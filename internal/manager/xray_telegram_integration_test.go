package manager

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func startTelegramFixtureCore(t *testing.T, bin string, config []byte, ports ...int) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, config, 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	t.Cleanup(cancel)
	check := exec.CommandContext(ctx, bin, "run", "-test", "-format", "json", "-config", path)
	check.Env = []string{"PATH=/usr/bin:/bin"}
	if output, err := check.CombinedOutput(); err != nil {
		t.Fatalf("invalid Xray config: %v: %s", err, output)
	}
	cmd := exec.CommandContext(ctx, bin, "run", "-config", path)
	cmd.Env = check.Env
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
	var log bytes.Buffer
	cmd.Stdout, cmd.Stderr = &log, &log
	done, err := startNodeProbeProcess(cmd, cancel)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancel()
		<-done
		if t.Failed() {
			t.Log(log.String())
		}
	})
	ready, stop := context.WithTimeout(ctx, 5*time.Second)
	defer stop()
	for _, port := range ports {
		if err := waitNodeProbeListener(ready, cmd.Process.Pid, port, done); err != nil {
			t.Fatalf("Xray did not bind port %d: %v", port, err)
		}
	}
}

// All requests use the same loopback HTTPS URL. Each synthetic VLESS node
// redirects to its own HTTPS endpoint, so an unintended direct connection or
// a cross-scene route cannot pass just because the destination is reachable.
func TestXrayTelegramListenerForwardingWithPinnedXray(t *testing.T) {
	bin := os.Getenv("PROXYSCENE_TEST_XRAY")
	if bin == "" {
		t.Skip("set PROXYSCENE_TEST_XRAY for real routing integration")
	}
	bin = copyProtocolFixtureCore(t, bin)
	ca := newProtocolFixtureTLS(t)
	target, direct := protocolHTTPSFixture(t, ca)
	hits := map[Scene]*atomic.Int64{"direct": direct}
	st := newStore()
	st.TelegramListener = true
	for _, scene := range []Scene{SceneGlobal, SceneDev, SceneTelegram} {
		redirect, requests := protocolHTTPSFixture(t, ca)
		hits[scene] = requests
		raw, inbound := protocolFixtureNode(t, "vless", ca)
		dst := redirect.Listener.Addr().(*net.TCPAddr)
		settings := map[string]any{
			"redirect": dst.String(),
			"finalRules": []any{
				map[string]any{"action": "allow", "network": "tcp", "ip": []string{"127.0.0.1"}, "port": dst.Port},
				map[string]any{"action": "block", "blockDelay": "0"},
			},
		}
		server, err := json.Marshal(map[string]any{
			"inbounds":  []any{inbound},
			"outbounds": []any{map[string]any{"protocol": "freedom", "settings": settings}},
		})
		if err != nil {
			t.Fatal(err)
		}
		startTelegramFixtureCore(t, bin, server, inbound["port"].(int))
		st.Nodes = append(st.Nodes, Node{ID: string(scene), RawURL: raw})
		st.SceneNodes[scene] = string(scene)
		st.SceneEnabled[scene] = true
	}
	// Reuse the same ephemeral ports across off/on/off.
	cfg := Config{ProxyHost: "127.0.0.1"}
	ports := reserveTelegramFixturePorts(t, &cfg)
	want := map[Scene]int64{}
	probe := func(t *testing.T, address string, scene Scene) {
		t.Helper()
		proxy, err := url.Parse(address)
		if err != nil {
			t.Fatal(err)
		}
		tr := &http.Transport{Proxy: http.ProxyURL(proxy), TLSClientConfig: &tls.Config{RootCAs: ca.roots, MinVersion: tls.VersionTLS12}}
		defer tr.CloseIdleConnections()
		client := &http.Client{Transport: tr, Timeout: 5 * time.Second}
		resp, err := client.Get(target.URL)
		if err != nil {
			t.Fatalf("%s: %v", address, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNoContent {
			t.Fatalf("%s: unexpected HTTPS result %s", address, resp.Status)
		}
		want[scene]++
		for route, count := range hits {
			if count.Load() != want[route] {
				t.Fatalf("%s expected %s, %s saw %d requests, want %d", address, scene, route, count.Load(), want[route])
			}
		}
	}
	standalone := newStore()
	standalone.TelegramListener = true
	for _, tc := range []struct {
		name  string
		store *Store
		tg    Scene
	}{
		{"off", st, "direct"},
		{"on", st, SceneTelegram},
		{"off-again", st, "direct"},
		{"no-nodes", standalone, "direct"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			candidate := cloneStore(tc.store)
			readyPorts := ports
			if len(candidate.Nodes) == 0 {
				readyPorts = []int{cfg.TGHTTPPort, cfg.TGSocksPort}
			}
			candidate.SceneEnabled[SceneTelegram] = tc.tg == SceneTelegram
			config, err := NewApp(cfg).renderXrayConfig(candidate)
			if err != nil {
				t.Fatal(err)
			}
			startTelegramFixtureCore(t, bin, config, readyPorts...)
			probe(t, cfg.HTTPAddr(SceneTelegram), tc.tg)
			probe(t, cfg.TGSocksAddr(), tc.tg)
			if len(candidate.Nodes) == 0 {
				return
			}
			probe(t, cfg.HTTPAddr(SceneDev), SceneDev)
			probe(t, cfg.HTTPAddr(SceneGlobal), SceneGlobal)
			probe(t, cfg.GlobalSocksAddr(), SceneGlobal)
		})
	}
}

func reserveTelegramFixturePorts(t *testing.T, cfg *Config) []int {
	t.Helper()
	var ports []int
	for _, field := range []*int{&cfg.TGHTTPPort, &cfg.TGSocksPort, &cfg.DevHTTPPort, &cfg.GlobalHTTPPort, &cfg.GlobalSocksPort} {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer l.Close()
		*field = l.Addr().(*net.TCPAddr).Port
		ports = append(ports, *field)
	}
	return ports
}
