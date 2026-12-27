package manager

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

func (a *App) failoverPath() string { return filepath.Join(a.cfg.CoreDir, "failover.json") }

func (a *App) readFailover() (failoverState, error) {
	var state failoverState
	file, err := readGlobalProxyArtifactStateNoFollow(a.failoverPath(), 4096)
	if err != nil || !file.present {
		return state, err
	}
	if file.uid != 0 || file.mode.Perm() != 0600 || json.Unmarshal(file.content, &state) != nil ||
		state.Version != 1 || state.EnabledAt <= 0 || state.Failures < 0 || state.Failures > failoverThreshold || state.Next < 0 || state.Next > maxTotalNodes {
		return failoverState{}, fmt.Errorf("故障切换记录无效，请核对 %s", a.failoverPath())
	}
	return state, nil
}

func (a *App) saveFailover(state failoverState) error {
	data, err := json.Marshal(state)
	if err != nil {
		return err
	}
	return writeFileAtomicOwned(a.failoverPath(), append(data, '\n'), 0600, 0, 0)
}

func (a *App) failoverCommand(args []string) error {
	if err := requireRoot(); err != nil {
		return err
	}
	if len(args) == 0 {
		args = []string{"status"}
	}
	if len(args) != 1 {
		return fmt.Errorf("用法：proxyscene failover on|off|status|check")
	}
	switch args[0] {
	case "check":
		// A manual check has the same targets as the timer. A URL for
		// interactive speed tests must not decide an unattended switch.
		cfg := a.cfg
		cfg.TestURL, cfg.testURLExplicit = defaultTestURL, false
		checker := NewApp(cfg)
		return checker.failoverCheck(checker.probeNodesForScenes)
	case "on", "off", "status":
	default:
		return fmt.Errorf("用法：proxyscene failover on|off|status|check")
	}
	return a.withFailoverLock(func() error {
		switch args[0] {
		case "on":
			if err := a.requireSettledRuntime(); err != nil {
				return err
			}
			if err := validatePrivilegedExecutable(a.cfg.InstallBin, "PROXYSCENE_SWITCH_BIN"); err != nil {
				return err
			}
			if err := a.verifyFailoverManager(); err != nil {
				return err
			}
			if _, err := a.loadStoreForBoot(); err != nil {
				return err
			}
			if err := a.enableFailover(); err != nil {
				return err
			}
		case "off":
			if err := a.disableFailover(); err != nil {
				return err
			}
		}
		return a.printFailoverStatus()
	})
}

func (a *App) printFailoverStatus() error {
	f, err := a.readFailover()
	if err != nil {
		return err
	}
	if f.EnabledAt == 0 {
		fmt.Println("默认节点故障切换：已关闭")
		return nil
	}
	st, err := a.loadStoreForBoot()
	if err != nil {
		return err
	}
	units := a.failoverUnits()
	for _, unit := range units {
		f, err := unit.inspect()
		if err != nil {
			return err
		}
		if !f.present {
			return fmt.Errorf("缺少 %s，请执行 proxyscene failover on 修复", unit.name)
		}
	}
	timer := units[1].name
	if systemctlRun("检查故障切换计时器", "is-active", "--quiet", "--", timer) != nil || systemctlRun("检查故障切换自启", "is-enabled", "--quiet", "--", timer) != nil {
		return fmt.Errorf("故障切换计时器未正常启用，请执行 proxyscene failover on 修复")
	}
	fmt.Printf("默认节点故障切换：已开启，每 5 分钟检测，连续失败 %d/%d，正在跟随的代理场景 %d 个\n", f.forStore(st, time.Now()).Failures, failoverThreshold, len(defaultProxyScenes(st)))
	return nil
}

type failoverUnit struct {
	name    string
	content string
}

func (a *App) failoverUnits() []failoverUnit {
	base := strings.TrimSuffix(a.cfg.SystemdService, ".service") + "-failover"
	return []failoverUnit{
		{base + ".service", fmt.Sprintf(managedSystemdUnitHeader+`[Unit]
Description=Check the proxyscene default node
After=network-online.target %s

[Service]
Type=oneshot
UMask=0077
TimeoutStartSec=4min
%s
ExecStart=%s failover check
`, a.cfg.RestoreService, restoreServiceEnvironmentLines(a.cfg), systemdQuote(a.cfg.InstallBin))},
		{base + ".timer", managedSystemdUnitHeader + `[Unit]
Description=Check the proxyscene default node every five minutes

[Timer]
OnActiveSec=5min
OnUnitActiveSec=5min
AccuracySec=15s

[Install]
WantedBy=timers.target
`},
	}
}

func (u failoverUnit) path() string { return "/etc/systemd/system/" + u.name }

func (u failoverUnit) inspect() (globalProxyArtifactState, error) {
	f, err := readGlobalProxyArtifactStateNoFollow(u.path(), 64<<10)
	if err != nil {
		return f, err
	}
	if f.present && (f.uid != 0 || f.gid != 0 || f.mode.Perm() != 0644 || !bytes.Equal(f.content, []byte(u.content))) {
		return f, fmt.Errorf("故障切换 unit 已存在且不匹配，已保留 %s", u.path())
	}
	return f, nil
}

// Write the ownership record before installing either unit. A partial
// installation is removable on retry. Only the timer is stopped under the
// Store lock: an in-flight check takes that lock again and verifies its epoch.
func (a *App) enableFailover() (retErr error) {
	state, err := a.readFailover()
	if err != nil {
		return err
	}
	units := a.failoverUnits()
	if units[0].name == a.cfg.RestoreService {
		return fmt.Errorf("故障切换服务与开机恢复服务同名")
	}
	for _, unit := range units {
		f, err := unit.inspect()
		if err != nil {
			return err
		}
		if !f.present {
			load, _, err := querySystemdUnitState(unit.name, "故障切换")
			if err != nil {
				return err
			}
			if load != "not-found" {
				return fmt.Errorf("拒绝覆盖其他位置的 %s", unit.name)
			}
		} else if state.EnabledAt == 0 {
			return fmt.Errorf("拒绝接管已有的 %s", unit.name)
		}
	}
	if state.EnabledAt == 0 {
		if err := a.saveFailover(failoverState{Version: 1, EnabledAt: time.Now().UnixNano()}); err != nil {
			return err
		}
		defer func() {
			if retErr != nil {
				retErr = errors.Join(retErr, a.disableFailover())
			}
		}()
	}
	for _, unit := range units {
		f, err := unit.inspect()
		if err != nil {
			return err
		}
		if !f.present {
			desired, _ := globalProxyManagedArtifactState([]byte(unit.content), 0644, 0, 0)
			if err := writeGlobalProxyArtifactCAS(unit.path(), []globalProxyArtifactState{{}}, desired); err != nil {
				return err
			}
		}
	}
	if err := systemctlRun("重新加载故障切换服务", "daemon-reload"); err != nil {
		return err
	}
	return systemctlRun("启用故障切换计时器", "enable", "--now", "--", units[1].name)
}

func (a *App) disableFailover() error {
	state, err := a.readFailover()
	if err != nil || state.EnabledAt == 0 {
		return err
	}
	units := a.failoverUnits()
	files := make([]globalProxyArtifactState, len(units))
	for i, unit := range units {
		if files[i], err = unit.inspect(); err != nil {
			return err
		}
	}
	if files[1].present {
		if err := systemctlRun("停用故障切换计时器", "disable", "--now", "--", units[1].name); err != nil {
			return err
		}
	} else {
		if err := systemctlRun("刷新故障切换计时器状态", "daemon-reload"); err != nil {
			return err
		}
		load, active, err := querySystemdUnitState(units[1].name, "故障切换")
		if err != nil {
			return err
		}
		if load != "not-found" || active == "active" {
			return fmt.Errorf("计时器文件缺失但 systemd 仍在使用，请核对 %s", units[1].name)
		}
	}
	for _, unit := range units {
		expected, _ := globalProxyManagedArtifactState([]byte(unit.content), 0644, 0, 0)
		if _, err := removeGlobalProxyArtifactCAS(unit.path(), []globalProxyArtifactState{expected}); err != nil {
			return err
		}
	}
	if err := systemctlRun("重新加载故障切换服务", "daemon-reload"); err != nil {
		return err
	}
	if err := os.Remove(a.failoverPath()); err != nil {
		return err
	}
	return fsyncDir(a.cfg.CoreDir)
}
