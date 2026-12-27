package manager

import (
	"errors"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Simulate an unavailable destination. A failed check must not turn a
// completed switch into a transaction error or cause another restart.
func expectSwitchCheck(t *testing.T, want ...Scene) {
	t.Helper()
	old := diagnoseNodeSwitch
	called := false
	t.Cleanup(func() {
		diagnoseNodeSwitch = old
		if !called && len(want) > 0 {
			t.Errorf("missing post-switch check for %v", want)
		}
	})
	diagnoseNodeSwitch = func(a *App, st *Store, scenes []Scene) error {
		if called || len(scenes) == 0 || !slices.Equal(scenes, want) {
			t.Fatalf("unexpected post-switch check for %v, want %v once", scenes, want)
		}
		called = true
		for _, path := range []string{installLockPath, hostLockPath, a.cfg.StoreLockPath()} {
			f, err := os.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
			f.Close()
			if err != nil {
				t.Fatalf("diagnosis attempted with %s locked: %v", path, err)
			}
		}
		if err := a.requireSettledRuntime(); err != nil {
			t.Fatal(err)
		}
		saved, err := a.loadStoreRaw()
		if err != nil || saved.Generation != st.Generation || !maps.Equal(nodeRoutes(saved), nodeRoutes(st)) {
			t.Fatalf("diagnosis preceded commit or used stale state: %v", err)
		}
		return errors.New("模拟检测失败")
	}
}

func TestNodeSwitchChecksActualChangedEntrances(t *testing.T) {
	for _, route := range []string{"use", "menu use", "auto", "menu auto", "menu follow", "remove"} {
		t.Run(route, func(t *testing.T) {
			withTemporaryNodeLocks(t)
			f := newCoreRuntimeFixture(t)
			f.store.Nodes = append(f.store.Nodes, reconcileTestNode(t, "other", false))
			// The dev proxy is pinned and Telegram is in direct mode.
			f.store.SceneEnabled[SceneDev] = true
			f.store.SceneNodes[SceneDev] = "other"
			f.store.TelegramListener = true
			if route == "menu follow" {
				f.store.DefaultNodeID = "other"
				f.store.SceneNodes[SceneGlobal] = "fixture"
			}
			prepareSubscriptionRuntimeFixture(t, f)
			a := f.app
			st, err := a.loadStore()
			if err != nil {
				t.Fatal(err)
			}
			expectSwitchCheck(t, SceneGlobal)
			results := []SpeedResult{
				{NodeID: "fixture", TestedAt: time.Now(), Success: true, LatencyMS: 30},
				{NodeID: "other", TestedAt: time.Now(), Success: true, LatencyMS: 10},
			}
			out, err := captureMainMenuTestOutput(t, func() error {
				switch route {
				case "menu use":
					nodeMenuInput(t, "2\n1\ny\n")
					return a.menuUseNode(st)
				case "menu follow":
					nodeMenuInput(t, "1\ny\n")
					return a.menuFollowNode(st)
				case "auto":
					return a.commitAutoSelection(st, "default", results)
				case "menu auto":
					nodeMenuInput(t, "y\n")
					return a.menuConfirmUseNode(st, "other", "default", results)
				case "remove":
					return a.nodeCommand([]string{"remove", "fixture"})
				default:
					return a.nodeCommand([]string{"use", "other"})
				}
			})
			if err != nil || !strings.Contains(out, "模拟检测失败") || !strings.Contains(out, "未自动回退") || strings.Contains(out, "secret@") {
				t.Fatalf("missing or unsafe diagnostic warning: %q %v", out, err)
			}
			saved, err := a.loadStore()
			if err != nil || saved.Generation != st.Generation+1 || saved.selectedNodeID(SceneGlobal) != "other" || f.restarts != 1 {
				t.Fatalf("failed check changed the switch outcome: restarts=%d err=%v", f.restarts, err)
			}
		})
	}
}

func TestNodeSwitchNoActiveRoutes(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("node selection requires root")
	}
	a, _, _ := nodeMenuFixture(t, false)
	expectSwitchCheck(t)
	out, err := captureMainMenuTestOutput(t, func() error {
		return a.nodeCommand([]string{"use", "backup"})
	})
	if err != nil || !strings.Contains(out, "未实测") {
		t.Fatalf("missing skipped check: %q %v", out, err)
	}
}

func TestNodeSwitchDiscardsStaleLiveResults(t *testing.T) {
	// Exercise the actual listener path without contacting the Internet. A
	// successful response for a stale generation cannot prove current health.
	t.Setenv("PROXYSCENE_TEST_URL", "http://probe.invalid/hidden")
	withTemporaryNodeLocks(t)
	f := newCoreRuntimeFixture(t)
	other := NewApp(f.app.cfg)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || !r.URL.IsAbs() || r.Host != "probe.invalid" {
			t.Errorf("unexpected request through proxy")
		}
		err := other.withLockedStoreRoot(func(current *Store) error {
			if current.DefaultNodeID != "other" {
				return errors.New("live check ran before switch committed")
			}
			current.Nodes[0].Name = "concurrent change"
			return other.saveStore(current)
		})
		if err != nil {
			t.Error(err)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer proxy.Close()
	f.app.cfg.ProxyHost = "127.0.0.1"
	f.app.cfg.GlobalHTTPPort = proxy.Listener.Addr().(*net.TCPAddr).Port
	f.store.Nodes = append(f.store.Nodes, reconcileTestNode(t, "other", false))
	prepareSubscriptionRuntimeFixture(t, f)
	out, err := captureMainMenuTestOutput(t, func() error {
		return f.app.nodeCommand([]string{"use", "other"})
	})
	if err != nil || !strings.Contains(out, "HTTP 204") || !strings.Contains(out, "本次结果无效") ||
		strings.Contains(out, "全部通过") || strings.Contains(out, "hidden") {
		t.Fatalf("missing, stale or unsafe output: %q %v", out, err)
	}
	st, err := f.app.loadStore()
	if err != nil || st.Generation != f.store.Generation+2 || st.DefaultNodeID != "other" || st.Nodes[0].Name != "concurrent change" {
		t.Fatalf("post-check overwrote a concurrent edit: %v", err)
	}
}

func TestNodeSwitchSkipsChecksWithInheritedLocks(t *testing.T) {
	t.Setenv(inheritedInstallLockFDEnv, "3")
	t.Setenv(inheritedHostLockFDEnv, "4")
	expectSwitchCheck(t)
	st := newStore()
	st.Nodes = []Node{{ID: "n", RawURL: "original"}}
	st.SceneEnabled[SceneGlobal] = true
	before := nodeRoutes(st)
	st.Nodes[0].RawURL = "replacement"
	out, err := captureMainMenuTestOutput(t, func() error {
		new(App).checkSwitchedScenes(before, st)
		return nil
	})
	if err != nil || !strings.Contains(out, "跳过出网检测") {
		t.Fatalf("expected an inherited-lock notice for a changed URL: %q %v", out, err)
	}
}

func TestSubscriptionSwitchChecksCommittedRoutes(t *testing.T) {
	withTemporaryNodeLocks(t)
	f := newCoreRuntimeFixture(t)
	original := reconcileTestNode(t, "old", true, reconcileSourceA)
	f.store = reconcileTestStore(original)
	f.store.SceneEnabled[SceneGlobal] = true
	prepareSubscriptionRuntimeFixture(t, f)
	expectSwitchCheck(t, SceneGlobal)
	f.app.cfg.GlobalHTTPPort += 100
	f.app.cfg.runtimeOverrides.GlobalHTTPPort = true
	if err := f.app.updateSubscriptionsWithDownloader("1", func(raw string) (preparedSubscription, error) {
		return reconcileTestRefresh(t, raw, reconcileTestNode(t, "new", false)), nil
	}); err != nil {
		t.Fatal(err)
	}
}
