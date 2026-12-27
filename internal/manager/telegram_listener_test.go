package manager

import (
	"bytes"
	"errors"
	"os"
	"reflect"
	"testing"
)

// Start from an idle, installed core. Even a configured legacy gateway must
// never be discovered or inspected by a fixed-listener operation.
func newTelegramListenerRuntime(t *testing.T) *coreRuntimeFixture {
	t.Helper()
	withTemporaryNodeLocks(t)
	f, _, _ := runtimeTransactionFixture(t)
	inspect := telegramInspectPlanUnit
	t.Cleanup(func() { telegramInspectPlanUnit = inspect })
	telegramInspectPlanUnit = func(target systemdTargetName, _ *persistedUserIdentity) (telegramPlanUnit, error) {
		t.Fatalf("fixed listener inspected gateway %v", target)
		return telegramPlanUnit{}, nil
	}
	f.app.cfg.TGHTTPPort, f.app.cfg.TGSocksPort = 17892, 17893
	// Reproduce v0.16.0 defaults saved alongside a fixed listener.
	f.app.cfg.TGTargetServices = []string{"hermes-gateway", "user:root:hermes-gateway"}
	f.app.cfg.ManageOpenClawConfig = true
	f.store.RuntimeConfig = f.app.cfg.runtimeConfig()
	f.store.SceneEnabled[SceneGlobal] = false
	f.service = coreServiceState{Load: "loaded", Active: "inactive", Sub: "dead", Enabled: "disabled", NeedReload: "no"}
	if err := os.Remove(f.app.cfg.XrayConfig()); err != nil {
		t.Fatal(err)
	}
	if err := f.app.saveStore(f.store); err != nil {
		t.Fatal(err)
	}
	return f
}

func assertTelegramListenerRuntime(t *testing.T, f *coreRuntimeFixture, listener, proxy bool) {
	t.Helper()
	if f.store.TelegramListener != listener || f.store.SceneEnabled[SceneTelegram] != proxy || len(f.store.TelegramTargets) != 0 {
		t.Fatalf("unexpected Telegram state: %+v", f.store)
	}
	assertRuntimeStoreRecoveryFinished(t, f.app, f.store)
	if owned, err := f.app.runtimeOwnershipEvidence(); err != nil || owned[SceneTelegram] {
		t.Fatalf("unexpected gateway ownership: %+v err=%v", owned, err)
	}
	config := f.file(f.app.cfg.XrayConfig())
	if !listener {
		if config.Present || f.service.Active != "inactive" || f.service.Enabled != "disabled" {
			t.Fatalf("stopped listener retained config or core: %+v", f.service)
		}
		return
	}
	want, err := f.app.renderXrayConfig(f.store)
	if err != nil || !bytes.Equal(config.Content, want) || f.service.Active != "active" || f.service.Enabled != "enabled" {
		t.Fatalf("loaded core differs from committed state: %+v err=%v", f.service, err)
	}
	if bytes.Contains(want, []byte("proxy-telegram")) != proxy || bytes.Contains(want, []byte("direct-telegram")) == proxy {
		t.Fatalf("wrong Telegram route: %s", want)
	}
}

func TestTelegramListenerSwitchAndStop(t *testing.T) {
	f := newTelegramListenerRuntime(t)
	for _, tc := range []struct {
		command         []string
		listener, proxy bool
		restarts        int
	}{
		{[]string{"tg", "off"}, true, false, 1},
		{[]string{"tg", "on"}, true, true, 2},
		{[]string{"tg", "on"}, true, true, 2},
		{[]string{"telegram", "toggle"}, true, false, 3},
		{[]string{"tg"}, true, true, 4},
		{[]string{"tg", "stop"}, false, false, 4},
		{[]string{"tg", "off"}, true, false, 5},
		{[]string{"tg", "disable"}, false, false, 5},
	} {
		if err := f.app.sceneCommand(tc.command); err != nil {
			t.Fatalf("%v: %v", tc.command, err)
		}
		var err error
		f.store, err = f.app.loadStoreRaw()
		if err != nil {
			t.Fatal(err)
		}
		assertTelegramListenerRuntime(t, f, tc.listener, tc.proxy)
		if f.restarts != tc.restarts {
			t.Fatalf("unexpected restart count %d, want %d", f.restarts, tc.restarts)
		}
	}
}

func TestTelegramListenerBootRestoresSavedModeAndPorts(t *testing.T) {
	for _, mode := range []string{"proxy", "direct-without-nodes"} {
		t.Run(mode, func(t *testing.T) {
			f := newTelegramListenerRuntime(t)
			proxy := mode == "proxy"
			if !proxy {
				if err := f.app.removeAllNodes(f.store); err != nil {
					t.Fatal(err)
				}
			}
			if err := f.app.setTelegramWithStore(f.store, true, proxy); err != nil {
				t.Fatal(err)
			}
			assertTelegramListenerRuntime(t, f, true, proxy)
			before := f.file(f.app.cfg.XrayConfig())
			if !proxy {
				if err := f.app.setTelegramWithStore(f.store, true, true); err == nil {
					t.Fatal("TG on succeeded without a node")
				}
				assertTelegramListenerRuntime(t, f, true, false)
			}
			// Simulate a stopped core with no generated configuration at boot.
			f.service = coreServiceState{Load: "loaded", Active: "inactive", Sub: "dead", Enabled: "enabled", NeedReload: "no"}
			if err := os.Remove(f.app.cfg.XrayConfig()); err != nil {
				t.Fatal(err)
			}
			boot := NewApp(f.app.cfg)
			boot.cfg.TGTargetServices = nil
			boot.cfg.ManageOpenClawConfig = false
			boot.cfg.TGHTTPPort, boot.cfg.TGSocksPort = 27892, 27893
			boot.cfg.runtimeOverrides.TGHTTPPort, boot.cfg.runtimeOverrides.TGSocksPort = true, true
			if err := boot.bootRestore(); err != nil {
				t.Fatal(err)
			}
			if !runtimeConfigsEqual(boot.cfg.runtimeConfig(), f.store.RuntimeConfig) {
				t.Fatal("boot changed the stored v0.16.0 runtime settings")
			}
			if !coreFilesEqual(before, f.file(f.app.cfg.XrayConfig())) || f.restarts != 2 {
				t.Fatal("boot did not restore the exact saved listener configuration")
			}
			assertTelegramListenerRuntime(t, f, true, proxy)
		})
	}
}

func TestTelegramListenerRestartFailureRestoresProxy(t *testing.T) {
	f := newTelegramListenerRuntime(t)
	if err := f.app.setTelegramWithStore(f.store, true, true); err != nil {
		t.Fatal(err)
	}
	before, config := cloneStore(f.store), f.file(f.app.cfg.XrayConfig())
	run := systemctlRun
	failure := errors.New("injected core restart failure")
	attempts := 0
	systemctlRun = func(label string, args ...string) error {
		if len(args) > 0 && args[0] == "restart" {
			attempts++
			if attempts == 1 {
				if !bytes.Contains(f.file(f.app.cfg.XrayConfig()).Content, []byte("direct-telegram")) {
					t.Fatal("failure was injected before installing the direct route")
				}
				return failure
			}
		}
		return run(label, args...)
	}
	err := f.app.setTelegramWithStore(f.store, true, false)
	if !errors.Is(err, failure) || attempts != 2 || !reflect.DeepEqual(before, f.store) || !coreFilesEqual(config, f.file(f.app.cfg.XrayConfig())) {
		t.Fatalf("failed switch did not restore the previous config and store: attempts=%d err=%v", attempts, err)
	}
	assertTelegramListenerRuntime(t, f, true, true)
}

func TestTelegramListenerNodeRemovalNeverImplicitlyEnablesDirect(t *testing.T) {
	for _, tc := range []struct {
		name       string
		proxy, all bool
	}{
		{"proxy-last", true, false},
		{"proxy-all", true, true},
		{"direct-last", false, false},
		{"direct-all", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newTelegramListenerRuntime(t)
			if tc.all {
				f.store.Nodes = append(f.store.Nodes, reconcileTestNode(t, "second", false))
				if err := f.app.saveStore(f.store); err != nil {
					t.Fatal(err)
				}
			}
			if err := f.app.setTelegramWithStore(f.store, true, tc.proxy); err != nil {
				t.Fatal(err)
			}
			var err error
			if tc.all {
				err = f.app.removeAllNodes(f.store)
			} else {
				err = f.app.removeNode(f.store, f.store.Nodes[0].ID)
			}
			if err != nil || len(f.store.Nodes) != 0 || hasEnabledScene(f.store) {
				t.Fatalf("node removal failed: %v", err)
			}
			assertTelegramListenerRuntime(t, f, !tc.proxy, false)
		})
	}
}
