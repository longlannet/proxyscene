package manager

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"time"
)

const failoverThreshold = 3

// Only the default is managed. Pinned scenes, stopped listeners and a
// deliberately direct Telegram listener must never drive a node change.
func defaultProxyScenes(st *Store) []Scene {
	var scenes []Scene
	for _, scene := range []Scene{SceneGlobal, SceneDev, SceneTelegram} {
		if st.SceneEnabled[scene] && st.SceneNodes[scene] == "" {
			scenes = append(scenes, scene)
		}
	}
	return scenes
}

// Keep counters out of the Store. A successful periodic check should not
// trigger a transaction or contend with interactive edits and subscription sync.
type failoverState struct {
	Version     int    `json:"version"`
	EnabledAt   int64  `json:"enabled_at"`
	Generation  uint64 `json:"generation"`
	Route       string `json:"route,omitempty"`
	LastFailure int64  `json:"last_failure"`
	Failures    int    `json:"failures"`
	Next        int    `json:"next"`
}

func (f failoverState) reset() failoverState {
	return failoverState{Version: 1, EnabledAt: f.EnabledAt}
}

// A rename, a new speed result or a reordered list advances the Store but
// does not change what the timer is checking. Keep only a digest on disk.
// This key applies between rounds; in-flight checks still compare all state.
func failoverRoute(st *Store) string {
	scenes := defaultProxyScenes(st)
	if len(scenes) == 0 {
		return ""
	}
	node := st.findNode(st.selectedNodeID(scenes[0]))
	if node == nil {
		return ""
	}
	data, err := json.Marshal(struct {
		Connection string
		Scenes     []Scene
		Runtime    *RuntimeConfig
	}{subscriptionNodeIdentity(node.RawURL), scenes, st.RuntimeConfig})
	if err != nil {
		return ""
	}
	return contentDigest(data)
}

func (f failoverState) forStore(st *Store, now time.Time) failoverState {
	route := failoverRoute(st)
	// A previous version may have recorded only the generation.
	same := f.Route == route
	if f.Route == "" {
		same = f.Generation == st.Generation
	}
	if !same || now.Unix() < f.LastFailure || now.Unix()-f.LastFailure > 15*60 {
		f = f.reset()
	}
	f.Generation, f.Route = st.Generation, route
	return f
}

type failoverProbe func(context.Context, []Node, []Scene) ([]SpeedResult, error)

// All network work happens outside installation and Store locks. Scan a
// bounded window in batches and rotate it on the next run for large lists.
func checkDefaultNode(ctx context.Context, st *Store, state failoverState, now time.Time, probe failoverProbe) (failoverState, string, error) {
	scenes := defaultProxyScenes(st)
	if len(scenes) == 0 {
		return state.reset(), "", nil
	}
	current := st.findNode(st.selectedNodeID(scenes[0]))
	if current == nil {
		return state, "", fmt.Errorf("默认节点不可用")
	}
	test := func(nodes []Node) (string, error) {
		results, err := probe(ctx, nodes, scenes)
		if err != nil {
			return "", err
		}
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if len(results) != len(nodes) {
			return "", fmt.Errorf("节点检测不完整")
		}
		fresh := make(map[string]SpeedResult, len(nodes))
		for i, r := range results {
			if r.NodeID != nodes[i].ID {
				return "", fmt.Errorf("节点检测顺序不匹配")
			}
			fresh[r.NodeID] = r
		}
		return fastestNodeID(fresh), nil
	}
	id, err := test([]Node{*current})
	if err != nil {
		return state, "", err
	}
	if id != "" {
		return state.reset(), "", nil
	}
	next := state.forStore(st, now)
	next.LastFailure = now.Unix()
	next.Failures = min(next.Failures+1, failoverThreshold)
	if next.Failures < failoverThreshold || len(st.Nodes) < 2 {
		return next, "", nil
	}

	var candidates []Node
	seen := map[string]bool{subscriptionNodeIdentity(current.RawURL): true}
	for _, n := range st.Nodes {
		if err := ctx.Err(); err != nil {
			return state, "", err
		}
		key := subscriptionNodeIdentity(n.RawURL)
		if seen[key] {
			continue
		}
		seen[key] = true
		candidates = append(candidates, n)
	}
	if len(candidates) == 0 {
		next.Next = 0
		return next, "", nil
	}
	// At most six alternatives. Even with a single worker each launch and
	// request shares a 15 s limit, within the two minute budget.
	start := next.Next % len(candidates)
	limit := min(len(candidates), 6)
	for i := 0; i < limit; {
		var batch []Node
		for i < limit && len(batch) < nodeProbeConcurrency {
			batch = append(batch, candidates[(start+i)%len(candidates)])
			i++
		}
		id, err := test(batch)
		if err != nil {
			return state, "", err
		}
		if id != "" {
			return state.reset(), id, nil
		}
	}
	next.Next = (start + limit) % len(candidates)
	return next, "", nil
}

func (a *App) verifyFailoverManager() error {
	self, err := os.Stat("/proc/self/exe")
	if err != nil {
		return err
	}
	installed, err := os.Lstat(a.cfg.InstallBin)
	if err != nil || !os.SameFile(self, installed) {
		return fmt.Errorf("管理程序已变更，请使用当前已安装版本")
	}
	return nil
}

// A timer must never reclaim host configuration if an uninstall completes
// while its network probes run. Acquire the regular locks without adoption.
func (a *App) withFailoverLock(fn func() error) error {
	return a.withInstallLock(func() error {
		if err := a.validateInstallationOwnership(); err != nil {
			return err
		}
		return withFileLock(hostLockPath, func() error {
			host, err := loadOwnershipRecord(hostOwnershipPath, "主机 ownership 记录")
			if err != nil {
				return err
			}
			if err := compareInstallationOwnership(host, a.expectedInstallationOwnership()); err != nil {
				return err
			}
			return withFileLock(a.cfg.StoreLockPath(), fn)
		})
	})
}

func (a *App) failoverCheck(probe failoverProbe) error {
	var snapshot *Store
	var before failoverState
	var service coreServiceState
	var active bool
	err := a.withFailoverLock(func() error {
		var err error
		if err = a.requireSettledRuntime(); err != nil {
			return err
		}
		if before, err = a.readFailover(); err != nil || before.EnabledAt == 0 {
			return err
		}
		if err = a.verifyFailoverManager(); err != nil {
			return err
		}
		if snapshot, err = a.loadStoreForBoot(); err != nil {
			return err
		}
		if len(defaultProxyScenes(snapshot)) == 0 {
			if before.Failures != 0 {
				return a.saveFailover(before.reset())
			}
			return nil
		}
		if service, err = coreReadService(a); err != nil {
			return err
		}
		active = service.Active == "active" && service.Enabled == "enabled" && service.NeedReload == "no"
		return nil
	})
	if err != nil {
		return err
	}
	if !active {
		fmt.Println("故障切换未启用、核心未运行或没有开启且跟随默认的场景，跳过检查")
		return nil
	}
	signals, stop := nodeProbeSignalContext()
	defer stop()
	ctx, cancel := context.WithTimeout(signals, nodeProbeBatchTimeout)
	defer cancel()
	next, replacement, err := checkDefaultNode(ctx, snapshot, before, time.Now(), probe)
	if err != nil {
		return err
	}
	var switched *Store
	err = a.withFailoverLock(func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := a.requireSettledRuntime(); err != nil {
			return err
		}
		if err := a.verifyFailoverManager(); err != nil {
			return err
		}
		current, err := a.readFailover()
		if err != nil {
			return err
		}
		if current != before {
			return fmt.Errorf("故障切换状态已变化，丢弃检测结果")
		}
		st, err := a.loadStoreForBoot()
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(snapshot, st) {
			return fmt.Errorf("节点或场景已变化，丢弃检测结果")
		}
		currentService, err := coreReadService(a)
		if err != nil {
			return err
		}
		if service != currentService {
			return fmt.Errorf("核心状态已变化，丢弃检测结果")
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if replacement != "" {
			if err := a.commitNodeStoreMutation(st, func(candidate *Store) error {
				return a.useNodeInStore(candidate, replacement, "default")
			}); err != nil {
				return err
			}
			switched = st
			fmt.Println("默认节点连续三次检测失败，已切换到通过各跟随场景检测的备用节点")
		} else if next.Failures == 0 {
			fmt.Println("默认节点检测通过")
		} else if next.Failures == failoverThreshold {
			fmt.Println("本轮没有可用备用节点，保留当前出口")
		} else {
			fmt.Printf("默认节点连续检测失败 %d/%d，保留当前出口\n", next.Failures, failoverThreshold)
		}
		if next != before {
			return a.saveFailover(next)
		}
		return nil
	})
	if err == nil && switched != nil {
		a.checkSwitchedScenes(nodeRoutes(snapshot), switched)
	}
	return err
}
