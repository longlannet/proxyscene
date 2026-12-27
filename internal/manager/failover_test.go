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
		st.Nodes = append(st.Nodes, Node{ID: fmt.Sprint(i)})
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
	run(1, "", "0")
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
	st.Nodes = []Node{{ID: "one"}, {ID: "two"}}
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
	for _, tc := range []string{"switch", "rollback", "pin", "stop", "disabled", "re-enabled", "uninstalled", "changed service", "pending", "healthy"} {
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
			wantErr := !slices.Contains([]string{"switch", "disabled", "stop", "healthy"}, tc)
			if (err != nil) != wantErr {
				t.Fatalf("unexpected err=%v probes=%v", err, seen)
			}
			if tc == "uninstalled" {
				if _, err := os.Stat(hostOwnershipPath); !os.IsNotExist(err) {
					t.Fatal("check reclaimed host after uninstall")
				}
			}
			if slices.Contains([]string{"stop", "disabled", "pending"}, tc) && len(seen) != 0 {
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
			if tc == "switch" || tc == "healthy" {
				saved, err := a.readFailover()
				if err != nil || saved != state.reset() {
					t.Fatalf("did not reset failures: %v %+v", err, saved)
				}
			}
			if tc == "pin" && !reflect.DeepEqual(got.SceneNodes, map[Scene]string{SceneGlobal: "fixture", SceneTelegram: "fixture"}) {
				t.Fatal("concurrent pin lost")
			}
		})
	}
}
