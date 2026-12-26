package manager

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRuntimeUpdateRejectsPendingBeforeInspection(t *testing.T) {
	app := testApp(t)
	path := app.runtimeTransitionPath()
	if err := os.WriteFile(path, []byte("pending"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := app.preflightSelfUpdate("amd64"); err == nil || !strings.Contains(err.Error(), "proxyscene recover") {
		t.Fatalf("expected recovery guidance, got %v", err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("missing", path); err != nil {
		t.Fatal(err)
	}
	if err := app.requireSettledRuntime(); err == nil {
		t.Fatal("dangling receipt accepted")
	}
}

func TestRuntimeProbePrivacyAndPendingStatus(t *testing.T) {
	f, _, _ := runtimeTransactionFixture(t)
	const secret = "private-probe-token"
	f.app.cfg.TestURL = "https://example.invalid/?token=" + secret
	plan, err := f.app.planRuntimeMutation(cloneStore(f.store), cloneStore(f.store), storeRuntimeSyncXray)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.app.writeRuntimeTransition(plan.record); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(f.app.runtimeTransitionPath())
	if err != nil || bytes.Contains(data, []byte(secret)) {
		t.Fatalf("probe credential persisted or unreadable receipt: %v", err)
	}
	if _, err := f.app.readRuntimeTransition(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(f.app.cfg.TestURL, secret) {
		t.Fatal("live probe URL changed")
	}
	if err := validateTestURL("https://bad%zz/?token=" + secret); err == nil || strings.Contains(err.Error(), secret) {
		t.Fatal("invalid URL echoed")
	}
	oldDiscover := telegramDiscoverTargetNames
	t.Cleanup(func() { telegramDiscoverTargetNames = oldDiscover })
	telegramDiscoverTargetNames = func() ([]string, error) { return nil, nil }
	out, err := captureMainMenuTestOutput(t, f.app.status)
	if err != nil || !strings.Contains(out, "proxyscene recover") || strings.Contains(out, secret) {
		t.Fatalf("pending status warning missing or unsafe: %v", err)
	}
}

func TestDevGitProxyValueStaysOutOfArgvAndErrors(t *testing.T) {
	requireDevGit(t)
	user, identity := realDevConfigFixture(t)
	path := filepath.Join(identity.Home, ".gitconfig")
	devIOWrite(t, path, "[user]\nname=fixture\n")
	const secret = "fixture-credential"
	check := func(args []string) {
		t.Helper()
		for _, arg := range args {
			if strings.Contains(arg, secret) {
				t.Fatal("credential passed to Git argv")
			}
		}
	}
	run, output := devRunAsUser, devOutputAsUser
	devRunAsUser = func(u string, id *persistedUserIdentity, cmd string, args ...string) error {
		check(args)
		return run(u, id, cmd, args...)
	}
	devOutputAsUser = func(u string, id *persistedUserIdentity, cmd string, args ...string) (string, error) {
		check(args)
		return output(u, id, cmd, args...)
	}
	want := []string{}
	for _, v := range []string{"https://user:" + secret + "@proxy.invalid:443", "quoted\"#;\\\n\t\b" + secret} {
		if err := mutateDevGitConfig(user, identity, devGitConfigHome, want, "--add", "--", "http.proxy", v); err != nil {
			t.Fatal(err)
		}
		want = append(want, v)
	}
	values, err := getGitConfigAllForIdentity(user, identity, devGitConfigHome, "http.proxy")
	if err != nil || len(values) != 2 || values[0] != want[0] || values[1] != want[1] {
		t.Fatalf("Git escaped values did not round-trip: %v", err)
	}
	if err := verifyManagedGitProxy(user, identity, devGitConfigHome, "http.proxy", "http://127.0.0.1:7891"); err == nil || strings.Contains(err.Error(), secret) {
		t.Fatal("verification error missing or exposed credentials")
	}
}

func TestOpenClawRefusesOversizeBeforeJournalOrWrite(t *testing.T) {
	original := "{}" + strings.Repeat(" ", int(maxOpenClawConfigBytes)-2)
	h := newOpenClawTestHarness(t, original)
	target := h.target("openclaw-test.service")
	h.beforeNextCAS = func() { t.Fatal("oversize result reached user file commit") }
	if _, _, err := h.app.applyOpenClawTelegramProxy(target, h.app.cfg.HTTPAddr(SceneTelegram)); err == nil || !strings.Contains(err.Error(), "超过") {
		t.Fatalf("oversize apply: %v", err)
	}
	if _, err := os.Stat(h.app.openClawJournalPath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("oversize apply left ownership")
	}
	if string(h.config(t)) != original {
		t.Fatal("oversize apply changed file")
	}
	if err := validateOpenClawOutput([]byte(original)); err != nil {
		t.Fatal("exact limit rejected")
	}
}

func TestOpenClawRefusesOversizeRestoreBeforeChangingOwnership(t *testing.T) {
	h := newOpenClawTestHarness(t, "{channels:{telegram:{proxy:'http://a-very-long-original-proxy.invalid:5678'}}}")
	target := h.target("openclaw-test.service")
	h.applyAndCommit(t, target, h.app.cfg.HTTPAddr(SceneTelegram))
	current := h.config(t)
	current = append(current, bytes.Repeat([]byte(" "), int(maxOpenClawConfigBytes)-len(current))...)
	if err := os.WriteFile(h.configPath, current, 0600); err != nil {
		t.Fatal(err)
	}
	h.beforeNextCAS = func() { t.Fatal("oversize restore reached user file commit") }
	if _, err := h.app.prepareRestoreOpenClawTelegramProxy(target); err == nil || !strings.Contains(err.Error(), "超过") {
		t.Fatalf("oversize restore: %v", err)
	}
	if h.journal(t).Users[h.user].Phase != openClawPhaseActive || !bytes.Equal(current, h.config(t)) {
		t.Fatal("oversize restore modified ownership or file")
	}
}
