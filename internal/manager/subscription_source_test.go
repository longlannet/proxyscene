package manager

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func subscriptionSourceServer(t *testing.T, fn http.HandlerFunc) string {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Skip("mutating the subscription list requires root")
	}
	t.Setenv("PROXYSCENE_ALLOW_HTTP_SUBSCRIPTION", "1")
	t.Setenv("PROXYSCENE_ALLOW_PRIVATE_SUBSCRIPTION", "1")
	server := httptest.NewServer(fn)
	t.Cleanup(server.Close)
	return server.URL + "/subscription?token=SOURCE_SECRET"
}

func TestSubscriptionSourceRemovePreservesAllNodesAndSelections(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("mutating the subscription list requires root")
	}
	const first = "https://example.com/sub?token=SOURCE_SECRET"
	a, st := subscriptionUpdateFixture(t, first, reconcileSourceB)
	st.Nodes = append(st.Nodes,
		reconcileTestNode(t, "exclusive", true, first),
		reconcileTestNode(t, "shared", true, first, reconcileSourceB),
		reconcileTestNode(t, "manual", false, first),
		reconcileTestNode(t, "orphan", true),
	)
	st.DefaultNodeID = "exclusive"
	st.SceneNodes[SceneDev] = "shared"
	st.SceneNodes[SceneTelegram] = "manual"
	st.SpeedResults["exclusive"] = SpeedResult{NodeID: "exclusive", Success: true, TestedAt: time.Unix(100, 0).UTC()}
	if err := a.saveStore(st); err != nil {
		t.Fatal(err)
	}
	id := subscriptionID(first)[:16]
	output, err := captureMainMenuTestOutput(t, func() error {
		return a.subscriptionCommand([]string{"remove", id})
	})
	if err != nil || !strings.Contains(output, id) || !strings.Contains(output, "1 个独占节点已转为手动节点") || strings.Contains(output, "SOURCE_SECRET") {
		t.Fatalf("unexpected removal message %q, err=%v", output, err)
	}
	want := cloneStore(st)
	want.Generation++
	want.Subscriptions = []string{reconcileSourceB}
	want.findNode("exclusive").SubscriptionManaged = false
	want.findNode("exclusive").SubscriptionIDs = nil
	want.findNode("shared").SubscriptionIDs = []string{subscriptionID(reconcileSourceB)}
	want.findNode("manual").SubscriptionIDs = nil
	assertSubscriptionStoreUnchanged(t, a, want)

	if err := a.subscriptionCommand([]string{"remove", "1"}); err != nil {
		t.Fatal(err)
	}
	want.Generation++
	want.Subscriptions = nil
	want.findNode("shared").SubscriptionIDs = nil
	want.findNode("shared").SubscriptionManaged = false
	assertSubscriptionStoreUnchanged(t, a, want)
}

func TestSubscriptionSourceReplacePreservesOwnershipAndMetadata(t *testing.T) {
	kept := reconcileTestNode(t, "kept", true, reconcileSourceB)
	kept.Name = "custom"
	shared := reconcileTestNode(t, "shared", true, reconcileSourceA, reconcileSourceB)
	manual := reconcileTestNode(t, "manual", false, reconcileSourceB)
	next := subscriptionSourceServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("token") != "SOURCE_SECRET" {
			t.Error("new credential omitted")
		}
		fmt.Fprintln(w, kept.RawURL, manual.RawURL)
	})
	a, st := subscriptionUpdateFixture(t, reconcileSourceA, reconcileSourceB)
	st.Nodes = append(st.Nodes, kept, shared, manual)
	st.DefaultNodeID = kept.ID
	st.SceneNodes[SceneDev] = shared.ID
	st.SpeedResults[kept.ID] = SpeedResult{NodeID: kept.ID, Success: true, LatencyMS: 7}
	if err := a.saveStore(st); err != nil {
		t.Fatal(err)
	}
	nodeMenuInput(t, next+"\n")
	output, err := captureMainMenuTestOutput(t, func() error { return a.subscriptionCommand([]string{"replace", "2", "--stdin"}) })
	if err != nil || strings.Contains(output, "SOURCE_SECRET") || !strings.Contains(output, subscriptionID(next)[:16]) {
		t.Fatalf("unexpected replacement message %q, err=%v", output, err)
	}
	want := cloneStore(st)
	want.Generation++
	want.Subscriptions[1] = next
	want.findNode(kept.ID).SubscriptionIDs = []string{subscriptionID(next)}
	want.findNode(shared.ID).SubscriptionIDs = []string{subscriptionID(reconcileSourceA)}
	want.findNode(manual.ID).SubscriptionIDs = []string{subscriptionID(next)}
	// The retained source A precedes the replacement for B.
	want.Nodes[1], want.Nodes[2] = want.Nodes[2], want.Nodes[1]
	assertSubscriptionStoreUnchanged(t, a, want)
}

func TestSubscriptionSourceRejectsInvalidOptionsOrIncompleteRefresh(t *testing.T) {
	var calls atomic.Int32
	next := subscriptionSourceServer(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		fmt.Fprintln(w, "trojan://secret@kept.example:443\ntrojan://invalid")
	})
	old := next + "&old=1"
	a, st := subscriptionUpdateFixture(t, old, reconcileSourceB)
	st.Nodes = append(st.Nodes, reconcileTestNode(t, "exclusive", true, old))
	if err := a.saveStore(st); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"replace", "1"}, {"replace", "1", next}, {"replace", "--all", "--stdin"},
		{"replace", "1", "--stdin", next}, {"replace", old, "--stdin"},
		{"remove", "--all"}, {"remove", old}, {"remove", "1", "--force"}, {"remove", "3"},
	} {
		nodeMenuInput(t, next+"\n")
		if err := a.subscriptionCommand(args); err == nil || strings.Contains(err.Error(), "SOURCE_SECRET") {
			t.Fatalf("invalid arguments accepted or exposed: %v", err)
		}
		assertSubscriptionStoreUnchanged(t, a, st)
	}
	for _, raw := range []string{"", "https://%zz?token=SOURCE_SECRET", old, strings.Replace(old, "http://", "HTTP://", 1), next} {
		nodeMenuInput(t, raw+"\n")
		output, err := captureMainMenuTestOutput(t, func() error { return a.subscriptionCommand([]string{"replace", "2", "--stdin"}) })
		if err == nil || strings.Contains(err.Error()+output, "SOURCE_SECRET") {
			t.Fatalf("invalid replacement accepted or exposed: %q %v", output, err)
		}
		assertSubscriptionStoreUnchanged(t, a, st)
	}
	if calls.Load() != 1 {
		t.Fatalf("invalid or duplicate source triggered a download: calls=%d", calls.Load())
	}
}

func TestSubscriptionSourceReplaceRejectsConcurrentChange(t *testing.T) {
	a, st := subscriptionUpdateFixture(t, reconcileSourceA, reconcileSourceB)
	writer := *a
	st.Nodes[0].Name = "concurrent"
	saved := make(chan error, 1)
	next := subscriptionSourceServer(t, func(w http.ResponseWriter, r *http.Request) {
		saved <- writer.saveStore(st)
		fmt.Fprintln(w, "trojan://secret@kept.example:443")
	})
	nodeMenuInput(t, next+"\n")
	if err := a.subscriptionCommand([]string{"replace", "1", "--stdin"}); err == nil || !strings.Contains(err.Error(), "状态发生变化") {
		t.Fatalf("concurrent change not rejected: %v", err)
	}
	if err := <-saved; err != nil {
		t.Fatal(err)
	}
	assertSubscriptionStoreUnchanged(t, a, st)
}

func TestSubscriptionSourceReplaceActiveSelectionAndRollback(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprintf("persistFailure=%v", fail), func(t *testing.T) {
			fresh := reconcileTestNode(t, "fresh", false)
			next := subscriptionSourceServer(t, func(w http.ResponseWriter, r *http.Request) { fmt.Fprintln(w, fresh.RawURL) })
			withTemporaryNodeLocks(t)
			f := newCoreRuntimeFixture(t)
			old := reconcileTestNode(t, "obsolete", true, reconcileSourceA)
			f.store = reconcileTestStore(old)
			f.store.SceneEnabled[SceneGlobal] = true
			f.store.SceneNodes[SceneDev] = old.ID
			prepareSubscriptionRuntimeFixture(t, f)
			before := cloneStore(f.store)
			beforeConfig := f.file(f.app.cfg.XrayConfig())
			failure := errors.New("injected replacement write failure")
			if fail {
				persist := runtimePersistStore
				t.Cleanup(func() { runtimePersistStore = persist })
				runtimePersistStore = func(*App, *Store) error { return failure }
			}
			nodeMenuInput(t, next+"\n")
			err := f.app.subscriptionCommand([]string{"replace", subscriptionID(reconcileSourceA)[:16], "--stdin"})
			if fail {
				if !errors.Is(err, failure) || f.restarts != 2 || !coreFilesEqual(beforeConfig, f.file(f.app.cfg.XrayConfig())) {
					t.Fatalf("running selection not rolled back: restarts=%d err=%v", f.restarts, err)
				}
				assertSubscriptionStoreUnchanged(t, f.app, before)
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			got, err := f.app.loadStore()
			if err != nil || got.Generation != before.Generation+1 || got.findNode(old.ID) != nil || !slices.Equal(got.Subscriptions, []string{next, reconcileSourceB}) {
				t.Fatalf("inconsistent saved replacement: %v", err)
			}
			selected := got.findNodeByURL(fresh.RawURL)
			if selected == nil || got.DefaultNodeID != selected.ID || got.SceneNodes[SceneDev] != selected.ID || !slices.Equal(selected.SubscriptionIDs, []string{subscriptionID(next)}) || f.restarts != 1 || coreFilesEqual(beforeConfig, f.file(f.app.cfg.XrayConfig())) {
				t.Fatal("replacement failed to move active selections to the new source")
			}
		})
	}
}
