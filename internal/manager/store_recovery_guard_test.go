package manager

import (
	"errors"
	"os"
	"strings"
	"testing"
)

func TestStoreFallbackNeverPresentsUncommittedBackup(t *testing.T) {
	a, st := runtimeStoreCASFixture(t)
	stop := errors.New("interruption after main was quarantined")
	globalProxyCASAfterQuarantine = func(path string) {
		if path == a.cfg.StorePath() {
			panic(stop)
		}
	}
	func() {
		defer func() {
			if got := recover(); got != stop {
				t.Fatalf("main quarantine was not interrupted: %v", got)
			}
		}()
		if err := a.commitStoreMutation(st, func(c *Store) error {
			c.Nodes[0].Name = "uncommitted"
			return nil
		}, storeRuntimeSyncNone); err != nil {
			t.Fatal(err)
		}
	}()
	globalProxyCASAfterQuarantine = func(string) {}
	backup, err := a.loadStoreBackup()
	if err != nil || backup.Nodes[0].Name != "uncommitted" {
		t.Fatalf("candidate was not staged in backup: %v", err)
	}
	restarted := NewApp(a.cfg)
	if got, err := restarted.loadStore(); got != nil || err == nil || !strings.Contains(err.Error(), "proxyscene recover") {
		t.Fatalf("pending read must refuse the uncommitted backup: %v", err)
	}
	if _, err := os.Lstat(a.cfg.StorePath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("read unexpectedly repaired main: %v", err)
	}
	if ok, err := restarted.recoverRuntimeTransition(); !ok || err != nil {
		t.Fatalf("recover after read: %v", err)
	}
	assertRuntimeStoreRecoveryFinished(t, restarted, st)
}

func TestStoreFallbackRequiresNoPendingEvidence(t *testing.T) {
	for _, mainState := range []string{"missing", "empty", "corrupt"} {
		for _, marker := range []string{"receipt", "main quarantine", "backup quarantine"} {
			t.Run(mainState+"/"+marker, func(t *testing.T) {
				a, st := runtimeStoreCASFixture(t)
				path := a.cfg.StorePath()
				var err error
				switch mainState {
				case "missing":
					err = os.Remove(path)
				case "empty":
					err = os.Truncate(path, 0)
				case "corrupt":
					err = os.WriteFile(path, []byte("{"), 0600)
				}
				if err != nil {
					t.Fatal(err)
				}
				evidence := a.runtimeTransitionPath()
				switch marker {
				case "main quarantine":
					evidence = globalProxyTestQuarantinePath(path)
				case "backup quarantine":
					evidence = globalProxyTestQuarantinePath(a.cfg.StoreBackupPath())
				}
				if err := os.WriteFile(evidence, []byte("pending"), 0600); err != nil {
					t.Fatal(err)
				}
				if got, err := a.loadStore(); err == nil || got != nil || !strings.Contains(err.Error(), "proxyscene recover") {
					t.Fatalf("backup exposed despite %s: %v", marker, err)
				}
				if err := os.Remove(evidence); err != nil {
					t.Fatal(err)
				}
				if got, err := a.loadStore(); err != nil || got.Nodes[0].Name != st.Nodes[0].Name {
					t.Fatalf("ordinary backup recovery failed: %v", err)
				}
			})
		}
	}
}
