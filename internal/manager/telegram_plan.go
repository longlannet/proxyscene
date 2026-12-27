package manager

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"reflect"
	"slices"
	"strconv"
)

// The fixed listener owns no application files. Only an explicit release may
// touch targets from an existing journal or a stored legacy record.
type telegramPlan struct {
	releases       []plannedTelegramTarget
	legacyReleases []systemdTargetName
	observed       telegramPlanObservation
}

type plannedTelegramTarget struct {
	target   systemdTargetName
	identity *persistedUserIdentity
	openClaw bool
	unit     telegramPlanUnit
	content  []byte
	missing  bool
}

type telegramPlanUnit struct {
	resolution telegramUnitResolution
	roots      []unitSearchRoot
	content    string
	kind       telegramUnitKind
}

type telegramPlanObservation struct {
	hermes        *telegramProxyJournal
	openClaw      *openClawProxyJournal
	runtime       *RuntimeConfig
	legacy        []string
	legacyRuntime *RuntimeConfig
}

// This boundary is replaced only by lifecycle fixtures. Production always uses
// the typed resolver and retains its path evidence plus effective drop-in bytes.
var telegramInspectPlanUnit = inspectTelegramPlanUnit

func inspectTelegramPlanUnit(target systemdTargetName, identity *persistedUserIdentity) (telegramPlanUnit, error) {
	var unit telegramPlanUnit
	if target.UserMode {
		if err := validatePersistedUserIdentity(target.User, identity); err != nil {
			return unit, err
		}
		unit.roots = userUnitSearchRootSpecsFor(identity.Home, strconv.Itoa(identity.UID))
	} else {
		for _, path := range systemUnitSearchRoots() {
			unit.roots = append(unit.roots, unitSearchRoot{Path: path})
		}
	}
	paths := make([]string, 0, len(unit.roots))
	for _, root := range unit.roots {
		paths = append(paths, root.Path)
	}
	unit.resolution = resolveTelegramUnitInRoots(target.Service, paths)
	switch unit.resolution.State {
	case telegramUnitAbsent, telegramUnitMasked:
		return unit, nil
	case telegramUnitResolved:
		var err error
		unit.content, err = readResolvedTelegramUnitContent(unit.resolution, unit.roots)
		if err != nil {
			return unit, err
		}
		unit.kind, err = classifyTelegramUnitContent(unit.content)
		return unit, err
	default:
		return unit, fmt.Errorf("目标 %s 的有效 unit 不可确认：%v", canonicalTelegramTargetName(target), unit.resolution.Err)
	}
}

func (a *App) planTelegramRelease(st *Store) (*telegramPlan, error) {
	hermes, err := a.loadTelegramProxyJournal()
	if err != nil {
		return nil, err
	}
	claw, err := a.loadOpenClawProxyJournal()
	if err != nil {
		return nil, err
	}
	plan := &telegramPlan{observed: telegramPlanObservation{hermes: hermes, openClaw: claw, runtime: a.cfg.runtimeConfig()}}
	if st != nil {
		plan.observed.legacy = slices.Clone(st.TelegramTargets)
		plan.observed.legacyRuntime = cloneStore(st).RuntimeConfig
	}
	owned := map[string]systemdTargetName{}
	for key := range hermes.Targets {
		target, err := parseSystemdTargetName(key)
		if err != nil {
			return nil, err
		}
		owned[key] = target
	}
	for _, entry := range claw.Users {
		for _, key := range entry.Targets {
			target, err := parseSystemdTargetName(key)
			if err != nil {
				return nil, err
			}
			if _, conflict := owned[key]; conflict {
				return nil, fmt.Errorf("目标 %s 同时存在 Hermes 与 OpenClaw ownership", key)
			}
			owned[key] = target
		}
	}
	ownedKeys := make([]string, 0, len(owned))
	for key := range owned {
		ownedKeys = append(ownedKeys, key)
	}
	slices.Sort(ownedKeys)
	for _, key := range ownedKeys {
		item, err := a.inspectTelegramRelease(owned[key], plan.observed)
		if err != nil {
			return nil, err
		}
		plan.releases = append(plan.releases, item)
	}
	for _, key := range plan.observed.legacy {
		target, err := parseSystemdTargetName(key)
		if err != nil {
			return nil, err
		}
		if err := a.preflightLegacyTelegramTarget(st, target); err != nil {
			return nil, err
		}
		plan.legacyReleases = append(plan.legacyReleases, target)
	}
	return plan, nil
}

func (a *App) inspectTelegramRelease(target systemdTargetName, observed telegramPlanObservation) (plannedTelegramTarget, error) {
	item := plannedTelegramTarget{target: target}
	key := canonicalTelegramTargetName(target)
	hermes := observed.hermes.Targets[key]
	claw := observed.openClaw.Users[target.User]
	item.openClaw = target.UserMode && claw != nil && containsString(claw.Targets, key)
	// Exactly one journal must own each target.
	if (hermes != nil) == item.openClaw {
		return item, fmt.Errorf("目标 %s 的旧版接管记录冲突或缺失", key)
	}
	if item.openClaw {
		item.identity = claw.Identity
		if err := verifyOpenClawUserIdentity(target.User, item.identity); err != nil {
			return item, fmt.Errorf("目标 %s 身份预检失败：%w", key, err)
		}
	} else {
		item.identity = hermes.Identity
		if err := verifyTelegramUserIdentity(target, item.identity); err != nil {
			return item, fmt.Errorf("目标 %s 身份预检失败：%w", key, err)
		}
	}
	unit, err := telegramInspectPlanUnit(target, item.identity)
	if err != nil {
		return item, err
	}
	item.unit = unit
	if unit.resolution.State != telegramUnitResolved {
		if err := validateTelegramAbsentRelease(target, item.identity); err != nil {
			return item, err
		}
	} else if item.openClaw {
		if unit.kind != telegramUnitOpenClaw {
			return item, fmt.Errorf("目标 %s 不再是可验证的 OpenClaw 网关", key)
		}
		if err := openClawValidateTargetRuntime(target, item.identity); err != nil {
			return item, err
		}
	} else {
		if unit.kind != telegramUnitHermes {
			return item, fmt.Errorf("目标 %s 不再是可验证的 Hermes 网关", key)
		}
		if err := telegramValidateHermesReleaseTarget(target, item.identity, ""); err != nil {
			return item, err
		}
	}
	if !item.openClaw {
		path, err := a.telegramManagedArtifactPath(target, item.identity)
		if err != nil {
			return item, err
		}
		item.content, err = readTelegramManagedArtifact(target, item.identity, path, maxTelegramManagedContentBytes)
		item.missing = errors.Is(err, os.ErrNotExist)
		if item.missing {
			return item, nil
		}
		return item, err
	}
	path, err := a.openClawConfigPath(target.User, item.identity)
	if err != nil {
		return item, err
	}
	item.content, err = readOpenClawUserConfig(target.User, item.identity, path)
	if err != nil {
		return item, err
	}
	if err := rejectOpenClawRuntimeConfigSelectors(item.content); err != nil {
		return item, err
	}
	if err := rejectOpenClawAccountProxyOverrides(item.content); err != nil {
		return item, err
	}
	current, present, err := openClawTelegramProxyRawValue(item.content)
	if err != nil {
		return item, err
	}
	if proxyStateMatchesString(current, present, claw.ManagedValue) ||
		(claw.Phase == openClawPhasePrepared && proxyStateMatchesString(current, present, claw.PendingManagedValue)) {
		_, _, err = claw.restoredConfig(item.content)
	}
	return item, err
}

func (a *App) validateTelegramPlan(st *Store, plan *telegramPlan) error {
	if plan == nil {
		return fmt.Errorf("电报代理 操作缺少已验证计划")
	}
	if !runtimeConfigsEqual(plan.observed.runtime, a.cfg.runtimeConfig()) || (st != nil && !slices.Equal(st.TelegramTargets, plan.observed.legacy)) {
		return fmt.Errorf("电报代理 规划后的运行配置或 legacy 集合已变化")
	}
	hermes, err := a.loadTelegramProxyJournal()
	if err != nil {
		return err
	}
	claw, err := a.loadOpenClawProxyJournal()
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(hermes, plan.observed.hermes) || !reflect.DeepEqual(claw, plan.observed.openClaw) {
		return fmt.Errorf("电报代理 规划后的 ownership journal 已变化")
	}
	for _, previous := range plan.releases {
		current, err := a.inspectTelegramRelease(previous.target, plan.observed)
		if err != nil {
			return err
		}
		if previous.unit.resolution.Path != "" {
			if err := validateTelegramUnitResolution(previous.unit.resolution); err != nil {
				return err
			}
		}
		if !sameTelegramPlannedTarget(current, previous) {
			return fmt.Errorf("目标 %s 在 Telegram 规划后发生变化", canonicalTelegramTargetName(previous.target))
		}
	}
	legacyStore := cloneStore(st)
	legacyStore.RuntimeConfig = plan.observed.legacyRuntime
	for _, target := range plan.legacyReleases {
		if err := a.preflightLegacyTelegramTarget(legacyStore, target); err != nil {
			return err
		}
	}
	return nil
}

func sameTelegramPlannedTarget(current, previous plannedTelegramTarget) bool {
	return current.target == previous.target && current.openClaw == previous.openClaw &&
		reflect.DeepEqual(current.identity, previous.identity) && current.missing == previous.missing &&
		bytes.Equal(current.content, previous.content) && current.unit.kind == previous.unit.kind &&
		current.unit.content == previous.unit.content && reflect.DeepEqual(current.unit.roots, previous.unit.roots) &&
		current.unit.resolution.State == previous.unit.resolution.State &&
		current.unit.resolution.Path == previous.unit.resolution.Path &&
		current.unit.resolution.Requested == previous.unit.resolution.Requested
}

func (a *App) preflightLegacyTelegramTarget(st *Store, target systemdTargetName) error {
	key := canonicalTelegramTargetName(target)
	if st == nil || st.RuntimeConfig == nil {
		return fmt.Errorf("旧 Telegram 目标 %s 缺少历史 RuntimeConfig，拒绝协调服务或丢弃记录", key)
	}
	if target.UserMode {
		return fmt.Errorf("旧 Telegram 用户级 ownership 记录 %s 没有 uid/gid/home 身份绑定，拒绝自动迁移", key)
	}
	path := telegramLegacySystemPath(a.cfg, target.Service)
	expected := []byte("[Service]\nEnvironmentFile=-/etc/openclaw-hermes-tg-proxy.env\n")
	current, err := telegramReadSystemArtifact(path, int64(len(expected))+1)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err == nil {
		if !bytes.Equal(current, expected) {
			return fmt.Errorf("旧 Telegram 目标 %s 的 drop-in 不符合已记录模板，保留迁移证据", key)
		}
		legacyCfg := st.RuntimeConfig.applyTo(a.cfg)
		expectedEnv := []byte(telegramProxyEnvContent(legacyCfg))
		currentEnv, err := telegramReadSystemArtifact(telegramLegacyEnvPath(), int64(len(expectedEnv))+1)
		if err != nil || !bytes.Equal(currentEnv, expectedEnv) {
			return fmt.Errorf("旧 Telegram 目标 %s 的环境文件无法与历史 RuntimeConfig 绑定，保留迁移证据", key)
		}
	}
	unit, err := telegramInspectPlanUnit(target, nil)
	if err != nil {
		return err
	}
	if unit.resolution.State != telegramUnitResolved {
		return validateTelegramAbsentRelease(target, nil)
	}
	if unit.kind != telegramUnitHermes {
		return fmt.Errorf("旧 Telegram 目标 %s 不是可安全协调的 Hermes 网关", key)
	}
	return telegramValidateHermesReleaseTarget(target, nil, path)
}

// A missing disk unit does not prove its previously loaded process stopped.
// Explicit shutdown may release its artifact only after that process is inactive.
func validateTelegramAbsentRelease(target systemdTargetName, identity *persistedUserIdentity) error {
	state, err := telegramReadServiceState(target, identity)
	if err != nil {
		return fmt.Errorf("无法确认缺失或屏蔽的 Telegram 目标 %s 已停止，保留 ownership", canonicalTelegramTargetName(target))
	}
	if err := validateTelegramServiceSettled(target, state); err != nil {
		return err
	}
	if state.ActiveState != "inactive" && state.ActiveState != "failed" {
		return fmt.Errorf("电报代理 目标 %s 的磁盘 unit 不可用但服务尚未确认停止，保留 ownership", canonicalTelegramTargetName(target))
	}
	switch state.LoadState {
	case "loaded", "not-found", "masked":
		return nil
	default:
		return fmt.Errorf("电报代理 目标 %s 的加载状态不明确，保留 ownership", canonicalTelegramTargetName(target))
	}
}

func (a *App) restoreTelegramPlan(st *Store, plan *telegramPlan) error {
	if plan == nil {
		return fmt.Errorf("电报代理 退管缺少明确关闭计划")
	}
	if err := a.validateTelegramPlan(st, plan); err != nil {
		return err
	}
	return a.releaseTelegramOwnership(st, plan)
}
