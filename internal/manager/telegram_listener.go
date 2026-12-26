package manager

import "fmt"

func (a *App) stopTelegram() error {
	return a.withLockedStoreRoot(func(st *Store) error {
		return a.setTelegramWithStore(st, false, false)
	})
}

func (a *App) setTelegramWithStore(st *Store, listener, enabled bool) error {
	if err := a.commitStoreMutation(st, func(candidate *Store) error {
		if listener && legacyTelegramStore(st) {
			return errLegacyTelegram
		}
		if enabled && st.findNode(st.selectedNodeID(SceneTelegram)) == nil {
			return fmt.Errorf("开启 Telegram 代理前，请先添加或选择节点")
		}
		candidate.TelegramListener = listener
		candidate.SceneEnabled[SceneTelegram] = enabled
		return nil
	}, storeRuntimeSyncTelegram); err != nil {
		return err
	}
	fmt.Println("Telegram 出口：", telegramMode(st))
	if listener {
		fmt.Println("HTTP：", a.cfg.HTTPAddr(SceneTelegram))
	}
	return nil
}

func telegramMode(st *Store) string {
	switch {
	case st.SceneEnabled[SceneTelegram] && !st.TelegramListener:
		return "代理（旧版接管）"
	case st.SceneEnabled[SceneTelegram]:
		return "代理"
	case st.TelegramListener:
		return "直连"
	default:
		return "已停止"
	}
}

var errLegacyTelegram = fmt.Errorf("检测到旧版 Telegram 接管，请先执行 sudo proxyscene tg stop 恢复原配置，再设置固定入口")

func legacyTelegramStore(st *Store) bool {
	return len(st.TelegramTargets) != 0 || st.SceneEnabled[SceneTelegram] && !st.TelegramListener
}

// Released journals can retain an empty generation. Their existence alone
// does not mean that either client is still managed.
func (a *App) legacyTelegramJournal() (bool, error) {
	hermes, err := a.loadTelegramProxyJournal()
	if err != nil {
		return false, err
	}
	claw, err := a.loadOpenClawProxyJournal()
	if err != nil {
		return false, err
	}
	return len(hermes.Targets) != 0 || len(claw.Users) != 0, nil
}

func (a *App) telegramReleaseRequired(before, candidate *Store, next Config, hasJournal bool, mode storeRuntimeSyncMode) (bool, error) {
	legacy := legacyTelegramStore(before)
	if !legacy && hasJournal {
		var err error
		legacy, err = a.legacyTelegramJournal()
		if err != nil {
			return false, err
		}
	}
	if !legacy {
		if legacyTelegramStore(candidate) {
			return false, fmt.Errorf("不支持新增旧版 Telegram 接管")
		}
		return false, nil
	}
	removingLastNode := len(before.Nodes) > 0 && len(candidate.Nodes) == 0
	if !candidate.TelegramListener && !candidate.SceneEnabled[SceneTelegram] && (mode == storeRuntimeSyncTelegram || removingLastNode) {
		return true, nil
	}
	if candidate.TelegramListener || mode == storeRuntimeSyncTelegram || runtimeSceneChanged(a.cfg, next, SceneTelegram) {
		return false, errLegacyTelegram
	}
	// Boot and upgrades keep the existing proxy route until explicit cleanup.
	return false, nil
}
