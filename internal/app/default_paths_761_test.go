package app

import (
	"path/filepath"
	"strings"
	"testing"
)

// 回归 #761：最小配置未显式指定的路径默认都在 data/v2 下，不写入 legacy data/。
func TestDefaultPathsUseDataV2Root761(t *testing.T) {
	raw := []byte(`version: 1
admin: {listen: "127.0.0.1:0"}
identity: {enabled: true}
observability: {coredump: {enabled: true}}
egress:
  enabled: true
  dlq_dir: data/v2/egress/dlq
  subscriptions:
    - name: audit
      url: "https://example.com/hook"
      secret: "secret"
accounts:
  - tenant: default
    platform: onebot
    account: "10001"
    onebot: {mode: reverse, listen: "127.0.0.1:0"}
`)
	cfg, err := ParseConfig(raw)
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	ac := cfg.Accounts[0]
	checks := map[string]string{
		"spool_dir":                ac.SpoolDir,
		"outbox_dir":               ac.OutboxDir,
		"state_dir":                ac.StateDir,
		"lease.dir":                cfg.HA.Lease.Dir,
		"egress.dlq_dir":           cfg.Egress.DLQDir,
		"identity.dir":             cfg.Identity.Dir,
		"coredump.dir":             cfg.Observability.CoreDump.Dir,
		"admin.audit_path":         cfg.Admin.AuditPath,
		"admin.idempotency_path":   cfg.Admin.IdempotencyPath,
		"handler_dlq_default_path": cfg.AccountDLQDirPath(ac),
	}
	for name, got := range checks {
		if !strings.HasPrefix(filepath.ToSlash(got), "data/v2/") {
			t.Errorf("%s = %q, want prefix data/v2/", name, got)
		}
	}
	want := map[string]string{
		"spool_dir":                filepath.Join("data", "v2", "default", "onebot", "10001", "spool"),
		"outbox_dir":               filepath.Join("data", "v2", "default", "onebot", "10001", "outbox"),
		"state_dir":                filepath.Join("data", "v2", "default", "onebot", "10001", "state"),
		"lease.dir":                filepath.Join("data", "v2", "lease"),
		"egress.dlq_dir":           filepath.Join("data", "v2", "egress", "dlq"),
		"identity.dir":             filepath.Join("data", "v2", "identity"),
		"coredump.dir":             filepath.Join("data", "v2", "coredump"),
		"admin.audit_path":         filepath.Join("data", "v2", "admin-audit.jsonl"),
		"admin.idempotency_path":   filepath.Join("data", "v2", "admin-idempotency.json"),
		"handler_dlq_default_path": filepath.Join("data", "v2", "default", "onebot", "10001", "dlq"),
	}
	for name, wantPath := range want {
		if got := filepath.ToSlash(checks[name]); got != filepath.ToSlash(wantPath) {
			t.Errorf("%s = %q, want %q", name, got, wantPath)
		}
	}

	// 显式配置路径不被改写。
	explicit := []byte(`version: 1
ha:
  lease: {backend: file, dir: custom/lease}
accounts:
  - tenant: default
    platform: onebot
    account: "10001"
    onebot: {mode: reverse, listen: "127.0.0.1:0"}
    spool_dir: custom/spool
    outbox_dir: custom/outbox
    state_dir: custom/state
dlq: {enabled: true, dir: custom/dlq}
`)
	cfg2, err := ParseConfig(explicit)
	if err != nil {
		t.Fatalf("ParseConfig explicit: %v", err)
	}
	if cfg2.Accounts[0].SpoolDir != "custom/spool" || cfg2.Accounts[0].OutboxDir != "custom/outbox" ||
		cfg2.Accounts[0].StateDir != "custom/state" || cfg2.HA.Lease.Dir != "custom/lease" {
		t.Fatalf("explicit paths rewritten: %+v lease=%q", cfg2.Accounts[0], cfg2.HA.Lease.Dir)
	}
	if got := cfg2.AccountDLQDirPath(cfg2.Accounts[0]); got != filepath.Join("custom/dlq", "default", "onebot", "10001") {
		t.Fatalf("explicit DLQ path = %q", got)
	}
}
