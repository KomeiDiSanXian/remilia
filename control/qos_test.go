package control

import (
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/runtime"
)

func TestQoSMetrics(t *testing.T) {
	status := runtime.AccountStatus{
		Account: identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"},
		Owned:   true,
		Ready:   true,
		QoS: runtime.QoSStatus{
			QuotaEnabled:          true,
			OverQuota:             "wait",
			PerSecond:             10,
			Burst:                 20,
			DailyQuota:            1000,
			DailyUsed:             42,
			Tokens:                7,
			Throttled:             3,
			ThrottledByReason:     map[string]uint64{"rate": 2, "daily_quota": 1},
			QueueAgeSeconds:       0.5,
			QueueWaitCount:        4,
			QueueWaitSumSeconds:   1.5,
			InteractiveDispatched: 6,
			BulkDispatched:        10,
			QueueWaitBuckets:      make([]uint64, len(runtime.QueueWaitBuckets)),
			AdmissionPending:      2,
			AdmissionWaitingChats: 1,
		},
	}
	_, base := startServer(t, Config{
		Node:     "node-a",
		Addr:     "127.0.0.1:0",
		Accounts: func() []runtime.AccountStatus { return []runtime.AccountStatus{status} },
	})
	code, body := get(t, base+"/metrics", "")
	if code != 200 {
		t.Fatalf("metrics status = %d", code)
	}
	for _, want := range []string{
		`remilia_v2_account_throttled_total{account="a",node="node-a",platform="p",reason="rate",tenant="t"} 2`,
		`remilia_v2_account_throttled_total{account="a",node="node-a",platform="p",reason="daily_quota",tenant="t"} 1`,
		`remilia_v2_account_queue_age_seconds{account="a",node="node-a",platform="p",tenant="t"} 0.5`,
		`remilia_v2_account_quota_tokens{account="a",node="node-a",platform="p",tenant="t"} 7`,
		`remilia_v2_account_quota_used_today{account="a",node="node-a",platform="p",tenant="t"} 42`,
		`remilia_v2_events_by_class_total{account="a",class="interactive",node="node-a",platform="p",tenant="t"} 6`,
		`remilia_v2_events_by_class_total{account="a",class="bulk",node="node-a",platform="p",tenant="t"} 10`,
		`remilia_v2_event_queue_wait_seconds_count{account="a",node="node-a",platform="p",tenant="t"} 4`,
		`remilia_v2_account_admission_pending{account="a",node="node-a",platform="p",tenant="t"} 2`,
		`remilia_v2_account_admission_waiting_chats{account="a",node="node-a",platform="p",tenant="t"} 1`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("metrics missing %q\n%s", want, body)
		}
	}
}
