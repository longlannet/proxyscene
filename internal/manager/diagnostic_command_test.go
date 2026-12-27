package manager

import (
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
)

func TestCommandRejectsTrailingArgumentsBeforeInstallationLookup(t *testing.T) {
	// Invalid locators are a second guard against ever running these commands.
	a := NewApp(Config{})
	for _, cmd := range []string{"uninstall", "recover", "boot-restore", "status", "version", "--version", "-v", "help", "-h", "--help"} {
		for _, opt := range []string{"--dry-run", "extra"} {
			if err := a.Run([]string{cmd, opt}); err == nil || !strings.Contains(err.Error(), "不接受其他参数") {
				t.Fatalf("unsafe handling of %s %s: %v", cmd, opt, err)
			}
		}
		out, err := captureMainMenuTestOutput(t, func() error { return a.Run([]string{cmd, "--help"}) })
		if err != nil || !strings.Contains(out, "proxyscene test [global|dev|telegram|all]") {
			t.Fatalf("help did not terminate dispatch: %s %v", cmd, err)
		}
	}
}

func TestDiagnosticScopeSelectsOnlyLiveProxyPorts(t *testing.T) {
	st := newStore()
	st.Nodes = []Node{{ID: "chosen"}}
	st.DefaultNodeID = "chosen"
	st.TelegramListener = true
	if _, err := diagnosticScenes(st, "telegram"); err == nil || !strings.Contains(err.Error(), "直连") {
		t.Fatal("direct listener treated as an enabled proxy")
	}
	if _, err := diagnosticScenes(st, "all"); err == nil {
		t.Fatal("all-disabled check returned success")
	}
	st.SceneEnabled[SceneTelegram] = true
	for _, arg := range []string{"tg", "telegram", "all"} {
		scope, err := diagnosticScope([]string{arg})
		if err != nil {
			t.Fatal(err)
		}
		scenes, err := diagnosticScenes(st, scope)
		if err != nil || !slices.Equal(scenes, []Scene{SceneTelegram}) {
			t.Fatalf("%s: %v %v", arg, scenes, err)
		}
	}
	if scope, err := diagnosticScope(nil); scope != "global" || err != nil {
		t.Fatal("default must stay global")
	}
	st.SceneEnabled[SceneDev] = true
	scenes, err := diagnosticScenes(st, "all")
	if err != nil || !slices.Equal(scenes, []Scene{SceneDev, SceneTelegram}) {
		t.Fatal("unexpected all selection")
	}
	for _, args := range [][]string{{""}, {"default"}, {"unknown"}, {"global", "dev"}} {
		if _, err := diagnosticScope(args); err == nil {
			t.Errorf("ignored arguments %v", args)
		}
	}
}

func TestCoreConfigSnapshotDoesNotTouchLiveFile(t *testing.T) {
	a := testApp(t)
	if err := os.WriteFile(a.cfg.XrayConfig(), []byte("prior"), 0600); err != nil {
		t.Fatal(err)
	}
	old := coreCheckConfig
	t.Cleanup(func() { coreCheckConfig = old })
	for _, want := range []error{errors.New("rejected"), nil} {
		var snapshot string
		coreCheckConfig = func(_ *App, path string) error {
			snapshot = path
			got, err := os.ReadFile(path)
			if err != nil || string(got) != "candidate" || path == a.cfg.XrayConfig() {
				t.Fatal("invalid validation snapshot")
			}
			return want
		}
		if err := a.checkCoreConfigSnapshot([]byte("candidate")); !errors.Is(err, want) {
			t.Fatalf("lost validation result: %v", err)
		}
		if snapshot == "" {
			t.Fatal("skipped validation")
		}
		if _, err := os.Stat(filepath.Dir(snapshot)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("temporary config directory left behind: %v", err)
		}
		if got, err := os.ReadFile(a.cfg.XrayConfig()); err != nil || string(got) != "prior" {
			t.Fatal("active configuration was overwritten")
		}
	}
}

func TestSourceMenuPreservesSelectionsAndChecksSnapshot(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("root-only subscription management")
	}
	a := testApp(t)
	node := reconcileTestNode(t, "primary", true, reconcileSourceA)
	shared := reconcileTestNode(t, "shared", true, reconcileSourceA, reconcileSourceB)
	st := reconcileTestStore(node, shared)
	if err := a.saveStore(st); err != nil {
		t.Fatal(err)
	}
	for _, in := range []string{"1\n1\nq\n", "2\n1\nn\n", "2\n1\ny"} {
		setMainMenuTestInput(t, in)
		_, err := captureMainMenuTestOutput(t, func() error { return a.subscriptionSourceMenu(st) })
		if err != nil && !errors.Is(err, errMenuCancelled) && !errors.Is(err, errMenuClosed) {
			t.Fatal(err)
		}
		disk, err := a.loadStore()
		if err != nil || disk.Generation != st.Generation {
			t.Fatal("cancelled action wrote to disk")
		}
	}
	stale := cloneStore(st)
	stale.Generation++
	setMainMenuTestInput(t, "2\n1\ny\n")
	if err := a.subscriptionSourceMenu(stale); err == nil || !strings.Contains(err.Error(), "发生变化") {
		t.Fatalf("stale selection accepted: %v", err)
	}
	disk, err := a.loadStore()
	if err != nil {
		t.Fatal(err)
	}
	setMainMenuTestInput(t, "2\n1\ny\n")
	out, err := captureMainMenuTestOutput(t, func() error { return a.subscriptionSourceMenu(disk) })
	if err != nil || !strings.Contains(out, "1 个独占节点") || strings.Contains(out, reconcileSourceA) {
		t.Fatalf("unexpected confirmation: %s %v", out, err)
	}
	after, err := a.loadStore()
	if err != nil || len(after.Subscriptions) != 1 || len(after.Nodes) != 2 || after.Nodes[0].SubscriptionManaged || !after.Nodes[1].SubscriptionManaged || after.DefaultNodeID != node.ID {
		t.Fatalf("lost ownership or selection: %v", err)
	}
}

func TestRejectOptionLikeSelectorsAndRemarksBeforeIO(t *testing.T) {
	for _, args := range [][]string{{"--skip-node", "--no-node"}, {"--skip-node", "--skip-node"}} {
		if _, _, err := parseInstallArgs(args); err == nil {
			t.Fatal("accepted duplicate install options")
		}
	}
	for _, name := range []string{"-h", "-x", "--dry-run"} {
		if _, err := parseNodeAddCommandArgs([]string{"--stdin", name}); err == nil {
			t.Fatal("unrecognized option silently used as a name")
		}
		if got, err := parseNodeAddCommandArgs([]string{"--stdin", "--", name}); err != nil || got.Name != name {
			t.Fatal("escaped name was rejected")
		}
	}
	a := NewApp(Config{})
	for _, args := range [][]string{
		{"update", "-h"}, {"remove", "--help"}, {"remove", "--all"},
		{"replace", "--all", "--stdin"}, {"adopt", "1", "--help"},
		{"adopt", "1", "valid", "--dry-run"}, {"adopt", "https://example.invalid/token", "valid"},
	} {
		if err := a.subscriptionCommand(args); err == nil || (!strings.HasPrefix(err.Error(), "用法") && !strings.Contains(err.Error(), "有效的节点 ID")) {
			t.Fatalf("invalid selector reached a stateful operation: %v %v", args, err)
		}
	}
	if os.Geteuid() != 0 {
		return
	}
	a, st, _ := nodeMenuFixture(t, false)
	for _, args := range [][]string{{"rename"}, {"rename", "backup", "--dry-run"}, {"rename", "backup", "-x"}} {
		if err := a.nodeCommand(args); err == nil || !strings.Contains(err.Error(), "用法") {
			t.Fatalf("invalid rename arguments %v: %v", args, err)
		}
	}
	assertSubscriptionStoreUnchanged(t, a, st)
	if err := a.nodeCommand([]string{"rename", "backup", "--", "-x"}); err != nil {
		t.Fatal(err)
	}
	disk, err := a.loadStore()
	if err != nil || disk.findNode("backup").Name != "-x" {
		t.Fatal("escaped remark was not saved")
	}
}

// A working global listener must not hide a broken Telegram proxy, even
// when the caller supplies the working port as a temporary override.
func TestDiagnosticMenuAndCommandUseSavedListeners(t *testing.T) {
	t.Setenv("PROXYSCENE_TEST_URL", "http://probe.invalid/private-path")
	withTemporaryNodeLocks(t)
	f := newCoreRuntimeFixture(t)
	var global, telegram atomic.Int32
	listener := func(hits *atomic.Int32, status int) int {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet || !r.URL.IsAbs() || r.Host != "probe.invalid" {
				t.Error("unexpected proxy request")
			}
			hits.Add(1)
			w.WriteHeader(status)
		}))
		t.Cleanup(server.Close)
		return server.Listener.Addr().(*net.TCPAddr).Port
	}
	f.app.cfg.ProxyHost = "127.0.0.1"
	f.app.cfg.GlobalHTTPPort = listener(&global, http.StatusNoContent)
	port := listener(&telegram, http.StatusBadGateway)
	f.app.cfg.TGHTTPPort = port
	f.store.SceneEnabled[SceneTelegram] = true
	f.store.TelegramListener = true
	prepareSubscriptionRuntimeFixture(t, f)
	f.app.cfg.TGHTTPPort = f.app.cfg.GlobalHTTPPort
	if err := f.app.testProxy(nil); err != nil || global.Load() != 1 || telegram.Load() != 0 {
		t.Fatalf("global check failed: %v", err)
	}
	for _, check := range []struct {
		input string
		all   bool
	}{{"3\n", false}, {"\n", true}, {"4\n", true}, {"", false}} {
		global.Store(0)
		telegram.Store(0)
		setMainMenuTestInput(t, check.input)
		out, err := captureMainMenuTestOutput(t, func() error {
			if check.input == "" {
				return f.app.testProxy([]string{"telegram"})
			}
			return f.app.testProxyMenu()
		})
		if err == nil || !strings.Contains(out, "HTTP 入口 "+strconv.Itoa(port)) || !strings.Contains(out, "HTTP 502") ||
			strings.Contains(out, "全部通过") || strings.Contains(out, "private-path") ||
			telegram.Load() != 1 || (global.Load() == 1) != check.all {
			t.Fatalf("incorrect listener result for %q: %s %v", check.input, out, err)
		}
	}
	if f.app.cfg.TGHTTPPort != f.app.cfg.GlobalHTTPPort {
		t.Fatal("test overwrote the caller's settings")
	}
}
