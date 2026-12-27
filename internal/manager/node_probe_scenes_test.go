package manager

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestNodeProbeTargetsFollowScope(t *testing.T) {
	t.Setenv("PROXYSCENE_TEST_URL", "")
	cfg := DefaultConfig()
	for _, tc := range []struct {
		scope string
		want  []string
	}{
		{"", []string{defaultTestURL}},
		{"default", []string{defaultTestURL}},
		{"全局", []string{defaultTestURL}},
		{"dev", []string{githubProbeURL, npmProbeURL}},
		{"telegram", []string{telegramProbeURL}},
		{"tg", []string{telegramProbeURL}},
		{"全部", []string{defaultTestURL, githubProbeURL, npmProbeURL, telegramProbeURL}},
	} {
		t.Run(tc.scope, func(t *testing.T) {
			scenes, err := nodeProbeScenes(newStore(), tc.scope)
			if err != nil {
				t.Fatal(err)
			}
			plan, err := cfg.nodeProbePlan(scenes)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, endpoint := range plan {
				got = append(got, endpoint.url.String())
				if endpoint.telegramRedirect != (endpoint.url.String() == telegramProbeURL) {
					t.Fatal("Telegram redirect acceptance has the wrong scope")
				}
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("got targets %v, want %v", got, tc.want)
			}
		})
	}
	if _, err := nodeProbeScenes(newStore(), "unknown"); err == nil {
		t.Fatal("unknown scope silently selected a default probe")
	}
	for _, scenes := range [][]Scene{nil, {SceneTelegram, "unknown"}} {
		if _, err := cfg.nodeProbePlan(scenes); err == nil {
			t.Errorf("accepted invalid scenes %v", scenes)
		}
	}
	plan, err := cfg.nodeProbePlan([]Scene{SceneTelegram, SceneDev, SceneDev})
	if err != nil || plan.label() != "GitHub、npm、Telegram API" {
		t.Fatalf("combined probe was not limited to distinct requested targets: %q, %v", plan.label(), err)
	}
}

func TestNodeProbeExplicitTargetIsStrictAndRedacted(t *testing.T) {
	scenes := []Scene{SceneDev, SceneTelegram}
	for _, raw := range []string{defaultTestURL, telegramProbeURL, "https://health.example/check?token=test-secret"} {
		t.Setenv("PROXYSCENE_TEST_URL", raw)
		cfg := DefaultConfig()
		plan, err := cfg.runtimeConfig().applyTo(cfg).nodeProbePlan(scenes)
		if err != nil || len(plan) != 1 || plan[0].url.String() != raw || plan[0].telegramRedirect || !plan[0].accepts(&http.Response{StatusCode: http.StatusOK}) || plan.label() != "自定义 HTTPS 目标" {
			t.Fatalf("explicit HTTPS target lost its single-target policy, err=%v", err)
		}
		config, err := (Config{}).renderNodeProbeConfig(&parsedNode{Outbound: map[string]any{"protocol": "freedom"}}, plan, 12345, "fixture")
		if err != nil || strings.Contains(string(config), "test-secret") {
			t.Fatal("could not render probe rules without URL secrets")
		}
	}
	for _, raw := range []string{"http://example.com/?token=test-secret", "https://localhost/?token=test-secret"} {
		t.Setenv("PROXYSCENE_TEST_URL", raw)
		if _, err := DefaultConfig().nodeProbePlan(scenes); err == nil || strings.Contains(err.Error(), "test-secret") {
			t.Errorf("custom URL accepted or included in error: %v", err)
		}
	}
}

func TestNodeProbeTelegramRedirectPolicy(t *testing.T) {
	t.Setenv("PROXYSCENE_TEST_URL", "")
	plan, err := DefaultConfig().nodeProbePlan([]Scene{SceneGlobal, SceneTelegram})
	if err != nil {
		t.Fatal(err)
	}
	const bots = "https://core.telegram.org/bots"
	for _, tc := range []struct {
		status   int
		location string
		want     bool
	}{
		{http.StatusOK, "", true},
		{http.StatusNoContent, "", true},
		{http.StatusFound, bots, true},
		{http.StatusFound, "", false},
		{http.StatusFound, "https://example.com/", false},
		{http.StatusFound, bots + "?token=test", false},
		{http.StatusMovedPermanently, bots, false},
		{http.StatusTooManyRequests, bots, false},
	} {
		resp := &http.Response{StatusCode: tc.status, Header: http.Header{"Location": []string{tc.location}}}
		if plan[1].accepts(resp) != tc.want || plan[0].accepts(resp) != (tc.status == http.StatusNoContent) {
			t.Errorf("unexpected response policy for %d %q", tc.status, tc.location)
		}
	}
}

func TestNodeProbeMultiTargetRoutingOnlyAllowsPlannedHosts(t *testing.T) {
	t.Setenv("PROXYSCENE_TEST_URL", "")
	plan, err := DefaultConfig().nodeProbePlan([]Scene{SceneDev, SceneTelegram})
	if err != nil {
		t.Fatal(err)
	}
	config, err := (Config{}).renderNodeProbeConfig(&parsedNode{Outbound: map[string]any{"protocol": "freedom"}}, plan, 12345, "fixture")
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		Outbounds []struct{ Tag, Protocol string }
		Routing   struct {
			Rules []struct {
				Domain, InboundTag         []string
				Network, Port, OutboundTag string
			}
		}
	}
	if err := json.Unmarshal(config, &cfg); err != nil {
		t.Fatal(err)
	}
	if len(cfg.Outbounds) != 2 || cfg.Outbounds[0].Protocol != "blackhole" || cfg.Outbounds[1].Tag != "probe-node" || len(cfg.Routing.Rules) != 3 {
		t.Fatal("unexpected default outbound or routing rules")
	}
	for i, host := range []string{"github.com", "registry.npmjs.org", "api.telegram.org"} {
		rule := cfg.Routing.Rules[i]
		if !slices.Equal(rule.Domain, []string{"full:" + host}) || !slices.Equal(rule.InboundTag, []string{"probe-http"}) ||
			rule.Network != "tcp" || rule.Port != "443" || rule.OutboundTag != "probe-node" {
			t.Fatalf("unrestricted or missing rule for %s", host)
		}
	}
}

func TestNodeProbeMultiTargetWithPinnedXray(t *testing.T) {
	// The first request cannot finish until the second arrives. Both must go
	// through the same short-lived core, with independent destination rules.
	for _, fail := range []bool{false, true} {
		t.Run(map[bool]string{false: "all reachable", true: "one unreachable"}[fail], func(t *testing.T) {
			var slowRequests, fastRequests atomic.Int32
			entered := make(chan struct{})
			slow := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				slowRequests.Add(1)
				select {
				case <-entered:
				case <-r.Context().Done():
					return
				}
				time.Sleep(30 * time.Millisecond)
				if fail {
					w.WriteHeader(http.StatusBadGateway)
					return
				}
				w.WriteHeader(http.StatusNoContent)
			}))
			defer slow.Close()
			fast := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if fastRequests.Add(1) == 1 {
					close(entered)
				}
				w.Header().Set("Location", "https://core.telegram.org/bots")
				w.WriteHeader(http.StatusFound)
			}))
			defer fast.Close()
			opts := probeFixtureOptions(t, slow)
			var starts int
			opts.onListeningForTest = func(int, string) { starts++ }
			slowURL, err := nodeProbeURL(slow.URL, true)
			if err != nil {
				t.Fatal(err)
			}
			fastURL, err := nodeProbeURL(fast.URL, true)
			if err != nil {
				t.Fatal(err)
			}
			plan := nodeProbePlan{{label: "slow", url: slowURL}, {label: "fast", url: fastURL, telegramRedirect: true}}
			n := &parsedNode{Outbound: map[string]any{"protocol": "freedom"}}
			elapsed, err := (&App{}).probeParsedNode(context.Background(), n, opts, plan...)
			if fail {
				if err == nil || !strings.Contains(err.Error(), "slow") || !strings.Contains(err.Error(), "502") || strings.Contains(err.Error(), slow.URL) {
					t.Fatalf("one failed endpoint must fail the whole group with a redacted reason, got %v", err)
				}
			} else if err != nil || elapsed < 30*time.Millisecond {
				t.Fatalf("probe did not measure the slower request: %v %v", elapsed, err)
			}
			if starts != 1 || slowRequests.Load() != 1 || fastRequests.Load() != 1 {
				t.Fatalf("core starts=%d slow requests=%d fast requests=%d", starts, slowRequests.Load(), fastRequests.Load())
			}
			if entries, err := os.ReadDir(opts.tempRoot); err != nil || len(entries) != 0 {
				t.Fatal("multi-target probe left temporary state")
			}
		})
	}
}
