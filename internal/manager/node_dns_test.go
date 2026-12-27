package manager

import (
	"bytes"
	"crypto/tls"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestNodeDNSSelection(t *testing.T) {
	cfg := DefaultConfig()
	if cfg.usesNodeDNS("node.example.org") {
		t.Fatal("unsolicited public DNS on upgrade")
	}
	cfg.NodeDNS = true
	for _, h := range []string{"", "node", "node.local", "host.LOCALHOST.", "home.arpa", "private.lan", "a.internal", "node.test", "127.0.0.1", "192.0.2.1", "::1", "a b.net"} {
		if cfg.usesNodeDNS(h) {
			t.Fatalf("unexpected public lookup for %q", h)
		}
	}
	if !cfg.usesNodeDNS("node.example.org.") {
		t.Fatal("missing DNS")
	}
	st := newStore()
	st.Nodes = []Node{{ID: "node", RawURL: "trojan://password@node.example.org:443?sni=server.example.org"}, {ID: "local", RawURL: "trojan://password@internal.lan:443"}}
	st.DefaultNodeID = "node"
	st.SceneEnabled[SceneGlobal] = true
	st.SceneEnabled[SceneDev] = true
	st.SceneNodes[SceneDev] = "local"
	st.TelegramListener = true
	raw, err := NewApp(cfg).renderXrayConfig(st)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Count(raw, []byte("ForceIP")) != 1 || !bytes.Contains(raw, []byte("tcp+local://8.8.8.8:53")) || !bytes.Contains(raw, []byte("tcp+local://1.1.1.1:53")) {
		t.Fatal("unexpected resolution scope")
	}
	var config struct {
		Outbounds []struct {
			Tag            string
			StreamSettings map[string]any
		}
	}
	if err := json.Unmarshal(raw, &config); err != nil {
		t.Fatal(err)
	}
	for _, o := range config.Outbounds {
		if (o.StreamSettings["sockopt"] != nil) != (o.Tag == "proxy-global") {
			t.Fatal("DNS policy leaked to another outbound")
		}
	}
	cfg.NodeDNS = false
	raw, err = NewApp(cfg).renderXrayConfig(st)
	if err != nil || bytes.Contains(raw, []byte("ForceIP")) || bytes.Contains(raw, []byte(`"dns"`)) {
		t.Fatal("disabled policy changed runtime config")
	}
}

func TestCoreNodeDNSTransaction(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(map[bool]string{false: "persist", true: "rollback"}[fail], func(t *testing.T) {
			withTemporaryNodeLocks(t)
			f := newCoreRuntimeFixture(t)
			f.store.Nodes[0].RawURL = "trojan://secret@node.example.org:443?sni=probe.test"
			prepareSubscriptionRuntimeFixture(t, f)
			old := f.file(f.app.cfg.XrayConfig())
			failure := errors.New("simulated write failure")
			if fail {
				persist := runtimePersistStore
				t.Cleanup(func() { runtimePersistStore = persist })
				runtimePersistStore = func(*App, *Store) error { return failure }
			}
			err := f.app.dnsCommand([]string{"on"})
			if fail {
				if !errors.Is(err, failure) || !coreFilesEqual(old, f.file(f.app.cfg.XrayConfig())) || f.app.cfg.NodeDNS {
					t.Fatalf("rollback failed: %v", err)
				}
				assertSubscriptionStoreUnchanged(t, f.app, f.store)
				current, err := f.app.loadStore()
				if err != nil {
					t.Fatal(err)
				}
				if _, err := f.app.diagnosticInvocation(current); err != nil {
					t.Fatalf("restored core cannot be diagnosed: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			a := NewApp(f.app.cfg)
			a.cfg.NodeDNS = false
			st, err := a.loadStoreForBoot()
			if err != nil || !a.cfg.NodeDNS || !st.RuntimeConfig.NodeDNS || !reflect.DeepEqual(st.Nodes, f.store.Nodes) || !bytes.Contains(f.file(a.cfg.XrayConfig()).Content, []byte("ForceIP")) || f.restarts != 1 {
				t.Fatalf("boot state not saved: %v", err)
			}
			if _, err := a.diagnosticInvocation(st); err != nil {
				t.Fatal(err)
			}
			if err := a.dnsCommand([]string{"off"}); err != nil || a.cfg.NodeDNS || !coreFilesEqual(old, f.file(a.cfg.XrayConfig())) {
				t.Fatalf("off did not restore system resolution: %v", err)
			}
			if _, err := a.diagnosticInvocation(st); err == nil {
				t.Fatal("stale snapshot trusted")
			}
		})
	}
}

// Answer only the fixture's endpoint. An AAAA query has no records. Any
// attempt to resolve a target or TLS name here invalidates the test.
func localNodeResolver(t *testing.T) *atomic.Int32 {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	old := nodeDNSServers
	nodeDNSServers = []string{"tcp+local://" + listener.Addr().String()}
	hits := new(atomic.Int32)
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		for {
			c, err := listener.Accept()
			if err != nil {
				return
			}
			func() {
				defer c.Close()
				_ = c.SetDeadline(time.Now().Add(2 * time.Second))
				var size uint16
				if binary.Read(c, binary.BigEndian, &size) != nil {
					return
				}
				query := make([]byte, size)
				const qname = "\x04node\x07example\x03org\x00"
				end := 12 + len(qname)
				if _, err := io.ReadFull(c, query); err != nil || len(query) < end+4 || string(query[12:end]) != qname {
					t.Error("unexpected DNS query")
					return
				}
				answer := query[:end+4]
				binary.BigEndian.PutUint16(answer[2:], 0x8180)
				clear(answer[6:12])
				if binary.BigEndian.Uint16(answer[end:]) == 1 {
					hits.Add(1)
					answer[7] = 1
					answer = append(answer, 0xc0, 12, 0, 1, 0, 1, 0, 0, 0, 30, 0, 4, 127, 0, 0, 1)
				}
				_, _ = c.Write(append(binary.BigEndian.AppendUint16(nil, uint16(len(answer))), answer...))
			}()
		}
	}()
	t.Cleanup(func() { listener.Close(); <-finished; nodeDNSServers = old })
	return hits
}

func TestNodeDNSWithPinnedXray(t *testing.T) {
	bin := os.Getenv("PROXYSCENE_TEST_XRAY")
	if bin == "" {
		t.Skip("set PROXYSCENE_TEST_XRAY for a local DNS and TLS integration")
	}
	bin = copyProtocolFixtureCore(t, bin)
	hits := localNodeResolver(t)
	ca := newProtocolFixtureTLS(t)
	target, requests := protocolHTTPSFixture(t, ca)
	for _, kind := range []string{"trojan", "ss", "hysteria2"} {
		t.Run(kind, func(t *testing.T) {
			raw, in := protocolFixtureNode(t, kind, ca)
			startProtocolFixtureServer(t, bin, in, target.URL)
			pn, err := parseRuntimeNode(strings.Replace(raw, "@127.0.0.1:", "@node.example.org:", 1))
			if err != nil {
				t.Fatal(err)
			}
			trustProtocolFixtureCA(pn, ca)
			app, opts := protocolFixtureProbe(t, bin)
			app.cfg.NodeDNS = true
			opts.targetURL, opts.allowLocalTarget = target.URL, true
			opts.tlsConfig = &tls.Config{RootCAs: ca.roots, MinVersion: tls.VersionTLS12}
			opts.requestTimeout = 5 * time.Second
			before, got := hits.Load(), requests.Load()
			if _, err := app.probeParsedNode(t.Context(), pn, opts); err != nil {
				t.Fatalf("independent DNS failed, A queries=%d: %v", hits.Load()-before, err)
			}
			if hits.Load() == before || requests.Load() != got+1 {
				t.Fatal("expected endpoint DNS and a forwarded HTTPS request")
			}
		})
	}
}
