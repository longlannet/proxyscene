package manager

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestNodeProbeDefaultUsesActiveFollowersInMenuAndCLI(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("node commands require root")
	}
	a, st, calls := nodeMenuFixture(t, false)
	st.TelegramListener = true
	st.SceneEnabled[SceneGlobal] = true
	st.SceneNodes[SceneGlobal] = "backup"
	st.SceneEnabled[SceneTelegram] = true
	if err := a.saveStore(st); err != nil {
		t.Fatal(err)
	}
	// Observe the real UI paths and stop before launching a core or using the network.
	t.Setenv("PROXYSCENE_PROBE_CONCURRENCY", "0")
	a.cfg.TestURL, a.cfg.testURLExplicit = defaultTestURL, false
	for _, route := range []string{"test", "auto", "menu test", "menu auto"} {
		out, err := captureMainMenuTestOutput(t, func() error {
			switch route {
			case "menu test":
				nodeMenuInput(t, "4\n1\n0\n")
				return a.nodeMenu()
			case "menu auto":
				nodeMenuInput(t, "5\n1\n0\n")
				return a.nodeMenu()
			default:
				return a.nodeCommand([]string{route})
			}
		})
		if !strings.Contains(out, "通过节点检测 Telegram API") || strings.Contains(out, "Google") || strings.Contains(out, "GitHub") {
			t.Fatalf("%s used wrong probe plan: %s %v", route, out, err)
		}
	}
	st.SceneEnabled[SceneTelegram] = false
	if err := a.saveStore(st); err != nil {
		t.Fatal(err)
	}
	for _, custom := range []bool{false, true} {
		want := "Google"
		if custom {
			a.cfg.TestURL, a.cfg.testURLExplicit = "https://health.example/?token=redact", true
			want = "自定义 HTTPS 目标"
		}
		out, err := captureMainMenuTestOutput(t, func() error { return a.nodeCommand([]string{"auto", "default"}) })
		if err == nil || !strings.Contains(out, "基础连通性检测") || !strings.Contains(out, "通过节点检测 "+want) || strings.Contains(out, "redact") {
			t.Fatalf("bad base probe fallback: %s %v", out, err)
		}
	}
	if *calls != 0 {
		t.Fatal("probe setup failure changed the runtime")
	}
	assertSubscriptionStoreUnchanged(t, a, st)
}

func TestNodeProbeAliasesShareOneResultAndDefaultChecksAllFollowers(t *testing.T) {
	st := newStore()
	st.Nodes = []Node{
		{ID: "fast", RawURL: "trojan://secret@fast.example:443#one"},
		{ID: "slow", RawURL: "trojan://secret@slow.example:443#two"},
		{ID: "fast-alias", RawURL: "trojan://secret@fast.example:443#three"},
		{ID: "slow-alias", RawURL: "trojan://secret@slow.example:443#four"},
	}
	st.DefaultNodeID = "fast"
	st.SceneEnabled[SceneGlobal] = true
	st.SceneEnabled[SceneTelegram] = true
	st.TelegramListener = true
	t.Setenv("PROXYSCENE_TEST_URL", "")
	for _, tc := range []struct{ mode, want string }{
		{"following", "slow"}, {"pinned", "fast"}, {"direct", "fast"}, {"stopped", "fast"},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			candidate := cloneStore(st)
			switch tc.mode {
			case "pinned":
				candidate.SceneNodes[SceneTelegram] = "slow"
			case "direct", "stopped":
				candidate.SceneEnabled[SceneTelegram] = false
				candidate.TelegramListener = tc.mode == "direct"
			}
			scenes, err := nodeProbeScenes(candidate, "default")
			if err != nil || !slices.Equal(scenes, defaultProxyScenes(candidate)) {
				t.Fatal("default auto and failover disagree")
			}
			plan, err := DefaultConfig().nodeProbePlan(scenes)
			if err != nil {
				t.Fatal(err)
			}
			var calls atomic.Int32
			results, err := runNodeProbeBatch(t.Context(), candidate.Nodes, nodeProbeConcurrency, func(_ context.Context, n Node) (time.Duration, error) {
				calls.Add(1)
				if n.ID == "fast" {
					for _, target := range plan {
						if target.url.String() == telegramProbeURL {
							return time.Millisecond, errors.New("Telegram unavailable")
						}
					}
					return time.Millisecond, nil
				}
				return 10 * time.Millisecond, nil
			})
			if err != nil || calls.Load() != 2 || len(results) != len(st.Nodes) {
				t.Fatalf("probes=%d err=%v results=%v", calls.Load(), err, results)
			}
			for i, result := range results {
				if result.NodeID != st.Nodes[i].ID {
					t.Fatal("probe results out of order")
				}
				want := results[i%2]
				want.NodeID = result.NodeID
				if result != want {
					t.Fatal("alias did not inherit timing and outcome")
				}
			}
			if id := fastestNodeForScope(candidate, "default", mergeSpeedResults(candidate, st.Nodes, results)); id != tc.want {
				t.Fatalf("picked %q for %s", id, plan.label())
			}
		})
	}
}

func TestNodeSelectAliasKeepsRunningCore(t *testing.T) {
	withTemporaryNodeLocks(t)
	f := newCoreRuntimeFixture(t)
	alias := f.store.Nodes[0]
	alias.ID, alias.Name, alias.RawURL = "alias", "alias", alias.RawURL+"#alias"
	f.store.Nodes = append(f.store.Nodes, alias)
	prepareSubscriptionRuntimeFixture(t, f)
	expectSwitchCheck(t)
	if err := f.app.nodeCommand([]string{"use", alias.ID}); err != nil {
		t.Fatal(err)
	}
	saved, err := f.app.loadStore()
	if err != nil || saved.DefaultNodeID != alias.ID || f.restarts != 0 {
		t.Fatalf("alias selection restarted core or was not saved: %d %v", f.restarts, err)
	}
}

func TestNodeAutoTieUsesCurrentChoiceForScope(t *testing.T) {
	st := newStore()
	st.Nodes = []Node{{ID: "selected"}, {ID: "pinned"}, {ID: "alias"}}
	st.SceneNodes[SceneTelegram] = "pinned"
	fresh := map[string]SpeedResult{
		"alias":    {Success: true, LatencyMS: 5},
		"selected": {Success: true, LatencyMS: 5},
		"pinned":   {Success: true, LatencyMS: 5},
	}
	// Legacy stores can implicitly select the first node.
	for scope, want := range map[string]string{
		"default": "selected", "all": "selected", "global": "selected",
		"telegram": "pinned", "电报": "pinned",
	} {
		if id := fastestNodeForScope(st, scope, fresh); id != want {
			t.Fatalf("scope %s selected %q, want %q", scope, id, want)
		}
	}
	fresh["selected"] = SpeedResult{Success: true, LatencyMS: 6}
	fresh["pinned"] = SpeedResult{Success: false, LatencyMS: 5}
	for _, scope := range []string{"default", "telegram"} {
		if id := fastestNodeForScope(st, scope, fresh); id != "alias" {
			t.Fatalf("scope %s kept a slower or failed selection %q", scope, id)
		}
	}
	if id := fastestNodeForScope(st, "default", nil); id != "" {
		t.Fatalf("selected %q without any fresh results", id)
	}
}

func TestNodeAutoAllKeepsFastestAliasAndReleasesPins(t *testing.T) {
	withTemporaryNodeLocks(t)
	f := newCoreRuntimeFixture(t)
	current := f.store.Nodes[0]
	alias := current
	alias.ID, alias.Name, alias.RawURL = "alias", "alias", current.RawURL+"#alias"
	f.store.Nodes = append(f.store.Nodes, alias)
	f.store.DefaultNodeID = current.ID
	f.store.SceneNodes[SceneGlobal] = alias.ID
	prepareSubscriptionRuntimeFixture(t, f)
	expectSwitchCheck(t)
	var calls atomic.Int32
	results, err := runNodeProbeBatch(t.Context(), f.store.Nodes, nodeProbeConcurrency, func(context.Context, Node) (time.Duration, error) {
		calls.Add(1)
		return time.Millisecond, nil
	})
	if err != nil || calls.Load() != 1 {
		t.Fatalf("calls=%d err=%v", calls.Load(), err)
	}
	if err := f.app.commitAutoSelection(f.store, "all", results); err != nil {
		t.Fatal(err)
	}
	saved, err := f.app.loadStore()
	if err != nil {
		t.Fatal(err)
	}
	if saved.DefaultNodeID != current.ID || len(saved.SceneNodes) != 0 || len(saved.SpeedResults) != 2 || f.restarts != 0 {
		t.Fatalf("default=%q pins=%v results=%d restarts=%d", saved.DefaultNodeID, saved.SceneNodes, len(saved.SpeedResults), f.restarts)
	}
}
