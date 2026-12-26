package manager

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func runtimeDevFixture(t *testing.T, tool, config string) (*coreRuntimeFixture, string) {
	t.Helper()
	if tool == "git" {
		requireDevGit(t)
	}
	f, _, _ := runtimeTransactionFixture(t)
	user, id := realDevConfigFixture(t)
	devCommandExists = func(name string) bool { return name == tool }
	f.app.cfg.DevTargetUser = user
	f.app.cfg.runtimeOverrides.DevTargetUser = true
	name := ".gitconfig"
	if tool == "npm" {
		name = ".npmrc"
	}
	path := filepath.Join(id.Home, name)
	devIOWrite(t, path, config)
	return f, path
}

func simulateUserFileCrash(t *testing.T, path string, published bool, start func() error) {
	t.Helper()
	marker := errors.New("simulated crash")
	hook := &userFileCASAfterQuarantine
	if published {
		hook = &userFileCASAfterPublish
	}
	previous := *hook
	defer func() {
		*hook = previous
		if v := recover(); v != marker {
			t.Fatalf("did not stop at requested boundary: %v", v)
		}
	}()
	*hook = func(actual string) {
		if path != actual {
			t.Fatalf("unexpected path %s", actual)
		}
		panic(marker)
	}
	if err := start(); err != nil {
		t.Fatalf("early failure: %v", err)
	}
}

func assertUserFileRecovered(t *testing.T, f *coreRuntimeFixture, path string) {
	t.Helper()
	if observed, err := NewApp(f.app.cfg).recoverRuntimeTransition(); !observed || err != nil {
		t.Fatalf("recovery failed: observed=%t err=%v", observed, err)
	}
	if observed, err := NewApp(f.app.cfg).recoverRuntimeTransition(); observed || err != nil {
		t.Fatalf("repeat recovery: observed=%t err=%v", observed, err)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(path), userFileQuarantineName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("quarantine remained: %v", err)
	}
}

func TestRuntimeUserFileDevQuarantine(t *testing.T) {
	for _, tool := range []string{"git", "npm"} {
		for _, stage := range []string{"claimed", "published", "cleaned"} {
			t.Run(tool+"/"+stage, func(t *testing.T) {
				original := "[user]\nname = example\n"
				if tool == "npm" {
					original = "registry=https://example.invalid/\n"
				}
				f, path := runtimeDevFixture(t, tool, original)
				if err := os.Chmod(path, 0640); err != nil {
					t.Fatal(err)
				}
				simulateUserFileCrash(t, path, stage != "claimed", func() error { return f.app.setSceneWithStore(f.store, SceneDev, true) })
				if stage == "cleaned" {
					if err := os.Remove(filepath.Join(filepath.Dir(path), userFileQuarantineName)); err != nil {
						t.Fatal(err)
					}
				}
				if tool == "git" {
					// panic unwinds defers. A killed Git writer would also leave this lock.
					devIOWrite(t, path+".lock", "proxyscene Git configuration lock v1\n"+path+"\n")
				}
				assertUserFileRecovered(t, f, path)
				if _, err := os.Stat(path + ".lock"); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("lock not released: %v", err)
				}
				if _, err := os.Stat(f.app.cfg.DevBackupPath()); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("backup present: %v", err)
				}
				raw, err := os.ReadFile(path)
				if err != nil || string(raw) != original {
					t.Fatalf("unexpected restored %s file: %q %v", tool, raw, err)
				}
				meta, err := os.Stat(path)
				if err != nil || meta.Mode().Perm() != 0640 {
					t.Fatalf("wrong restored permissions: %v %v", meta, err)
				}
			})
		}
	}
}

func TestRuntimeUserFileConflictsKeepEvidence(t *testing.T) {
	for _, conflict := range []string{"new-final", "different-inode", "content", "mode", "legacy-unbound", "wrong-target", "published-changed"} {
		t.Run(conflict, func(t *testing.T) {
			original := "[user]\nname = example\n"
			f, path := runtimeDevFixture(t, "git", original)
			simulateUserFileCrash(t, path, conflict == "published-changed", func() error { return f.app.setSceneWithStore(f.store, SceneDev, true) })
			q := filepath.Join(filepath.Dir(path), userFileQuarantineName)
			switch conflict {
			case "new-final", "published-changed":
				devIOWrite(t, path, "[user]\nname = edited\n")
			case "different-inode":
				if err := os.Rename(q, q+".orig"); err != nil {
					t.Fatal(err)
				}
				devIOWrite(t, q, original)
			case "content":
				devIOWrite(t, q, "[user]\nname = edited\n")
			case "mode":
				if err := os.Chmod(q, 0640); err != nil {
					t.Fatal(err)
				}
			case "legacy-unbound", "wrong-target":
				r, err := f.app.readRuntimeTransition()
				if err != nil {
					t.Fatal(err)
				}
				if conflict == "legacy-unbound" {
					r.Resources.PendingUserFile = nil
				} else {
					r.Resources.PendingUserFile.Relative = ".npmrc"
				}
				raw, err := json.Marshal(r)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(f.app.runtimeTransitionPath(), raw, 0600); err != nil {
					t.Fatal(err)
				}
			}
			beforeQ, _ := os.ReadFile(q)
			beforeFinal, _ := os.ReadFile(path)
			if _, err := NewApp(f.app.cfg).recoverRuntimeTransition(); err == nil {
				t.Fatal("recovery accepted conflict")
			}
			if pending, err := f.app.hasRuntimeTransition(); !pending || err != nil {
				t.Fatal("lost transition")
			}
			afterQ, err := os.ReadFile(q)
			if err != nil || !bytes.Equal(beforeQ, afterQ) {
				t.Fatal("lost quarantined evidence")
			}
			afterFinal, _ := os.ReadFile(path)
			if !bytes.Equal(beforeFinal, afterFinal) {
				t.Fatal("overwrote final file")
			}
		})
	}
}

func TestRuntimeUserFileGitExtra(t *testing.T) {
	f, path := runtimeDevFixture(t, "git", "[http]\nproxy = original-one\n")
	if err := f.app.setSceneWithStore(f.store, SceneDev, true); err != nil {
		t.Fatal(err)
	}
	p := f.app.cfg.HTTPAddr(SceneDev)
	devIOWrite(t, path, "[http]\nproxy = "+p+"\nproxy = new-extra\nproxy = new-extra\n[https]\nproxy = "+p+"\n")
	prior := runtimePersistStore
	t.Cleanup(func() { runtimePersistStore = prior })
	fail := errors.New("simulated store failure")
	runtimePersistStore = func(*App, *Store) error { return fail }
	err := f.app.setSceneWithStore(f.store, SceneDev, false)
	if !errors.Is(err, fail) {
		t.Fatalf("expected simulated store failure, got %v", err)
	}
	runtimePersistStore = prior
	if pending, err := f.app.hasRuntimeTransition(); pending || err != nil {
		t.Fatalf("compensation left pending transaction: %v", err)
	}
	backup, err := f.app.loadDevBackup()
	if err != nil {
		t.Fatal(err)
	}
	check := func(want []string) {
		t.Helper()
		got, err := getGitConfigAllForIdentity(backup.User, backup.Identity, backup.GitConfigLocation, "http.proxy")
		if err != nil || !slices.Equal(got, want) {
			t.Fatalf("wrong Git result: %v (%v)", got, err)
		}
	}
	check([]string{p, "new-extra", "new-extra"})
	if err := f.app.setSceneWithStore(f.store, SceneDev, false); err != nil {
		t.Fatal(err)
	}
	check([]string{"original-one", "new-extra", "new-extra"})
}

func TestRuntimeUserFileNpmRemoved(t *testing.T) {
	f, path := runtimeDevFixture(t, "npm", "proxy=http://original.invalid:8080\n")
	if err := f.app.setSceneWithStore(f.store, SceneDev, true); err != nil {
		t.Fatal(err)
	}
	devCommandExists = func(string) bool { return false }
	err := f.app.setSceneWithStore(f.store, SceneDev, false)
	raw, _ := os.ReadFile(path)
	if err != nil || !strings.Contains(string(raw), "original") {
		t.Fatalf("dev off: %v, remaining content: %q", err, raw)
	}
}

func TestRuntimeUserFileNpmPortChange(t *testing.T) {
	f, path := runtimeDevFixture(t, "npm", "proxy=http://original.invalid:8080\n")
	if err := f.app.setSceneWithStore(f.store, SceneDev, true); err != nil {
		t.Fatal(err)
	}
	cfg := f.app.cfg
	cfg.DevHTTPPort += 1000
	cfg.runtimeOverrides.DevHTTPPort = true
	next := NewApp(cfg)
	extra := cfg.HTTPAddr(SceneDev)
	devIOWrite(t, path, "proxy="+extra+"\nhttps-proxy="+f.app.cfg.HTTPAddr(SceneDev)+"\n")
	st, err := next.loadStore()
	if err != nil {
		t.Fatal(err)
	}
	if err := next.setSceneWithStore(st, SceneDev, false); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(path)
	if !strings.Contains(string(raw), extra) {
		t.Fatalf("User change %q lost, after: %s", extra, raw)
	}
}

func TestRuntimeUserFileClawQuarantine(t *testing.T) {
	t.Run("claimed", func(t *testing.T) { testRuntimeClawQuarantine(t, false) })
	t.Run("published", func(t *testing.T) { testRuntimeClawQuarantine(t, true) })
}

func testRuntimeClawQuarantine(t *testing.T, published bool) {
	f, _, _ := runtimeTransactionFixture(t)
	realCAS := openClawWriteUserConfigCAS
	h := newOpenClawTestHarness(t, `{"channels":{"telegram":{"enabled":true}}}`)
	h.app = f.app
	target := h.target("openclaw-test.service")
	h.app.cfg.ManageOpenClawConfig = true
	h.app.cfg.TGTargetServices = []string{canonicalTelegramTargetName(target)}
	oldExists, oldCtl := telegramUserUnitExists, userSystemctlRun
	t.Cleanup(func() { telegramUserUnitExists = oldExists; userSystemctlRun = oldCtl })
	telegramUserUnitExists = func(string, string) bool { return true }
	userSystemctlRun = func(string, *persistedUserIdentity, string, ...string) error { return nil }
	oldInspect := telegramInspectPlanUnit
	t.Cleanup(func() { telegramInspectPlanUnit = oldInspect })
	telegramInspectPlanUnit = func(target systemdTargetName, _ *persistedUserIdentity) (telegramPlanUnit, error) {
		var unit telegramPlanUnit
		unit.resolution.State = telegramUnitResolved
		unit.kind = telegramUnitOpenClaw
		unit.content = "fixture:" + canonicalTelegramTargetName(target)
		return unit, nil
	}
	openClawWriteUserConfigCAS = realCAS
	h.applyAndCommit(t, target, h.app.cfg.HTTPAddr(SceneTelegram))
	f.store.SceneEnabled[SceneTelegram] = true
	f.store.RuntimeConfig = f.app.cfg.runtimeConfig()
	if err := f.app.saveStore(f.store); err != nil {
		t.Fatal(err)
	}
	before := h.config(t)
	simulateUserFileCrash(t, h.configPath, published, func() error { return f.app.setSceneWithStore(f.store, SceneTelegram, false) })
	assertUserFileRecovered(t, f, h.configPath)
	if !bytes.Equal(before, h.config(t)) {
		t.Fatal("OpenClaw configuration changed during recovery")
	}
	if entry := h.journal(t).Users[h.user]; entry == nil || entry.Phase != openClawPhaseActive {
		t.Fatal("lost OpenClaw ownership")
	}
}

func TestRuntimeUserFileNpmNull(t *testing.T) {
	npm, err := exec.LookPath("npm")
	if err != nil {
		t.Skip("npm required")
	}
	f, path := runtimeDevFixture(t, "npm", "proxy=null\n")
	dir := t.TempDir()
	global := filepath.Join(dir, "globalrc")
	devIOWrite(t, global, "proxy=http://fallback.invalid:8181\n")
	read := func(args ...string) string {
		cmd := exec.Command(npm, args...)
		cmd.Dir = dir
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + filepath.Dir(path), "NPM_CONFIG_USERCONFIG=" + path, "NPM_CONFIG_GLOBALCONFIG=" + global, "NPM_CONFIG_OFFLINE=true", "NPM_CONFIG_UPDATE_NOTIFIER=false"}
		out, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(out))
	}
	t.Log("npm", read("--version"))
	before := read("config", "get", "proxy")
	if err := f.app.setSceneWithStore(f.store, SceneDev, true); err != nil {
		t.Fatal(err)
	}
	if err := f.app.setSceneWithStore(f.store, SceneDev, false); err != nil {
		t.Fatal(err)
	}
	after := read("config", "get", "proxy")
	if before != after {
		t.Fatalf("effective user proxy changed from %q to %q", before, after)
	}
}

func TestRuntimeUserFileDevLateEdit(t *testing.T) {
	for _, stage := range []string{"core", "after-start", "before-claim"} {
		t.Run(stage, func(t *testing.T) {
			f, path := runtimeDevFixture(t, "npm", "proxy=http://initial.invalid:8080\n")
			edited := []byte("proxy=http://edited.invalid:8080\n")
			oldApply, oldWrite := runtimeApplyCore, runtimeWriteTransition
			t.Cleanup(func() { runtimeApplyCore, runtimeWriteTransition = oldApply, oldWrite })
			if stage == "core" {
				runtimeApplyCore = func(app *App, plan *runtimeCorePlan) error {
					if err := oldApply(app, plan); err != nil {
						return err
					}
					return os.WriteFile(path, edited, 0600)
				}
			} else {
				runtimeWriteTransition = func(p string, data []byte, mode os.FileMode) error {
					if err := oldWrite(p, data, mode); err != nil {
						return err
					}
					needle := []byte(`"name":"dev","started":true`)
					if stage == "before-claim" {
						needle = []byte(`"pending_user_file":{`)
					}
					if bytes.Contains(data, needle) {
						runtimeWriteTransition = oldWrite
						return os.WriteFile(path, edited, 0600)
					}
					return nil
				}
			}
			err := f.app.setSceneWithStore(f.store, SceneDev, true)
			if !errors.Is(err, errDevPlanChanged) {
				t.Fatalf("did not detect drift: %v", err)
			}
			after, readErr := os.ReadFile(path)
			if readErr != nil || !bytes.Equal(after, edited) {
				t.Fatalf("concurrent edit lost: %v", readErr)
			}
			if pending, err := f.app.hasRuntimeTransition(); pending || err != nil {
				t.Fatal("unstarted dev step stranded a receipt")
			}
			if _, err := os.Stat(f.app.cfg.DevBackupPath()); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("unstarted dev step acquired ownership")
			}
		})
	}
}

func TestRuntimeUserFileNpmExplicitValues(t *testing.T) {
	for _, value := range []string{"", "null", "undefined"} {
		t.Run("proxy="+value, func(t *testing.T) {
			original := "proxy=" + value + "\nregistry=https://example.invalid/\n"
			f, path := runtimeDevFixture(t, "npm", original)
			if err := f.app.setSceneWithStore(f.store, SceneDev, true); err != nil {
				t.Fatal(err)
			}
			if err := f.app.setSceneWithStore(f.store, SceneDev, false); err != nil {
				t.Fatal(err)
			}
			got, err := os.ReadFile(path)
			if err != nil || string(got) != original {
				t.Fatalf("literal lost: %q, %v", got, err)
			}
		})
	}
}

func TestRuntimeResourceOpenClawLateAcquisition(t *testing.T) {
	const original = `{"channels":{"telegram":{"proxy":"http://original.invalid"}}}`
	for _, tc := range []struct{ name, before, edited string }{
		{"proxy", original, `{"channels":{"telegram":{"proxy":"http://operator.invalid"}}}`},
		{"lexeme", original, `{"channels":{"telegram":{"proxy":'http://original.invalid'}}}`},
		{"parent", `{}`, `{"channels":{"telegram":{}}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testOpenClawLateAcquisition(t, tc.before, tc.edited)
		})
	}
}

func testOpenClawLateAcquisition(t *testing.T, before, edited string) {
	realCAS := openClawWriteUserConfigCAS
	h := newOpenClawTestHarness(t, before)
	openClawWriteUserConfigCAS = realCAS
	h.app.cfg.ManageOpenClawConfig = true
	target := h.target("openclaw-first.service")
	oldExists, oldCtl := telegramUserUnitExists, userSystemctlRun
	t.Cleanup(func() { telegramUserUnitExists = oldExists; userSystemctlRun = oldCtl })
	telegramUserUnitExists = func(string, string) bool { return true }
	userSystemctlRun = func(string, *persistedUserIdentity, string, ...string) error { return nil }
	st := newStore()
	candidate := NewApp(h.app.cfg)
	plan, err := candidate.planTelegramSelection(st, []systemdTargetName{target}, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := captureRuntimeTelegram(h.app, candidate, st, st, plan)
	if err != nil {
		t.Fatal(err)
	}
	candidate.userFiles = &runtimeUserFiles{resources: &runtimeResourceSnapshot{Telegram: snapshot}, checkpoint: func() error { return nil }}
	originalRead := openClawReadUserConfig
	changed := false
	openClawReadUserConfig = func(user, path string, max int64) ([]byte, error) {
		b, err := originalRead(user, path, max)
		if err == nil && !changed {
			changed = true
			devIOWrite(t, path, edited)
		}
		return b, err
	}
	_, err = candidate.applyTelegramPlan(st, plan)
	if !changed {
		t.Fatal("did not inject edit")
	}
	if err == nil {
		t.Error("unexpectedly accepted edit after validation")
	}
	if !bytes.Equal(h.config(t), []byte(edited)) {
		t.Error("operator's proxy was overwritten")
	}
	if h.journal(t).Users[h.user] != nil {
		t.Error("new ownership taken for concurrent operator edit")
	}
	if err := compensateRuntimeTelegram(h.app, snapshot); err != nil {
		t.Fatalf("recovery after outer failure: %v", err)
	}

	if !bytes.Equal(h.config(t), []byte(edited)) {
		t.Error("recovery changed the unowned file")
	}
}

func TestRuntimeUserFileDevGitLockBeforeClaim(t *testing.T) {
	for _, kind := range []string{"marked", "ordinary"} {
		t.Run(kind, func(t *testing.T) {
			f, path := runtimeDevFixture(t, "git", "[user]\nname = example\n")
			stop := errors.New("interrupted editing Git's private copy")
			oldRun := devRunAsUser
			devRunAsUser = func(string, *persistedUserIdentity, string, ...string) error {
				if _, err := os.Stat(path + ".lock"); err != nil {
					t.Fatalf("missing real-path lock: %v", err)
				}
				panic(stop)
			}
			func() {
				defer func() {
					devRunAsUser = oldRun
					if recovered := recover(); recovered != stop {
						t.Fatalf("failed to interrupt: %v", recovered)
					}
				}()
				if err := f.app.setSceneWithStore(f.store, SceneDev, true); err != nil {
					t.Fatalf("early failure: %v", err)
				}
			}()
			r, err := f.app.readRuntimeTransition()
			if err != nil || r.Resources.PendingUserFile != nil {
				t.Fatalf("unexpected claim or missing receipt: %v", err)
			}
			// The panic unwound the lock defer, so model what a killed
			// writer or an ordinary concurrent writer would leave behind.
			marker := string(devGitLockMarker(path))
			if kind == "ordinary" {
				marker = strings.Repeat("x", len(marker))
			}
			devIOWrite(t, path+".lock", marker)
			assertUserFileRecovered(t, f, path)
			got, err := os.ReadFile(path + ".lock")
			if kind == "ordinary" {
				if err != nil || string(got) != marker {
					t.Fatalf("ordinary Git lock changed: %v", err)
				}
			} else if !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("abandoned marker was not removed: %v", err)
			}
		})
	}
}
