package manager

import (
	"errors"
	"fmt"
	"os"
	"strings"
)

type App struct {
	userFiles          *runtimeUserFiles
	cfg                Config
	runtimeStoreCommit *runtimeTransitionRecord
}

type installStoreCommit func(*Store, func(*Store) error, storeRuntimeSyncMode) error

func NewApp(cfg Config) *App { return &App{cfg: cfg} }

func (a *App) Run(args []string) (err error) {
	defer func() {
		if err == errMenuClosed || err == errMenuCancelled {
			err = nil
		}
	}()
	// Reject unexpected flags before even looking at the installation. In
	// particular "uninstall --help" must never start the uninstall transaction.
	if len(args) == 2 && (args[1] == "--help" || args[1] == "-h") {
		a.help()
		return nil
	}
	if len(args) > 1 {
		switch args[0] {
		case "status", "recover", "boot-restore", "uninstall", "version", "--version", "-v", "help", "-h", "--help":
			return fmt.Errorf("用法：proxyscene %s（不接受其他参数）", args[0])
		}
	}
	if err := a.cfg.ValidateLocators(); err != nil {
		return err
	}
	if len(args) == 0 {
		return a.menu()
	}
	switch args[0] {
	case "install", "setup", "init":
		raw, promptNode, err := parseInstallArgs(args[1:])
		if err != nil {
			return err
		}
		return a.install(raw, promptNode)
	case "status":
		return a.status()
	case "global", "dev", "tg", "telegram":
		return a.sceneCommand(args)
	case "node", "nodes":
		return a.nodeCommand(args[1:])
	case "subscription":
		return a.subscriptionCommand(args[1:])
	case "update":
		return a.updateCommand(args[1:])
	case "dns":
		return a.dnsCommand(args[1:])
	case "test":
		return a.testProxy(args[1:])
	case "failover":
		return a.failoverCommand(args[1:])
	case "boot-restore":
		return a.bootRestore()
	case "recover":
		return a.recoverRuntimeCommand()
	case "uninstall":
		return a.uninstall()
	case "help", "-h", "--help":
		a.help()
		return nil
	case "version", "--version", "-v":
		fmt.Printf("proxyscene %s\n", VersionString())
		return nil
	default:
		return fmt.Errorf("未知命令：%s", args[0])
	}
}

func (a *App) help() {
	fmt.Println("用法：")
	fmt.Println("  proxyscene install                  初始化/修复管理服务，并交互录入节点")
	fmt.Println("  proxyscene install --skip-node      初始化/修复管理服务，不交互录入节点")
	fmt.Println("  proxyscene                         打开交互菜单")
	fmt.Println("  proxyscene global|dev|tg           切换场景开关（tg 在代理和直连之间切换）")
	fmt.Println("  proxyscene global on|off           显式开启/关闭全局代理")
	fmt.Println("  proxyscene tg on|off|stop          代理 / 直连（保留入口）/ 停止监听并清理旧接管")
	fmt.Println("  proxyscene tg status               查看 Telegram 模式与入口地址")
	fmt.Println("  proxyscene node                    打开节点管理菜单")
	fmt.Println("  proxyscene node list               查看节点")
	fmt.Println("  proxyscene node add --stdin [--set-default] [备注]  添加节点，首个节点自动设为默认")
	fmt.Println("  proxyscene node import --stdin      从标准输入读取订阅链接")
	fmt.Println("  proxyscene subscription             打开订阅管理菜单")
	fmt.Println("  proxyscene subscription list        查看订阅列表（隐藏链接凭据）")
	fmt.Println("  proxyscene subscription update <序号或ID>  更新单个订阅")
	fmt.Println("  proxyscene subscription update --all      更新全部订阅")
	fmt.Println("  proxyscene subscription replace <序号或ID> --stdin  从标准输入更换订阅链接并更新")
	fmt.Println("  proxyscene subscription remove <序号或ID>  取消订阅并保留节点")
	fmt.Println("  proxyscene subscription adopt <序号或ID> <节点ID...>  关联旧节点到订阅")
	fmt.Println("  proxyscene node rename '节点ID' [--] '新备注'")
	fmt.Println("  proxyscene node remove '节点ID'      删除节点（别名：delete）")
	fmt.Println("  proxyscene node remove --all         删除全部节点并关闭依赖节点的代理（保留订阅和已选的 TG 直连）")
	fmt.Println("  proxyscene node test [范围]         默认按已启用且跟随默认节点的场景测速，没有跟随者时测 Google")
	fmt.Println("  proxyscene node follow global|dev|telegram|all   恢复跟随默认节点")
	fmt.Println("  proxyscene failover on|off|status|check   默认节点故障切换，默认关闭，check 立即执行一轮")
	fmt.Println("  proxyscene node auto [范围]         按代理请求延迟自动选用可用节点；范围可为 默认(default)/全局(global)/开发(dev)/电报(telegram)/全部(all)")
	fmt.Println("  proxyscene node use '节点ID' [范围] 使用指定节点；范围可为 默认(default)/全局(global)/开发(dev)/电报(telegram)/全部(all)")
	fmt.Println("  use 和 auto 的 all 会清除所有单独绑定，default 保留单独绑定")
	fmt.Println("  proxyscene dns on|off|status       节点独立解析（直连 Google 和 Cloudflare，默认关闭）")
	fmt.Println("  proxyscene test [global|dev|telegram|all]  核对 DNS 和实际 HTTP 入口，省略时只测全局")
	fmt.Println("  proxyscene status                  查看状态")
	fmt.Println("  proxyscene update --check           检查程序新版本和更新说明")
	fmt.Println("  proxyscene update [--yes] [--source github|mirror]  升级程序")
	fmt.Println("  proxyscene recover                 续跑未完成事务的固定恢复计划")
	fmt.Println("  proxyscene version                 查看版本")
	fmt.Println("  proxyscene uninstall               卸载 systemd 服务（保留数据目录）")
}

func (a *App) menu() error {
	for {
		st, stateErr := a.loadStore()
		fmt.Printf("\n========== proxyscene %s ==========\n", sanitizeDisplayText(VersionString(), 200))
		if stateErr != nil {
			fmt.Println("状态读取失败：", stateErr)
		} else {
			printMenuSceneSummary(st)
		}
		fmt.Println()
		for i, scene := range []Scene{SceneGlobal, SceneDev} {
			action := "开启"
			if stateErr != nil {
				action = "状态未知，无法操作："
			} else if st.SceneEnabled[scene] {
				action = "关闭"
			}
			fmt.Printf("%d. %s%s\n", i+1, action, menuSceneName(scene))
		}
		fmt.Println("3. Telegram 出口（代理 / 直连 / 停止）\n\n4. 节点管理\n5. 订阅管理\n6. 状态与连接检测\n7. 程序更新\n8. 安装与维护\n0. 退出")
		choice, err := menuInput("请输入选项 [0-8，q 退出]: ")
		if errors.Is(err, errMenuCancelled) || (err == nil && (choice == "0" || choice == "9")) {
			return nil
		}
		if err != nil {
			return err
		}
		switch choice {
		case "1", "2":
			if stateErr != nil {
				err = fmt.Errorf("无法读取当前状态，请先检查状态读取错误")
			} else {
				scene := []Scene{SceneGlobal, SceneDev}[int(choice[0]-'1')]
				// Execute the action displayed above, even if another process has
				// changed the switch since this menu was rendered.
				err = a.setScene(scene, !st.SceneEnabled[scene])
			}
		case "3":
			err = a.telegramMenu()
		case "4":
			err = a.nodeMenu()
		case "5":
			err = a.subscriptionMenu()
		case "6":
			err = a.statusMenu()
		case "7":
			attempted, updateErr := a.updateMenu()
			if attempted {
				return updateErr
			}
			err = updateErr
		case "8":
			err = a.maintenanceMenu()
		default:
			fmt.Println("无效选项，请输入 0-8")
		}
		if err := reportMenuAction(err); err != nil {
			return err
		}
	}
}

func parseInstallArgs(args []string) (raw string, promptNode bool, err error) {
	promptNode = true
	for _, arg := range args {
		switch arg {
		case "--skip-node", "--no-node":
			if !promptNode {
				return "", false, fmt.Errorf("初始化选项重复，请只指定一次 --skip-node")
			}
			promptNode = false
		default:
			if strings.HasPrefix(arg, "-") {
				return "", false, fmt.Errorf("未知选项：%s（可用：--skip-node）", arg)
			}
			return "", false, fmt.Errorf("初始化命令不接受节点链接位置参数（避免凭据出现在进程 argv）；请交互录入，或使用 proxyscene node add --stdin")
		}
	}
	return raw, promptNode, nil
}

func (a *App) install(raw string, promptNode bool) error {
	if err := requireRoot(); err != nil {
		return err
	}
	if raw == "" && promptNode {
		var err error
		raw, err = menuInput("请输入节点链接（VLESS / VMess / Trojan / Shadowsocks / Hysteria2，留空跳过，q 取消初始化）: ")
		if err != nil {
			return err
		}
	}
	return a.installPrepared(raw)
}

func (a *App) installPrepared(raw string) error {
	installerHandoff, err := installerLockHandoffRequested()
	if err != nil {
		return err
	}
	return a.withInstallLock(func() error {
		if err := a.ensureCoreDirs(); err != nil {
			return err
		}
		return a.withHostAndStoreLocksAfterInstallLock(func() error {
			if err := a.requireSettledRuntime(); err != nil {
				return err
			}
			if installerHandoff {
				if err := a.validateInstallationOwnership(); err != nil {
					return err
				}
			} else if err := a.ensureInstallationOwnership(); err != nil {
				return err
			}
			st, err := a.loadStore()
			if err != nil {
				return err
			}
			if err := a.preflightInstallation(st, raw); err != nil {
				return err
			}
			if err := a.preflightRestoreService(); err != nil {
				return err
			}
			if err := a.installWithStore(st, raw, a.ensureXrayInstalled, a.installXrayService, a.installRestoreService, a.commitStoreMutation); err != nil {
				return err
			}
			fmt.Println("管理服务初始化/修复完成")
			return nil
		})
	})
}

func (a *App) installWithStore(st *Store, raw string, ensureXray, installMainUnit, installRestoreUnit func() error, commit installStoreCommit) error {
	if err := ensureXray(); err != nil {
		return err
	}
	// The caller has completed the read-only installation preflight. Only a
	// fresh installation may bootstrap its account and main unit. Existing core
	// units and permissions must be captured before the runtime transaction writes.
	if st.RuntimeConfig == nil {
		if err := installMainUnit(); err != nil {
			return err
		}
	}
	mode := storeRuntimeSyncXray
	if needsXray(st) || a.runtimeConfigDiffers(st) {
		mode = storeRuntimeSyncAll
	}
	if err := commit(st, func(candidate *Store) error {
		if strings.TrimSpace(raw) == "" {
			return nil
		}
		_, err := a.addNode(candidate, raw, "", "default")
		return err
	}, mode); err != nil {
		return err
	}
	// Boot activation follows the committed runtime state. This final install
	// step is outside the runtime transaction and has an explicit partial result.
	if err := installRestoreUnit(); err != nil {
		return fmt.Errorf("运行配置已提交，但开机恢复服务安装失败；修复后执行 proxyscene install --skip-node 重试：%w", err)
	}
	return nil
}

func (a *App) sceneCommand(args []string) error {
	scene := Scene(args[0])
	if scene == "tg" {
		scene = SceneTelegram
	}
	if len(args) > 2 {
		return fmt.Errorf("场景命令只接受一个操作")
	}
	if len(args) == 1 || args[1] == "toggle" {
		return a.toggleScene(scene)
	}
	switch args[1] {
	case "on", "enable", "start":
		return a.setScene(scene, true)
	case "status":
		if scene == SceneTelegram {
			return a.telegramStatus()
		}
		return fmt.Errorf("请使用 proxyscene status 查看场景状态")
	case "disable", "stop":
		if scene == SceneTelegram {
			return a.stopTelegram()
		}
		fallthrough
	case "off":
		return a.setScene(scene, false)
	default:
		return fmt.Errorf("未知场景参数：%s", args[1])
	}
}

func (a *App) printSceneStatus(st *Store) {
	if st == nil {
		st = newStore()
	}
	fmt.Printf("全局代理：%s\n", onOff(st.SceneEnabled[SceneGlobal]))
	fmt.Printf("开发代理：%s\n", onOff(st.SceneEnabled[SceneDev]))
	a.printTelegramStatus(st)
}

func onOff(v bool) string {
	if v {
		return "已开启"
	}
	return "已关闭"
}

func (a *App) status() error {
	pending, err := a.hasRuntimeTransition()
	if err != nil {
		return err
	}
	if pending {
		fmt.Println("警告：运行事务尚未完成，下方为磁盘状态，可能与实际运行情况不同。请执行 proxyscene recover")
	}
	st, err := a.loadStore()
	if err != nil {
		return err
	}
	a.printSceneStatus(st)
	a.printDNSStatus(st)
	fmt.Printf("核心目录：%s\n", a.cfg.CoreDir)
	fmt.Printf("Xray：%s\n", a.cfg.XrayBin())
	fmt.Printf("配置：%s\n", a.cfg.XrayConfig())
	fmt.Println("节点：")
	for _, n := range st.Nodes {
		fmt.Printf("  %s [%s] %s\n", n.ID, n.Protocol, n.Name)
	}
	return nil
}

func (a *App) bootRestore() error {
	if err := requireRoot(); err != nil {
		return err
	}
	return a.withStoreLock(func() error {
		if recovered, err := a.recoverRuntimeTransition(); err != nil {
			return err
		} else if recovered {
			fmt.Println("已恢复未完成事务；本次启动不再重新协调其他场景")
			return nil
		}
		st, err := a.loadStoreForBoot()
		if err != nil {
			return err
		}
		return a.bootRestoreWithStore(st, a.commitStoreMutation)
	})
}

func (a *App) bootRestoreWithStore(st *Store, commit installStoreCommit) error {
	if err := commit(st, func(*Store) error { return nil }, storeRuntimeSyncAll); err != nil {
		return fmt.Errorf("恢复场景未完全成功：%w", err)
	}
	return nil
}

func (a *App) uninstall() error {
	if err := requireRoot(); err != nil {
		return err
	}
	return a.withStoreLock(func() error {
		// 卸载必须按最后一次已提交的运行配置清理所有权；忽略本次进程中可能污染
		// 端口、用户或 Telegram 目标的 runtime 环境变量，仅保留 locator 环境。
		st, err := a.loadStoreForBoot()
		if err != nil {
			return err
		}
		return a.uninstallWithStore(st)
	})
}

// uninstallWithStore 在调用方持有 Store 锁期间完成整个卸载事务，避免各场景分别
// 加锁留下可被并发开启命令插入的窗口。
func (a *App) uninstallWithStore(st *Store) error {
	if err := a.disableFailover(); err != nil {
		return fmt.Errorf("清理故障切换计时器失败：%w", err)
	}
	if err := disableScenesForUninstall(st, func(st *Store, scene Scene, enabled bool) error {
		if scene == SceneTelegram {
			return a.setTelegramWithStore(st, false, false)
		}
		return a.setSceneWithStore(st, scene, enabled)
	}); err != nil {
		fmt.Println("警告：", err)
		return fmt.Errorf("场景清理失败，已保留 systemd unit 和核心服务：%w", err)
	}
	if err := removeSystemdUnitsForUninstall(a.cfg, disableAndRemoveSystemdUnit, func() error {
		return runQuietLabel("重新加载 systemd 配置", "systemctl", "daemon-reload")
	}); err != nil {
		fmt.Println("警告：", err)
		return fmt.Errorf("卸载 systemd unit 未完全成功：%w", err)
	}
	if err := a.releaseHostOwnership(); err != nil {
		return fmt.Errorf("卸载已清理共享资源，但释放主机 ownership 失败：%w", err)
	}
	fmt.Println("已卸载 systemd 服务，数据目录保留：", a.cfg.CoreDir)
	return nil
}

type uninstallSceneSetter func(*Store, Scene, bool) error

func disableScenesForUninstall(st *Store, setScene uninstallSceneSetter) error {
	for _, scene := range []Scene{SceneTelegram, SceneDev, SceneGlobal} {
		if err := setScene(st, scene, false); err != nil {
			return fmt.Errorf("关闭%s失败：%w", sceneName(scene), err)
		}
	}
	return nil
}

type systemdUnitRemover func(service, unitPath, label string) error

func removeSystemdUnitsForUninstall(cfg Config, remove systemdUnitRemover, reload func() error) error {
	// 先拆开机恢复 unit：只要它仍启用，下一次启动就可能重新创建并启动 Xray 主 unit。
	if err := remove(
		cfg.RestoreService,
		"/etc/systemd/system/"+cfg.RestoreService,
		"开机恢复服务",
	); err != nil {
		return err
	}
	mainErr := remove(
		cfg.SystemdService,
		"/etc/systemd/system/"+cfg.SystemdService,
		"Xray 主服务",
	)
	// restore unit 已经从磁盘删除，即使主 unit 拆除失败也要刷新 systemd 的缓存。
	return errors.Join(mainErr, reload())
}

func disableAndRemoveSystemdUnit(service, unitPath, label string) error {
	if err := safeProxysceneServiceName(service); err != nil {
		return err
	}
	_, statErr := os.Lstat(unitPath)
	if errors.Is(statErr, os.ErrNotExist) {
		loadState, activeState, err := querySystemdUnitState(service, label)
		if err != nil {
			return err
		}
		if loadState != "not-found" || (activeState != "inactive" && activeState != "failed") {
			// 上一次卸载可能已 unlink unit、却在 outer daemon-reload 前崩溃。此时
			// systemd 仍持有 loaded 缓存；主动停止/禁用并 reload 后再验证，保证重试可收敛。
			if err := systemctlRun("停止并禁用残留"+label, "disable", "--now", "--", service); err != nil {
				return fmt.Errorf("%s unit 文件已缺失且仍被 systemd 跟踪，清理失败：%w", label, err)
			}
			if err := systemctlRun("重新加载 systemd 配置", "daemon-reload"); err != nil {
				return err
			}
			loadState, activeState, err = querySystemdUnitState(service, label)
			if err != nil {
				return err
			}
			if loadState != "not-found" || (activeState != "inactive" && activeState != "failed") {
				return fmt.Errorf("清理%s残留后 systemd LoadState=%q ActiveState=%q", label, loadState, activeState)
			}
		}
		return nil
	}
	if statErr != nil {
		return fmt.Errorf("检查%s unit 失败：%w", label, statErr)
	}
	if err := validateManagedUnitForRemoval(unitPath); err != nil {
		return err
	}
	if err := systemctlRun("停止并禁用"+label, "disable", "--now", "--", service); err != nil {
		return fmt.Errorf("%w；为避免遗留已加载但磁盘不可追踪的配置，已保留 unit 文件 %s", err, unitPath)
	}
	if err := removeIfExists(unitPath); err != nil {
		return fmt.Errorf("删除%s unit 失败：%w", label, err)
	}
	return nil
}

func querySystemdUnitState(service, label string) (string, string, error) {
	state, err := systemctlOutput("确认"+label+"未加载", "show", "--property=LoadState", "--property=ActiveState", "--", service)
	if err != nil {
		return "", "", fmt.Errorf("%s unit 文件已缺失，但无法确认 systemd 加载状态：%w", label, err)
	}
	loadState, activeState, err := parseSystemdUnitState(state)
	if err != nil {
		return "", "", fmt.Errorf("%s unit 文件已缺失，但 systemd 状态无法确认：%w", label, err)
	}
	return loadState, activeState, nil
}

func parseSystemdUnitState(output string) (loadState, activeState string, err error) {
	for _, line := range strings.Split(strings.ReplaceAll(output, "\r\n", "\n"), "\n") {
		key, value, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		switch key {
		case "LoadState":
			loadState = strings.TrimSpace(value)
		case "ActiveState":
			activeState = strings.TrimSpace(value)
		}
	}
	if loadState == "" || activeState == "" {
		return "", "", fmt.Errorf("缺少 LoadState 或 ActiveState")
	}
	return loadState, activeState, nil
}
