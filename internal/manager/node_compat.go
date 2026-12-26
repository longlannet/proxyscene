package manager

import (
	"fmt"
	"net/netip"
	"strings"
)

func parseRuntimeNode(raw string) (*parsedNode, error) {
	pn, err := parseNode(raw)
	if err != nil {
		return nil, err
	}
	if err := validateNodeRuntimeCompatibility(pn); err != nil {
		return nil, err
	}
	return pn, nil
}

func validateNodeRuntimeCompatibility(pn *parsedNode) error {
	if err := validateNodeTransportRuntimeCompatibility(pn); err != nil {
		return err
	}
	switch pn.Protocol {
	case "vless", "trojan":
		stream := pn.Outbound["streamSettings"].(map[string]any)
		if stream["security"] == "none" && !xrayAllowsPlaintextHost(pn.EndpointHost) {
			if pn.Protocol == "vless" {
				user := pn.Outbound["settings"].(map[string]any)
				if encryption, ok := user["encryption"].(string); ok && encryption != "none" && validateVLESSEncryption(encryption) == nil {
					return nil
				}
			}
			return fmt.Errorf("节点不兼容：当前 Xray 不再支持公网明文 %s；请使用 TLS/REALITY 节点", pn.Protocol)
		}
	case "ss":
		server := pn.Outbound["settings"].(map[string]any)
		if server["method"] == "none" || server["method"] == "plain" {
			return fmt.Errorf("节点不兼容：当前 Xray 已移除 Shadowsocks none/plain；请使用受支持的 AEAD 加密节点")
		}
	}
	return nil
}

// Match infra/conf/xray.go requiresTransportSecurity. The core uses a
// narrower IP exception than the general-purpose geodata matcher, and
// classifies domain literals without a DNS lookup.
func xrayAllowsPlaintextHost(host string) bool {
	if addr, err := netip.ParseAddr(host); err == nil {
		addr = addr.Unmap()
		return addr.IsPrivate() || addr.IsLoopback() || addr.IsLinkLocalUnicast()
	}
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	for _, domain := range []string{"lan", "localdomain", "example", "invalid", "localhost", "test", "local", "home.arpa", "internal"} {
		if host == domain || strings.HasSuffix(host, "."+domain) {
			return true
		}
	}
	// validateNodeHost has already checked the rest of the DNS label syntax.
	return len(host) > 0 && len(host) <= 63 && !strings.Contains(host, ".") && host[0] >= 'a' && host[0] <= 'z'
}
