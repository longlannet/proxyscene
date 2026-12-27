package manager

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	githubProbeURL   = "https://github.com/robots.txt"
	npmProbeURL      = "https://registry.npmjs.org/-/ping"
	telegramProbeURL = "https://api.telegram.org/"
)

// Only labels may appear in saved results or output. In particular, an
// explicit URL can contain secrets in its query and never inherits a built-in
// endpoint's exception to the 2xx rule.
type nodeProbeEndpoint struct {
	label            string
	url              *url.URL
	require204       bool
	telegramRedirect bool
}

type nodeProbePlan []nodeProbeEndpoint

func (p nodeProbePlan) label() string {
	labels := make([]string, len(p))
	for i, target := range p {
		labels[i] = target.label
	}
	return strings.Join(labels, "、")
}

func nodeProbeScenes(st *Store, scope string) ([]Scene, error) {
	switch scope = normalizeScope(scope); scope {
	case "", "default":
		if scenes := defaultProxyScenes(st); len(scenes) != 0 {
			return scenes, nil
		}
		fmt.Println("当前没有开启且跟随默认节点的代理场景，执行基础连通性检测。")
		fallthrough
	case "global":
		return []Scene{SceneGlobal}, nil
	case "dev", "telegram":
		return []Scene{Scene(scope)}, nil
	case "all":
		return []Scene{SceneGlobal, SceneDev, SceneTelegram}, nil
	default:
		return nil, fmt.Errorf("未知节点测试范围，可选 default、global、dev、telegram 或 all")
	}
}

func (c Config) nodeProbePlan(scenes []Scene) (nodeProbePlan, error) {
	if len(scenes) == 0 {
		return nil, fmt.Errorf("没有要测试的代理场景")
	}
	want := make(map[Scene]bool)
	for _, scene := range scenes {
		if !knownScene(scene) {
			return nil, fmt.Errorf("节点测试场景无效")
		}
		want[scene] = true
	}
	if c.testURLExplicit || c.TestURL != defaultTestURL {
		u, err := nodeProbeURL(c.TestURL, false)
		if err != nil {
			return nil, err
		}
		return nodeProbePlan{{label: "自定义 HTTPS 目标", url: u}}, nil
	}
	var plan nodeProbePlan
	for _, endpoint := range []struct {
		scene Scene
		label string
		raw   string
	}{
		{SceneGlobal, "Google", defaultTestURL},
		{SceneDev, "GitHub", githubProbeURL},
		{SceneDev, "npm", npmProbeURL},
		{SceneTelegram, "Telegram API", telegramProbeURL},
	} {
		if !want[endpoint.scene] {
			continue
		}
		u, err := nodeProbeURL(endpoint.raw, false)
		if err != nil {
			return nil, err
		}
		plan = append(plan, nodeProbeEndpoint{label: endpoint.label, url: u, require204: endpoint.scene == SceneGlobal, telegramRedirect: endpoint.scene == SceneTelegram})
	}
	return plan, nil
}

func (a *App) runSpeedTests(st *Store, scope string) ([]SpeedResult, error) {
	scenes, err := nodeProbeScenes(st, scope)
	if err != nil {
		return nil, err
	}
	plan, err := a.cfg.nodeProbePlan(scenes)
	if err != nil {
		return nil, err
	}
	fmt.Printf("通过节点检测 %s 的 HTTPS 连通性。\n", plan.label())
	if len(plan) > 1 {
		fmt.Println("各目标同时测试，全部通过才算成功，延迟取最慢的一次。")
	}
	signalCtx, stop := nodeProbeSignalContext()
	defer stop()
	ctx, cancel := context.WithTimeout(signalCtx, nodeProbeBatchTimeout)
	defer cancel()
	return a.probeNodes(ctx, st.Nodes, plan)
}

// An unattended check supplies its own cancellation and time budget. It must
// distinguish setup and cancellation errors from individual node failures.
func (a *App) probeNodesForScenes(ctx context.Context, nodes []Node, scenes []Scene) ([]SpeedResult, error) {
	plan, err := a.cfg.nodeProbePlan(scenes)
	if err != nil {
		return nil, err
	}
	return a.probeNodes(ctx, nodes, plan)
}

func (a *App) probeNodes(ctx context.Context, nodes []Node, plan nodeProbePlan) ([]SpeedResult, error) {
	workers, err := nodeProbeWorkerCount()
	if err != nil {
		return nil, err
	}
	started := time.Now()
	if err := a.validateNodeProbeBatch(ctx); err != nil {
		return nil, fmt.Errorf("节点测试准备失败，未保存结果或切换节点：%w", err)
	}
	results, err := runNodeProbeBatch(ctx, nodes, workers, func(ctx context.Context, n Node) (time.Duration, error) {
		return a.probeNode(ctx, n, plan...)
	})
	// A later worker may finish after the next batch. Share one timestamp
	// across this batch so it cannot overwrite newer probes.
	label := plan.label()
	for i := range results {
		results[i].TestedAt = started
		results[i].Target = label
	}
	return results, err
}

// One Xray child per node handles at most four distinct HTTPS destinations.
// Running the requests concurrently keeps them within one request budget.
func (p nodeProbePlan) request(ctx context.Context, client *http.Client) (time.Duration, error) {
	type result struct {
		latency time.Duration
		err     error
	}
	results := make([]result, len(p))
	var wg sync.WaitGroup
	for i, target := range p {
		wg.Go(func() {
			results[i].latency, results[i].err = target.request(ctx, client)
		})
	}
	wg.Wait()
	var slowest time.Duration
	for i, result := range results {
		if result.err != nil {
			return result.latency, fmt.Errorf("%s %w", p[i].label, result.err)
		}
		slowest = max(slowest, result.latency)
	}
	return slowest, nil
}

func (target nodeProbeEndpoint) accepts(resp *http.Response) bool {
	if target.require204 {
		return resp.StatusCode == http.StatusNoContent
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return true
	}
	// api.telegram.org redirects its root to the public Bot API page.
	// Verify that exact response without following it or using a bot token.
	return target.telegramRedirect && resp.StatusCode == http.StatusFound &&
		len(resp.Header.Values("Location")) == 1 && resp.Header.Get("Location") == "https://core.telegram.org/bots"
}
