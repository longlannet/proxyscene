package manager

import (
	"context"
	"errors"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func dnsTestStore() *Store {
	st := newStore()
	st.Nodes = []Node{
		{ID: "pinned", RawURL: "trojan://secret@edge.hidden.net:443"},
		{ID: "default", RawURL: "trojan://secret@[2001:db8::1]:443"},
		{ID: "shared", RawURL: "trojan://secret@EDGE.hidden.net:8443"},
	}
	st.DefaultNodeID = "default"
	st.SceneNodes[SceneGlobal] = "pinned"
	st.SceneNodes[SceneDev] = "shared"
	st.SceneEnabled[SceneGlobal], st.SceneEnabled[SceneDev], st.SceneEnabled[SceneTelegram] = true, true, true
	return st
}

func TestDNSLoopRisk(t *testing.T) {
	const loopback = "nameserver 127.0.2.1\noptions timeout:3"
	const socks = "proxy = 'socks5://user:secret@127.0.0.1:9876' # active\n"
	const proxy = "listen_addresses = []\n" + socks
	const rules = "forwarding_rules = 'nodes.txt'\n"
	const absolute = "forwarding_rules = \"/etc/dnscrypt-proxy/nodes.txt\"\n"
	cfg := Config{ProxyHost: "127.0.0.1", GlobalSocksPort: 9876, GlobalHTTPPort: 9877}
	for _, tc := range []struct {
		name, resolv, config, forward string
		risk                          bool
	}{
		{"Debian socket", loopback, proxy, "", true},
		{"http", loopback, "http_proxy=\"http://127.0.0.1:9877\"", "", true},
		{"explicit listener", loopback, "listen_addresses=['127.0.0.1:53', '127.0.2.1:53']\n" + socks, "", true},
		{"IPv6 listener", "nameserver ::1", "listen_addresses=['[::1]:53']\n" + socks, "", true},
		{"unrelated listener", loopback, socks + "listen_addresses = ['127.0.0.1:53']", "", false},
		{"unrelated stub", "nameserver 127.0.0.53", proxy, "", false},
		{"missing configuration", loopback, "", "", false},
		{"public nameserver", "nameserver 8.8.8.8", proxy, "", false},
		{"different socks port", loopback, "proxy = 'socks5://127.0.0.1:7894'", "", false},
		{"different bind", loopback, "proxy = 'socks5://127.0.0.2:9876'", "", false},
		{"comment", loopback, "# proxy = 'socks5://127.0.0.1:9876'", "", false},
		{"not global configuration", loopback, "[static]\n" + proxy, "", false},
		{"forwarded exact", loopback, proxy + rules, "EDGE.hidden.net. 8.8.8.8:53,1.1.1.1:53 # test", false},
		{"forwarded suffix", loopback, proxy + absolute, "hidden.net 1.1.1.1", false},
		{"suffix must respect label", loopback, proxy + rules, "den.net 8.8.8.8", true},
		{"missing rules", loopback, proxy + rules, "", true},
		{"commented rule", loopback, proxy + rules, "# edge.hidden.net 8.8.8.8", true},
		{"loops locally", loopback, proxy + rules, "edge.hidden.net 127.0.2.1", true},
		{"outside directory", loopback, proxy + "forwarding_rules = '/etc/shadow'", "", true},
		{"traversal", loopback, proxy + "forwarding_rules = '../shadow'", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			warning := cfg.dnsLoopRisk(dnsTestStore(), func(path string) string {
				switch path {
				case "/etc/resolv.conf":
					return tc.resolv
				case "/etc/dnscrypt-proxy/dnscrypt-proxy.toml":
					return tc.config
				case "/etc/dnscrypt-proxy/nodes.txt":
					return tc.forward
				default:
					t.Fatalf("unexpected file read %s", path)
					return ""
				}
			})
			if (warning != "") != tc.risk || strings.Contains(warning, "secret") || strings.Contains(warning, "hidden.net") {
				t.Fatalf("unexpected DNS warning %q", warning)
			}
		})
	}
}

func TestDNSLoopRiskRequiresGlobalSystemLookup(t *testing.T) {
	st := dnsTestStore()
	cfg := Config{NodeDNS: true}
	noReads := func(path string) string { t.Fatalf("unexpected file read %s", path); return "" }
	if cfg.dnsLoopRisk(st, noReads) != "" {
		t.Fatal("independent node resolver reported a loop")
	}
	cfg.NodeDNS = false
	st.SceneEnabled[SceneGlobal] = false
	if cfg.dnsLoopRisk(st, noReads) != "" {
		t.Fatal("disabled scene reported a loop")
	}
	st.SceneEnabled[SceneGlobal] = true
	delete(st.SceneNodes, SceneGlobal)
	if cfg.dnsLoopRisk(st, noReads) != "" {
		t.Fatal("IP literal reported a loop")
	}
}

func TestSystemDNSChecksScopeAndRedaction(t *testing.T) {
	cfg := Config{TestURL: defaultTestURL}
	st := dnsTestStore()
	scenes := []Scene{SceneGlobal, SceneDev, SceneTelegram}
	var nodeQueries, controlQueries atomic.Int32
	lookup := func(_ context.Context, host string) ([]net.IPAddr, error) {
		switch host {
		case "www.google.com":
			controlQueries.Add(1)
			return []net.IPAddr{{IP: net.IPv4(192, 0, 2, 1)}}, nil
		case "edge.hidden.net":
			nodeQueries.Add(1)
			return nil, &net.DNSError{IsNotFound: true, Name: host, Err: "secret"}
		default:
			t.Errorf("unexpected lookup %q", host)
			return nil, errors.New("unexpected")
		}
	}
	var output strings.Builder
	err := cfg.runDNSChecks(t.Context(), st, scenes, lookup, &output)
	got := output.String()
	if err == nil || !strings.Contains(got, "未找到地址记录") || !strings.Contains(got, "无需解析") || !strings.Contains(got, "通过") {
		t.Fatalf("unexpected DNS diagnostic %q, %v", got, err)
	}
	if strings.Contains(got+err.Error(), "hidden.net") || strings.Contains(got+err.Error(), "secret") {
		t.Fatal("DNS diagnostic disclosed a node or resolver error")
	}
	if controlQueries.Load() != 1 || nodeQueries.Load() != 1 {
		t.Fatal("shared endpoint should only be looked up once")
	}
	output.Reset()
	cfg.NodeDNS = true
	if err := cfg.runDNSChecks(t.Context(), st, scenes, lookup, &output); err != nil || !strings.Contains(output.String(), "独立解析") || nodeQueries.Load() != 1 || controlQueries.Load() != 2 {
		t.Fatalf("independent resolver queried system for a node: %v %s", err, output.String())
	}
}

func TestSystemDNSChecksSkipExplicitTarget(t *testing.T) {
	for _, c := range []Config{{TestURL: defaultTestURL, testURLExplicit: true}, {TestURL: "https://secret.example/private"}} {
		var output strings.Builder
		err := c.runDNSChecks(t.Context(), dnsTestStore(), []Scene{SceneGlobal}, func(context.Context, string) ([]net.IPAddr, error) {
			t.Error("explicit probe caused additional DNS traffic")
			return nil, nil
		}, &output)
		if err != nil || !strings.Contains(output.String(), "跳过") || strings.Contains(output.String(), "secret") {
			t.Fatalf("unexpected output %q %v", output.String(), err)
		}
	}
}

func TestSystemDNSChecksTimeout(t *testing.T) {
	var output strings.Builder
	ctx, cancel := context.WithTimeout(t.Context(), time.Millisecond)
	defer cancel()
	err := (Config{TestURL: defaultTestURL}).runDNSChecks(ctx, dnsTestStore(), []Scene{SceneGlobal}, func(ctx context.Context, _ string) ([]net.IPAddr, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}, &output)
	if err == nil || strings.Count(output.String(), "解析超时") != 2 {
		t.Fatalf("missing DNS timeout %q %v", output.String(), err)
	}
}
