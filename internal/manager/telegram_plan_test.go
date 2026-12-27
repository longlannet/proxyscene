package manager

import (
	"bytes"
	"os"
	"strings"
	"testing"
)

// Existing lifecycle fixtures provide synthetic unit existence and runtime
// validators. Give their read-only plans matching unit evidence as well.
func stubTelegramPlanUnitsForLifecycle(t *testing.T) {
	t.Helper()
	previous := telegramInspectPlanUnit
	t.Cleanup(func() { telegramInspectPlanUnit = previous })
	telegramInspectPlanUnit = func(target systemdTargetName, identity *persistedUserIdentity) (telegramPlanUnit, error) {
		unit, err := inspectTelegramPlanUnit(target, identity)
		if err != nil || unit.resolution.State != telegramUnitAbsent || !telegramTargetUnitInstalled(target) {
			return unit, err
		}
		unit.resolution.State = telegramUnitResolved
		unit.kind = telegramUnitHermes
		if strings.HasPrefix(target.Service, "openclaw") {
			unit.kind = telegramUnitOpenClaw
		}
		unit.content = "fixture:" + canonicalTelegramTargetName(target)
		return unit, nil
	}
}

func TestTelegramPlanRejectsChangedArtifactBeforeExecute(t *testing.T) {
	hermes := newTelegramJournalTestHarness(t)
	st := newStore()
	hermes.seedLegacyHermes(t, hermes.app, hermes.target())
	plan, err := hermes.app.planTelegramRelease(st)
	if err != nil {
		t.Fatal(err)
	}
	replacement := []byte("operator replacement")
	if err := os.WriteFile(hermes.systemPath, replacement, 0600); err != nil {
		t.Fatal(err)
	}
	systemctlRun = func(string, ...string) error { t.Fatal("changed plan executed systemctl"); return nil }
	if err := hermes.app.restoreTelegramPlan(st, plan); err == nil {
		t.Fatal("changed artifact accepted")
	}
	raw, _ := os.ReadFile(hermes.systemPath)
	if !bytes.Equal(raw, replacement) {
		t.Fatal("operator replacement overwritten")
	}
}

func TestTelegramPlanExplicitShutdownReleasesSharedConfig(t *testing.T) {
	hermes := newTelegramJournalTestHarness(t)
	claw := newOpenClawTestHarness(t, `{}`)
	targets := []systemdTargetName{hermes.target(), claw.target("openclaw-plan-one.service"), claw.target("openclaw-plan-two.service")}
	hermes.seedLegacyHermes(t, claw.app, targets[0])
	for _, target := range targets[1:] {
		claw.seedOwned(t, target, claw.app.cfg.HTTPAddr(SceneTelegram))
	}
	st := newStore()
	plan, err := claw.app.planTelegramRelease(st)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.releases) != 3 {
		t.Fatalf("unexpected shutdown plan: %+v", plan)
	}
	if err := claw.app.restoreTelegramPlan(st, plan); err != nil {
		t.Fatal(err)
	}
	hj, _ := claw.app.loadTelegramProxyJournal()
	if len(hj.Targets) != 0 || len(claw.journal(t).Users) != 0 {
		t.Fatal("explicit full shutdown retained ownership")
	}
}

func TestTelegramPlanLegacyMissingRuntimeDoesNotCoordinateOrDropRecord(t *testing.T) {
	h, st, before := legacyLifecycleReviewFixture(t)
	st.RuntimeConfig = nil
	systemctlRun = func(string, ...string) error { t.Fatal("missing runtime called service"); return nil }
	if _, err := h.app.planTelegramRelease(st); err == nil {
		t.Fatal("missing history accepted by planning")
	}
	if err := h.app.cleanupLegacyTelegramTarget(st, h.target()); err == nil {
		t.Fatal("legacy executor accepted missing runtime")
	}
	if len(st.TelegramTargets) != 1 {
		t.Fatal("missing history lost ownership")
	}
	after, err := os.ReadFile(h.legacyPath)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("missing history modified artifact")
	}
}

func TestTelegramPlanMissingUnitShutdownRequiresStoppedProcess(t *testing.T) {
	hermes := newTelegramJournalTestHarness(t)
	hermes.seedLegacyHermes(t, hermes.app, hermes.target())
	telegramSystemUnitExists = func(string) bool { return false }
	if _, err := hermes.app.planTelegramRelease(newStore()); err == nil {
		t.Fatal("missing disk unit authorized release of an active process")
	}
	stubTelegramServiceState(t, telegramServiceState{LoadState: "not-found", ActiveState: "inactive"})
	plan, err := hermes.app.planTelegramRelease(newStore())
	if err != nil {
		t.Fatal(err)
	}
	if err := hermes.app.restoreTelegramPlan(newStore(), plan); err != nil {
		t.Fatal(err)
	}
	if len(hermes.journal(t).Targets) != 0 {
		t.Fatal("explicit inactive missing-unit release retained ownership")
	}
}

func TestTelegramReleaseRejectsReclassifiedTargetBeforeAnyWrite(t *testing.T) {
	h := newTelegramJournalTestHarness(t)
	h.seedLegacyHermes(t, h.app, h.target())
	claw := newOpenClawTestHarness(t, "{}")
	claw.app = h.app
	claw.seedOwned(t, claw.target("openclaw-peer.service"), h.app.cfg.HTTPAddr(SceneTelegram))
	target := claw.target("openclaw-target.service")
	claw.seedOwned(t, target, h.app.cfg.HTTPAddr(SceneTelegram))
	before := claw.config(t)
	st := newStore()
	plan, err := h.app.planTelegramRelease(st)
	if err != nil {
		t.Fatal(err)
	}
	base := telegramInspectPlanUnit
	telegramInspectPlanUnit = func(current systemdTargetName, id *persistedUserIdentity) (telegramPlanUnit, error) {
		unit, err := base(current, id)
		if current == target {
			unit.kind = telegramUnitHermes
		}
		return unit, err
	}
	if err := h.app.restoreTelegramPlan(st, plan); err == nil {
		t.Fatal("gateway identity change after planning accepted")
	}
	if _, err := h.app.planTelegramRelease(st); err == nil {
		t.Fatal("reclassified gateway accepted on retry")
	}
	entry := claw.journal(t).Users[claw.user]
	if !bytes.Equal(before, claw.config(t)) || entry == nil || len(entry.Targets) != 2 || len(h.journal(t).Targets) != 1 {
		t.Fatal("release preflight modified ownership")
	}
}
