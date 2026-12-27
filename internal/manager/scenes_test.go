package manager

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

func TestTelegramProxyEnvPairsOnlyTelegramScoped(t *testing.T) {
	cfg := DefaultConfig()
	pairs := telegramProxyEnvPairs(cfg)

	// 只注入 TELEGRAM_PROXY（Hermes 实际消费的唯一 telegram 专用变量）。
	want := map[string]string{
		"TELEGRAM_PROXY": "http://127.0.0.1:7892",
	}
	if len(pairs) != len(want) {
		t.Fatalf("telegramProxyEnvPairs() returned %d pairs, want %d: %v", len(pairs), len(want), pairs)
	}
	for _, pair := range pairs {
		key, value, ok := strings.Cut(pair, "=")
		if !ok {
			t.Fatalf("env pair missing '=': %q", pair)
		}
		if !strings.HasPrefix(key, "TELEGRAM_") {
			t.Fatalf("telegram proxy env must not inject broad proxy variable %q", key)
		}
		if wantValue, ok := want[key]; !ok {
			t.Fatalf("unexpected telegram proxy env key %q", key)
		} else if value != wantValue {
			t.Fatalf("%s=%q, want %q", key, value, wantValue)
		}
		delete(want, key)
	}
	for key := range want {
		t.Fatalf("missing telegram proxy env key %q", key)
	}
}

func TestLegacyTelegramMigrationRetainsInvalidRecord(t *testing.T) {
	a := testApp(t)
	st := newStore()
	st.TelegramTargets = []string{"bad//name"}
	err := a.cleanupLegacyTelegramTargets(st)
	if err == nil {
		t.Fatal("invalid stored record must be reported")
	}
	if !containsString(st.TelegramTargets, "bad//name") {
		t.Fatalf("invalid migration record must be retained: %v", st.TelegramTargets)
	}
}

func TestCleanupOpenClawReloadsUserManagerOnceBeforeMultipleRestarts(t *testing.T) {
	const original = "socks5://original.example:1080"
	const managedProxy = "http://127.0.0.1:7892"
	h := newOpenClawTestHarness(t, `{"channels":{"telegram":{"proxy":"`+original+`"}}}`)
	a := h.app
	targets := []systemdTargetName{
		h.target("openclaw-first-restore-test.service"),
		h.target("openclaw-second-restore-test.service"),
	}
	h.seedOwned(t, targets[0], managedProxy)
	h.seedOwned(t, targets[1], managedProxy)
	oldUserRun := userSystemctlRun
	oldUserExists := telegramUserUnitExists
	t.Cleanup(func() {
		userSystemctlRun = oldUserRun
		telegramUserUnitExists = oldUserExists
	})
	telegramUserUnitExists = func(string, string) bool { return true }
	events := []string{}
	userSystemctlRun = func(_ string, _ *persistedUserIdentity, _ string, args ...string) error {
		if len(args) == 1 && args[0] == "daemon-reload" {
			events = append(events, "reload")
			return nil
		}
		if len(args) == 3 && args[0] == "try-restart" && args[1] == "--" {
			events = append(events, "restart:"+args[2])
			return nil
		}
		return errors.New("unexpected systemctl invocation")
	}

	gotTargets, err := a.cleanupManagedOpenClawTargets(targets[0])
	if err != nil || len(gotTargets) != len(targets) {
		t.Fatalf("multi-target OpenClaw restore failed: targets=%v err=%v", gotTargets, err)
	}
	want := []string{
		"reload",
		"restart:" + targets[0].Service,
		"restart:" + targets[1].Service,
	}
	if !slices.Equal(events, want) {
		t.Fatalf("OpenClaw restore reload/restart order=%v, want %v", events, want)
	}
	if h.journal(t).Users[h.user] != nil {
		t.Fatal("OpenClaw restore ownership remained after all restarts")
	}
	value, present, err := openClawTelegramProxyRawValue(h.config(t))
	if err != nil || !proxyStateMatchesString(value, present, original) {
		t.Fatalf("OpenClaw original proxy not restored: value=%s present=%v err=%v", value, present, err)
	}
}

func TestCleanupOpenClawReplaysAfterUserManagerReloadFailure(t *testing.T) {
	h := newOpenClawTestHarness(t, `{}`)
	a := h.app
	target := h.target("openclaw-restore-reload-replay-test.service")
	h.seedOwned(t, target, "http://127.0.0.1:7892")

	oldUserRun := userSystemctlRun
	oldUserExists := telegramUserUnitExists
	t.Cleanup(func() {
		userSystemctlRun = oldUserRun
		telegramUserUnitExists = oldUserExists
	})
	telegramUserUnitExists = func(string, string) bool { return true }
	reloadAttempts := 0
	restartAttempts := 0
	userSystemctlRun = func(_ string, _ *persistedUserIdentity, _ string, args ...string) error {
		if len(args) == 1 && args[0] == "daemon-reload" {
			reloadAttempts++
			if reloadAttempts == 1 {
				return errors.New("reload failed")
			}
			return nil
		}
		if len(args) == 3 && args[0] == "try-restart" {
			restartAttempts++
			return nil
		}
		return errors.New("unexpected systemctl invocation")
	}

	if _, err := a.cleanupManagedOpenClawTargets(target); err == nil || restartAttempts != 0 {
		t.Fatalf("restore reload failure must skip restart: restarts=%d err=%v", restartAttempts, err)
	}
	entry := h.journal(t).Users[h.user]
	if entry == nil || entry.Phase != openClawPhaseRestoring {
		t.Fatalf("restore reload failure did not retain restoring journal: %+v", entry)
	}
	value, present, err := openClawTelegramProxyRawValue(h.config(t))
	if err != nil || present {
		t.Fatalf("restore reload failure did not preserve restored config: value=%s present=%v err=%v", value, present, err)
	}

	if _, err := a.cleanupManagedOpenClawTargets(target); err != nil {
		t.Fatalf("restore reload replay failed: %v", err)
	}
	if reloadAttempts != 2 || restartAttempts != 1 {
		t.Fatalf("restore reload replay counts: reload=%d restart=%d", reloadAttempts, restartAttempts)
	}
	if h.journal(t).Users[h.user] != nil {
		t.Fatal("restore reload replay did not release ownership")
	}
}

func TestTelegramProxySystemdEnvironmentLinesDoNotInjectBroadProxy(t *testing.T) {
	lines := telegramProxySystemdEnvironmentLines(DefaultConfig())
	for _, line := range strings.Split(strings.TrimSpace(lines), "\n") {
		line = strings.TrimPrefix(line, "Environment=")
		line = strings.Trim(line, "\"")
		key, _, ok := strings.Cut(line, "=")
		if !ok {
			t.Fatalf("systemd environment line missing env assignment: %q", line)
		}
		switch key {
		case "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "all_proxy":
			t.Fatalf("systemd env lines include forbidden broad proxy %q in:\n%s", key, lines)
		}
	}
	for _, required := range []string{
		`Environment="TELEGRAM_PROXY=http://127.0.0.1:7892"`,
		`Environment="PYTHONSAFEPATH=1"`,
		`Environment="HERMES_TELEGRAM_DISABLE_FALLBACK_IPS=1"`,
	} {
		if !strings.Contains(lines, required) {
			t.Fatalf("systemd env lines missing %s in:\n%s", required, lines)
		}
	}
}

func TestRuntimeTransitionDoesNotCleanDisabledUnownedScenes(t *testing.T) {
	a := testApp(t)
	st := newStore()
	stubStoreTransitionCore(t)
	if err := a.commitStoreMutation(st, func(*Store) error { return nil }, storeRuntimeSyncAll); err != nil {
		t.Fatalf("disabled unowned scenes should be skipped during a runtime transition: %v", err)
	}
}
