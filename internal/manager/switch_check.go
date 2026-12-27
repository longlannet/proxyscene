package manager

import "fmt"

// Keep only the identities used for comparison. A change to a pin, label or
// speed result alone must not trigger an outbound request.
type nodeRoute struct{ id, rawURL string }

func nodeRoutes(st *Store) map[Scene]nodeRoute {
	routes := make(map[Scene]nodeRoute, 3)
	for _, scene := range []Scene{SceneGlobal, SceneDev, SceneTelegram} {
		if n := st.findNode(st.selectedNodeID(scene)); n != nil {
			routes[scene] = nodeRoute{n.ID, n.RawURL}
		}
	}
	return routes
}

// Only the committed Store may be checked, and only after releasing the
// installation, host and state locks. The timer has its own ownership checks.
func (a *App) withNodeChange(apply func(*Store) error) error {
	var before map[Scene]nodeRoute
	var after *Store
	err := a.withLockedStoreRoot(func(st *Store) error {
		before, after = nodeRoutes(st), st
		return apply(st)
	})
	if err == nil {
		a.checkSwitchedScenes(before, after)
	}
	return err
}

var diagnoseNodeSwitch = (*App).diagnoseScenes

func (a *App) checkSwitchedScenes(before map[Scene]nodeRoute, st *Store) {
	after := nodeRoutes(st)
	var scenes []Scene
	changed := false
	for _, scene := range []Scene{SceneGlobal, SceneDev, SceneTelegram} {
		if after[scene].id == "" || before[scene] == after[scene] || (before[scene].id != "" && subscriptionNodeIdentity(before[scene].rawURL) == subscriptionNodeIdentity(after[scene].rawURL)) {
			continue
		}
		changed = true
		if st.SceneEnabled[scene] {
			scenes = append(scenes, scene)
		}
	}
	if len(scenes) == 0 {
		if changed {
			fmt.Println("已保存节点选择。受影响的场景未开启代理，未实测出网。")
		}
		return
	}
	// An inherited lock remains owned by the installer after the callback.
	if inherited, err := installerLockHandoffRequested(); inherited || err != nil {
		fmt.Println("已保存节点选择。安装器仍持有锁，跳过出网检测。")
		return
	}
	fmt.Println("节点切换已提交，正在通过已切换的代理入口检测出网。")
	if err := diagnoseNodeSwitch(a, st, scenes); err != nil {
		fmt.Printf("警告：%v。本次切换未自动回退。\n", err)
	}
}
