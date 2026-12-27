package manager

import (
	"fmt"
	"net/url"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

func snapshotVLESS(host, remark string) string {
	return "vless://" + subscriptionIdentityUUID + "@" + host + ".example:443?security=tls#" + url.PathEscape(remark)
}

func TestSubscriptionSnapshotSeparatesInfoAndRepairsOldName(t *testing.T) {
	// Same connection for the three notices and first route, ten more routes.
	rows := []string{
		snapshotVLESS("west", "[vless]剩余流量:20.50 GB"),
		snapshotVLESS("west", "[VLESS] 距离下次重置剩余：5 天"),
		snapshotVLESS("west", "套餐到期:2030-03-31"),
		snapshotVLESS("west", "[vless]US-West"),
	}
	for i := 1; i <= 10; i++ {
		rows = append(rows, snapshotVLESS(fmt.Sprintf("node-%d", i), fmt.Sprintf("region %d", i)))
	}
	for _, custom := range []bool{false, true} {
		st := newStore()
		before := identityTestRefresh(t, reconcileSourceA, rows...)
		legacy := before.Nodes[0]
		original := Node{ID: "original", Protocol: "vless", Name: legacy.Parsed.Name, RawURL: legacy.RawURL, SubscriptionIDs: []string{subscriptionID(reconcileSourceA)}, SubscriptionManaged: true}
		if custom {
			original.Name = "operator"
		}
		st.Nodes = []Node{original}
		st.Subscriptions = []string{reconcileSourceA}
		st.DefaultNodeID = original.ID
		st.SceneNodes[SceneDev] = original.ID
		st.SpeedResults[original.ID] = SpeedResult{NodeID: original.ID, Success: true}
		changes, err := reconcileSubscriptions(st, []preparedSubscription{before})
		if err != nil {
			t.Fatal(err)
		}
		if len(st.Nodes) != 11 || len(changes.Info[subscriptionID(reconcileSourceA)]) != 3 || changes.Reselected != 0 || changes.Existing != 1 || changes.Added != 10 {
			t.Fatalf("wrong count of visible routes or notices: %+v", changes)
		}
		for i, n := range st.Nodes {
			if n.RawURL != rows[3+i] {
				t.Fatalf("lost provider order at %d", i)
			}
		}
		want := "[vless]US-West"
		if custom {
			want = "operator"
		}
		if st.Nodes[0].Name != want || st.Nodes[0].ID != original.ID || st.DefaultNodeID != original.ID || st.SceneNodes[SceneDev] != original.ID || !st.SpeedResults[original.ID].Success {
			t.Fatal("updating a provider notice changed operator metadata or identity")
		}
		saved := cloneStore(st)
		rotated := append(slices.Clone(rows[3:]), rows[:3]...)
		if _, err := reconcileSubscriptions(st, []preparedSubscription{identityTestRefresh(t, reconcileSourceA, rotated...)}); err != nil || !reflect.DeepEqual(st, saved) {
			t.Fatalf("reordered notices affected stored routes: %v", err)
		}
	}
}

func TestSubscriptionSnapshotRetainsUncertainLabelsAndUniqueRoutes(t *testing.T) {
	rows := []string{
		snapshotVLESS("edge", "低流量专线"), snapshotVLESS("edge", "流量优化"),
		snapshotVLESS("edge", "剩余流量:20 GB 快速线路"),
		snapshotVLESS("edge", "套餐到期:UNTRUSTED"),
		snapshotVLESS("isolated", "剩余流量:100 MB"),
		snapshotVLESS("other", "流量优化"),
	}
	st := newStore()
	changes, err := reconcileSubscriptions(st, []preparedSubscription{identityTestRefresh(t, reconcileSourceA, rows...)})
	if err != nil || len(st.Nodes) != len(rows) || len(changes.Info[subscriptionID(reconcileSourceA)]) != 0 {
		t.Fatalf("potentially real route filtered or unsafe message exposed: %v", err)
	}
}

func TestSubscriptionSnapshotReordersAliasesWithoutMisplacingCustomNames(t *testing.T) {
	a := snapshotVLESS("same", "A")
	b := snapshotVLESS("obsolete", "B")
	c := snapshotVLESS("same", "C")
	d := snapshotVLESS("new", "D")
	st := newStore()
	if _, err := reconcileSubscriptions(st, []preparedSubscription{identityTestRefresh(t, reconcileSourceA, a, b, c)}); err != nil {
		t.Fatal(err)
	}
	st.Nodes[0].Name = "custom A"
	st.Nodes[2].Name = "custom C"
	st.DefaultNodeID = "" // older stores may implicitly follow their first node
	st.SceneNodes[SceneTelegram] = st.Nodes[1].ID
	for _, n := range st.Nodes {
		st.SpeedResults[n.ID] = SpeedResult{NodeID: n.ID, Success: true}
	}
	old := slices.Clone(st.Nodes)
	// Equivalent encoding plus reordered aliases. The exact URL for C is
	// absent, so its provider name must be used before any rename matching.
	encodedC := strings.Replace(c, "#C", "#%43", 1)
	renamedA := strings.Replace(a, "#A", "#renamed-A", 1)
	changes, err := reconcileSubscriptions(st, []preparedSubscription{identityTestRefresh(t, reconcileSourceA, encodedC, renamedA, d)})
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Nodes) != 3 || changes.Added != 1 || changes.Removed != 1 || changes.Reselected != 1 ||
		st.Nodes[0].ID != old[2].ID || st.Nodes[0].Name != "custom C" || st.Nodes[1].ID != old[0].ID || st.Nodes[1].Name != "custom A" ||
		st.Nodes[2].RawURL != d || st.DefaultNodeID != old[0].ID || st.SceneNodes[SceneTelegram] != old[2].ID || len(st.SpeedResults) != 2 {
		t.Fatalf("wrong order, rename or binding migration: %+v", changes)
	}
	if _, ok := st.SpeedResults[old[1].ID]; ok {
		t.Fatal("withdrawn node kept speed result")
	}
}

func TestSubscriptionSnapshotRespectsSavedSourceOrderAndManualSlots(t *testing.T) {
	a, b, c, d := snapshotVLESS("a", "A"), snapshotVLESS("b", "B"), snapshotVLESS("c", "C"), snapshotVLESS("d", "D")
	alias := snapshotVLESS("a", "Other A")
	st := reconcileTestStore()
	left := identityTestRefresh(t, reconcileSourceA, a, b)
	right := identityTestRefresh(t, reconcileSourceB, b, a, c, alias)
	if _, err := reconcileSubscriptions(st, []preparedSubscription{right, left}); err != nil {
		t.Fatal(err)
	}
	if len(st.Nodes) != 4 || st.Nodes[0].RawURL != a || st.Nodes[1].RawURL != b || len(st.Nodes[0].SubscriptionIDs) != 2 || st.Nodes[3].RawURL != alias {
		t.Fatal("batch did not use saved source order or merged a named alias")
	}
	manual := reconcileTestNode(t, "manual", false)
	st.Nodes = slices.Insert(st.Nodes, 1, manual)
	before := slices.Clone(st.Nodes)
	if _, err := reconcileSubscriptions(st, []preparedSubscription{identityTestRefresh(t, reconcileSourceB, d, alias, a, b)}); err != nil {
		t.Fatal(err)
	}
	if len(st.Nodes) != 5 || !reflect.DeepEqual(before[:3], st.Nodes[:3]) || st.Nodes[3].RawURL != d || st.Nodes[4].ID != before[4].ID {
		t.Fatal("refresh of B moved A, a manual node, or lost the alias")
	}
}

func TestSubscriptionSnapshotRejectsNoticesOnlyForWholeBatch(t *testing.T) {
	a, st := subscriptionUpdateFixture(t, reconcileSourceA, reconcileSourceB)
	err := a.updateSubscriptionsWithDownloader("--all", func(source string) (preparedSubscription, error) {
		if source == reconcileSourceA {
			return identityTestRefresh(t, source, snapshotVLESS("a", "A")), nil
		}
		return identityTestRefresh(t, source, snapshotVLESS("b", "[vless]剩余流量：0 GB"), snapshotVLESS("b", "套餐到期：2030-03-31")), nil
	})
	if err == nil || !strings.Contains(err.Error(), "只有套餐提示") {
		t.Fatalf("notice-only refresh was not rejected: %v", err)
	}
	assertSubscriptionStoreUnchanged(t, a, st)
}

func TestSubscriptionSnapshotNoopDoesNotWriteOrResetFailures(t *testing.T) {
	a, _ := subscriptionUpdateFixture(t, reconcileSourceA)
	refresh := func(amount int) error {
		return a.updateSubscriptionsWithDownloader("1", func(source string) (preparedSubscription, error) {
			label := fmt.Sprintf("[vless] 剩余流量：%d GB", amount)
			return identityTestRefresh(t, source, snapshotVLESS("a", label), snapshotVLESS("a", "NEVER_ECHO")), nil
		})
	}
	if err := refresh(50); err != nil {
		t.Fatal(err)
	}
	before, err := a.loadStore()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	health := failoverState{Generation: before.Generation, LastFailure: now.Unix() - 5, Failures: 2}
	writes := 0
	original := runtimeWriteStoreCAS
	t.Cleanup(func() { runtimeWriteStoreCAS = original })
	runtimeWriteStoreCAS = func(path string, expected runtimeStoreEvidence, data []byte) error {
		writes++
		return original(path, expected, data)
	}
	for _, amount := range []int{50, 49} {
		output, err := captureMainMenuTestOutput(t, func() error { return refresh(amount) })
		if err != nil || !strings.Contains(output, fmt.Sprintf("剩余流量：%d GB", amount)) || strings.Contains(output, "NEVER_ECHO") || strings.Contains(output, subscriptionIdentityUUID) {
			t.Fatalf("wrong diagnostic or leaked a provider secret: %v", err)
		}
		assertSubscriptionStoreUnchanged(t, a, before)
	}
	got, err := a.loadStore()
	if err != nil || writes != 0 || health.forStore(got, now).Failures != 2 {
		t.Fatalf("no-op committed or disturbed consecutive failures: %d writes, %v", writes, err)
	}
	if err := os.Remove(a.cfg.StoreBackupPath()); err != nil {
		t.Fatal(err)
	}
	if err := refresh(48); err != nil {
		t.Fatal(err)
	}
	before.Generation++
	assertSubscriptionStoreUnchanged(t, a, before)
	if writes != 2 {
		t.Fatal("missing backup did not use a normal repair transaction")
	}
	if err := os.WriteFile(a.runtimeTransitionPath(), []byte("pending"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := refresh(47); err == nil || !strings.Contains(err.Error(), "recover") {
		t.Fatalf("no-op bypassed pending transaction: %v", err)
	}
	assertSubscriptionStoreUnchanged(t, a, before)
}

func TestSubscriptionSnapshotDistinctSourcesCanRenameSameConnectionIndependently(t *testing.T) {
	st := reconcileTestStore()
	snapshot := func(prefix string) []preparedSubscription {
		return []preparedSubscription{
			identityTestRefresh(t, reconcileSourceB, snapshotVLESS("edge", prefix+"-B")),
			identityTestRefresh(t, reconcileSourceA, snapshotVLESS("edge", prefix+"-A")),
		}
	}
	if _, err := reconcileSubscriptions(st, snapshot("first")); err != nil {
		t.Fatal(err)
	}
	st.Nodes[1].Name = "custom B"
	st.SceneNodes[SceneDev] = st.Nodes[1].ID
	before := cloneStore(st)
	changes, err := reconcileSubscriptions(st, snapshot("second"))
	if err != nil || changes.Added != 0 || changes.Removed != 0 || changes.Existing != 2 {
		t.Fatalf("same-source rename was ambiguous: %+v %v", changes, err)
	}
	if st.Nodes[0].ID != before.Nodes[0].ID || st.Nodes[1].ID != before.Nodes[1].ID || st.Nodes[0].Name != "second-A" || st.Nodes[1].Name != "custom B" || st.SceneNodes[SceneDev] != before.Nodes[1].ID {
		t.Fatal("source change stole a custom remark or remapped an independent alias")
	}
}

func TestSubscriptionSnapshotProviderNameCannotStealAnotherSourcesAlias(t *testing.T) {
	st := reconcileTestStore()
	a, b := snapshotVLESS("edge", "A"), snapshotVLESS("edge", "B")
	if _, err := reconcileSubscriptions(st, []preparedSubscription{
		identityTestRefresh(t, reconcileSourceA, a),
		identityTestRefresh(t, reconcileSourceB, b),
	}); err != nil {
		t.Fatal(err)
	}
	st.Nodes[0].Name, st.Nodes[1].Name = "custom A", "custom B"
	st.SceneNodes[SceneTelegram] = st.Nodes[1].ID
	before := cloneStore(st)
	// B's new provider name decodes to A. The two sources still own one
	// alias each, so the apparent name match must not swap their identities.
	changes, err := reconcileSubscriptions(st, []preparedSubscription{
		identityTestRefresh(t, reconcileSourceB, strings.Replace(a, "#A", "#%41", 1)),
		identityTestRefresh(t, reconcileSourceA, snapshotVLESS("edge", "A-updated")),
	})
	if err != nil || changes.Existing != 2 || changes.RemovedCustomNames != 0 || st.SceneNodes[SceneTelegram] != st.Nodes[1].ID {
		t.Fatalf("same-source matching changed bindings: %+v %v", changes, err)
	}
	for i, old := range before.Nodes {
		if st.Nodes[i].ID != old.ID || st.Nodes[i].Name != old.Name {
			t.Fatal("a different source inherited a custom alias")
		}
	}
}

func TestSubscriptionSnapshotRenameRequiresAtLeastOneContinuingOwner(t *testing.T) {
	for _, shared := range []bool{false, true} {
		st := reconcileTestStore()
		original := snapshotVLESS("edge", "old")
		anchor := snapshotVLESS("other", "anchor")
		b := []string{anchor}
		if shared {
			b = append(b, original)
		}
		if _, err := reconcileSubscriptions(st, []preparedSubscription{
			identityTestRefresh(t, reconcileSourceA, original),
			identityTestRefresh(t, reconcileSourceB, b...),
		}); err != nil {
			t.Fatal(err)
		}
		st.Nodes[0].Name = "custom"
		id := st.Nodes[0].ID
		renamed := snapshotVLESS("edge", "new")
		changes, err := reconcileSubscriptions(st, []preparedSubscription{
			identityTestRefresh(t, reconcileSourceA, anchor),
			identityTestRefresh(t, reconcileSourceB, renamed),
		})
		if err != nil {
			t.Fatal(err)
		}
		n := st.findNodeByURL(renamed)
		if n == nil || st.DefaultNodeID != n.ID {
			t.Fatal("lost the selected connection")
		}
		if shared {
			if n.ID != id || n.Name != "custom" || changes.RemovedCustomNames != 0 {
				t.Fatal("lost a shared record when one owner withdrew")
			}
		} else if n.ID == id || n.Name != "new" || changes.RemovedCustomNames != 1 {
			t.Fatal("unrelated source inherited a withdrawn alias")
		}
	}
}

func TestSubscriptionSnapshotCountsOnlyRemovedCustomNames(t *testing.T) {
	st := newStore()
	refresh := func(rows ...string) subscriptionChanges {
		t.Helper()
		changes, err := reconcileSubscriptions(st, []preparedSubscription{identityTestRefresh(t, reconcileSourceA, rows...)})
		if err != nil {
			t.Fatal(err)
		}
		return changes
	}
	kept := snapshotVLESS("kept", "kept")
	refresh(kept, snapshotVLESS("edge", "East"), snapshotVLESS("edge", "West"), snapshotVLESS("removed", "ordinary"))
	st.Nodes[0].Name, st.Nodes[1].Name, st.Nodes[2].Name = "custom kept", "custom East", "custom West"
	// Neither of the two renamed aliases has a unique match. Report the
	// lost remarks without arbitrarily attaching them to the new names.
	changes := refresh(kept, snapshotVLESS("edge", "North"), snapshotVLESS("edge", "South"))
	if changes.Removed != 3 || changes.RemovedCustomNames != 2 || st.Nodes[0].Name != "custom kept" ||
		st.Nodes[1].Name != "North" || st.Nodes[2].Name != "South" {
		t.Fatalf("wrong ambiguous-rename handling: %+v", changes)
	}
	output, err := captureMainMenuTestOutput(t, func() error {
		changes.printSummary(nil)
		return nil
	})
	if err != nil || !strings.Contains(output, "2 个自定义备注") || strings.Contains(output, "custom") {
		t.Fatal("summary must report a count without revealing the lost remarks")
	}
	st.Nodes[1].Name = "custom North"
	if changes := refresh(kept); changes.Removed != 2 || changes.RemovedCustomNames != 1 {
		t.Fatalf("expected one removed remark when no rows were added: %+v", changes)
	}
}
