package manager

import (
	"fmt"
	"regexp"
	"strings"
)

// Only show known fields with bounded, non-arbitrary values. Provider remarks
// may contain credentials and must never be echoed in sync diagnostics.
var subscriptionInfoPattern = regexp.MustCompile(
	`(?i)^(?:\[(?:vless|vmess|trojan|ss|shadowsocks|hysteria2|hy2)\]\s*)?(?:` +
		`剩余流量\s*[:：]\s*(?:[0-9]{1,12}(?:\.[0-9]{1,6})?\s*(?:[kmgtpe]i?)?b|无限|不限量)` +
		`|(?:距离下次重置剩余|距离流量重置|距离下次重置|流量重置)\s*[:：]\s*[0-9]{1,5}\s*(?:天|日|小时)` +
		`|(?:套餐到期(?:时间)?|到期时间)\s*[:：]\s*(?:[0-9]{4}[-/][0-9]{1,2}[-/][0-9]{1,2}(?:\s+[0-9]{1,2}:[0-9]{2}(?::[0-9]{2})?)?|长期有效|永久有效|永不过期|永久)` +
		`)$`)

// A status remark is safe to separate only if this response also supplies
// the same connection under an ordinary name. Never discard a unique route.
func subscriptionRows(sub preparedSubscription) ([]preparedNode, []string, error) {
	info := make(map[int]string)
	for i, node := range sub.Nodes {
		if node.Parsed == nil || node.RawURL == "" {
			return nil, nil, fmt.Errorf("订阅节点解析结果无效")
		}
		name := subscriptionNodeName(node)
		if subscriptionInfoPattern.MatchString(name) {
			_, value, _ := strings.Cut(name, "]")
			if value == "" {
				value = name
			}
			info[i] = strings.TrimSpace(value)
		}
	}
	if len(info) == 0 {
		return sub.Nodes, nil, nil
	}
	if len(info) == len(sub.Nodes) {
		return nil, nil, fmt.Errorf("订阅 %s 只有套餐提示，没有可确认的节点，本次未提交", subscriptionID(sub.URL)[:16])
	}

	ordinary := make(map[string]bool)
	for i, node := range sub.Nodes {
		if info[i] == "" {
			ordinary[preparedConnectionIdentity(node)] = true
		}
	}
	nodes := make([]preparedNode, 0, len(sub.Nodes))
	var notices []string
	for i, node := range sub.Nodes {
		if info[i] != "" && ordinary[preparedConnectionIdentity(node)] {
			notices = append(notices, info[i])
			continue
		}
		nodes = append(nodes, node)
	}
	return nodes, notices, nil
}
