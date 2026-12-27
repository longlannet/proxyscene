package manager

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// A live check goes through the scene's own HTTP listener. Its node label
// describes the saved selection, not a claim about the remote exit identity.
type liveSceneCheck struct {
	heading string
	client  *http.Client
	plan    nodeProbePlan
	results []liveCheckResult
}

type liveCheckResult struct {
	elapsed time.Duration
	status  int
	failure string
}

func (c Config) liveCheckPlan(scene Scene) (nodeProbePlan, error) {
	// The live listener also supports operator-specified HTTP and LAN
	// services. Never broaden the separate isolated Xray probe policy.
	if c.testURLExplicit || c.TestURL != defaultTestURL {
		u, err := url.Parse(c.TestURL)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" || u.User != nil ||
			u.Opaque != "" || strings.Contains(c.TestURL, "#") || strings.HasSuffix(u.Host, ":") {
			return nil, fmt.Errorf("自定义检测地址必须是无用户信息和片段的 HTTP(S) URL")
		}
		if u.Scheme == "http" && (u.RawQuery != "" || u.ForceQuery) {
			return nil, fmt.Errorf("明文 HTTP 检测地址不能带查询参数，请使用 HTTPS")
		}
		if p := u.Port(); p != "" {
			port, err := strconv.Atoi(p)
			if err != nil || port < 1 || port > 65535 {
				return nil, fmt.Errorf("自定义检测地址端口无效")
			}
		}
		return nodeProbePlan{{label: "自定义 " + strings.ToUpper(u.Scheme) + " 目标", url: u}}, nil
	}
	if scene == SceneGlobal {
		return c.nodeProbePlan([]Scene{SceneGlobal, SceneDev, SceneTelegram})
	}
	return c.nodeProbePlan([]Scene{scene})
}

func (a *App) checkLiveScenes(st *Store, scenes []Scene) error {
	var checks []liveSceneCheck
	seen := make(map[Scene]bool)
	for _, scene := range scenes {
		if st == nil || !knownScene(scene) {
			return fmt.Errorf("代理检测场景无效")
		}
		if seen[scene] || !st.SceneEnabled[scene] {
			continue
		}
		seen[scene] = true
		id := st.selectedNodeID(scene)
		index := slices.IndexFunc(st.Nodes, func(n Node) bool { return n.ID == id })
		if !safeStoreIdentifier(id) || index < 0 {
			return fmt.Errorf("%s没有可用节点", menuSceneName(scene))
		}
		plan, err := a.cfg.liveCheckPlan(scene)
		if err != nil {
			return err
		}
		proxy, err := url.Parse(a.cfg.HTTPAddr(scene))
		if err != nil {
			return fmt.Errorf("%s入口地址无效", menuSceneName(scene))
		}
		client := liveProxyClient(proxy)
		defer client.CloseIdleConnections()
		checks = append(checks, liveSceneCheck{
			heading: fmt.Sprintf("%s · 配置节点 #%d [%s] · HTTP 入口 %s", menuSceneName(scene), index+1, menuShortNodeID(st, id), proxy.Port()),
			client:  client,
			plan:    plan,
			results: make([]liveCheckResult, len(plan)),
		})
	}
	if len(checks) == 0 {
		return fmt.Errorf("没有已开启的代理场景可检测")
	}

	// At most 4 + 2 + 1 requests share a single deadline. Keep the output in
	// scene/target order even if one listener fails before another connects.
	signalCtx, stop := nodeProbeSignalContext()
	defer stop()
	ctx, cancel := context.WithTimeout(signalCtx, nodeProbeRequestTimeout)
	defer cancel()
	var wg sync.WaitGroup
	for _, check := range checks {
		for i, target := range check.plan {
			wg.Go(func() {
				check.results[i] = checkLiveTarget(ctx, check.client, target)
			})
		}
	}
	wg.Wait()
	failed := 0
	for _, check := range checks {
		fmt.Println(check.heading)
		for i, result := range check.results {
			outcome := "通过"
			if result.failure != "" {
				failed++
				outcome = "失败，" + result.failure
			}
			if result.status != 0 {
				outcome += fmt.Sprintf("（HTTP %d）", result.status)
			}
			fmt.Printf("  %s  %s，耗时 %dms\n", check.plan[i].label, outcome, result.elapsed.Milliseconds())
		}
	}
	if failed != 0 {
		return fmt.Errorf("%d 项代理入口检测未通过", failed)
	}
	return nil
}

func liveProxyClient(proxy *url.URL) *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			Proxy: http.ProxyURL(proxy), TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12},
			MaxResponseHeaderBytes: 16 << 10, DisableKeepAlives: true, DisableCompression: true,
		},
		Timeout:       nodeProbeRequestTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func checkLiveTarget(ctx context.Context, client *http.Client, target nodeProbeEndpoint) (result liveCheckResult) {
	start := time.Now()
	defer func() { result.elapsed = time.Since(start) }()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.url.String(), nil)
	if err != nil {
		result.failure = "无法创建检测请求"
		return
	}
	req.Header.Set("User-Agent", "proxyscene/"+Version+" live-check")
	resp, err := client.Do(req)
	if err != nil {
		// URL errors, proxy status lines and TLS errors may contain secrets.
		var certErr *tls.CertificateVerificationError
		switch {
		case errors.Is(err, context.Canceled):
			result.failure = "已取消"
		case errors.Is(err, context.DeadlineExceeded) || os.IsTimeout(err):
			result.failure = "连接或响应超时"
		case errors.Is(err, syscall.ECONNREFUSED):
			result.failure = "代理入口拒绝连接"
		case errors.As(err, &certErr):
			result.failure = "TLS 证书验证失败"
		default:
			result.failure = "无法通过代理连接目标"
		}
		return
	}
	defer resp.Body.Close()
	result.status = resp.StatusCode
	if target.require204 && resp.StatusCode != http.StatusNoContent {
		result.failure = "预期 HTTP 204"
		return
	}
	if !target.accepts(resp) {
		result.failure = "目标返回异常状态或重定向"
		return
	}
	n, err := io.Copy(io.Discard, io.LimitReader(resp.Body, nodeProbeBodyLimit+1))
	switch {
	case errors.Is(ctx.Err(), context.Canceled):
		result.failure = "已取消"
	case ctx.Err() != nil || errors.Is(err, context.DeadlineExceeded) || os.IsTimeout(err):
		result.failure = "读取响应超时"
	case err != nil:
		result.failure = "响应接收不完整"
	case n > nodeProbeBodyLimit:
		result.failure = "响应超过 64 KiB 限制"
	}
	return
}
