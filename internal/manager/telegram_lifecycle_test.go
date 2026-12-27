package manager

import (
	"bytes"
	"errors"
	"os"
	"strings"
	"testing"
)

func TestHermesRestoreRetainsRetryEvidenceWhenMessagePolicyChanges(t *testing.T) {
	h := newTelegramJournalTestHarness(t)
	h.seedLegacyHermes(t, h.app, h.target())
	before, err := os.ReadFile(h.systemPath)
	if err != nil {
		t.Fatal(err)
	}
	policyCalls := 0
	telegramValidateHermesRestartPolicy = func(systemdTargetName, *persistedUserIdentity) error {
		policyCalls++
		if policyCalls == 1 {
			return nil // pre-removal release policy is safe; it changes before restart
		}
		return errors.New("unsafe cold boot")
	}
	systemctlRun = func(_ string, args ...string) error {
		if strings.Contains(strings.Join(args, " "), "try-restart") {
			t.Fatal("restoration restarted with an unsafe message policy")
		}
		return nil
	}
	if err := h.app.cleanupHermesTelegramTarget(h.target()); err == nil {
		t.Fatal("unsafe restoration restart accepted")
	}
	after, err := os.ReadFile(h.systemPath)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("failed restoration did not put owned drop-in back")
	}
	entry := h.journal(t).Targets[canonicalTelegramTargetName(h.target())]
	if entry == nil || entry.Phase != telegramPhaseRestoring {
		t.Fatal("restoration retry evidence lost")
	}
	// A stopped gateway can be safely detached without changing its message
	// policy: the operation must not start it or discard any queued updates.
	stubTelegramServiceState(t, telegramServiceState{LoadState: "loaded", ActiveState: "inactive"})
	if err := h.app.cleanupHermesTelegramTarget(h.target()); err != nil {
		t.Fatal(err)
	}
	if len(h.journal(t).Targets) != 0 {
		t.Fatal("stopped gateway restoration was not completed")
	}
}

func TestTelegramRestartExitSuccessDoesNotProveServiceRunning(t *testing.T) {
	h := newTelegramJournalTestHarness(t)
	restarted := false
	telegramReadServiceState = func(systemdTargetName, *persistedUserIdentity) (telegramServiceState, error) {
		state := "active"
		if restarted {
			state = "failed"
		}
		return telegramServiceState{LoadState: "loaded", ActiveState: state}, nil
	}
	systemctlRun = func(_ string, args ...string) error {
		if strings.Contains(strings.Join(args, " "), "try-restart") {
			restarted = true
		}
		return nil
	}
	h.seedLegacyHermes(t, h.app, h.target())
	if err := h.app.restartTelegramTarget(h.target()); err == nil {
		t.Fatal("failed gateway was reported successfully reconciled")
	}
	if entry := h.journal(t).Targets[canonicalTelegramTargetName(h.target())]; entry == nil || entry.Phase != telegramPhaseActive {
		t.Fatal("failed gateway lost ownership")
	}
}

func TestHermesUnknownServiceStateBlocksWrite(t *testing.T) {
	h := newTelegramJournalTestHarness(t)
	telegramReadServiceState = func(systemdTargetName, *persistedUserIdentity) (telegramServiceState, error) {
		return telegramServiceState{}, errors.New("manager unavailable")
	}
	h.seedLegacyHermes(t, h.app, h.target())
	if _, err := h.app.planTelegramRelease(newStore()); err == nil {
		t.Fatal("unknown state accepted")
	}
	if len(h.journal(t).Targets) != 1 {
		t.Fatal("unknown service state lost ownership")
	}
}
