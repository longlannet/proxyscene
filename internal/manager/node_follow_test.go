package manager

import (
	"bytes"
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

func TestNodeFollowProbeScopeBeforeTesting(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("node probes require root")
	}
	a, st, calls := nodeMenuFixture(t, false)
	// Stop before creating an actual probe, after logging the planned targets.
	t.Setenv("PROXYSCENE_PROBE_CONCURRENCY", "0")
	a.cfg.TestURL, a.cfg.testURLExplicit = defaultTestURL, false
	for _, tc := range []struct {
		action, scope, targets string
	}{
		{"test", "电报", "Telegram API"},
		{"auto", "开发", "GitHub、npm"},
		{"menu", "4\n4\n0\n", "Telegram API"},
		{"menu", "5\n5\n0\n", "Google、GitHub、npm、Telegram API"},
	} {
		out, err := captureMainMenuTestOutput(t, func() error {
			if tc.action == "menu" {
				nodeMenuInput(t, tc.scope)
				return a.nodeMenu()
			}
			return a.nodeCommand([]string{tc.action, tc.scope})
		})
		if !strings.Contains(out, tc.targets) {
			t.Fatalf("%q used wrong targets: %s (%v)", tc, out, err)
		}
		if tc.action == "menu" && (err != nil || !strings.Contains(out, "PROXYSCENE_PROBE_CONCURRENCY")) ||
			tc.action != "menu" && (err == nil || !strings.Contains(err.Error(), "PROXYSCENE_PROBE_CONCURRENCY")) {
			t.Fatalf("probe did not stop as requested: %s %v", out, err)
		}
	}
	assertSubscriptionStoreUnchanged(t, a, st)
	if *calls != 0 {
		t.Fatal("failed probe changed runtime")
	}
}

func TestNodeFollowAllThenChangeDefault(t *testing.T) {
	a := testApp(t)
	st := newStore()
	st.Nodes = []Node{{ID: "a"}, {ID: "b"}}
	st.DefaultNodeID = "a"
	st.TelegramListener = true // Explicit direct mode must stay direct.
	st.SceneEnabled[SceneGlobal] = true
	for _, scene := range []Scene{SceneGlobal, SceneDev, SceneTelegram} {
		st.SceneNodes[scene] = "a"
	}
	if err := a.useNodeInStore(st, "b", "default"); err != nil {
		t.Fatal(err)
	}
	if len(st.SceneNodes) != 3 || st.selectedNodeID(SceneGlobal) != "a" {
		t.Fatal("default change silently discarded identical legacy pins")
	}
	if err := a.useNodeInStore(st, "a", "all"); err != nil {
		t.Fatal(err)
	}
	if st.DefaultNodeID != "a" || len(st.SceneNodes) != 0 {
		t.Fatal("all did not set the default and release all bindings")
	}
	if err := a.useNodeInStore(st, "b", "默认"); err != nil {
		t.Fatal(err)
	}
	for _, scene := range []Scene{SceneGlobal, SceneDev, SceneTelegram} {
		if st.selectedNodeID(scene) != "b" {
			t.Fatalf("%s no longer follows default", scene)
		}
	}
	if !st.SceneEnabled[SceneGlobal] || st.SceneEnabled[SceneDev] || st.SceneEnabled[SceneTelegram] || !st.TelegramListener {
		t.Fatal("node selection changed a listener or scene switch")
	}
}

func TestNodeFollowCLIAndMenu(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("node mutation requires root")
	}
	for _, tc := range []struct {
		scope string
		scene Scene
	}{
		{"global", SceneGlobal}, {"开发", SceneDev}, {"tg", SceneTelegram},
		{"电报", SceneTelegram}, {"all", ""}, {"全部", ""}, {"menu", SceneTelegram},
	} {
		t.Run(tc.scope, func(t *testing.T) {
			a, st, calls := nodeMenuFixture(t, false)
			st.SceneNodes = map[Scene]string{SceneGlobal: "backup", SceneDev: "selected", SceneTelegram: "backup"}
			if err := a.saveStore(st); err != nil {
				t.Fatal(err)
			}
			run := func() error {
				if tc.scope == "menu" {
					nodeMenuInput(t, "9\n3\ny\n0\n")
					return a.nodeMenu()
				}
				return a.nodeCommand([]string{"follow", tc.scope})
			}
			output, err := captureMainMenuTestOutput(t, run)
			if err != nil || !strings.Contains(output, "跟随默认") || strings.Contains(output, "secret@") {
				t.Fatalf("missing or unsafe selection summary: %s %v", output, err)
			}
			if tc.scope == "menu" && (!strings.Contains(output, "确认恢复跟随") ||
				!strings.Contains(output, "备用节点 [backup] → manual [selected]")) {
				t.Fatalf("menu did not preview actual switch: %s", output)
			}
			want := cloneStore(st)
			want.Generation++
			if tc.scene == "" {
				clear(want.SceneNodes)
			} else {
				delete(want.SceneNodes, tc.scene)
			}
			assertSubscriptionStoreUnchanged(t, a, want)
			if tc.scope != "menu" {
				if err := run(); err != nil {
					t.Fatal(err)
				}
				assertSubscriptionStoreUnchanged(t, a, want)
			}
			if *calls != 1 {
				t.Fatalf("runtime plans = %d, want one", *calls)
			}
		})
	}
}

func TestNodeFollowRejectsInvalidCommandsAndCancelledMenu(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("node command requires root")
	}
	a, st, calls := nodeMenuFixture(t, false)
	st.SceneNodes[SceneGlobal] = "backup"
	if err := a.saveStore(st); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"follow"}, {"follow", "default"}, {"follow", "bogus"}, {"follow", "all", "global"},
		{"use", "backup", "all", "extra"}, {"auto", "global", "extra"}, {"test", "tg", "extra"},
	} {
		if err := a.nodeCommand(args); err == nil {
			t.Fatalf("accepted invalid command: %q", args)
		}
	}
	for _, input := range []string{"q\n", "0\n", "1\nq\n", "4\n\n", "4\ny"} {
		nodeMenuInput(t, input)
		err := a.menuFollowNode(st)
		if !errors.Is(err, errMenuCancelled) && !errors.Is(err, errMenuClosed) {
			t.Fatalf("accepted incomplete confirmation %q: %v", input, err)
		}
	}
	assertSubscriptionStoreUnchanged(t, a, st)
	if *calls != 0 {
		t.Fatal("rejected operation touched runtime")
	}
}

func TestNodeFollowAutoAllPreservesConcurrentPins(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("node command requires root")
	}
	a, st, calls := nodeMenuFixture(t, false)
	results := []SpeedResult{
		{NodeID: "selected", TestedAt: time.Now(), Success: true, LatencyMS: 30},
		{NodeID: "backup", TestedAt: time.Now(), Success: true, LatencyMS: 10},
	}
	current := cloneStore(st)
	current.SceneNodes[SceneTelegram] = "selected"
	if err := a.saveStore(current); err != nil {
		t.Fatal(err)
	}
	if err := a.commitAutoSelection(st, "all", results); err == nil || !strings.Contains(err.Error(), "发生变化") {
		t.Fatalf("stale probe silently cleared a new binding: %v", err)
	}
	assertSubscriptionStoreUnchanged(t, a, current)
	if err := a.commitAutoSelection(current, "all", results); err != nil {
		t.Fatal(err)
	}
	got, err := a.loadStore()
	if err != nil || len(got.SceneNodes) != 0 || got.DefaultNodeID != "backup" || len(got.SpeedResults) != 2 || *calls != 1 {
		t.Fatalf("auto all did not commit a single selection: %+v %v", got, err)
	}
}

func TestCoreNodeFollowRuntime(t *testing.T) {
	for _, tc := range []string{"same", "switch", "rollback"} {
		t.Run(tc, func(t *testing.T) {
			withTemporaryNodeLocks(t)
			f := newCoreRuntimeFixture(t)
			f.store.Nodes = append(f.store.Nodes, reconcileTestNode(t, "other", false))
			for _, scene := range []Scene{SceneGlobal, SceneDev, SceneTelegram} {
				f.store.SceneEnabled[scene] = true
				f.store.SceneNodes[scene] = "fixture"
			}
			f.store.TelegramListener = true
			if tc != "same" {
				f.store.DefaultNodeID = "other"
			}
			prepareSubscriptionRuntimeFixture(t, f)
			before := f.file(f.app.cfg.XrayConfig())
			failure := errors.New("injected persistence failure")
			if tc == "rollback" {
				orig := runtimePersistStore
				t.Cleanup(func() { runtimePersistStore = orig })
				runtimePersistStore = func(*App, *Store) error { return failure }
			}
			if tc == "switch" {
				expectSwitchCheck(t, SceneGlobal, SceneDev, SceneTelegram)
			} else {
				expectSwitchCheck(t)
			}
			err := f.app.nodeCommand([]string{"follow", "all"})
			if tc == "rollback" {
				if !errors.Is(err, failure) || f.restarts != 2 || !coreFilesEqual(before, f.file(f.app.cfg.XrayConfig())) {
					t.Fatalf("previous runtime not restored: %v, restarts=%d", err, f.restarts)
				}
				assertSubscriptionStoreUnchanged(t, f.app, f.store)
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			want := cloneStore(f.store)
			clear(want.SceneNodes)
			want.Generation++
			assertSubscriptionStoreUnchanged(t, f.app, want)
			config, err := f.app.renderXrayConfig(want)
			if err != nil || !bytes.Equal(config, f.file(f.app.cfg.XrayConfig()).Content) {
				t.Fatalf("effective config diverged from committed selection: %v", err)
			}
			if tc == "same" && f.restarts != 0 || tc == "switch" && f.restarts != 1 {
				t.Fatalf("unnecessary or missing restart: %d", f.restarts)
			}
		})
	}
}
