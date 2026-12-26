package manager

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// Stop after CAS has durably moved the old inode, optionally publishing the
// replacement before interrupting cleanup. Exercise the same window in reverse.
func interruptCoreCAS(t *testing.T, f *coreRuntimeFixture, target string, reverse, publish bool) {
	t.Helper()
	oldPersist, oldHook := runtimePersistStore, globalProxyCASAfterQuarantine
	defer func() {
		runtimePersistStore, globalProxyCASAfterQuarantine = oldPersist, oldHook
	}()
	compensating := false
	if reverse {
		runtimePersistStore = func(*App, *Store) error {
			compensating = true
			return errors.New("interrupt before Store commit")
		}
	}
	stop := errors.New("simulated interruption during core CAS")
	globalProxyCASAfterQuarantine = func(path string) {
		if path != target || reverse != compensating {
			return
		}
		if publish {
			record, err := f.app.readRuntimeTransition()
			if err != nil {
				t.Fatal(err)
			}
			before, after := record.Core.BeforeConfig, record.Core.AfterConfig
			if target == f.unit {
				before, after = record.Core.BeforeUnit, record.Core.AfterUnit
			}
			if reverse {
				after = before
			}
			_, dir, err := openGlobalProxyArtifactDir(target, false)
			if err != nil {
				t.Fatal(err)
			}
			defer syscall.Close(dir)
			if err := writeGlobalProxyArtifactAtNoReplace(dir, filepath.Base(target), after.artifact()); err != nil {
				t.Fatal(err)
			}
		}
		panic(stop)
	}
	defer func() {
		if got := recover(); got != stop {
			t.Fatalf("did not interrupt core CAS at %s: %v", target, got)
		}
	}()
	err := f.app.commitStoreMutation(f.store, func(candidate *Store) error {
		candidate.Nodes[0].RawURL = "trojan://secret@different.example:443"
		return nil
	}, storeRuntimeSyncXray)
	t.Fatalf("core CAS interruption missed: %v", err)
}

func TestCoreRecoveryHandlesInterruptedCAS(t *testing.T) {
	for _, artifact := range []string{"config", "unit"} {
		for _, direction := range []string{"apply", "compensate"} {
			for _, phase := range []string{"claimed", "published"} {
				t.Run(artifact+"/"+direction+"/"+phase, func(t *testing.T) {
					f, _, _ := runtimeTransactionFixture(t)
					path := f.app.cfg.XrayConfig()
					if artifact == "unit" {
						path = f.unit
						if err := os.WriteFile(path, append(f.app.xrayUnitContent(), []byte("# previous unit\n")...), 0644); err != nil {
							t.Fatal(err)
						}
					}
					if err := os.Chmod(path, 0640); err != nil {
						t.Fatal(err)
					}
					config, unit := f.file(f.app.cfg.XrayConfig()), f.file(f.unit)
					interruptCoreCAS(t, f, path, direction == "compensate", phase == "published")
					if !f.file(globalProxyTestQuarantinePath(path)).Present || f.file(path).Present != (phase == "published") {
						t.Fatal("did not reproduce expected interrupted state")
					}
					restarted := NewApp(f.app.cfg)
					if ok, err := restarted.recoverRuntimeTransition(); !ok || err != nil {
						t.Fatalf("recovery failed: %v", err)
					}
					if !coreFilesEqual(config, f.file(f.app.cfg.XrayConfig())) || !coreFilesEqual(unit, f.file(f.unit)) {
						t.Fatal("core bytes, mode or ownership not restored")
					}
					assertGlobalProxyTestQuarantineAbsent(t, path)
					assertRuntimeStoreRecoveryFinished(t, restarted, f.store)
					count := len(f.commands)
					if ok, err := restarted.recoverRuntimeTransition(); ok || err != nil || count != len(f.commands) {
						t.Fatalf("second recovery was not a no-op: %v", err)
					}
				})
			}
		}
	}
}

func TestCoreRecoveryPreservesQuarantineConflicts(t *testing.T) {
	for _, conflict := range []string{"new final", "changed content", "changed mode", "changed uid", "changed gid", "changed peer"} {
		t.Run(conflict, func(t *testing.T) {
			f, _, _ := runtimeTransactionFixture(t)
			path := f.app.cfg.XrayConfig()
			interruptCoreCAS(t, f, path, false, false)
			quarantine := globalProxyTestQuarantinePath(path)
			var err error
			switch conflict {
			case "new final":
				err = os.WriteFile(path, []byte("operator\n"), 0600)
			case "changed content":
				err = os.WriteFile(quarantine, []byte("operator\n"), 0600)
			case "changed mode":
				err = os.Chmod(quarantine, 0644)
			case "changed uid":
				err = os.Chown(quarantine, 65534, -1)
			case "changed gid":
				err = os.Chown(quarantine, -1, 65534)
			case "changed peer":
				err = os.WriteFile(f.unit, []byte("operator unit\n"), 0644)
			}
			if err != nil {
				t.Fatal(err)
			}
			config, unit, held := f.file(path), f.file(f.unit), f.file(quarantine)
			for range 2 {
				if ok, err := NewApp(f.app.cfg).recoverRuntimeTransition(); !ok || err == nil {
					t.Fatal("accepted recovery despite conflicting file")
				}
				if !coreFilesEqual(config, f.file(path)) || !coreFilesEqual(unit, f.file(f.unit)) || !coreFilesEqual(held, f.file(quarantine)) || len(f.commands) != 0 {
					t.Fatal("recovery modified a core file, quarantine or service before resolving conflict")
				}
			}
		})
	}
}
