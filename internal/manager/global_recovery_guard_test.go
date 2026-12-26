package manager

import (
	"encoding/json"
	"errors"
	"os"
	"testing"
)

// The second window covers a change while the outer Started checkpoint is
// written. The journal must still use the original preflight baseline.
func TestGlobalRecoveryRejectsEditsAfterPlanning(t *testing.T) {
	for _, target := range []string{"profile", "apt", "symlink"} {
		for _, when := range []string{"after core", "after started"} {
			t.Run(target+"/"+when, func(t *testing.T) {
				f, profile, apt := runtimeTransactionFixture(t)
				f.store.SceneEnabled[SceneGlobal] = false
				f.service = coreServiceState{Load: "loaded", Active: "inactive", Sub: "dead", Enabled: "disabled", NeedReload: "no"}
				if err := os.Remove(f.app.cfg.XrayConfig()); err != nil {
					t.Fatal(err)
				}
				if err := f.app.saveStore(f.store); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(apt, []byte("// original\n"), 0644); err != nil {
					t.Fatal(err)
				}
				var edited bool
				var wantProfile, wantAPT globalProxyArtifactState
				edit := func() {
					t.Helper()
					edited = true
					switch target {
					case "symlink":
						if err := os.Symlink(apt, profile); err != nil {
							t.Fatal(err)
						}
						wantAPT = mustReadGlobalProxyTestState(t, apt)
						return
					case "profile":
						if err := os.WriteFile(profile, []byte("# operator\n"), 0600); err != nil {
							t.Fatal(err)
						}
					case "apt":
						if err := os.Chmod(apt, 0600); err != nil {
							t.Fatal(err)
						}
					}
					wantProfile, wantAPT = mustReadGlobalProxyTestState(t, profile), mustReadGlobalProxyTestState(t, apt)
				}
				oldApply, oldWrite, oldPersist := runtimeApplyCore, runtimeWriteTransition, runtimePersistStore
				t.Cleanup(func() { runtimeApplyCore, runtimeWriteTransition, runtimePersistStore = oldApply, oldWrite, oldPersist })
				runtimePersistStore = func(*App, *Store) error {
					t.Fatal("attempted to commit stale global plan")
					return nil
				}
				if when == "after core" {
					runtimeApplyCore = func(app *App, plan *runtimeCorePlan) error {
						if err := oldApply(app, plan); err != nil {
							return err
						}
						edit()
						return nil
					}
				} else {
					runtimeWriteTransition = func(path string, data []byte, mode os.FileMode) error {
						if err := oldWrite(path, data, mode); err != nil {
							return err
						}
						var record runtimeTransitionRecord
						if err := json.Unmarshal(data, &record); err != nil {
							t.Fatal(err)
						}
						for _, step := range record.Steps {
							if step.Name == string(SceneGlobal) && step.Started && !edited {
								edit()
							}
						}
						return nil
					}
				}
				if err := f.app.setSceneWithStore(f.store, SceneGlobal, true); !edited || err == nil || (when == "after started" && !errors.Is(err, errGlobalPlanChanged)) {
					t.Fatalf("late edit not rejected: edited=%v err=%v", edited, err)
				}
				if target == "symlink" {
					if dest, err := os.Readlink(profile); err != nil || dest != apt {
						t.Fatalf("changed operator's symlink: %q, %v", dest, err)
					}
				} else if !globalProxyArtifactStatesEqual(wantProfile, mustReadGlobalProxyTestState(t, profile)) {
					t.Fatal("profile changed")
				}
				if !globalProxyArtifactStatesEqual(wantAPT, mustReadGlobalProxyTestState(t, apt)) {
					t.Fatal("edited file or its peer was changed")
				}
				if f.service.Active != "inactive" || f.service.Enabled != "disabled" || f.file(f.app.cfg.XrayConfig()).Present {
					t.Fatal("earlier core operation was not compensated")
				}
				assertGlobalProxyJournalCopiesAbsent(t, f.app)
				assertRuntimeStoreRecoveryFinished(t, f.app, f.store)
			})
		}
	}
}

func TestGlobalRecoveryBindsReleaseToPlannedOwnership(t *testing.T) {
	f, profile, apt := runtimeTransactionFixture(t)
	if err := f.app.applyGlobalWithJournal(); err != nil {
		t.Fatal(err)
	}
	snapshot, err := captureRuntimeGlobal(f.app, f.app, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(profile, 0600); err != nil {
		t.Fatal(err)
	}
	if err := f.app.restoreGlobalWithPlan(snapshot); !errors.Is(err, errGlobalPlanChanged) {
		t.Fatalf("late change not rejected during planned release: %v", err)
	}
	assertGlobalProxyTestFile(t, profile, globalProxyDesiredArtifacts(f.app.cfg)[profile], 0600)
	assertGlobalProxyTestFile(t, apt, globalProxyDesiredArtifacts(f.app.cfg)[apt], 0644)
	if journal, err := f.app.loadGlobalProxyJournal(); err != nil || journal.Generation != snapshot.Before.Generation || journal.Phase != globalProxyPhaseActive {
		t.Fatalf("ownership changed on failed release: %v", err)
	}
}
