package manager

import (
	"fmt"
	"slices"
)

// Bind the old source before reading the new secret. A URL change is a full
// refresh of that source, with identical validation and runtime rollback.
func (a *App) replaceSubscription(selector string) error {
	if err := requireRoot(); err != nil {
		return err
	}
	snapshot, err := a.loadStore()
	if err != nil {
		return err
	}
	index, err := singleSubscriptionIndex(snapshot, selector)
	if err != nil {
		return err
	}
	raw, err := resolveNodeSecretArg("", true, "新订阅链接: ", "新订阅链接")
	if err != nil {
		return err
	}
	next, err := parseSubscriptionURL(raw)
	if err != nil {
		return err
	}
	canonical := next.String()
	for _, saved := range snapshot.Subscriptions {
		// Stored URLs may predate normalization of the scheme.
		current, err := parseSubscriptionURL(saved)
		if err == nil && current.String() == canonical {
			return fmt.Errorf("该订阅链接已保存。如需刷新请使用 subscription update")
		}
	}
	prepared, err := a.downloadAndPrepareSubscriptionForStore(raw, snapshot)
	if err != nil {
		return err
	}
	if err := validateSubscriptionRefresh(prepared); err != nil {
		return err
	}
	return a.withSubscriptionSnapshot(snapshot, func(st *Store) error {
		staged := cloneStore(st)
		oldID, newID := subscriptionID(staged.Subscriptions[index]), subscriptionID(prepared.URL)
		staged.Subscriptions[index] = prepared.URL
		// Transfer ownership in the candidate before reconciliation so withdrawn
		// selections can be matched to the same source under its new ID.
		for i := range staged.Nodes {
			ids := staged.Nodes[i].SubscriptionIDs
			if j := slices.Index(ids, oldID); j >= 0 {
				ids[j] = newID
				slices.Sort(ids)
			}
		}
		if err := a.commitStagedSubscriptions(st, staged, []preparedSubscription{prepared}); err != nil {
			return err
		}
		fmt.Printf("已替换订阅 %s，新 ID 为 %s\n", oldID[:16], newID[:16])
		return nil
	})
}

func (a *App) removeSubscription(selector string) error {
	return a.withLockedStoreRoot(func(st *Store) error {
		index, err := singleSubscriptionIndex(st, selector)
		if err != nil {
			return err
		}
		source := subscriptionID(st.Subscriptions[index])
		converted := 0
		err = a.commitStoreMutation(st, func(candidate *Store) error {
			candidate.Subscriptions = slices.Delete(candidate.Subscriptions, index, index+1)
			for i := range candidate.Nodes {
				node := &candidate.Nodes[i]
				j := slices.Index(node.SubscriptionIDs, source)
				if j < 0 {
					continue
				}
				node.SubscriptionIDs = slices.Delete(node.SubscriptionIDs, j, j+1)
				if node.SubscriptionManaged && len(node.SubscriptionIDs) == 0 {
					node.SubscriptionManaged = false
					converted++
				}
			}
			return nil
		}, storeRuntimeSyncNone)
		if err != nil {
			return err
		}
		fmt.Printf("已取消订阅 %s，%d 个独占节点已转为手动节点。已保留所有节点、默认选择和各场景选择。\n", source[:16], converted)
		return nil
	})
}
