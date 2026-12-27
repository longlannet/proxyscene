package manager

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func TestLiveScenesUseTheirOwnListeners(t *testing.T) {
	t.Setenv("PROXYSCENE_TEST_URL", "")
	t.Setenv("NO_PROXY", "*")
	st := newStore()
	st.Nodes = []Node{{ID: "default", Name: "private-name"}, {ID: "dedicated", RawURL: "private-link"}}
	st.DefaultNodeID = "default"
	st.SceneNodes[SceneDev] = "dedicated"
	cfg := DefaultConfig()
	cfg.ProxyHost = "127.0.0.1"
	var mu sync.Mutex
	hosts := make(map[Scene][]string)
	allArrived := make(chan struct{})
	arrived := 0
	// No relay connects to a destination. The first check can't finish until
	// the last scene reaches its listener, and a failure must not skip siblings.
	for scene, port := range map[Scene]*int{SceneGlobal: &cfg.GlobalHTTPPort, SceneDev: &cfg.DevHTTPPort, SceneTelegram: &cfg.TGHTTPPort} {
		st.SceneEnabled[scene] = true
		proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodConnect {
				t.Errorf("unexpected request method %s", r.Method)
			}
			mu.Lock()
			hosts[scene] = append(hosts[scene], r.Host)
			arrived++
			if arrived == 7 {
				close(allArrived)
			}
			mu.Unlock()
			select {
			case <-allArrived:
			case <-time.After(2 * time.Second):
				t.Error("checks did not run concurrently")
			}
			http.Error(w, "private-response", http.StatusBadGateway)
		}))
		defer proxy.Close()
		*port = proxy.Listener.Addr().(*net.TCPAddr).Port
	}
	out, err := captureMainMenuTestOutput(t, func() error {
		return NewApp(cfg).checkLiveScenes(st, []Scene{SceneGlobal, SceneDev, SceneGlobal, SceneTelegram})
	})
	if err == nil || strings.Count(out, "失败") != 7 || strings.Count(out, "耗时") != 7 || strings.Contains(out+err.Error(), "private-") {
		t.Fatalf("expected seven redacted failures: %v, %s", err, out)
	}
	mu.Lock()
	defer mu.Unlock()
	for scene, want := range map[Scene][]string{
		SceneGlobal:   {"api.telegram.org:443", "github.com:443", "registry.npmjs.org:443", "www.google.com:443"},
		SceneDev:      {"github.com:443", "registry.npmjs.org:443"},
		SceneTelegram: {"api.telegram.org:443"},
	} {
		slices.Sort(hosts[scene])
		if !slices.Equal(hosts[scene], want) {
			t.Errorf("%s received %v, want %v", scene, hosts[scene], want)
		}
	}
	order := []string{"全局代理 · 配置节点 #1 [default]", "Google", "GitHub", "npm", "Telegram API", "开发代理 · 配置节点 #2 [dedicate]", "GitHub", "npm", "Telegram 出口 · 配置节点 #1 [default]", "Telegram API"}
	for _, part := range order {
		_, rest, found := strings.Cut(out, part)
		if !found {
			t.Fatalf("missing or out of order: %s in %q", part, out)
		}
		out = rest
	}
}

func TestLiveSceneCustomTargetAndDisabledListeners(t *testing.T) {
	t.Setenv("PROXYSCENE_TEST_URL", "https://private.example/check?token=private-secret")
	cfg := DefaultConfig()
	connects := make(chan string, 8)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		connects <- r.Host
		if r.Method == http.MethodGet && r.URL.IsAbs() && r.URL.Path == "/check" {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer proxy.Close()
	cfg.ProxyHost = "127.0.0.1"
	cfg.GlobalHTTPPort = proxy.Listener.Addr().(*net.TCPAddr).Port
	cfg.TGHTTPPort = cfg.GlobalHTTPPort
	cfg.DevHTTPPort = cfg.GlobalHTTPPort
	st := newStore()
	st.Nodes = []Node{{ID: "node"}}
	st.TelegramListener = true // direct Telegram must never be tested as a proxy
	scenes := []Scene{SceneGlobal, SceneTelegram, SceneDev}
	check := func() error { return NewApp(cfg).checkLiveScenes(st, scenes) }
	if err := check(); err == nil || len(connects) != 0 {
		t.Fatal("checked a disabled scene")
	}
	st.SceneEnabled[SceneGlobal] = true
	out, err := captureMainMenuTestOutput(t, check)
	if err == nil || !strings.Contains(out, "自定义 HTTPS 目标") || strings.Contains(out+err.Error(), "private") ||
		len(connects) != 1 || <-connects != "private.example:443" {
		t.Fatalf("unexpected explicit target handling: %s %v", out, err)
	}
	cfg.TestURL = "http://127.0.0.1:81/check"
	out, err = captureMainMenuTestOutput(t, check)
	if err != nil || !strings.Contains(out, "自定义 HTTP 目标") || !strings.Contains(out, "HTTP 200") ||
		strings.Contains(out, "private") || len(connects) != 1 || <-connects != "127.0.0.1:81" {
		t.Fatalf("custom HTTP check did not use the live listener: %s %v", out, err)
	}
	cfg.TestURL = "https://localhost/check?token=private-secret"
	if plan, err := cfg.liveCheckPlan(SceneGlobal); err != nil || len(plan) != 1 || plan[0].url.String() != cfg.TestURL {
		t.Fatal("live HTTPS check rejected a local service")
	}
	for _, raw := range []string{"http://127.0.0.1:81/check?token=private-secret", "https://private@example.com", "http://a:private@example.com", "https://example.com/#private", "http://:81/?private", "ftp://private", "http://private:65536"} {
		cfg.TestURL = raw
		if err := check(); err == nil || strings.Contains(err.Error(), "private") || len(connects) != 0 {
			t.Fatal("invalid URL was contacted or leaked")
		}
	}
}

func TestLiveTargetHTTPSPolicy(t *testing.T) {
	const bots = "https://core.telegram.org/bots"
	for _, tc := range []struct {
		name           string
		code           int
		location       string
		google, tg, ok bool
	}{
		{"Google", 204, "", true, false, true},
		{"Google captive portal", 200, "", true, false, false},
		{"custom", 200, "", false, false, true},
		{"custom redirect", 302, bots, false, false, false},
		{"Telegram", 302, bots, false, true, true},
		{"wrong Telegram redirect", 302, bots + "?token=private", false, true, false},
		{"oversized", 200, "", false, false, false},
		{"truncated", 200, "", false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/check" {
					t.Error("unexpected request or redirect followed")
				}
				if tc.location != "" {
					w.Header().Set("Location", tc.location)
				}
				if tc.name == "truncated" {
					w.Header().Set("Content-Length", "100")
				}
				w.WriteHeader(tc.code)
				if tc.name == "oversized" {
					_, _ = io.WriteString(w, strings.Repeat("x", nodeProbeBodyLimit+1))
				}
			}))
			defer server.Close()
			connects := make(chan string, 12)
			proxy := subscriptionTestProxy(t, server.Listener.Addr().String(), connects)
			defer proxy.Close()
			proxyURL, _ := url.Parse(proxy.URL)
			client := liveProxyClient(proxyURL)
			defer client.CloseIdleConnections()
			roots := x509.NewCertPool()
			roots.AddCert(server.Certificate())
			client.Transport.(*http.Transport).TLSClientConfig.RootCAs = roots
			dest, _ := url.Parse("https://example.com/check?token=private")
			result := checkLiveTarget(t.Context(), client, nodeProbeEndpoint{url: dest, telegramRedirect: tc.tg, require204: tc.google})
			if (result.failure == "") != tc.ok || result.status != tc.code || result.elapsed <= 0 ||
				strings.Contains(result.failure, "private") || len(connects) != 1 || <-connects != "example.com:443" {
				t.Fatalf("unexpected live HTTPS result: %+v", result)
			}
		})
	}
}

func TestLiveTargetErrorsRedacted(t *testing.T) {
	dest, _ := url.Parse("https://example.com/check?token=private")
	for _, tc := range []struct {
		err  error
		want string
	}{
		{context.DeadlineExceeded, "超时"},
		{context.Canceled, "取消"},
		{syscall.ECONNREFUSED, "拒绝连接"},
		{&tls.CertificateVerificationError{Err: errors.New("private")}, "证书验证失败"},
		{errors.New("private"), "无法通过代理"},
	} {
		client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) { return nil, tc.err })}
		result := checkLiveTarget(t.Context(), client, nodeProbeEndpoint{url: dest})
		if !strings.Contains(result.failure, tc.want) || strings.Contains(result.failure, "private") || result.status != 0 {
			t.Fatalf("unexpected error result: %+v", result)
		}
	}
}
