package manager

import (
	"bytes"
	"errors"
	"fmt"
)

// The selection printed by a live test must belong to the installed core.
// Verify the receipt and process before and after the requests, without
// preparing a mutation or holding store locks over the network.
func (a *App) diagnosticInvocation(st *Store) (string, error) {
	pending, err := a.hasRuntimeTransition()
	if err != nil || pending {
		return "", fmt.Errorf("运行事务未完成或状态不可读，无法确认当前出口")
	}
	disk, err := a.loadStoreRaw()
	if err != nil || disk.Generation != st.Generation || !runtimeConfigsEqual(disk.RuntimeConfig, st.RuntimeConfig) || !runtimeConfigsEqual(st.RuntimeConfig, a.cfg.runtimeConfig()) {
		return "", fmt.Errorf("节点或运行配置已变化，请按已保存的配置重新检测")
	}
	mismatch := fmt.Errorf("无法确认运行中的 Xray 已加载当前节点，请检查服务和配置。如手动重启过核心，可用 sudo proxyscene install --skip-node 重新协调")
	desired, err := a.renderXrayConfig(st)
	if err != nil {
		return "", mismatch
	}
	actual, err := readCoreFile(a.cfg.XrayConfig())
	if err != nil || !actual.Present || !bytes.Equal(actual.Content, desired) {
		return "", mismatch
	}
	service, err := coreReadService(a)
	if err != nil || service.Invocation == "" {
		return "", mismatch
	}
	identity, err := coreLookupIdentity(a.cfg.XrayServiceUser)
	if err != nil {
		return "", mismatch
	}
	digest, err := coreBinaryDigest(a.cfg.XrayBin())
	plan := runtimeCorePlan{AfterConfig: actual, AfterUnit: coreFileState{Content: a.xrayUnitContent()}, Identity: identity, BinaryDigest: digest}
	if err != nil || !a.coreLoadedMatches(&plan, service) {
		return "", mismatch
	}
	return service.Invocation, nil
}

func (a *App) diagnoseScenes(st *Store, scenes []Scene) error {
	before, err := a.diagnosticInvocation(st)
	if err != nil {
		return err
	}
	fmt.Println("已核对 Xray 加载记录与节点配置。")
	dnsErr := a.checkSystemDNS(st, scenes)
	liveErr := a.checkLiveScenes(st, scenes)
	after, err := a.diagnosticInvocation(st)
	if err != nil || before != after {
		return fmt.Errorf("检测期间节点、配置或核心进程发生变化，本次结果无效，请重新检测")
	}
	if err := errors.Join(dnsErr, liveErr); err != nil {
		return err
	}
	fmt.Println("所列检测项目全部通过。")
	return nil
}

// A diagnostic scope names HTTP listeners. "default" is a selection policy,
// not a listener, and must not silently fall back to the global proxy.
func diagnosticScope(args []string) (string, error) {
	if len(args) == 0 {
		return "global", nil
	}
	if len(args) == 1 {
		switch scope := normalizeScope(args[0]); scope {
		case "global", "dev", "telegram", "all":
			return scope, nil
		}
	}
	return "", fmt.Errorf("用法：proxyscene test [global|dev|telegram|all]")
}

func diagnosticScenes(st *Store, scope string) ([]Scene, error) {
	var scenes []Scene
	for _, scene := range []Scene{SceneGlobal, SceneDev, SceneTelegram} {
		if scope != "all" && scope != string(scene) {
			continue
		}
		if !st.SceneEnabled[scene] {
			mode := "已关闭"
			if scene == SceneTelegram {
				mode = telegramMode(st)
			}
			if scope != "all" {
				return nil, fmt.Errorf("%s%s，未检测代理入口", menuSceneName(scene), mode)
			}
			fmt.Printf("%s%s，跳过代理检测。\n", menuSceneName(scene), mode)
			continue
		}
		if st.selectedNodeID(scene) == "" {
			return nil, fmt.Errorf("%s没有可用节点，请先添加或选择节点", menuSceneName(scene))
		}
		scenes = append(scenes, scene)
	}
	if len(scenes) == 0 {
		return nil, fmt.Errorf("没有已开启的代理场景可检测")
	}
	return scenes, nil
}

func (a *App) testProxy(args []string) error {
	scope, err := diagnosticScope(args)
	if err != nil {
		return err
	}
	// Load the installed ports without mutating the interactive session's
	// explicit settings for future edits.
	live := NewApp(a.cfg)
	st, err := live.loadStoreForBoot()
	if err != nil {
		return err
	}
	scenes, err := diagnosticScenes(st, scope)
	if err != nil {
		return err
	}
	return live.diagnoseScenes(st, scenes)
}

func (a *App) testProxyMenu() error {
	choice, err := menuInput("检测 HTTP 入口  1. 全局  2. 开发  3. Telegram  4. 全部已启用  0. 返回 [0-4，回车测全部，q 返回]: ")
	if err != nil || choice == "0" {
		return err
	}
	switch choice {
	case "1":
		return a.testProxy([]string{"global"})
	case "2":
		return a.testProxy([]string{"dev"})
	case "3":
		return a.testProxy([]string{"telegram"})
	case "4", "":
		return a.testProxy([]string{"all"})
	default:
		return fmt.Errorf("无效选项，请输入 0-4")
	}
}
