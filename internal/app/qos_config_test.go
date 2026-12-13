package app

import (
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/qos"
)

const qosBaseConfig = `
accounts:
  - account: "10001"
    onebot: {listen: "127.0.0.1:8080"}
`

func TestQoSDefaults(t *testing.T) {
	cfg, err := ParseConfig([]byte(qosBaseConfig))
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	q := cfg.QoS
	if !q.FairEnabled() {
		t.Fatal("fair scheduling should be enabled by default")
	}
	if q.Workers != qos.DefaultWorkers || q.MaxBatch != qos.DefaultMaxBatch ||
		q.DispatchBatch != qos.DefaultDispatchBatch ||
		q.InteractiveWeight != 4 || q.BulkWeight != 1 ||
		q.DefaultWeight != 1 {
		t.Fatalf("unexpected QoS defaults: %+v", q)
	}
	if d, err := time.ParseDuration(q.ShardIdleTTL); err != nil || d != 5*time.Minute {
		t.Fatalf("shard_idle_ttl = %q", q.ShardIdleTTL)
	}
	if q.OverQuota != string(qos.OverQuotaWait) {
		t.Fatalf("over_quota = %q", q.OverQuota)
	}
	settings := q.Settings()
	if settings.QuotaEnabled() {
		t.Fatalf("quota should be disabled by default: %+v", settings)
	}
	if policy := q.FairPolicy(); policy == nil || policy.MaxBatch != qos.DefaultMaxBatch {
		t.Fatalf("FairPolicy = %+v", policy)
	}
}

func TestQoSCustomSettings(t *testing.T) {
	cfg, err := ParseConfig([]byte(qosBaseConfig + `
qos:
  enabled: true
  workers: 4
  default_weight: 2
  weights:
    "123456": 4
  max_batch: 16
  shard_idle_ttl: 90s
  dispatch_batch: 8
  interactive_weight: 6
  bulk_weight: 2
  per_second: 20
  burst: 40
  daily_quota: 1000
  over_quota: reject
`))
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	settings := cfg.QoS.Settings()
	if settings.Workers != 4 || settings.DefaultWeight != 2 || settings.MaxBatch != 16 ||
		settings.DispatchBatch != 8 || settings.InteractiveWeight != 6 || settings.BulkWeight != 2 {
		t.Fatalf("settings = %+v", settings)
	}
	if settings.ShardIdleTTL != 90*time.Second || settings.Weights["123456"] != 4 {
		t.Fatalf("settings = %+v", settings)
	}
	if settings.PerSecond != 20 || settings.Burst != 40 || settings.DailyQuota != 1000 {
		t.Fatalf("quota settings = %+v", settings)
	}
	if cfg.QoS.QuotaMode() != qos.OverQuotaReject {
		t.Fatalf("quota mode = %q", cfg.QoS.QuotaMode())
	}
	policy := cfg.QoS.FairPolicy()
	if policy == nil || policy.MaxBatch != 16 || policy.Weights["123456"] != 4 {
		t.Fatalf("FairPolicy = %+v", policy)
	}
}

func TestQoSDisabled(t *testing.T) {
	cfg, err := ParseConfig([]byte(qosBaseConfig + `
qos:
  enabled: false
  per_second: 10
`))
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	if cfg.QoS.FairEnabled() {
		t.Fatal("fair scheduling should be disabled")
	}
	if cfg.QoS.FairPolicy() != nil {
		t.Fatal("FairPolicy should be nil when disabled")
	}
}

func TestQoSValidation(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{"negative workers", "qos: {workers: -1}"},
		{"zero default weight", "qos: {default_weight: -1}"},
		{"zero weight entry", "qos: {weights: {\"1\": 0}}"},
		{"empty weight key", "qos: {weights: {\"\": 1}}"},
		{"negative max batch", "qos: {max_batch: -1}"},
		{"bad idle ttl", "qos: {shard_idle_ttl: soon}"},
		{"zero idle ttl", "qos: {shard_idle_ttl: 0s}"},
		{"negative dispatch batch", "qos: {dispatch_batch: -2}"},
		{"negative interactive weight", "qos: {interactive_weight: -1}"},
		{"negative bulk weight", "qos: {bulk_weight: -1}"},
		{"negative per second", "qos: {per_second: -1}"},
		{"burst without rate", "qos: {burst: 10}"},
		{"negative daily quota", "qos: {daily_quota: -1}"},
		{"bad over quota", "qos: {over_quota: drop}"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ParseConfig([]byte(qosBaseConfig + "\n" + tc.body + "\n")); err == nil {
				t.Fatalf("config should fail: %s", tc.body)
			}
		})
	}
}
