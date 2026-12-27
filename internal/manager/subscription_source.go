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
	return a.replaceSource(snapshot, index, raw)
}

func (a *App) replaceSource(snapshot *Store, index int, raw string) error {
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
		return a.detachSource(st, index)
	})
}

func (a *App) detachSource(st *Store, index int) error {
	source := subscriptionID(st.Subscriptions[index])
	converted := 0
	err := a.commitStoreMutation(st, func(candidate *Store) error {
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
}

func (a *App) subscriptionSourceMenu(st *Store) error {
	if len(st.Subscriptions) == 0 {
		return fmt.Errorf("暂无订阅，请先添加订阅")
	}
	choice, err := menuInput("1. 更换链接并更新  2. 取消订阅并保留节点  3. 关联旧节点  0. 返回 [0-3，q 返回]: ")
	if err != nil || choice == "0" {
		return err
	}
	if choice == "3" {
		return a.adoptSubscriptionNodesMenu()
	}
	if choice != "1" && choice != "2" {
		return fmt.Errorf("无效选项，请输入 0-3")
	}
	if err := requireRoot(); err != nil {
		return err
	}
	selector, err := menuInput("订阅序号或 ID（q 取消）: ")
	if err != nil {
		return err
	}
	index, err := singleSubscriptionIndex(st, selector)
	if err != nil {
		return err
	}
	id := subscriptionID(st.Subscriptions[index])
	if choice == "1" {
		fmt.Printf("将更换订阅 %s 并完整更新，未保留的节点将按来源撤回。\n", id[:16])
		raw, err := menuInput("新订阅链接（q 取消）: ")
		if err != nil {
			return err
		}
		return a.replaceSource(st, index, raw)
	}
	count := 0
	for _, node := range st.Nodes {
		if node.SubscriptionManaged && len(node.SubscriptionIDs) == 1 && node.SubscriptionIDs[0] == id {
			count++
		}
	}
	fmt.Printf("取消订阅 %s 后，%d 个独占节点转为手动节点，现有选择保持不变。\n", id[:16], count)
	yes, err := menuConfirm("确认取消订阅并保留节点？")
	if err != nil || !yes {
		return err
	}
	return a.withMenuNodeSnapshot(st, func(current *Store) error {
		return a.detachSource(current, index)
	})
}
