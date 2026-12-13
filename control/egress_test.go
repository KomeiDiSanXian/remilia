package control

import (
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/egress"
	"github.com/KomeiDiSanXian/remilia/v2/runtime"
)

// TestEgressMetrics 对应 #237：出口投递/失败/丢弃/队列/DLQ 进入 /metrics。
func TestEgressMetrics(t *testing.T) {
	cfg := Config{
		Node: "node-a",
		Addr: "127.0.0.1:0",
		Accounts: func() []runtime.AccountStatus {
			return nil
		},
		EgressStats: func() []egress.SubscriptionStats {
			return []egress.SubscriptionStats{{
				Name:       "audit",
				Delivered:  11,
				Failed:     3,
				Dropped:    2,
				DLQ:        1,
				QueueDepth: 4,
			}}
		},
	}
	_, base := startServer(t, cfg)
	status, body := get(t, base+"/metrics", "")
	if status != 200 {
		t.Fatalf("metrics = %d %s", status, body)
	}
	for _, want := range []string{
		`remilia_v2_egress_delivered_total{node="node-a",subscription="audit"} 11`,
		`remilia_v2_egress_failed_total{node="node-a",subscription="audit"} 3`,
		`remilia_v2_egress_dropped_total{node="node-a",subscription="audit"} 2`,
		`remilia_v2_egress_queue_depth{node="node-a",subscription="audit"} 4`,
		`remilia_v2_egress_dlq_total{node="node-a",subscription="audit"} 1`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("metrics missing %q:\n%s", want, body)
		}
	}
}
