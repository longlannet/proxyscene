package manager

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"
)

// Called under the Store lock. Skip a transaction only for a completely
// unchanged snapshot with two intact copies. Otherwise let the usual commit
// path repair missing backups, reject drift or require recovery.
func (a *App) subscriptionSnapshotCurrent(st, candidate *Store) (bool, error) {
	if !reflect.DeepEqual(st, candidate) {
		return false, nil
	}
	pending, err := a.hasRuntimeTransition()
	if err != nil || pending {
		return false, err
	}
	data, err := encodedRuntimeStore(st)
	if err != nil {
		return false, err
	}
	want := runtimeStoreEvidence{true, contentDigest(data)}
	for _, path := range []string{a.cfg.StorePath(), a.cfg.StoreBackupPath()} {
		got, err := storeEvidence(path)
		if err != nil || got != want {
			return false, err
		}
	}
	return true, nil
}

type subscriptionChanges struct {
	Added, Existing, Removed, Invalid, Unmanaged, Reselected int
	RemovedCustomNames                                       int
	Info                                                     map[string][]string
}

type subscriptionRow struct {
	preparedNode
	sources []string
}

// A row is addressed by its full link, including the provider's remark.
// Different rows may still use the same outbound connection.
type subscriptionBatch struct {
	subscriptions []string
	order         map[string][]string // source ID -> raw links in display order
	rows          map[string]*subscriptionRow
	refreshing    map[string]bool
}

func prepareSubscriptionBatch(st *Store, prepared []preparedSubscription, changes *subscriptionChanges) (subscriptionBatch, error) {
	b := subscriptionBatch{
		subscriptions: slices.Clone(st.Subscriptions),
		order:         make(map[string][]string),
		rows:          make(map[string]*subscriptionRow),
		refreshing:    make(map[string]bool, len(prepared)),
	}
	changes.Info = make(map[string][]string)
	for _, sub := range prepared {
		if len(sub.Nodes) == 0 {
			return b, fmt.Errorf("订阅中没有可导入节点")
		}
		if slices.Contains(st.Subscriptions, sub.URL) {
			if err := validateSubscriptionRefresh(sub); err != nil {
				return b, err
			}
		} else {
			if len(b.subscriptions) >= maxSubscriptions {
				return b, fmt.Errorf("订阅记录数已达到上限 %d", maxSubscriptions)
			}
			b.subscriptions = append(b.subscriptions, sub.URL)
		}
		id := subscriptionID(sub.URL)
		if b.refreshing[id] {
			return b, fmt.Errorf("本次更新含重复订阅")
		}
		nodes, info, err := subscriptionRows(sub)
		if err != nil {
			return b, err
		}
		b.refreshing[id] = true
		changes.Info[id] = info
		changes.Invalid += sub.Invalid
		for _, n := range nodes {
			row := b.rows[n.RawURL]
			if row == nil {
				row = &subscriptionRow{preparedNode: n}
				b.rows[n.RawURL] = row
			}
			if !slices.Contains(row.sources, id) {
				row.sources = append(row.sources, id)
				b.order[id] = append(b.order[id], n.RawURL)
			}
		}
	}
	return b, nil
}

// Match only withdrawn managed rows. Exact links have already been reserved.
// Never transfer a user remark or one ID to multiple newly supplied aliases.
type subscriptionMatch struct{ connection, name, sources string }

func uniqueSubscriptionMatches(keys map[string]subscriptionMatch, byName, bySource bool) map[subscriptionMatch]string {
	byKey := make(map[subscriptionMatch]string, len(keys))
	for raw, key := range keys {
		if !byName {
			key.name = ""
		}
		if !bySource {
			key.sources = ""
		}
		if _, found := byKey[key]; found {
			raw = "" // ambiguous
		}
		byKey[key] = raw
	}
	return byKey
}

func subscriptionMatchKey(row preparedNode, ids []string) subscriptionMatch {
	sources := slices.Clone(ids)
	slices.Sort(sources)
	return subscriptionMatch{preparedConnectionIdentity(row), subscriptionNodeName(row), strings.Join(sources, ",")}
}

func matchSubscriptionRenames(stale map[string]Node, incoming map[string]*subscriptionRow) map[string]Node {
	oldKeys := make(map[string]subscriptionMatch, len(stale))
	newKeys := make(map[string]subscriptionMatch, len(incoming))
	for raw, node := range stale {
		if old, err := prepareNode(raw); err == nil {
			oldKeys[raw] = subscriptionMatchKey(old, node.SubscriptionIDs)
		}
	}
	for raw, row := range incoming {
		newKeys[raw] = subscriptionMatchKey(row.preparedNode, row.sources)
	}
	renamed := make(map[string]Node)
	// A shared row may gain or lose owners. Even a unique alias must retain
	// at least one owner to inherit a withdrawn row's ID and custom name.
	for _, match := range []struct{ name, source bool }{{true, true}, {true, false}, {false, true}, {false, false}} {
		if len(oldKeys) == 0 || len(newKeys) == 0 {
			break
		}
		old := uniqueSubscriptionMatches(oldKeys, match.name, match.source)
		for key, raw := range uniqueSubscriptionMatches(newKeys, match.name, match.source) {
			prior := old[key]
			if prior == "" || raw == "" {
				continue
			}
			n := stale[prior]
			if !match.source && !slices.ContainsFunc(n.SubscriptionIDs, func(id string) bool {
				return slices.Contains(incoming[raw].sources, id)
			}) {
				continue
			}
			if n.Name == oldKeys[prior].name {
				n.Name = newKeys[raw].name
			}
			n.RawURL = raw
			n.UpdatedAt = time.Now()
			renamed[raw] = n
			delete(stale, prior)
			delete(oldKeys, prior)
			delete(newKeys, raw)
		}
	}
	return renamed
}

// Memberships of sources outside this batch must survive untouched. Exact
// matches reuse their original owner, including manually retained records.
func (b subscriptionBatch) reconcileRows(st *Store, changes *subscriptionChanges) (map[string]Node, map[string]Node) {
	kept := make(map[string]Node)
	stale := make(map[string]Node)
	ids := make(map[string]bool, len(st.Nodes))
	for _, node := range st.Nodes {
		ids[node.ID] = true
		var memberships []string
		for _, id := range node.SubscriptionIDs {
			if !b.refreshing[id] {
				memberships = append(memberships, id)
				b.order[id] = append(b.order[id], node.RawURL)
			}
		}
		if row := b.rows[node.RawURL]; row != nil {
			memberships = append(memberships, row.sources...)
			changes.Existing++
			delete(b.rows, node.RawURL)
		}
		if node.SubscriptionManaged && len(memberships) == 0 {
			stale[node.RawURL] = node
			continue
		}
		if !node.SubscriptionManaged {
			changes.Unmanaged++
		}
		slices.Sort(memberships)
		if !slices.Equal(node.SubscriptionIDs, memberships) {
			node.SubscriptionIDs = memberships
		}
		kept[node.RawURL] = node
	}
	var renamed map[string]Node
	if len(b.rows) > 0 && len(stale) > 0 {
		renamed = matchSubscriptionRenames(stale, b.rows)
	}
	now := time.Now()
	for raw, row := range b.rows {
		n, found := renamed[raw]
		if found {
			changes.Existing++
		} else {
			id := newNodeID()
			for ids[id] {
				id = newNodeID()
			}
			ids[id] = true
			n = Node{ID: id, Name: subscriptionNodeName(row.preparedNode), Protocol: row.Parsed.Protocol, RawURL: raw,
				CreatedAt: now, UpdatedAt: now, SubscriptionManaged: true}
			changes.Added++
		}
		slices.Sort(row.sources)
		n.SubscriptionIDs = row.sources
		kept[raw] = n
	}
	changes.Removed = len(stale)
	for raw, n := range stale {
		if old, err := prepareStoredNode(raw); err == nil && n.Name != "" && n.Name != subscriptionNodeName(old) {
			changes.RemovedCustomNames++
		}
	}
	return kept, stale
}

// The Store has one list. A shared link appears at its first occurrence in
// saved source order. Keep manual records in their old slots where possible.
func (b subscriptionBatch) orderedNodes(st *Store, kept map[string]Node) []Node {
	managed := make([]Node, 0, len(kept))
	seen := make(map[string]bool, len(kept))
	for _, source := range b.subscriptions {
		for _, raw := range b.order[subscriptionID(source)] {
			if !seen[raw] && kept[raw].SubscriptionManaged {
				managed = append(managed, kept[raw])
				seen[raw] = true
			}
		}
	}
	nodes := make([]Node, 0, len(kept))
	for _, n := range st.Nodes {
		if !n.SubscriptionManaged {
			nodes = append(nodes, kept[n.RawURL])
		} else if len(managed) != 0 {
			nodes = append(nodes, managed[0])
			managed = managed[1:]
		}
	}
	return append(nodes, managed...)
}

func (b subscriptionBatch) migrateSelections(st *Store, nodes []Node, kept, stale map[string]Node) int {
	defaultID := st.DefaultNodeID
	if defaultID == "" {
		defaultID = st.firstNodeID()
	}
	selected := map[string]bool{defaultID: true}
	for _, id := range st.SceneNodes {
		selected[id] = true
	}
	replacements := make(map[string]string)
	var byConnection map[string]string
	for _, n := range stale {
		delete(st.SpeedResults, n.ID)
		if !selected[n.ID] {
			continue
		}
		if byConnection == nil {
			byConnection = make(map[string]string, len(nodes))
			for _, survivor := range nodes {
				key := subscriptionNodeIdentity(survivor.RawURL)
				if byConnection[key] == "" {
					byConnection[key] = survivor.ID
				}
			}
		}
		if id := byConnection[subscriptionNodeIdentity(n.RawURL)]; id != "" {
			replacements[n.ID] = id
			continue
		}
		// Prefer the original source, then the first refreshed source for a
		// previously retained node which no longer has its ownership metadata.
		for _, sub := range b.subscriptions {
			source := subscriptionID(sub)
			if !b.refreshing[source] {
				continue
			}
			first := kept[b.order[source][0]].ID
			if slices.Contains(n.SubscriptionIDs, source) {
				replacements[n.ID] = first
				break
			}
			if replacements[n.ID] == "" {
				replacements[n.ID] = first
			}
		}
	}
	if next := replacements[defaultID]; next != "" {
		st.DefaultNodeID = next
	} else if st.DefaultNodeID == "" && len(nodes) > 0 && nodes[0].ID != defaultID {
		st.DefaultNodeID = firstNonEmpty(defaultID, nodes[0].ID)
	}
	for scene, id := range st.SceneNodes {
		if next := replacements[id]; next != "" {
			st.SceneNodes[scene] = next
		}
	}
	return len(replacements)
}

// Validate the whole candidate before changing any selections or speed data.
func reconcileSubscriptions(st *Store, prepared []preparedSubscription) (subscriptionChanges, error) {
	var changes subscriptionChanges
	b, err := prepareSubscriptionBatch(st, prepared, &changes)
	if err != nil {
		return subscriptionChanges{}, err
	}
	kept, stale := b.reconcileRows(st, &changes)
	if len(kept) > maxTotalNodes {
		return subscriptionChanges{}, fmt.Errorf("更新后节点总数超过上限 %d，本次更新未提交", maxTotalNodes)
	}
	nodes := b.orderedNodes(st, kept)
	if len(nodes) != len(kept) || len(nodes) == 0 {
		return subscriptionChanges{}, fmt.Errorf("无法生成完整订阅列表，本次更新未提交")
	}
	changes.Reselected = b.migrateSelections(st, nodes, kept, stale)
	st.Nodes = nodes
	st.Subscriptions = b.subscriptions
	return changes, nil
}
