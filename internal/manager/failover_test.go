package manager

import (
	"context"
	"errors"
	"fmt"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestFailoverProbeSelection(t *testing.T) {
	st := newStore()
	st.Generation = 2
	st.TelegramListener = true
	st.SceneEnabled[SceneDev] = true
	st.SceneEnabled[SceneGlobal] = true
	st.SceneNodes[SceneGlobal] = "0"
	for i := 0; i < 10; i++ {
		st.Nodes = append(st.Nodes, reconcileTestNode(t, fmt.Sprint(i), false))
	}
	st.DefaultNodeID = "0"
	base := failoverState{Version: 1, EnabledAt: 1}
	state := base
	now := time.Now()
	good := map[string]int64{}
	var seen []string
	probe := func(_ context.Context, nodes []Node, scenes []Scene) ([]SpeedResult, error) {
		if !slices.Equal(scenes, []Scene{SceneDev}) || len(nodes) > 3 {
			t.Fatalf("wrong scope %v or excessive probes %d", scenes, len(nodes))
		}
		results := make([]SpeedResult, len(nodes))
		for i, n := range nodes {
			seen = append(seen, n.ID)
			ms, ok := good[n.ID]
			results[i] = SpeedResult{NodeID: n.ID, Success: ok, LatencyMS: ms}
		}
		return results, nil
	}
	run := func(failures int, want, expectedProbes string) {
		t.Helper()
		seen = nil
		next, id, err := checkDefaultNode(t.Context(), st, state, now, probe)
		if err != nil || next.Failures != failures || id != want || strings.Join(seen, "") != expectedProbes {
			t.Fatalf("state=%+v id=%s seen=%v err=%v", next, id, seen, err)
		}
		state = next
		now = now.Add(5 * time.Minute)
	}
	run(1, "", "0")
	run(2, "", "0")
	good["0"] = 3
	run(0, "", "0")
	delete(good, "0")
	run(1, "", "0")
	st.Generation++
	run(2, "", "0") // A metadata-only commit does not change the monitored route.
	now = now.Add(20 * time.Minute)
	run(1, "", "0")
	run(2, "", "0")
	run(3, "", "0123456")
	good["8"] = 5
	good["9"] = 4
	run(0, "9", "0789")
	if state != base {
		t.Fatal("failed to clear state after switching")
	}
	st.SceneEnabled[SceneDev] = false
	run(0, "", "")
	if st.DefaultNodeID != "0" || st.SceneEnabled[SceneTelegram] || !st.TelegramListener {
		t.Fatal("probe mutated Store")
	}
}

func TestFailoverCancelledOrIncomplete(t *testing.T) {
	st := newStore()
	st.Nodes = []Node{reconcileTestNode(t, "one", false), reconcileTestNode(t, "two", false)}
	st.SceneEnabled[SceneGlobal] = true
	now := time.Now()
	state := failoverState{Version: 1, EnabledAt: 1, Failures: 2, LastFailure: now.Unix()}
	for _, tc := range []string{"error", "cancel", "short", "wrong id"} {
		t.Run(tc, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			next, id, err := checkDefaultNode(ctx, st, state, now, func(_ context.Context, nodes []Node, _ []Scene) ([]SpeedResult, error) {
				if nodes[0].ID == "one" {
					return []SpeedResult{{NodeID: "one"}}, nil
				}
				switch tc {
				case "error":
					return nil, errors.New("fixture")
				case "cancel":
					cancel()
				case "short":
					return nil, nil
				case "wrong id":
					return []SpeedResult{{NodeID: "unknown", Success: true}}, nil
				}
				return []SpeedResult{{NodeID: "two", Success: true}}, nil
			})
			if next != state || id != "" || err == nil {
				t.Fatal("invalid probe caused a decision")
			}
		})
	}
}

func TestFailoverTransaction(t *testing.T) {
	for _, tc := range []string{"switch", "rollback", "pin", "rename", "no followers", "stop", "disabled", "re-enabled", "uninstalled", "changed service", "pending", "healthy"} {
		t.Run(tc, func(t *testing.T) {
			withTemporaryNodeLocks(t)
			f := newCoreRuntimeFixture(t)
			a := f.app
			exe, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			a.cfg.InstallBin = exe
			if err := a.writeInstallationOwnership(a.expectedInstallationOwnership()); err != nil {
				t.Fatal(err)
			}
			if err := a.ensureHostOwnership(); err != nil {
				t.Fatal(err)
			}
			f.store.Nodes = append(f.store.Nodes, reconcileTestNode(t, "other", false))
			f.store.SceneEnabled[SceneTelegram] = true
			f.store.TelegramListener = true
			f.store.SceneNodes[SceneTelegram] = "fixture"
			if tc == "no followers" {
				f.store.SceneNodes[SceneGlobal] = "fixture"
			}
			prepareSubscriptionRuntimeFixture(t, f)
			before := f.file(a.cfg.XrayConfig())
			state := failoverState{Version: 1, EnabledAt: 1, Failures: 2, LastFailure: time.Now().Unix(), Generation: f.store.Generation}
			if tc != "disabled" {
				if err := a.saveFailover(state); err != nil {
					t.Fatal(err)
				}
			}
			if tc == "stop" {
				f.service.Active = "inactive"
			}
			if tc == "rollback" {
				old := runtimePersistStore
				t.Cleanup(func() { runtimePersistStore = old })
				runtimePersistStore = func(*App, *Store) error { return errors.New("simulated disk failure") }
			}
			if tc == "pending" {
				if err := os.WriteFile(a.runtimeTransitionPath(), []byte("{}"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if tc == "switch" {
				expectSwitchCheck(t, SceneGlobal)
			} else {
				expectSwitchCheck(t)
			}
			var seen []string
			err = a.failoverCheck(func(_ context.Context, nodes []Node, scenes []Scene) ([]SpeedResult, error) {
				if !slices.Equal(scenes, []Scene{SceneGlobal}) || len(nodes) != 1 {
					t.Fatalf("unexpected probe %v nodes=%d", scenes, len(nodes))
				}
				n := nodes[0].ID
				seen = append(seen, n)
				if n == "other" {
					switch tc {
					case "rename":
						updated := cloneStore(f.store)
						updated.Nodes[0].Name = "renamed during probe"
						if err := a.saveStore(updated); err != nil {
							t.Fatal(err)
						}
					case "pin":
						updated := cloneStore(f.store)
						updated.SceneNodes[SceneGlobal] = "fixture"
						if err := a.saveStore(updated); err != nil {
							t.Fatal(err)
						}
					case "re-enabled":
						state.EnabledAt++
						if err := a.saveFailover(state); err != nil {
							t.Fatal(err)
						}
					case "uninstalled":
						if err := a.releaseHostOwnership(); err != nil {
							t.Fatal(err)
						}
					case "changed service":
						f.service.Invocation = strings.Repeat("c", 32)
					}
				}
				return []SpeedResult{{NodeID: n, Success: n == "other" || tc == "healthy"}}, nil
			})
			wantErr := !slices.Contains([]string{"switch", "disabled", "stop", "healthy", "no followers"}, tc)
			if (err != nil) != wantErr {
				t.Fatalf("unexpected err=%v probes=%v", err, seen)
			}
			if tc == "uninstalled" {
				if _, err := os.Stat(hostOwnershipPath); !os.IsNotExist(err) {
					t.Fatal("check reclaimed host after uninstall")
				}
			}
			if slices.Contains([]string{"stop", "disabled", "pending", "no followers"}, tc) && len(seen) != 0 {
				t.Fatal("should skip probes")
			}
			got, err := a.loadStore()
			if err != nil {
				t.Fatal(err)
			}
			if got.SceneNodes[SceneTelegram] != "fixture" || !got.SceneEnabled[SceneTelegram] || !got.TelegramListener {
				t.Fatal("changed pinned TG")
			}
			if tc == "switch" {
				if f.restarts != 1 || got.DefaultNodeID != "other" {
					t.Fatal("failed to switch once")
				}
				want, err := a.renderXrayConfig(got)
				if err != nil || !slices.Equal(want, f.file(a.cfg.XrayConfig()).Content) {
					t.Fatal("Store/runtime mismatch")
				}
			} else {
				if !coreFilesEqual(before, f.file(a.cfg.XrayConfig())) || got.DefaultNodeID != "fixture" {
					t.Fatal("lost previous config")
				}
				if tc == "rollback" && f.restarts != 2 || tc != "rollback" && f.restarts != 0 {
					t.Fatalf("restarts=%d", f.restarts)
				}
			}
			if tc == "switch" || tc == "healthy" || tc == "no followers" {
				saved, err := a.readFailover()
				if err != nil || saved != state.reset() {
					t.Fatalf("did not reset failures: %v %+v", err, saved)
				}
			}
			if tc == "rename" {
				saved, err := a.readFailover()
				if err != nil || saved != state || got.Nodes[0].Name != "renamed during probe" {
					t.Fatal("stale probe replaced counters or a concurrent remark")
				}
			}
			if tc == "pin" && !reflect.DeepEqual(got.SceneNodes, map[Scene]string{SceneGlobal: "fixture", SceneTelegram: "fixture"}) {
				t.Fatal("concurrent pin lost")
			}
		})
	}
}

func TestFailoverRouteSurvivesMetadataButNotChangedProbes(t *testing.T) {
	st := newStore()
	st.Generation = 1
	st.RuntimeConfig = DefaultConfig().runtimeConfig()
	st.Nodes = []Node{reconcileTestNode(t, "primary", false), reconcileTestNode(t, "other", false)}
	st.DefaultNodeID = "primary"
	st.SceneEnabled[SceneGlobal] = true
	now := time.Now()
	failure := func(_ context.Context, nodes []Node, _ []Scene) ([]SpeedResult, error) {
		return []SpeedResult{{NodeID: nodes[0].ID}}, nil
	}
	state, _, err := checkDefaultNode(t.Context(), st, failoverState{Version: 1, EnabledAt: 1}, now, failure)
	if err != nil || state.Failures != 1 || len(state.Route) != 64 || strings.Contains(state.Route, "secret") {
		t.Fatalf("missing digest: %v", err)
	}
	st.Generation++
	st.Nodes[0].Name = "renamed"
	st.Nodes[0].RawURL += "#provider"
	st.Nodes[0].UpdatedAt = now
	st.SpeedResults["primary"] = SpeedResult{NodeID: "primary", LatencyMS: 5, Success: true}
	slices.Reverse(st.Nodes)
	now = now.Add(time.Minute)
	state, _, err = checkDefaultNode(t.Context(), st, state, now, failure)
	if err != nil || state.Failures != 2 {
		t.Fatalf("metadata change interrupted count: %d %v", state.Failures, err)
	}
	for name, change := range map[string]func(*Store){
		"default connection":     func(s *Store) { s.DefaultNodeID = "other" },
		"same id changed config": func(s *Store) { s.Nodes[1].RawURL = "trojan://other@primary.example:443" },
		"scope":                  func(s *Store) { s.SceneEnabled[SceneDev] = true },
		"pinned":                 func(s *Store) { s.SceneNodes[SceneGlobal] = "primary" },
		"DNS policy":             func(s *Store) { s.RuntimeConfig.NodeDNS = !s.RuntimeConfig.NodeDNS },
	} {
		candidate := cloneStore(st)
		candidate.Generation++
		change(candidate)
		if state.forStore(candidate, now).Failures != 0 {
			t.Fatalf("kept stale count after change to %s", name)
		}
	}
	legacy := state
	legacy.Route = ""
	if legacy.forStore(st, now).Failures != 2 {
		t.Fatal("lost old record for unchanged generation")
	}
	st.Generation++
	if legacy.forStore(st, now).Failures != 0 {
		t.Fatal("trusted a legacy record across generations")
	}
}

func TestFailoverAliasesUseDistinctBackupSlots(t *testing.T) {
	st := newStore()
	st.SceneEnabled[SceneGlobal] = true
	for i := range 9 {
		st.Nodes = append(st.Nodes, Node{ID: itoa(i), RawURL: "trojan://secret@current.example:443#" + itoa(i)})
	}
	st.DefaultNodeID = "5"
	now := time.Now()
	state := failoverState{Version: 1, EnabledAt: 1, Failures: 2, Generation: st.Generation, LastFailure: now.Unix()}
	var seen []string
	probe := func(_ context.Context, nodes []Node, _ []Scene) ([]SpeedResult, error) {
		results := make([]SpeedResult, len(nodes))
		for i, n := range nodes {
			seen = append(seen, n.ID)
			results[i] = SpeedResult{NodeID: n.ID, Success: n.ID == "backup-5"}
		}
		return results, nil
	}
	next, replacement, err := checkDefaultNode(t.Context(), st, state, now, probe)
	if err != nil || replacement != "" || !slices.Equal(seen, []string{"5"}) || next.Failures != 3 {
		t.Fatalf("alias-only set should not switch: %q %v %v", replacement, seen, err)
	}
	for i := range 6 {
		id := "backup-" + itoa(i)
		node := reconcileTestNode(t, id, false)
		alias := node
		alias.ID += "-alias"
		alias.RawURL += "#other"
		st.Nodes = append(st.Nodes, node, alias)
	}
	seen = nil
	st.Generation++
	_, replacement, err = checkDefaultNode(t.Context(), st, next, now.Add(time.Minute), probe)
	if err != nil || replacement != "backup-5" || !slices.Equal(seen, []string{"5", "backup-0", "backup-1", "backup-2", "backup-3", "backup-4", "backup-5"}) {
		t.Fatalf("aliases consumed alternatives: %q %v %v", replacement, seen, err)
	}
}
