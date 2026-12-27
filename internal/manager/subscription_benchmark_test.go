package manager

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Compare the same pre-parsed input across releases. Includes three changing
// notices and two normal labels per connection. No network or disk writes.
func BenchmarkSubscriptionSnapshot(b *testing.B) {
	for _, count := range []int{11, 500, 2048} {
		b.Run(fmt.Sprint(count), func(b *testing.B) {
			prepare := func(quota int) []preparedSubscription {
				var body strings.Builder
				add := func(host int, name string) {
					fmt.Fprintf(&body, "vless://%s@edge-%d.example:443?security=tls#%s\n", subscriptionIdentityUUID, host, url.PathEscape(name))
				}
				add(0, fmt.Sprintf("[vless]剩余流量:%d GB", quota))
				add(0, "[vless]距离下次重置剩余:7 天")
				add(0, "[vless]套餐到期:2030-01-01")
				for i := range count - 3 {
					add(i/2, fmt.Sprintf("region-%d", i))
				}
				sub, err := prepareSubscriptionBody(reconcileSourceA, []byte(body.String()))
				if err != nil || len(sub.Nodes) != count {
					b.Fatalf("bad benchmark data: %v", err)
				}
				return []preparedSubscription{sub}
			}
			batches := [2][]preparedSubscription{prepare(100), prepare(99)}
			st := newStore()
			if _, err := reconcileSubscriptions(st, batches[0]); err != nil {
				b.Fatal(err)
			}
			var calls atomic.Int32
			results, err := runNodeProbeBatch(b.Context(), st.Nodes, nodeProbeConcurrency, func(context.Context, Node) (time.Duration, error) {
				calls.Add(1)
				return time.Millisecond, nil
			})
			if err != nil {
				b.Fatal(err)
			}
			completed := 0
			for _, r := range results {
				if r.Success {
					completed++
				}
			}
			i := 0
			for b.Loop() {
				i = 1 - i
				if _, err := reconcileSubscriptions(st, batches[i]); err != nil {
					b.Fatal(err)
				}
			}
			b.ReportMetric(float64(len(st.Nodes)), "rows")
			b.ReportMetric(float64(calls.Load()), "mock-probes")
			b.ReportMetric(float64(len(st.Nodes)-completed), "incomplete")
		})
	}
}
