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
