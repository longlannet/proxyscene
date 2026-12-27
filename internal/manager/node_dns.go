package manager

import (
	"fmt"
	"maps"
	"net"
	"strings"
)

// Public resolution is opt-in. Keep literal addresses, search-list names and
// common private namespaces on their original path. An arbitrary split-horizon
// name cannot be identified by its spelling, so keep the system default.
func (c Config) usesNodeDNS(host string) bool {
	if !c.NodeDNS {
		return false
	}
	name := strings.ToLower(strings.TrimSuffix(host, "."))
	if !strings.Contains(name, ".") || net.ParseIP(name) != nil || validateNodeHost(name) != nil {
		return false
	}
	for _, suffix := range []string{"localhost", "local", "lan", "internal", "home", "arpa", "onion", "test", "example", "invalid", "corp", "private", "localdomain"} {
		if strings.HasSuffix(name, "."+suffix) {
			return false
		}
	}
	return true
}

var nodeDNSServers = []string{"tcp+local://8.8.8.8:53", "tcp+local://1.1.1.1:53"}

// Xray resolves the endpoint on dial, keeping TTL handling and the hostname
// used for TLS, REALITY, gRPC and HTTP intact. tcp+local dials the DNS server
// directly. ForceIP forbids falling back to the system resolver on failure.
func nodeDNSConfig() map[string]any {
	return map[string]any{"servers": nodeDNSServers}
}
func setNodeDNSDialer(outbound map[string]any) {
	stream, _ := outbound["streamSettings"].(map[string]any)
	stream = maps.Clone(stream)
	if stream == nil {
		stream = map[string]any{}
	}
	sock, _ := stream["sockopt"].(map[string]any)
	sock = maps.Clone(sock)
	if sock == nil {
		sock = map[string]any{}
	}
	sock["domainStrategy"] = "ForceIP"
	stream["sockopt"] = sock
	outbound["streamSettings"] = stream
}

func (a *App) printDNSStatus(st *Store) {
	if a.cfg.NodeDNS {
		fmt.Println("节点独立解析已开启。节点域名直连 Google 8.8.8.8 和 Cloudflare 1.1.1.1（明文 TCP/53）。IP 和常见本地名称除外。")
	} else {
		fmt.Println("节点独立解析已关闭，使用系统 DNS。")
	}
	if warning := a.dnsLoopWarning(st); warning != "" {
		fmt.Println(warning)
	}
}

func (a *App) dnsCommand(args []string) error {
	if len(args) == 0 || len(args) == 1 && args[0] == "status" {
		st, err := a.loadStore()
		if err != nil {
			return err
		}
		a.printDNSStatus(st)
		return nil
	}
	if len(args) != 1 || args[0] != "on" && args[0] != "off" {
		return fmt.Errorf("用法：proxyscene dns on|off|status")
	}
	if err := requireRoot(); err != nil {
		return err
	}
	return a.withStoreLock(func() error {
		// Do not commit unrelated command-line environment overrides.
		st, err := a.loadStoreForBoot()
		if err != nil {
			return err
		}
		if err := a.setNodeDNS(st, args[0] == "on"); err != nil {
			return err
		}
		a.printDNSStatus(st)
		return nil
	})
}
func (a *App) setNodeDNS(st *Store, enabled bool) error {
	next := NewApp(a.cfg)
	next.cfg.NodeDNS = enabled
	if err := next.commitStoreMutation(st, func(*Store) error { return nil }, storeRuntimeSyncXray); err != nil {
		return err
	}
	a.cfg.NodeDNS = enabled
	return nil
}
func (a *App) dnsMenu() error {
	if err := a.dnsCommand(nil); err != nil {
		return err
	}
	fmt.Println("开启后，Xray 在连接和测速时直接向 Google、Cloudflare 发送节点域名（明文 TCP/53），不修改系统 DNS。使用内网域名或自定义 hosts 时建议保持关闭。")
	choice, err := menuInput("1. 开启  2. 关闭  0. 返回 [0-2，q 返回]: ")
	if err != nil || choice == "0" {
		return err
	}
	if choice != "1" && choice != "2" {
		return fmt.Errorf("无效选项")
	}
	ok, err := menuConfirm("改变解析方式可能短暂重启 Xray，确认应用？")
	if err != nil || !ok {
		return err
	}
	if choice == "1" {
		return a.dnsCommand([]string{"on"})
	}
	return a.dnsCommand([]string{"off"})
}
