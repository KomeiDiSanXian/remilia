package app

import (
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/egress"
)

func TestConfigDLQRetentionDefaultsValidationAndDisabled648(t *testing.T) {
	body := `
accounts:
  - tenant: default
    platform: onebot
    account: "1"
    onebot: {mode: reverse, listen: "127.0.0.1:0"}
egress:
  enabled: true
  subscriptions:
    - name: audit
      url: "https://hooks.example.com/remilia"
      secret: "egress-secret"
  dlq_retention:
    max_bytes: 4096
    max_records: 7
    max_age: 24h
    archive_dir: data/archive
    max_archives: 2
  dlq_max_list_records: 55
dlq:
  enabled: true
  retention:
    max_bytes: 2048
    max_records: 3
    max_age: 1h
    archive_dir: data/handler-archive
    max_archives: 1
`
	cfg, err := ParseConfig([]byte(body))
	if err != nil {
		t.Fatalf("ParseConfig retention: %v", err)
	}
	egressPolicy, err := cfg.Egress.DLQRetention.Policy()
	if err != nil {
		t.Fatalf("egress Policy: %v", err)
	}
	if egressPolicy.MaxBytes != 4096 || egressPolicy.MaxRecords != 7 || egressPolicy.MaxAge != 24*time.Hour ||
		egressPolicy.ArchiveDir != "data/archive" || egressPolicy.MaxArchives != 2 || egressPolicy.Disabled {
		t.Fatalf("egress retention policy = %+v", egressPolicy)
	}
	if cfg.Egress.DLQMaxListRecords != 55 {
		t.Fatalf("egress dlq_max_list_records = %d, want 55", cfg.Egress.DLQMaxListRecords)
	}
	handlerPolicy, err := cfg.DLQ.Retention.Policy()
	if err != nil {
		t.Fatalf("handler Policy: %v", err)
	}
	if handlerPolicy.MaxBytes != 2048 || handlerPolicy.MaxRecords != 3 || handlerPolicy.MaxAge != time.Hour ||
		handlerPolicy.ArchiveDir != "data/handler-archive" || handlerPolicy.MaxArchives != 1 {
		t.Fatalf("handler retention policy = %+v", handlerPolicy)
	}

	// 默认值有界，不是无限增长。
	defaults, err := ParseConfig([]byte(`
accounts:
  - tenant: default
    platform: onebot
    account: "1"
    onebot: {mode: reverse, listen: "127.0.0.1:0"}
`))
	if err != nil {
		t.Fatal(err)
	}
	defPolicy, err := defaults.DLQ.Retention.Policy()
	if err != nil {
		t.Fatal(err)
	}
	wantDefault := egress.DefaultRetentionPolicy()
	if defPolicy.MaxBytes <= 0 || defPolicy.MaxRecords <= 0 || defPolicy.MaxAge <= 0 || defPolicy.MaxArchives <= 0 ||
		defPolicy.MaxBytes != wantDefault.MaxBytes || defPolicy.MaxRecords != wantDefault.MaxRecords {
		t.Fatalf("default handler retention = %+v, want bounded defaults %+v", defPolicy, wantDefault)
	}

	// 非法 max_age 在解析/校验阶段报错并指出字段。
	bad := strings.Replace(body, "max_age: 24h", "max_age: not-a-duration", 1)
	if _, err := ParseConfig([]byte(bad)); err == nil || !strings.Contains(err.Error(), "max_age") {
		t.Fatalf("invalid egress max_age err = %v, want max_age error", err)
	}
	badHandler := strings.Replace(body, "max_age: 1h", "max_age: bad", 1)
	if _, err := ParseConfig([]byte(badHandler)); err == nil || !strings.Contains(err.Error(), "max_age") {
		t.Fatalf("invalid handler max_age err = %v, want max_age error", err)
	}

	// disabled 显式关闭所有维度，只有显式配置才无界；Policy 返回 Disabled。
	disabled, err := ParseConfig([]byte(`
accounts:
  - tenant: default
    platform: onebot
    account: "1"
    onebot: {mode: reverse, listen: "127.0.0.1:0"}
dlq:
  enabled: true
  retention:
    disabled: true
`))
	if err != nil {
		t.Fatalf("disabled retention config: %v", err)
	}
	p, err := disabled.DLQ.Retention.Policy()
	if err != nil || !p.Disabled {
		t.Fatalf("disabled Policy = (%+v, %v), want Disabled", p, err)
	}
}
