package manager

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

const dnscryptDir = "/etc/dnscrypt-proxy"

// This is a read-only hint, not a parser for arbitrary resolver configurations.
// Do not follow symlinks, open devices or expose config values in diagnostics.
func readDNSSetting(path string) string {
	if validateNoSymlinkComponents(path, true) != nil {
		return ""
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o022 != 0 {
		return ""
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Uid != 0 {
		return ""
	}
	data, err := readRegularFileNoFollow(path, 256<<10)
	if err != nil {
		return ""
	}
	return string(data)
}

// Recognize simple top-level assignments in dnscrypt-proxy.toml. In particular,
// never interpret a key in a [static] or [sources] table as a proxy setting.
func dnscryptSettings(raw string) map[string]string {
	settings := make(map[string]string)
	for line := range strings.SplitSeq(raw, "\n") {
		line, _, _ = strings.Cut(line, "#")
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "[") {
			break
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key, value = strings.TrimSpace(key), strings.TrimSpace(value)
		switch key {
		case "proxy", "http_proxy", "forwarding_rules":
			if len(value) >= 2 && (value[0] == '\'' || value[0] == '"') && value[len(value)-1] == value[0] {
				settings[key] = value[1 : len(value)-1]
			}
		case "listen_addresses":
			settings[key] = value
		}
	}
	return settings
}

func dnscryptLocalResolver(resolv, listeners string) bool {
	if listeners != "" && !(strings.HasPrefix(listeners, "[") && strings.HasSuffix(listeners, "]")) {
		return false
	}
	listeners = strings.TrimSpace(strings.Trim(listeners, "[]"))
	for line := range strings.SplitSeq(resolv, "\n") {
		parts := strings.Fields(line)
		if len(parts) < 2 || parts[0] != "nameserver" {
			continue
		}
		ip, err := netip.ParseAddr(parts[1])
		if err != nil || !ip.IsLoopback() {
			continue
		}
		// Debian uses a systemd socket on 127.0.2.1 and an empty listen list.
		if listeners == "" {
			if ip.String() == "127.0.2.1" || ip.String() == "127.0.0.1" || ip == netip.IPv6Loopback() {
				return true
			}
			continue
		}
		for item := range strings.SplitSeq(listeners, ",") {
			addr, err := netip.ParseAddrPort(strings.Trim(strings.TrimSpace(item), "'\""))
			if err == nil && addr.Port() == 53 && addr.Addr() == ip {
				return true
			}
		}
	}
	return false
}

func (c Config) dnscryptUsesGlobal(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	host := net.ParseIP(u.Hostname())
	bind := net.ParseIP(c.ProxyHost)
	if bind == nil || !(host.Equal(bind) || host.IsLoopback() && bind.IsUnspecified() ||
		strings.EqualFold(u.Hostname(), "localhost") && bind.IsLoopback()) {
		return false
	}
	switch u.Scheme {
	case "socks5", "socks5h":
		return u.Port() == itoa(c.GlobalSocksPort)
	case "http":
		return u.Port() == itoa(c.GlobalHTTPPort)
	}
	return false
}

func dnscryptForwardsNode(host, file string, read func(string) string) bool {
	if file == "" || filepath.Clean(file) != file {
		return false
	}
	if filepath.Base(file) == file {
		file = filepath.Join(dnscryptDir, file)
	}
	if filepath.Dir(file) != dnscryptDir {
		return false
	}
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	for line := range strings.SplitSeq(read(file), "\n") {
		line, _, _ = strings.Cut(line, "#")
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		suffix := strings.TrimSuffix(strings.ToLower(fields[0]), ".")
		if host != suffix && !strings.HasSuffix(host, "."+suffix) {
			continue
		}
		for server := range strings.SplitSeq(fields[1], ",") {
			ip, err := netip.ParseAddr(server)
			if addr, e := netip.ParseAddrPort(server); e == nil && addr.Port() != 0 {
				ip, err = addr.Addr(), nil
			}
			if err == nil && ip.IsGlobalUnicast() {
				return true
			}
		}
	}
	return false
}

func (a *App) dnsLoopWarning(st *Store) string {
	return a.cfg.dnsLoopRisk(st, readDNSSetting)
}

func (c Config) dnsLoopRisk(st *Store, read func(string) string) string {
	if st == nil || !st.SceneEnabled[SceneGlobal] {
		return ""
	}
	node := st.findNode(st.selectedNodeID(SceneGlobal))
	if node == nil {
		return ""
	}
	pn, err := parseRuntimeNode(node.RawURL)
	if err != nil || net.ParseIP(pn.EndpointHost) != nil || c.usesNodeDNS(pn.EndpointHost) {
		return ""
	}
	cfg := dnscryptSettings(read(dnscryptDir + "/dnscrypt-proxy.toml"))
	if !(c.dnscryptUsesGlobal(cfg["proxy"]) || c.dnscryptUsesGlobal(cfg["http_proxy"])) ||
		!dnscryptLocalResolver(read("/etc/resolv.conf"), cfg["listen_addresses"]) ||
		dnscryptForwardsNode(pn.EndpointHost, cfg["forwarding_rules"], read) {
		return ""
	}
	return "警告：系统 DNS 可能经 dnscrypt-proxy 使用全局代理，而全局节点也需要系统 DNS。请检查循环依赖和节点域名的独立解析规则。"
}

func (a *App) checkSystemDNS(st *Store, scenes []Scene) error {
	if warning := a.dnsLoopWarning(st); warning != "" {
		fmt.Println(warning)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return a.cfg.runDNSChecks(ctx, st, scenes, net.DefaultResolver.LookupIPAddr, os.Stdout)
}

// Resolve at most one control name and three distinct node names under one
// deadline. A custom probe must never cause an additional system DNS lookup.
func (c Config) runDNSChecks(ctx context.Context, st *Store, scenes []Scene, lookup func(context.Context, string) ([]net.IPAddr, error), w io.Writer) error {
	if st == nil {
		return fmt.Errorf("系统 DNS 检查失败，无法读取节点状态")
	}
	if c.testURLExplicit || c.TestURL != defaultTestURL {
		fmt.Fprintln(w, "系统 DNS：已指定测试地址，跳过额外解析")
		return nil
	}
	type check struct {
		label, host, result string
		failed              bool
	}
	checks := []check{{label: "www.google.com", host: "www.google.com"}}
	seen := map[string]bool{}
	for _, scene := range scenes {
		if !knownScene(scene) || !st.SceneEnabled[scene] {
			continue
		}
		node := st.findNode(st.selectedNodeID(scene))
		if node == nil {
			return fmt.Errorf("系统 DNS 检查失败，未选用节点")
		}
		pn, err := parseRuntimeNode(node.RawURL)
		if err != nil {
			return fmt.Errorf("系统 DNS 检查失败，无法读取节点地址")
		}
		host := strings.ToLower(pn.EndpointHost)
		if seen[host] {
			continue
		}
		seen[host] = true
		q := check{label: sceneName(scene) + "节点", host: host}
		switch {
		case net.ParseIP(host) != nil:
			q.result = "IP 地址，无需解析"
		case c.usesNodeDNS(host):
			q.result = "Xray 独立解析，连通性见代理测试"
		}
		checks = append(checks, q)
	}

	var wg sync.WaitGroup
	for i := range checks {
		q := &checks[i]
		if q.result != "" {
			continue
		}
		wg.Go(func() {
			start := time.Now()
			addrs, err := lookup(ctx, q.host)
			q.failed = err != nil || len(addrs) == 0
			var dnsErr *net.DNSError
			switch {
			case !q.failed:
				q.result = fmt.Sprintf("通过，耗时 %dms", time.Since(start).Milliseconds())
			case errors.Is(err, context.DeadlineExceeded) || errors.As(err, &dnsErr) && dnsErr.Timeout():
				q.result = "解析超时"
			case errors.As(err, &dnsErr) && dnsErr.IsNotFound:
				q.result = "未找到地址记录"
			default:
				q.result = "解析失败"
			}
		})
	}
	wg.Wait()
	var failed bool
	for _, q := range checks {
		fmt.Fprintf(w, "系统 DNS（%s）：%s\n", q.label, q.result)
		failed = failed || q.failed
	}
	if failed {
		return fmt.Errorf("系统 DNS 检查未通过")
	}
	return nil
}
