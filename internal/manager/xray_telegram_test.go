package manager

import (
	"bytes"
	"encoding/json"
	"slices"
	"testing"
)

func TestXrayTelegramListenerWithoutNodes(t *testing.T) {
	a := NewApp(Config{ProxyHost: "127.0.0.1", TGHTTPPort: 7892, TGSocksPort: 7893})
	st := newStore()
	if _, err := a.renderXrayConfig(st); err == nil {
		t.Fatal("idle legacy state should have no config")
	}
	st.TelegramListener = true
	data, err := a.renderXrayConfig(st)
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		Inbounds []struct {
			Tag, Listen, Protocol string
			Port                  int
			Settings              struct{ UDP bool }
		}
		Outbounds []struct{ Tag, Protocol string }
		Routing   struct {
			Rules []struct {
				InboundTag  []string
				OutboundTag string
			}
		}
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		t.Fatal(err)
	}
	if len(cfg.Inbounds) != 2 || len(cfg.Outbounds) != 1 || len(cfg.Routing.Rules) != 1 {
		t.Fatalf("unexpected routes: %s", data)
	}
	http, socks := cfg.Inbounds[0], cfg.Inbounds[1]
	if http.Tag != "telegram-http" || http.Protocol != "http" || http.Listen != "127.0.0.1" || http.Port != 7892 ||
		socks.Tag != "telegram-socks" || socks.Protocol != "socks" || socks.Listen != "127.0.0.1" || socks.Port != 7893 || !socks.Settings.UDP {
		t.Fatalf("unexpected TG listeners: %s", data)
	}
	rule, out := cfg.Routing.Rules[0], cfg.Outbounds[0]
	if !slices.Equal(rule.InboundTag, []string{http.Tag, socks.Tag}) || rule.OutboundTag != "direct-telegram" ||
		out.Tag != rule.OutboundTag || out.Protocol != "freedom" {
		t.Fatalf("unexpected direct route: %s", data)
	}
	st.SceneEnabled[SceneTelegram] = true
	if _, err := a.renderXrayConfig(st); err == nil {
		t.Fatal("TG on without nodes must fail, even with a fixed listener")
	}
	st.Nodes = []Node{{ID: "broken", RawURL: "invalid"}}
	if _, err := a.renderXrayConfig(st); err == nil {
		t.Fatal("TG on with an invalid node must fail")
	}
}

func TestXrayTelegramListenerIsolatedFromOtherScenes(t *testing.T) {
	a := NewApp(Config{ProxyHost: "127.0.0.1", TGHTTPPort: 17892, TGSocksPort: 17893, GlobalHTTPPort: 17890, GlobalSocksPort: 17894})
	st := newStore()
	st.Nodes = []Node{{ID: "global", RawURL: "trojan://global-key@global.test:443"}, {ID: "tg", RawURL: "trojan://tg-key@telegram.test:443"}}
	st.SceneEnabled[SceneGlobal] = true
	st.SceneNodes[SceneTelegram] = "tg"
	render := func() []byte {
		t.Helper()
		b, err := a.renderXrayConfig(st)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	if b := render(); bytes.Contains(b, []byte("telegram")) {
		t.Fatalf("legacy TG off must not listen: %s", b)
	}
	st.TelegramListener = true
	b := render()
	var cfg struct{ Outbounds []struct{ Tag string } }
	if err := json.Unmarshal(b, &cfg); err != nil {
		t.Fatal(err)
	}
	if len(cfg.Outbounds) != 2 || cfg.Outbounds[0].Tag != "proxy-global" || cfg.Outbounds[1].Tag != "direct-telegram" ||
		!bytes.Contains(b, []byte("global-key")) || bytes.Contains(b, []byte("tg-key")) {
		t.Fatalf("direct route changed the default outbound or exposed the disabled TG node: %s", b)
	}
	st.SceneEnabled[SceneTelegram] = true
	b = render()
	st.TelegramListener = false
	if !bytes.Equal(b, render()) || !bytes.Contains(b, []byte("proxy-telegram")) ||
		!bytes.Contains(b, []byte("tg-key")) || bytes.Contains(b, []byte("freedom")) {
		t.Fatalf("TG on must use the same selected node, regardless of listener setting: %s", b)
	}
}
