package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/control"
	"github.com/KomeiDiSanXian/remilia/v2/internal/app"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

func configWriteBody(level, format, token string) []byte {
	return []byte(fmt.Sprintf(`logging:
  level: %s
  format: %s
reload:
  enabled: false
  interval: 2s
accounts:
  - account: "10001"
    onebot:
      listen: "127.0.0.1:8080"
      token: %q
`, level, format, token))
}

func configWriteRichBody(level, token, secret, header, apiKey string) []byte {
	return []byte(fmt.Sprintf(`logging:
  level: %s
  format: text
reload:
  enabled: false
  interval: 1s
accounts:
  - account: "10001"
    onebot:
      listen: "127.0.0.1:8080"
      token: %q
      secret: %q
observability:
  tracing:
    headers:
      Authorization: %q
plugins:
  ai:
    api_key: %q
`, level, token, secret, header, apiKey))
}

func configWriteSchedulerReplayBody(level, timezone string, maxJobs int, replaySeed uint64) []byte {
	replay := ""
	if replaySeed > 0 {
		replay = fmt.Sprintf(`replay:
  deterministic: true
  seed: %d
  virtual_start: "2026-01-01"
  virtual_end: "2026-01-02"
`, replaySeed)
	}
	return []byte(fmt.Sprintf(`logging:
  level: %s
  format: text
reload:
  enabled: false
  interval: 2s
accounts:
  - account: "10001"
    onebot:
      listen: "127.0.0.1:8080"
      token: "scheduler-write-token"
scheduler:
  timezone: %q
  max_jobs: %d
%s`, level, timezone, maxJobs, replay))
}

type configWriteFixture struct {
	dir        string
	path       string
	initialRaw []byte
	initialCfg *Config
}

func newConfigWriteFixture(t *testing.T, initialRaw []byte) configWriteFixture {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, initialRaw, 0o600); err != nil {
		t.Fatalf("WriteFile initial: %v", err)
	}
	cfg, err := ParseConfig(initialRaw)
	if err != nil {
		t.Fatalf("ParseConfig initial: %v", err)
	}
	return configWriteFixture{dir: dir, path: path, initialRaw: initialRaw, initialCfg: cfg}
}

func newConfigWriteReloader(t *testing.T, path string, initial *Config, mutate func(*reloadOptions)) *configReloader {
	t.Helper()
	opts := reloadOptions{
		Enabled:  false,
		Path:     path,
		Interval: time.Second,
		Logger:   discardLogger(),
		Initial:  initial,
	}
	if mutate != nil {
		mutate(&opts)
	}
	r, err := newConfigReloader(opts)
	if err != nil {
		t.Fatalf("newConfigReloader: %v", err)
	}
	t.Cleanup(func() { r.Close() })
	return r
}

func startConfigWriteControlServer(t *testing.T, cfg control.Config) (*control.Server, string) {
	t.Helper()
	server, err := control.New(cfg)
	if err != nil {
		t.Fatalf("control.New: %v", err)
	}
	if err := server.Start(); err != nil {
		t.Fatalf("server.Start: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = server.Stop(ctx)
	})
	return server, "http://" + server.Addr()
}

func configWriteRequest(t *testing.T, method, url, token, key string, body []byte) (int, []byte, http.Header) {
	t.Helper()
	req, err := http.NewRequest(method, url, bytes.NewReader(body))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if key != "" {
		req.Header.Set(control.HeaderIdempotencyKey, key)
	}
	req.Header.Set("Content-Type", "application/yaml")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	return resp.StatusCode, raw, resp.Header
}

func assertNoConfigWriteTempFiles(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	for _, entry := range entries {
		if strings.Contains(entry.Name(), ".tmp-") {
			t.Fatalf("temp file left behind: %s", entry.Name())
		}
	}
}

func assertConfigWriteFile(t *testing.T, path string, want []byte) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile %s: %v", path, err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("file %s content mismatch:\ngot:  %s\nwant: %s", path, got, want)
	}
}

func assertConfigWriteOpKind(t *testing.T, err error, want control.OpErrorKind) {
	t.Helper()
	var op *control.OpError
	if !errors.As(err, &op) {
		t.Fatalf("error %v is not *control.OpError", err)
	}
	if op.Kind != want {
		t.Fatalf("OpError kind = %v, want %v (err=%v)", op.Kind, want, err)
	}
}

func configWriteHealthSnapshot(r *configReloader) control.ReloadStatus {
	return r.Health()
}

func configWriteHealthEqual(a, b control.ReloadStatus) bool {
	return a.Enabled == b.Enabled &&
		a.LastAttempt.Equal(b.LastAttempt) &&
		a.LastSuccess.Equal(b.LastSuccess) &&
		a.Error == b.Error &&
		strings.Join(a.RestartRequired, ",") == strings.Join(b.RestartRequired, ",")
}

// TestConfigWriteRequiresOwnerAndPersists 覆盖真实 control server + 配置文件 +
// configReloader 的 owner 持久化写入、RBAC 拒绝、热加载/重启段报告、备份与现有
// POST /api/v1/config/reload 行为保持。
func TestConfigWriteRequiresOwnerAndPersists(t *testing.T) {
	fx := newConfigWriteFixture(t, configWriteBody("info", "text", "old-onebot-token"))
	rec := &loggingRecorder{}
	reloader := newConfigWriteReloader(t, fx.path, fx.initialCfg, func(opts *reloadOptions) {
		opts.Apply = rec.apply
	})
	auditPath := filepath.Join(fx.dir, "audit.jsonl")
	audit, err := control.OpenFileAuditLog(auditPath)
	if err != nil {
		t.Fatalf("OpenFileAuditLog: %v", err)
	}
	t.Cleanup(func() { _ = audit.Close() })

	const (
		viewerToken   = "cmd-viewer-token"
		operatorToken = "cmd-operator-token"
		ownerToken    = "cmd-owner-token"
	)
	_, base := startConfigWriteControlServer(t, control.Config{
		Node: "node-config-write",
		Addr: "127.0.0.1:0",
		Tokens: []control.TokenRule{
			{Name: "viewer", Token: viewerToken, Role: control.RoleViewer},
			{Name: "operator", Token: operatorToken, Role: control.RoleOperator},
			{Name: "owner", Token: ownerToken, Role: control.RoleOwner},
		},
		AuditStore:   audit,
		Idempotency:  control.NewMemoryIdempotencyStore(time.Hour),
		ConfigReload: reloader.ReloadNow,
		ConfigWrite:  reloader.WriteConfig,
		Reload:       reloader.Health,
	})
	nextRaw := configWriteBody("debug", "json", "new-onebot-token")

	for _, token := range []string{viewerToken, operatorToken} {
		status, raw, _ := configWriteRequest(t, http.MethodPut, base+"/api/v1/config", token, "", nextRaw)
		if status != http.StatusForbidden {
			t.Fatalf("token %s config write = %d %s", token, status, raw)
		}
	}
	if rec.count() != 0 {
		t.Fatalf("denied config writes applied %d times", rec.count())
	}
	assertConfigWriteFile(t, fx.path, fx.initialRaw)
	if _, statErr := os.Stat(fx.path + ".bak"); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("denied write created backup: %v", statErr)
	}

	status, raw, header := configWriteRequest(t, http.MethodPut, base+"/api/v1/config", ownerToken, "", nextRaw)
	if status != http.StatusOK {
		t.Fatalf("owner config write = %d %s", status, raw)
	}
	if header.Get("Cache-Control") != "no-store" {
		t.Fatalf("cache-control = %q", header.Get("Cache-Control"))
	}
	var response control.MutationResponse
	if err := jsonx.Unmarshal(raw, &response); err != nil {
		t.Fatalf("decode response: %v (%s)", err, raw)
	}
	if response.Action != "config.write" || response.Target != "config" ||
		response.Actor != "owner" || response.Role != control.RoleOwner {
		t.Fatalf("unexpected response envelope: %+v", response)
	}
	configWrite := response.ConfigWrite
	if configWrite == nil || !configWrite.Persisted || !configWrite.Applied {
		t.Fatalf("config_write result = %+v", configWrite)
	}
	if got := strings.Join(configWrite.AppliedSections, ","); got != "logging" {
		t.Fatalf("applied_sections = %q, want logging", got)
	}
	if got := strings.Join(configWrite.RestartRequired, ","); got != "accounts" {
		t.Fatalf("restart_required = %q, want accounts", got)
	}
	if got := strings.Join(configWrite.ChangedSections, ","); got != "logging,accounts" {
		t.Fatalf("changed_sections = %q, want logging,accounts", got)
	}
	if configWrite.Status.LastSuccess.IsZero() || configWrite.Status.Error != "" {
		t.Fatalf("unexpected status: %+v", configWrite.Status)
	}
	byPath := make(map[string]control.ConfigChange, len(configWrite.Changes))
	for _, change := range configWrite.Changes {
		byPath[change.Path] = change
	}
	if got := byPath["logging.level"]; got.Previous != "info" || got.Current != "debug" || got.Redacted {
		t.Fatalf("logging.level change = %+v", got)
	}
	if got := byPath["accounts[0].onebot.token"]; !got.Redacted || got.Previous != "[redacted]" || got.Current != "[redacted]" {
		t.Fatalf("token change not redacted: %+v", got)
	}
	for _, secret := range []string{"old-onebot-token", "new-onebot-token", ownerToken, viewerToken, operatorToken} {
		if bytes.Contains(raw, []byte(secret)) {
			t.Fatalf("response leaked %q: %s", secret, raw)
		}
	}
	assertConfigWriteFile(t, fx.path, nextRaw)
	assertConfigWriteFile(t, fx.path+".bak", fx.initialRaw)
	assertNoConfigWriteTempFiles(t, fx.dir)
	if rec.count() != 1 {
		t.Fatalf("apply calls = %d, want 1", rec.count())
	}
	if got := rec.last(); got.Level != "debug" || got.Format != "json" {
		t.Fatalf("applied logging = %+v", got)
	}
	health := reloader.Health()
	if health.Error != "" || health.LastAttempt.IsZero() || health.LastSuccess.IsZero() ||
		strings.Join(health.RestartRequired, ",") != "accounts" {
		t.Fatalf("health after write = %+v", health)
	}

	// 手动 reload 继续读取新文件并按既有语义去重（不重复 apply），审计 action 不变。
	reloadResult, err := reloader.ReloadNow(context.Background())
	if err != nil || !reloadResult.Applied {
		t.Fatalf("ReloadNow after write = %+v, err=%v", reloadResult, err)
	}
	if rec.count() != 1 {
		t.Fatalf("ReloadNow re-applied identical written config: count=%d", rec.count())
	}
	status, raw, _ = configWriteRequest(t, http.MethodPost, base+"/api/v1/config/reload", ownerToken, "", nil)
	if status != http.StatusOK {
		t.Fatalf("POST config/reload = %d %s", status, raw)
	}
	var reloadResp control.MutationResponse
	if err := jsonx.Unmarshal(raw, &reloadResp); err != nil {
		t.Fatalf("decode reload: %v", err)
	}
	if reloadResp.Action != "config.reload" || reloadResp.Config == nil || !reloadResp.Config.Applied {
		t.Fatalf("config reload response changed: %+v", reloadResp)
	}
	if rec.count() != 1 {
		t.Fatalf("config reload re-applied: count=%d", rec.count())
	}

	auditFile, err := os.ReadFile(auditPath)
	if err != nil {
		t.Fatalf("ReadFile audit: %v", err)
	}
	for _, secret := range []string{"old-onebot-token", "new-onebot-token", ownerToken, viewerToken, operatorToken} {
		if bytes.Contains(auditFile, []byte(secret)) {
			t.Fatalf("audit leaked %q:\n%s", secret, auditFile)
		}
	}
	if !bytes.Contains(auditFile, []byte(`"action":"config.write"`)) || !bytes.Contains(auditFile, []byte(`[redacted]`)) {
		t.Fatalf("audit file missing config.write redaction:\n%s", auditFile)
	}
}

// TestConfigWriteValidationRollsBack 覆盖非法 YAML、schema、未知字段、插件
// manifest/ConfigSchema 校验失败时返回 4xx 且磁盘、备份、运行期与 reload health 不变；
// 也覆盖空请求体和最小合法配置边界。
func TestConfigWriteValidationRollsBack(t *testing.T) {
	cases := []struct {
		name       string
		body       func(fx configWriteFixture) []byte
		mutate     func(*reloadOptions)
		wantStatus int
		wantCode   string
		wantError  string
		secrets    []string
	}{
		{
			name:       "invalid yaml",
			body:       func(configWriteFixture) []byte { return []byte("logging: [unterminated\n") },
			wantStatus: http.StatusConflict, wantCode: "config_rejected",
		},
		{
			name: "schema validation error",
			body: func(configWriteFixture) []byte {
				return configWriteBody("verbose", "text", "validation-secret-token")
			},
			wantStatus: http.StatusConflict, wantCode: "config_rejected",
			wantError: "logging.level", secrets: []string{"validation-secret-token", "old-onebot-token"},
		},
		{
			name: "unknown field",
			body: func(fx configWriteFixture) []byte {
				return append(append([]byte(nil), configWriteBody("debug", "text", "new-token")...), []byte("bogus_field: true\n")...)
			},
			wantStatus: http.StatusConflict, wantCode: "config_rejected",
		},
		{
			name: "plugin manifest validation",
			body: func(configWriteFixture) []byte {
				return []byte(`logging:
  level: debug
  format: text
accounts:
  - account: "10001"
    onebot: {listen: "127.0.0.1:8080"}
plugins:
  bogus: {enabled: true}
`)
			},
			mutate: func(opts *reloadOptions) {
				opts.Validate = func(next *Config) error {
					if _, ok := next.Plugins["bogus"]; ok {
						return errors.New("config: plugins.bogus has no registered plugin manifest")
					}
					return nil
				}
			},
			wantStatus: http.StatusConflict, wantCode: "config_rejected", wantError: "plugins.bogus",
		},
		{
			name: "plugin schema validation redacts error",
			body: func(configWriteFixture) []byte {
				return configWriteBody("debug", "text", "plugin-schema-secret")
			},
			mutate: func(opts *reloadOptions) {
				opts.WriteValidate = func(next *Config) error {
					return fmt.Errorf("plugin schema rejected token %s", next.Accounts[0].OneBot.Token)
				}
			},
			wantStatus: http.StatusConflict, wantCode: "config_rejected",
			wantError: "plugin schema rejected token [redacted]",
			secrets:   []string{"plugin-schema-secret", "old-onebot-token"},
		},
		{
			name:       "empty body",
			body:       func(configWriteFixture) []byte { return []byte("\n\t") },
			wantStatus: http.StatusBadRequest, wantCode: "invalid",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fx := newConfigWriteFixture(t, configWriteBody("info", "text", "old-onebot-token"))
			rec := &loggingRecorder{}
			reloader := newConfigWriteReloader(t, fx.path, fx.initialCfg, func(opts *reloadOptions) {
				opts.Apply = rec.apply
				if tc.mutate != nil {
					tc.mutate(opts)
				}
			})
			beforeHealth := configWriteHealthSnapshot(reloader)
			auditPath := filepath.Join(fx.dir, "audit.jsonl")
			audit, err := control.OpenFileAuditLog(auditPath)
			if err != nil {
				t.Fatalf("OpenFileAuditLog: %v", err)
			}
			t.Cleanup(func() { _ = audit.Close() })
			_, base := startConfigWriteControlServer(t, control.Config{
				Node:        "node-config-invalid",
				Addr:        "127.0.0.1:0",
				Tokens:      []control.TokenRule{{Name: "owner", Token: "owner-token", Role: control.RoleOwner}},
				AuditStore:  audit,
				ConfigWrite: reloader.WriteConfig,
				Reload:      reloader.Health,
			})
			body := tc.body(fx)
			status, raw, _ := configWriteRequest(t, http.MethodPut, base+"/api/v1/config", "owner-token", "", body)
			if status != tc.wantStatus {
				t.Fatalf("status = %d, want %d: %s", status, tc.wantStatus, raw)
			}
			var errorResp struct {
				Error string `json:"error"`
				Code  string `json:"code"`
			}
			if err := jsonx.Unmarshal(raw, &errorResp); err != nil {
				t.Fatalf("decode error: %v (%s)", err, raw)
			}
			if errorResp.Code != tc.wantCode {
				t.Fatalf("error code = %q, want %q (%+v)", errorResp.Code, tc.wantCode, errorResp)
			}
			if tc.wantError != "" && !strings.Contains(errorResp.Error, tc.wantError) {
				t.Fatalf("error = %q, want substring %q", errorResp.Error, tc.wantError)
			}
			for _, secret := range append(tc.secrets, "owner-token") {
				if strings.Contains(string(raw), secret) {
					t.Fatalf("response leaked secret %q: %s", secret, raw)
				}
				auditRaw, err := os.ReadFile(auditPath)
				if err != nil {
					t.Fatalf("ReadFile audit: %v", err)
				}
				if bytes.Contains(auditRaw, []byte(secret)) {
					t.Fatalf("audit leaked secret %q:\n%s", secret, auditRaw)
				}
			}
			assertConfigWriteFile(t, fx.path, fx.initialRaw)
			if _, statErr := os.Stat(fx.path + ".bak"); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("rejected write created/changed backup: %v", statErr)
			}
			assertNoConfigWriteTempFiles(t, fx.dir)
			if rec.count() != 0 {
				t.Fatalf("rejected write applied %d times", rec.count())
			}
			if afterHealth := configWriteHealthSnapshot(reloader); !configWriteHealthEqual(beforeHealth, afterHealth) {
				t.Fatalf("rejected write changed reload health: before=%+v after=%+v", beforeHealth, afterHealth)
			}
		})
	}

	t.Run("minimal valid config edge", func(t *testing.T) {
		fx := newConfigWriteFixture(t, configWriteBody("info", "text", "old-onebot-token"))
		rec := &loggingRecorder{}
		reloader := newConfigWriteReloader(t, fx.path, fx.initialCfg, func(opts *reloadOptions) {
			opts.Apply = rec.apply
		})
		_, base := startConfigWriteControlServer(t, control.Config{
			Node:        "node-config-minimal",
			Addr:        "127.0.0.1:0",
			Tokens:      []control.TokenRule{{Name: "owner", Token: "owner-token", Role: control.RoleOwner}},
			Audit:       func(control.AuditEvent) {},
			ConfigWrite: reloader.WriteConfig,
		})
		minimal := []byte(`accounts:
  - account: "10001"
    onebot: {listen: "127.0.0.1:8080"}
`)
		status, raw, _ := configWriteRequest(t, http.MethodPut, base+"/api/v1/config", "owner-token", "", minimal)
		if status != http.StatusOK {
			t.Fatalf("minimal config write = %d %s", status, raw)
		}
		var response control.MutationResponse
		if err := jsonx.Unmarshal(raw, &response); err != nil {
			t.Fatalf("decode response: %v", err)
		}
		if response.ConfigWrite == nil || !response.ConfigWrite.Persisted || !response.ConfigWrite.Applied {
			t.Fatalf("minimal result = %+v", response.ConfigWrite)
		}
		if len(response.ConfigWrite.AppliedSections) != 0 {
			t.Fatalf("minimal applied sections = %v, want none", response.ConfigWrite.AppliedSections)
		}
		if got := strings.Join(response.ConfigWrite.RestartRequired, ","); got != "accounts" {
			t.Fatalf("minimal restart_required = %q, want accounts", got)
		}
		byPath := make(map[string]control.ConfigChange, len(response.ConfigWrite.Changes))
		for _, change := range response.ConfigWrite.Changes {
			byPath[change.Path] = change
		}
		if got := byPath["accounts[0].onebot.token"]; !got.Redacted || got.Previous != "[redacted]" || got.Current != "" {
			t.Fatalf("removed token diff = %+v", got)
		}
		if bytes.Contains(raw, []byte("old-onebot-token")) {
			t.Fatalf("response leaked old token: %s", raw)
		}
		assertConfigWriteFile(t, fx.path, minimal)
		assertConfigWriteFile(t, fx.path+".bak", fx.initialRaw)
		assertNoConfigWriteTempFiles(t, fx.dir)
		if rec.count() != 1 {
			t.Fatalf("apply calls = %d, want 1", rec.count())
		}
	})
}

// TestConfigWriteAuditedAndIdempotent 覆盖敏感值在响应/审计/日志 fallback 中
// 全部脱敏、Idempotency-Key 重放/冲突，以及重启后持久化配置与幂等记录恢复。
func TestConfigWriteAuditedAndIdempotent(t *testing.T) {
	initialRaw := configWriteRichBody("info", "old-token", "old-secret", "Bearer old-header", "old-api-key")
	nextRaw := configWriteRichBody("debug", "new-token", "new-secret", "Bearer new-header", "new-api-key")
	secrets := []string{
		"old-token", "new-token", "old-secret", "new-secret",
		"Bearer old-header", "Bearer new-header", "old-header", "new-header",
		"old-api-key", "new-api-key",
	}
	fx := newConfigWriteFixture(t, initialRaw)
	rec := &loggingRecorder{}
	reloader := newConfigWriteReloader(t, fx.path, fx.initialCfg, func(opts *reloadOptions) {
		opts.Apply = rec.apply
	})
	auditPath := filepath.Join(fx.dir, "audit.jsonl")
	audit, err := control.OpenFileAuditLog(auditPath)
	if err != nil {
		t.Fatalf("OpenFileAuditLog: %v", err)
	}
	t.Cleanup(func() { _ = audit.Close() })
	idempotencyPath := filepath.Join(fx.dir, "idempotency.json")
	idemStore, err := control.OpenFileIdempotencyStore(idempotencyPath, time.Hour)
	if err != nil {
		t.Fatalf("OpenFileIdempotencyStore: %v", err)
	}
	const ownerToken = "cmd-owner-token"
	server, base := startConfigWriteControlServer(t, control.Config{
		Node:        "node-config-audit",
		Addr:        "127.0.0.1:0",
		Tokens:      []control.TokenRule{{Name: "owner", Token: ownerToken, Role: control.RoleOwner}},
		AuditStore:  audit,
		Idempotency: idemStore,
		ConfigWrite: reloader.WriteConfig,
		Reload:      reloader.Health,
	})

	status, raw, _ := configWriteRequest(t, http.MethodPut, base+"/api/v1/config", ownerToken, "cfg-audit-key", nextRaw)
	if status != http.StatusOK {
		t.Fatalf("owner write = %d %s", status, raw)
	}
	firstBody := append([]byte(nil), raw...)
	for _, secret := range append(append([]string(nil), secrets...), ownerToken) {
		if bytes.Contains(raw, []byte(secret)) {
			t.Fatalf("response leaked %q: %s", secret, raw)
		}
	}
	var response control.MutationResponse
	if err := jsonx.Unmarshal(raw, &response); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if response.ConfigWrite == nil || !response.ConfigWrite.Persisted || !response.ConfigWrite.Applied {
		t.Fatalf("config write result = %+v", response.ConfigWrite)
	}
	byPath := make(map[string]control.ConfigChange, len(response.ConfigWrite.Changes))
	for _, change := range response.ConfigWrite.Changes {
		byPath[change.Path] = change
	}
	for _, path := range []string{
		"accounts[0].onebot.token",
		"accounts[0].onebot.secret",
		"observability.tracing.headers.Authorization",
		"plugins.ai.api_key",
	} {
		change, ok := byPath[path]
		if !ok || !change.Redacted || change.Previous != "[redacted]" || change.Current != "[redacted]" {
			t.Fatalf("secret change %q not redacted: %+v", path, change)
		}
	}
	if change := byPath["logging.level"]; change.Previous != "info" || change.Current != "debug" || change.Redacted {
		t.Fatalf("non-secret change = %+v", change)
	}
	auditRaw, err := os.ReadFile(auditPath)
	if err != nil {
		t.Fatalf("ReadFile audit: %v", err)
	}
	for _, secret := range append(append([]string(nil), secrets...), ownerToken) {
		if bytes.Contains(auditRaw, []byte(secret)) {
			t.Fatalf("audit leaked %q:\n%s", secret, auditRaw)
		}
	}
	if !bytes.Contains(auditRaw, []byte(`"action":"config.write"`)) || !bytes.Contains(auditRaw, []byte(`[redacted]`)) {
		t.Fatalf("audit missing config.write redaction:\n%s", auditRaw)
	}

	// /api/v1/logs 查询返回结构化脱敏摘要。
	status, logsRaw, _ := configWriteRequest(t, http.MethodGet, base+"/api/v1/logs?action=config.write&result=success", ownerToken, "", nil)
	if status != http.StatusOK {
		t.Fatalf("logs = %d %s", status, logsRaw)
	}
	for _, secret := range append(append([]string(nil), secrets...), ownerToken) {
		if bytes.Contains(logsRaw, []byte(secret)) {
			t.Fatalf("logs leaked %q: %s", secret, logsRaw)
		}
	}
	var logs struct {
		Events []control.AuditEvent `json:"events"`
	}
	if err := jsonx.Unmarshal(logsRaw, &logs); err != nil {
		t.Fatalf("decode logs: %v", err)
	}
	if len(logs.Events) == 0 || logs.Events[0].Config == nil || len(logs.Events[0].Config.Changes) == 0 {
		t.Fatalf("logs events missing config summary: %+v", logs.Events)
	}

	// 重放返回原始响应，不重新写入/应用。
	replayStatus, replayRaw, replayHeader := configWriteRequest(t, http.MethodPut, base+"/api/v1/config", ownerToken, "cfg-audit-key", nextRaw)
	if replayStatus != http.StatusOK || replayHeader.Get(control.HeaderIdempotent) != "true" {
		t.Fatalf("replay = %d headers=%v %s", replayStatus, replayHeader, replayRaw)
	}
	if !bytes.Equal(replayRaw, firstBody) {
		t.Fatalf("replay body mismatch")
	}
	if rec.count() != 1 {
		t.Fatalf("replay applied config again: count=%d", rec.count())
	}
	// 同一 key 不同 payload（合法或非法）都冲突，不触发写入。
	for _, body := range [][]byte{configWriteRichBody("warn", "third-token", "x", "y", "z"), []byte("logging: [bad\n")} {
		status, raw, _ := configWriteRequest(t, http.MethodPut, base+"/api/v1/config", ownerToken, "cfg-audit-key", body)
		if status != http.StatusConflict {
			t.Fatalf("conflict = %d %s", status, raw)
		}
		var conflictResp struct {
			Code string `json:"code"`
		}
		if err := jsonx.Unmarshal(raw, &conflictResp); err != nil || conflictResp.Code != "idempotency_conflict" {
			t.Fatalf("conflict code = %q err=%v body=%s", conflictResp.Code, err, raw)
		}
	}
	if rec.count() != 1 {
		t.Fatalf("conflict applied config: count=%d", rec.count())
	}
	assertConfigWriteFile(t, fx.path, nextRaw)
	assertConfigWriteFile(t, fx.path+".bak", initialRaw)

	// 模拟进程重启：重新加载持久化配置文件，重新打开幂等存储并重建 server。
	if err := server.Stop(context.Background()); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	loaded, err := LoadConfig(fx.path)
	if err != nil {
		t.Fatalf("LoadConfig persisted: %v", err)
	}
	if loaded.Logging.Level != "debug" || loaded.Accounts[0].OneBot.Token != "new-token" {
		t.Fatalf("persisted config not loaded after restart: %+v %+v", loaded.Logging, loaded.Accounts[0].OneBot)
	}
	rec2 := &loggingRecorder{}
	var writerCalls atomic.Int32
	reloader2 := newConfigWriteReloader(t, fx.path, loaded, func(opts *reloadOptions) {
		opts.Apply = rec2.apply
		opts.WriteOps = &app.ConfigWriteOps{
			BeforeRename: func(_, _ string) error {
				writerCalls.Add(1)
				return nil
			},
		}
	})
	store2, err := control.OpenFileIdempotencyStore(idempotencyPath, time.Hour)
	if err != nil {
		t.Fatalf("reopen idempotency: %v", err)
	}
	_, base2 := startConfigWriteControlServer(t, control.Config{
		Node:        "node-config-audit-restarted",
		Addr:        "127.0.0.1:0",
		Tokens:      []control.TokenRule{{Name: "owner", Token: ownerToken, Role: control.RoleOwner}},
		Audit:       func(control.AuditEvent) {},
		Idempotency: store2,
		ConfigWrite: reloader2.WriteConfig,
		Reload:      reloader2.Health,
	})
	afterRestartStatus, afterRestartRaw, afterRestartHeader := configWriteRequest(t, http.MethodPut, base2+"/api/v1/config", ownerToken, "cfg-audit-key", nextRaw)
	if afterRestartStatus != http.StatusOK || afterRestartHeader.Get(control.HeaderIdempotent) != "true" {
		t.Fatalf("restart replay = %d headers=%v %s", afterRestartStatus, afterRestartHeader, afterRestartRaw)
	}
	if !bytes.Equal(afterRestartRaw, firstBody) {
		t.Fatalf("restart replay body mismatch")
	}
	if rec2.count() != 0 || writerCalls.Load() != 0 {
		t.Fatalf("restart replay rewrote config: apply=%d writer=%d", rec2.count(), writerCalls.Load())
	}
	afterRestartConflict, conflictRaw, _ := configWriteRequest(t, http.MethodPut, base2+"/api/v1/config", ownerToken, "cfg-audit-key", configWriteRichBody("warn", "third-token", "x", "y", "z"))
	if afterRestartConflict != http.StatusConflict || !bytes.Contains(conflictRaw, []byte("idempotency_conflict")) {
		t.Fatalf("restart conflict = %d %s", afterRestartConflict, conflictRaw)
	}
	if rec2.count() != 0 || writerCalls.Load() != 0 {
		t.Fatalf("restart conflict invoked writer: apply=%d writer=%d", rec2.count(), writerCalls.Load())
	}
	// 新 key 在重启后的实例上正常写入并应用。
	thirdRaw := configWriteRichBody("warn", "third-token", "third-secret", "Bearer third-header", "third-api-key")
	status, raw, _ = configWriteRequest(t, http.MethodPut, base2+"/api/v1/config", ownerToken, "cfg-audit-key-2", thirdRaw)
	if status != http.StatusOK {
		t.Fatalf("post-restart write = %d %s", status, raw)
	}
	if rec2.count() != 1 || writerCalls.Load() == 0 {
		t.Fatalf("post-restart write did not persist/apply: apply=%d writer=%d", rec2.count(), writerCalls.Load())
	}
	assertConfigWriteFile(t, fx.path, thirdRaw)
	assertConfigWriteFile(t, fx.path+".bak", nextRaw)
	assertNoConfigWriteTempFiles(t, fx.dir)

	// fallback 标准日志不得泄露配置密钥（无 AuditStore）。
	t.Run("fallback log redacts config secrets", func(t *testing.T) {
		var buf bytes.Buffer
		oldOutput, oldFlags := log.Writer(), log.Flags()
		log.SetOutput(&buf)
		log.SetFlags(0)
		t.Cleanup(func() {
			log.SetOutput(oldOutput)
			log.SetFlags(oldFlags)
		})
		fxFallback := newConfigWriteFixture(t, initialRaw)
		recFallback := &loggingRecorder{}
		reloaderFallback := newConfigWriteReloader(t, fxFallback.path, fxFallback.initialCfg, func(opts *reloadOptions) {
			opts.Apply = recFallback.apply
		})
		_, baseFallback := startConfigWriteControlServer(t, control.Config{
			Node:        "node-config-fallback",
			Addr:        "127.0.0.1:0",
			Tokens:      []control.TokenRule{{Name: "owner", Token: ownerToken, Role: control.RoleOwner}},
			ConfigWrite: reloaderFallback.WriteConfig,
		})
		status, raw, _ := configWriteRequest(t, http.MethodPut, baseFallback+"/api/v1/config", ownerToken, "", nextRaw)
		if status != http.StatusOK {
			t.Fatalf("fallback write = %d %s", status, raw)
		}
		if strings.Contains(buf.String(), `"action":"config.write"`) == false ||
			strings.Contains(buf.String(), `[redacted]`) == false {
			t.Fatalf("fallback log missing config audit redaction: %q", buf.String())
		}
		for _, secret := range append(append([]string(nil), secrets...), ownerToken) {
			if strings.Contains(buf.String(), secret) {
				t.Fatalf("fallback log leaked %q: %q", secret, buf.String())
			}
		}
		// 校验失败路径的 fallback 日志也不泄露提交配置里的敏感值。
		invalid := []byte("logging:\n  level: verbose\naccounts:\n  - account: \"10001\"\n    onebot: {listen: \"127.0.0.1:8080\", token: rejected-fallback-secret}\n")
		status, raw, _ = configWriteRequest(t, http.MethodPut, baseFallback+"/api/v1/config", ownerToken, "", invalid)
		if status != http.StatusConflict {
			t.Fatalf("invalid fallback write = %d %s", status, raw)
		}
		if strings.Contains(buf.String(), "rejected-fallback-secret") || strings.Contains(string(raw), "rejected-fallback-secret") {
			t.Fatalf("rejected fallback leaked secret: log=%q response=%s", buf.String(), raw)
		}
	})
}

// TestConfigWriteAtomicFailureRollsBack 覆盖写失败/rename 失败/应用失败/取消时
// 文件、备份、临时文件与 reloader 状态回滚，并验证恢复后重试成功。
func TestConfigWriteAtomicFailureRollsBack(t *testing.T) {
	nextRaw := configWriteBody("debug", "json", "new-onebot-token")

	t.Run("write temp failure", func(t *testing.T) {
		fx := newConfigWriteFixture(t, configWriteBody("info", "text", "old-onebot-token"))
		rec := &loggingRecorder{}
		reloader := newConfigWriteReloader(t, fx.path, fx.initialCfg, func(opts *reloadOptions) {
			opts.Apply = rec.apply
			opts.WriteOps = &app.ConfigWriteOps{
				WriteTemp: func(string, string, []byte, os.FileMode) (string, error) {
					return "", errors.New("disk full")
				},
			}
		})
		beforeHealth := reloader.Health()
		_, err := reloader.WriteConfig(context.Background(), nextRaw)
		if err == nil {
			t.Fatal("write temp failure should fail")
		}
		assertConfigWriteOpKind(t, err, control.OpInternal)
		if !strings.Contains(err.Error(), "disk full") {
			t.Fatalf("error = %v", err)
		}
		if rec.count() != 0 {
			t.Fatalf("apply calls = %d, want 0", rec.count())
		}
		assertConfigWriteFile(t, fx.path, fx.initialRaw)
		if _, statErr := os.Stat(fx.path + ".bak"); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("backup should not exist after write temp failure: %v", statErr)
		}
		assertNoConfigWriteTempFiles(t, fx.dir)
		if after := reloader.Health(); !configWriteHealthEqual(beforeHealth, after) {
			t.Fatalf("health changed on failure: before=%+v after=%+v", beforeHealth, after)
		}
		// 恢复后重试成功。
		reloader.writeOps = nil
		if _, err := reloader.WriteConfig(context.Background(), nextRaw); err != nil {
			t.Fatalf("retry WriteConfig: %v", err)
		}
		assertConfigWriteFile(t, fx.path, nextRaw)
		assertConfigWriteFile(t, fx.path+".bak", fx.initialRaw)
		assertNoConfigWriteTempFiles(t, fx.dir)
		if rec.count() != 1 {
			t.Fatalf("apply calls after retry = %d, want 1", rec.count())
		}
	})

	t.Run("target rename failure", func(t *testing.T) {
		fx := newConfigWriteFixture(t, configWriteBody("info", "text", "old-onebot-token"))
		rec := &loggingRecorder{}
		var calls atomic.Int32
		reloader := newConfigWriteReloader(t, fx.path, fx.initialCfg, func(opts *reloadOptions) {
			opts.Apply = rec.apply
			opts.WriteOps = &app.ConfigWriteOps{
				Rename: func(oldPath, newPath string) error {
					if newPath == fx.path && calls.Add(1) == 1 {
						return errors.New("simulated rename failure")
					}
					return os.Rename(oldPath, newPath)
				},
			}
		})
		beforeHealth := reloader.Health()
		_, err := reloader.WriteConfig(context.Background(), nextRaw)
		if err == nil {
			t.Fatal("rename failure should fail")
		}
		assertConfigWriteOpKind(t, err, control.OpInternal)
		if rec.count() != 0 {
			t.Fatalf("apply calls = %d, want 0", rec.count())
		}
		assertConfigWriteFile(t, fx.path, fx.initialRaw)
		assertConfigWriteFile(t, fx.path+".bak", fx.initialRaw)
		assertNoConfigWriteTempFiles(t, fx.dir)
		if after := reloader.Health(); !configWriteHealthEqual(beforeHealth, after) {
			t.Fatalf("health changed on rename failure: before=%+v after=%+v", beforeHealth, after)
		}
		reloader.writeOps = nil
		if _, err := reloader.WriteConfig(context.Background(), nextRaw); err != nil {
			t.Fatalf("retry WriteConfig: %v", err)
		}
		assertConfigWriteFile(t, fx.path, nextRaw)
		assertConfigWriteFile(t, fx.path+".bak", fx.initialRaw)
		assertNoConfigWriteTempFiles(t, fx.dir)
		if rec.count() != 1 {
			t.Fatalf("apply calls after retry = %d, want 1", rec.count())
		}
	})

	t.Run("apply failure rolls back file and reloader state and redacts error", func(t *testing.T) {
		fx := newConfigWriteFixture(t, configWriteBody("info", "text", "old-onebot-token"))
		reloader := newConfigWriteReloader(t, fx.path, fx.initialCfg, func(opts *reloadOptions) {
			opts.Apply = func(next *Config) error {
				return fmt.Errorf("apply failed for token %s and old token old-onebot-token", next.Accounts[0].OneBot.Token)
			}
		})
		beforeHealth := reloader.Health()
		_, err := reloader.WriteConfig(context.Background(), nextRaw)
		if err == nil {
			t.Fatal("apply failure should fail")
		}
		assertConfigWriteOpKind(t, err, control.OpConflict)
		if !strings.Contains(err.Error(), "[redacted]") || strings.Contains(err.Error(), "new-onebot-token") ||
			strings.Contains(err.Error(), "old-onebot-token") {
			t.Fatalf("apply error not redacted: %v", err)
		}
		assertConfigWriteFile(t, fx.path, fx.initialRaw)
		assertConfigWriteFile(t, fx.path+".bak", fx.initialRaw)
		assertNoConfigWriteTempFiles(t, fx.dir)
		if after := reloader.Health(); !configWriteHealthEqual(beforeHealth, after) {
			t.Fatalf("health changed on apply failure: before=%+v after=%+v", beforeHealth, after)
		}
		reloader.mu.Lock()
		if reloader.current == nil || reloader.current.Logging.Level != "info" || reloader.lastApplied != nil {
			t.Fatalf("reloader state changed on apply failure: current=%+v lastApplied=%q", reloader.current, reloader.lastApplied)
		}
		reloader.mu.Unlock()
		// 恢复 apply 后重试成功。
		reloader.apply = func(*Config) error { return nil }
		if _, err := reloader.WriteConfig(context.Background(), nextRaw); err != nil {
			t.Fatalf("retry WriteConfig: %v", err)
		}
		assertConfigWriteFile(t, fx.path, nextRaw)
		assertConfigWriteFile(t, fx.path+".bak", fx.initialRaw)
		assertNoConfigWriteTempFiles(t, fx.dir)
		health := reloader.Health()
		if health.Error != "" || health.LastSuccess.IsZero() || strings.Join(health.RestartRequired, ",") != "accounts" {
			t.Fatalf("health after retry = %+v", health)
		}
	})

	t.Run("canceled HTTP request rolls back and is not cached", func(t *testing.T) {
		fx := newConfigWriteFixture(t, configWriteBody("info", "text", "old-onebot-token"))
		rec := &loggingRecorder{}
		atTarget := make(chan struct{})
		var once sync.Once
		reloader := newConfigWriteReloader(t, fx.path, fx.initialCfg, func(opts *reloadOptions) {
			opts.Apply = rec.apply
			opts.WriteOps = &app.ConfigWriteOps{
				BeforeRenameCtx: func(ctx context.Context, tempPath, target string) error {
					if target == fx.path {
						once.Do(func() { close(atTarget) })
						<-ctx.Done()
						return ctx.Err()
					}
					return nil
				},
			}
		})
		beforeHealth := reloader.Health()
		auditCh := make(chan control.AuditEvent, 4)
		idempotency := control.NewMemoryIdempotencyStore(time.Hour)
		_, base := startConfigWriteControlServer(t, control.Config{
			Node:        "node-config-cancel",
			Addr:        "127.0.0.1:0",
			Audit:       func(event control.AuditEvent) { auditCh <- event },
			Idempotency: idempotency,
			ConfigWrite: reloader.WriteConfig,
		})
		reqCtx, cancel := context.WithCancel(context.Background())
		requestDone := make(chan error, 1)
		go func() {
			req, err := http.NewRequestWithContext(reqCtx, http.MethodPut, base+"/api/v1/config", bytes.NewReader(nextRaw))
			if err != nil {
				requestDone <- err
				return
			}
			req.Header.Set(control.HeaderIdempotencyKey, "cancel-http-key")
			resp, err := http.DefaultClient.Do(req)
			if err == nil {
				_ = resp.Body.Close()
			}
			requestDone <- err
		}()
		select {
		case <-atTarget:
		case <-time.After(5 * time.Second):
			t.Fatal("config write did not reach target rename (deadlock guard)")
		}
		cancel()
		select {
		case <-requestDone:
			// 客户端取消后请求通常以 context canceled 结束；无论客户端错误类型如何，
			// 服务端都必须回滚文件、记录超时审计且不写幂等记录。
		case <-time.After(5 * time.Second):
			t.Fatal("canceled HTTP request did not return (deadlock guard)")
		}
		var audit control.AuditEvent
		select {
		case audit = <-auditCh:
		case <-time.After(5 * time.Second):
			t.Fatal("canceled config write produced no audit event (deadlock guard)")
		}
		if audit.Action != "config.write" || audit.Result != control.AuditResultTimeout || audit.Status != http.StatusRequestTimeout {
			t.Fatalf("canceled audit = %+v", audit)
		}
		if _, found := idempotency.Get("cancel-http-key"); found {
			t.Fatal("canceled HTTP config write was cached in idempotency store")
		}
		if rec.count() != 0 {
			t.Fatalf("canceled HTTP config write applied %d times", rec.count())
		}
		assertConfigWriteFile(t, fx.path, fx.initialRaw)
		assertConfigWriteFile(t, fx.path+".bak", fx.initialRaw)
		assertNoConfigWriteTempFiles(t, fx.dir)
		if after := reloader.Health(); !configWriteHealthEqual(beforeHealth, after) {
			t.Fatalf("canceled HTTP write changed health: before=%+v after=%+v", beforeHealth, after)
		}
	})

	t.Run("cancellation leaves file unchanged", func(t *testing.T) {
		fx := newConfigWriteFixture(t, configWriteBody("info", "text", "old-onebot-token"))
		rec := &loggingRecorder{}
		reloader := newConfigWriteReloader(t, fx.path, fx.initialCfg, func(opts *reloadOptions) {
			opts.Apply = rec.apply
		})
		beforeHealth := reloader.Health()
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := reloader.WriteConfig(ctx, nextRaw)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled error = %v", err)
		}
		if rec.count() != 0 {
			t.Fatalf("canceled write applied %d times", rec.count())
		}
		assertConfigWriteFile(t, fx.path, fx.initialRaw)
		if _, statErr := os.Stat(fx.path + ".bak"); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("canceled write created backup: %v", statErr)
		}
		assertNoConfigWriteTempFiles(t, fx.dir)
		if after := reloader.Health(); !configWriteHealthEqual(beforeHealth, after) {
			t.Fatalf("canceled write changed health: before=%+v after=%+v", beforeHealth, after)
		}

		reloader.writeOps = &app.ConfigWriteOps{
			BeforeRename: func(_ string, target string) error {
				if target == fx.path {
					return context.Canceled
				}
				return nil
			},
		}
		_, err = reloader.WriteConfig(context.Background(), nextRaw)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("mid-flow canceled error = %v", err)
		}
		if rec.count() != 0 {
			t.Fatalf("mid-flow canceled write applied %d times", rec.count())
		}
		assertConfigWriteFile(t, fx.path, fx.initialRaw)
		assertNoConfigWriteTempFiles(t, fx.dir)
		if after := reloader.Health(); !configWriteHealthEqual(beforeHealth, after) {
			t.Fatalf("mid-flow canceled write changed health: before=%+v after=%+v", beforeHealth, after)
		}
		reloader.writeOps = nil
		if _, err := reloader.WriteConfig(context.Background(), nextRaw); err != nil {
			t.Fatalf("retry after cancel: %v", err)
		}
		assertConfigWriteFile(t, fx.path, nextRaw)
		assertConfigWriteFile(t, fx.path+".bak", fx.initialRaw)
		assertNoConfigWriteTempFiles(t, fx.dir)
		if rec.count() != 1 {
			t.Fatalf("apply calls after retry = %d, want 1", rec.count())
		}
	})
}

// TestConfigWriteConcurrentWritesAndReloadsSerialize 验证并发写/重载的串行化，
// 以及 ReloadNow 持锁后重读文件，避免陈旧快照覆盖已完成的配置写入。
func TestConfigWriteConcurrentWritesAndReloadsSerialize(t *testing.T) {
	t.Run("ReloadNow stale snapshot cannot overwrite concurrent write", func(t *testing.T) {
		fx := newConfigWriteFixture(t, configWriteBody("info", "text", "old-onebot-token"))
		nextRaw := configWriteBody("debug", "json", "new-onebot-token")
		var (
			firstRead    atomic.Bool
			snapshotRead = make(chan struct{})
			releaseRead  = make(chan struct{})
		)
		readFile := func(path string) ([]byte, error) {
			if firstRead.CompareAndSwap(false, true) {
				raw, err := os.ReadFile(path)
				close(snapshotRead)
				<-releaseRead
				return raw, err
			}
			return os.ReadFile(path)
		}
		var appliedMu sync.Mutex
		var applied []LoggingConfig
		reloader := newConfigWriteReloader(t, fx.path, fx.initialCfg, func(opts *reloadOptions) {
			opts.ReadFile = readFile
			opts.Apply = func(next *Config) error {
				appliedMu.Lock()
				applied = append(applied, next.Logging)
				appliedMu.Unlock()
				return nil
			}
		})
		type reloadOutcome struct {
			result control.ConfigReloadResult
			err    error
		}
		reloadDone := make(chan reloadOutcome, 1)
		go func() {
			result, err := reloader.ReloadNow(context.Background())
			reloadDone <- reloadOutcome{result: result, err: err}
		}()
		select {
		case <-snapshotRead:
		case <-time.After(5 * time.Second):
			t.Fatal("ReloadNow did not take snapshot (deadlock guard)")
		}
		// ReloadNow 已读取旧文件并阻塞；此时写入新配置应成功并完成 apply。
		if _, err := reloader.WriteConfig(context.Background(), nextRaw); err != nil {
			t.Fatalf("concurrent WriteConfig: %v", err)
		}
		close(releaseRead)
		var outcome reloadOutcome
		select {
		case outcome = <-reloadDone:
		case <-time.After(5 * time.Second):
			t.Fatal("ReloadNow did not return after write (deadlock guard)")
		}
		if outcome.err != nil || !outcome.result.Applied {
			t.Fatalf("ReloadNow outcome = %+v, err=%v", outcome.result, outcome.err)
		}
		appliedMu.Lock()
		appliedCopy := append([]LoggingConfig(nil), applied...)
		appliedMu.Unlock()
		if len(appliedCopy) != 1 || appliedCopy[0].Level != "debug" || appliedCopy[0].Format != "json" {
			t.Fatalf("ReloadNow applied stale snapshot; applied=%+v", appliedCopy)
		}
		reloader.mu.Lock()
		current := reloader.current
		reloader.mu.Unlock()
		if current == nil || current.Logging.Level != "debug" || current.Accounts[0].OneBot.Token != "new-onebot-token" {
			t.Fatalf("active config reverted to stale snapshot: %+v", current)
		}
		assertConfigWriteFile(t, fx.path, nextRaw)
		assertConfigWriteFile(t, fx.path+".bak", fx.initialRaw)
		assertNoConfigWriteTempFiles(t, fx.dir)
	})

	t.Run("concurrent writes and reloads serialize", func(t *testing.T) {
		initialRaw := configWriteBody("info", "text", "init-token")
		fx := newConfigWriteFixture(t, initialRaw)
		combos := [][2]string{
			{"debug", "text"},
			{"debug", "json"},
			{"info", "json"},
			{"warn", "text"},
			{"warn", "json"},
			{"error", "text"},
			{"error", "json"},
		}
		bodies := make([][]byte, 0, len(combos))
		for i, combo := range combos {
			bodies = append(bodies, configWriteBody(combo[0], combo[1], fmt.Sprintf("token-%d", i)))
		}
		var (
			active    atomic.Int32
			maxActive atomic.Int32
			appliedMu sync.Mutex
			applied   []LoggingConfig
		)
		apply := func(next *Config) error {
			cur := active.Add(1)
			for {
				prev := maxActive.Load()
				if cur <= prev || maxActive.CompareAndSwap(prev, cur) {
					break
				}
			}
			// 主动让出调度，增加错误实现（缺少串行化）并发进入 apply 的可观察性。
			runtime.Gosched()
			appliedMu.Lock()
			applied = append(applied, next.Logging)
			appliedMu.Unlock()
			active.Add(-1)
			return nil
		}
		reloader := newConfigWriteReloader(t, fx.path, fx.initialCfg, func(opts *reloadOptions) {
			opts.Apply = apply
		})
		start := make(chan struct{})
		errs := make(chan error, len(bodies)+4)
		var wg sync.WaitGroup
		for _, body := range bodies {
			wg.Go(func() {
				<-start
				_, err := reloader.WriteConfig(context.Background(), body)
				if err != nil {
					errs <- fmt.Errorf("write: %w", err)
				}
			})
		}
		for range 4 {
			wg.Go(func() {
				<-start
				if _, err := reloader.ReloadNow(context.Background()); err != nil {
					errs <- fmt.Errorf("reload: %w", err)
				}
			})
		}
		close(start)
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatalf("concurrent operation failed: %v", err)
		}
		if got := maxActive.Load(); got != 1 {
			t.Fatalf("apply concurrency = %d, want 1", got)
		}
		finalRaw, err := os.ReadFile(fx.path)
		if err != nil {
			t.Fatalf("ReadFile final: %v", err)
		}
		matched := false
		for _, body := range bodies {
			if bytes.Equal(finalRaw, body) {
				matched = true
				break
			}
		}
		if !matched {
			t.Fatalf("final config file is not one of the complete submitted configs:\n%s", finalRaw)
		}
		finalCfg, err := ParseConfig(finalRaw)
		if err != nil {
			t.Fatalf("final config is invalid: %v", err)
		}
		appliedMu.Lock()
		if len(applied) == 0 {
			appliedMu.Unlock()
			t.Fatal("no config was applied")
		}
		lastApplied := applied[len(applied)-1]
		appliedMu.Unlock()
		if finalCfg.Logging != lastApplied {
			t.Fatalf("final disk config %+v does not match last applied %+v", finalCfg.Logging, lastApplied)
		}
		health := reloader.Health()
		if health.Error != "" || health.LastSuccess.IsZero() {
			t.Fatalf("health after concurrent operations = %+v", health)
		}
		assertNoConfigWriteTempFiles(t, fx.dir)
		// backup 应等于初始配置或某个提交之间的完整配置（不能是半截临时内容）。
		backupRaw, err := os.ReadFile(fx.path + ".bak")
		if err != nil {
			t.Fatalf("ReadFile backup: %v", err)
		}
		if !bytes.Equal(backupRaw, initialRaw) {
			matched = false
			for _, body := range bodies {
				if bytes.Equal(backupRaw, body) {
					matched = true
					break
				}
			}
			if !matched {
				t.Fatalf("backup is not a complete config:\n%s", backupRaw)
			}
		}
		if _, err := ParseConfig(backupRaw); err != nil {
			t.Fatalf("backup config is invalid: %v", err)
		}
	})
}

// TestConfigWriteSchedulerAndReplayRestartRequiredAndHealth 覆盖 PUT /api/v1/config
// 对 scheduler/replay 变更的响应、审计摘要与 /healthz 的 config_reload 快照：
// changed_sections/applied_sections/restart_required 必须准确，scheduler/replay
// 不得被报告为已热应用且必须带重启提示；重启后新基线清空 restart_required，
// 写入相同配置报告无变化。错误实现：漏掉 scheduler/replay spec 时字段断言失败。
func TestConfigWriteSchedulerAndReplayRestartRequiredAndHealth(t *testing.T) {
	initialRaw := configWriteSchedulerReplayBody("info", "UTC", 10, 0)
	fx := newConfigWriteFixture(t, initialRaw)
	rec := &loggingRecorder{}
	reloader := newConfigWriteReloader(t, fx.path, fx.initialCfg, func(opts *reloadOptions) {
		opts.Apply = rec.apply
	})
	var (
		auditMu sync.Mutex
		audits  []control.AuditEvent
	)
	_, base := startConfigWriteControlServer(t, control.Config{
		Node:        "node-config-restart",
		Addr:        "127.0.0.1:0",
		Tokens:      []control.TokenRule{{Name: "owner", Token: "owner-token", Role: control.RoleOwner}},
		Audit:       func(event control.AuditEvent) { auditMu.Lock(); audits = append(audits, event); auditMu.Unlock() },
		Idempotency: control.NewMemoryIdempotencyStore(time.Hour),
		ConfigWrite: reloader.WriteConfig,
		Reload:      reloader.Health,
	})

	nextRaw := configWriteSchedulerReplayBody("debug", "Asia/Shanghai", 20, 0)
	status, raw, _ := configWriteRequest(t, http.MethodPut, base+"/api/v1/config", "owner-token", "", nextRaw)
	if status != http.StatusOK {
		t.Fatalf("scheduler write = %d %s", status, raw)
	}
	var response control.MutationResponse
	if err := jsonx.Unmarshal(raw, &response); err != nil {
		t.Fatalf("decode scheduler response: %v (%s)", err, raw)
	}
	cw := response.ConfigWrite
	// applied 表示写入/提交被接受，不代表所有段已热加载；restart_required 必须同时给出重启提示。
	if cw == nil || !cw.Persisted || !cw.Applied {
		t.Fatalf("scheduler config_write = %+v", cw)
	}
	if !slices.Equal(cw.ChangedSections, []string{"logging", "scheduler"}) {
		t.Fatalf("scheduler changed_sections = %v, want [logging scheduler]", cw.ChangedSections)
	}
	if !slices.Equal(cw.AppliedSections, []string{"logging"}) {
		t.Fatalf("scheduler applied_sections = %v, want [logging]", cw.AppliedSections)
	}
	if !slices.Equal(cw.RestartRequired, []string{"scheduler"}) {
		t.Fatalf("scheduler restart_required = %v, want [scheduler]", cw.RestartRequired)
	}
	if len(cw.RestartDiagnostics) != 1 || !strings.Contains(cw.RestartDiagnostics[0], "scheduler:") ||
		!strings.Contains(cw.RestartDiagnostics[0], "restart required") {
		t.Fatalf("scheduler restart_diagnostics = %v", cw.RestartDiagnostics)
	}
	if !slices.Equal(cw.Status.RestartRequired, []string{"scheduler"}) || len(cw.Status.RestartDiagnostics) != 1 ||
		!strings.Contains(cw.Status.RestartDiagnostics[0], "scheduler:") || cw.Status.Error != "" {
		t.Fatalf("scheduler status = %+v", cw.Status)
	}
	byPath := make(map[string]control.ConfigChange, len(cw.Changes))
	for _, change := range cw.Changes {
		byPath[change.Path] = change
	}
	if got := byPath["logging.level"]; got.Previous != "info" || got.Current != "debug" {
		t.Fatalf("logging.level change = %+v", got)
	}
	if got := byPath["scheduler.timezone"]; got.Previous != "UTC" || got.Current != "Asia/Shanghai" {
		t.Fatalf("scheduler.timezone change = %+v", got)
	}
	if got := byPath["scheduler.max_jobs"]; got.Previous != "10" || got.Current != "20" {
		t.Fatalf("scheduler.max_jobs change = %+v", got)
	}
	if got := rec.count(); got != 1 || rec.last().Level != "debug" {
		t.Fatalf("logging apply count=%d last=%+v", got, rec.last())
	}
	assertConfigWriteFile(t, fx.path, nextRaw)
	assertConfigWriteFile(t, fx.path+".bak", initialRaw)
	assertNoConfigWriteTempFiles(t, fx.dir)

	health := decodeConfigReloadHealth(t, base)
	if !slices.Equal(health.RestartRequired, []string{"scheduler"}) || len(health.RestartDiagnostics) != 1 ||
		!strings.Contains(health.RestartDiagnostics[0], "scheduler:") || health.Error != "" ||
		health.LastSuccess.IsZero() {
		t.Fatalf("healthz scheduler status = %+v", health)
	}
	healthAgain := decodeConfigReloadHealth(t, base)
	if !slices.Equal(healthAgain.RestartRequired, health.RestartRequired) ||
		!slices.Equal(healthAgain.RestartDiagnostics, health.RestartDiagnostics) || healthAgain.Error != health.Error {
		t.Fatalf("repeated healthz changed: %+v -> %+v", health, healthAgain)
	}

	// 审计摘要同样记录 changed/restart 段，不把 scheduler 当作 applied。
	auditMu.Lock()
	auditSnapshot := append([]control.AuditEvent(nil), audits...)
	auditMu.Unlock()
	foundAudit := false
	for _, event := range auditSnapshot {
		if event.Action != "config.write" || event.Result != control.AuditResultSuccess || event.Config == nil {
			continue
		}
		foundAudit = true
		if !slices.Equal(event.Config.ChangedSections, []string{"logging", "scheduler"}) ||
			!slices.Equal(event.Config.AppliedSections, []string{"logging"}) ||
			!slices.Equal(event.Config.RestartRequired, []string{"scheduler"}) {
			t.Fatalf("config.write audit summary = %+v", event.Config)
		}
	}
	if !foundAudit {
		t.Fatalf("missing successful config.write audit: %+v", auditSnapshot)
	}

	// replay 变化：无热加载段，必须报告 restart_required replay。
	replayRaw := configWriteSchedulerReplayBody("debug", "Asia/Shanghai", 20, 2)
	status, raw, _ = configWriteRequest(t, http.MethodPut, base+"/api/v1/config", "owner-token", "", replayRaw)
	if status != http.StatusOK {
		t.Fatalf("replay write = %d %s", status, raw)
	}
	var replayResp control.MutationResponse
	if err := jsonx.Unmarshal(raw, &replayResp); err != nil {
		t.Fatalf("decode replay response: %v (%s)", err, raw)
	}
	cw = replayResp.ConfigWrite
	if cw == nil || !cw.Persisted || !cw.Applied {
		t.Fatalf("replay config_write = %+v", cw)
	}
	if !slices.Equal(cw.ChangedSections, []string{"replay"}) {
		t.Fatalf("replay changed_sections = %v, want [replay]", cw.ChangedSections)
	}
	if len(cw.AppliedSections) != 0 {
		t.Fatalf("replay applied_sections = %v, want none", cw.AppliedSections)
	}
	if !slices.Equal(cw.RestartRequired, []string{"replay"}) ||
		!slices.Equal(cw.Status.RestartRequired, []string{"replay"}) {
		t.Fatalf("replay restart_required = %v / status %v, want [replay]", cw.RestartRequired, cw.Status.RestartRequired)
	}
	if len(cw.RestartDiagnostics) != 1 || !strings.Contains(cw.RestartDiagnostics[0], "replay:") ||
		!strings.Contains(cw.RestartDiagnostics[0], "restart required") {
		t.Fatalf("replay restart_diagnostics = %v", cw.RestartDiagnostics)
	}
	byPath = make(map[string]control.ConfigChange, len(cw.Changes))
	for _, change := range cw.Changes {
		byPath[change.Path] = change
	}
	if got := byPath["replay.seed"]; got.Current != "2" {
		t.Fatalf("replay.seed change = %+v, want current 2", got)
	}
	health = decodeConfigReloadHealth(t, base)
	if !slices.Equal(health.RestartRequired, []string{"replay"}) || len(health.RestartDiagnostics) != 1 ||
		!strings.Contains(health.RestartDiagnostics[0], "replay:") || health.Error != "" {
		t.Fatalf("healthz replay status = %+v", health)
	}
	assertConfigWriteFile(t, fx.path, replayRaw)
	assertConfigWriteFile(t, fx.path+".bak", nextRaw)
	assertNoConfigWriteTempFiles(t, fx.dir)

	// 重启后以持久化配置为新基线：restart_required 清空，写相同配置报告无变化。
	restartedCfg, err := ParseConfig(replayRaw)
	if err != nil {
		t.Fatalf("ParseConfig persisted: %v", err)
	}
	restarted := newConfigWriteReloader(t, fx.path, restartedCfg, nil)
	if got := restarted.Health().RestartRequired; len(got) != 0 {
		t.Fatalf("restarted health restart_required = %v, want empty", got)
	}
	reloadedResult, err := restarted.ReloadNow(context.Background())
	if err != nil || !reloadedResult.Applied || len(reloadedResult.RestartRequired) != 0 ||
		len(reloadedResult.Status.RestartRequired) != 0 {
		t.Fatalf("restarted ReloadNow result = %+v err=%v", reloadedResult, err)
	}
	sameMeta, err := restarted.WriteConfig(context.Background(), replayRaw)
	if err != nil {
		t.Fatalf("identical WriteConfig: %v", err)
	}
	if len(sameMeta.ChangedSections) != 0 || len(sameMeta.AppliedSections) != 0 ||
		len(sameMeta.RestartRequired) != 0 || len(sameMeta.Changes) != 0 {
		t.Fatalf("identical write meta = %+v, want no changes", sameMeta)
	}
	if got := restarted.Health().RestartRequired; len(got) != 0 {
		t.Fatalf("health after identical write = %v, want empty", got)
	}
	assertConfigWriteFile(t, fx.path, replayRaw)
}

// TestConfigWriteInvalidSchedulerRejectedBeforeApply 验证非法 scheduler 配置在
// diff/持久化/应用前被拒绝：返回 409 config_rejected、文件/备份/健康/运行期不变。
func TestConfigWriteInvalidSchedulerRejectedBeforeApply(t *testing.T) {
	initialRaw := configWriteSchedulerReplayBody("info", "UTC", 10, 0)
	fx := newConfigWriteFixture(t, initialRaw)
	rec := &loggingRecorder{}
	reloader := newConfigWriteReloader(t, fx.path, fx.initialCfg, func(opts *reloadOptions) {
		opts.Apply = rec.apply
	})
	beforeHealth := reloader.Health()
	_, base := startConfigWriteControlServer(t, control.Config{
		Node:        "node-config-invalid-scheduler",
		Addr:        "127.0.0.1:0",
		Tokens:      []control.TokenRule{{Name: "owner", Token: "owner-token", Role: control.RoleOwner}},
		Audit:       func(control.AuditEvent) {},
		ConfigWrite: reloader.WriteConfig,
		Reload:      reloader.Health,
	})
	invalidRaw := configWriteSchedulerReplayBody("info", "Mars/Olympus", 10, 0)
	status, raw, _ := configWriteRequest(t, http.MethodPut, base+"/api/v1/config", "owner-token", "", invalidRaw)
	if status != http.StatusConflict {
		t.Fatalf("invalid scheduler write = %d %s, want 409", status, raw)
	}
	var errorResp struct {
		Error string `json:"error"`
		Code  string `json:"code"`
	}
	if err := jsonx.Unmarshal(raw, &errorResp); err != nil {
		t.Fatalf("decode error: %v (%s)", err, raw)
	}
	if errorResp.Code != "config_rejected" || !strings.Contains(errorResp.Error, "scheduler.timezone") {
		t.Fatalf("invalid scheduler error = %+v", errorResp)
	}
	if rec.count() != 0 {
		t.Fatalf("invalid scheduler invoked apply %d times", rec.count())
	}
	assertConfigWriteFile(t, fx.path, initialRaw)
	if _, statErr := os.Stat(fx.path + ".bak"); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("invalid scheduler write created backup: %v", statErr)
	}
	assertNoConfigWriteTempFiles(t, fx.dir)
	if after := reloader.Health(); !configWriteHealthEqual(beforeHealth, after) {
		t.Fatalf("invalid scheduler changed health: before=%+v after=%+v", beforeHealth, after)
	}
	reloader.mu.Lock()
	current := reloader.current
	reloader.mu.Unlock()
	if current == nil || current.Scheduler.Timezone != "UTC" || current.Scheduler.MaxJobs != 10 {
		t.Fatalf("invalid scheduler changed runtime config: %+v", current)
	}
}
