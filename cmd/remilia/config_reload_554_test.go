package main

// 回归 #554：对应修复/增强的确定性回归测试。

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/builtin/workflow"
	"github.com/KomeiDiSanXian/remilia/v2/control"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/scheduler"
)

type pluginBackendCall struct {
	Account string
	Name    string
	Mode    string
	Secret  string
}

type schedulerBackendCall struct {
	Account string
	Jobs    string
}

type fakeConfigBackend struct {
	mu             sync.Mutex
	accounts       []string
	pluginState    map[string]map[string]map[string]any
	jobState       map[string][]string
	pluginCalls    []pluginBackendCall
	schedulerCalls []schedulerBackendCall
	active         int
	maxActive      int
	onPlugin       func(ctx context.Context, account, name string, raw map[string]any) error
	onScheduler    func(ctx context.Context, account string, cfg scheduler.ServiceConfig) error
	onApplied      func()
}

func newFakeConfigBackend(initial *Config) *fakeConfigBackend {
	b := &fakeConfigBackend{
		accounts:    []string{"acct-a", "acct-b"},
		pluginState: make(map[string]map[string]map[string]any),
		jobState:    make(map[string][]string),
	}
	for _, account := range b.accounts {
		b.pluginState[account] = make(map[string]map[string]any)
		for name, raw := range initial.Plugins {
			b.pluginState[account][name] = clonePluginRaw(raw)
		}
		settings, err := initial.Scheduler.Settings()
		if err == nil {
			names := make([]string, 0, len(settings.Jobs))
			for _, job := range settings.Jobs {
				names = append(names, job.Name)
			}
			b.jobState[account] = names
		}
	}
	return b
}

func rawMode(raw map[string]any) string {
	if raw == nil {
		return ""
	}
	value, _ := raw["mode"].(string)
	return value
}

func rawSecret(raw map[string]any) string {
	if raw == nil {
		return ""
	}
	value, _ := raw["secret"].(string)
	return value
}

func (b *fakeConfigBackend) ReloadPluginConfig(ctx context.Context, name string, raw map[string]any) error {
	b.mu.Lock()
	accounts := append([]string(nil), b.accounts...)
	b.mu.Unlock()
	var errs []error
	for _, account := range accounts {
		if err := ctx.Err(); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", account, err))
			continue
		}
		b.mu.Lock()
		b.active++
		if b.active > b.maxActive {
			b.maxActive = b.active
		}
		hook := b.onPlugin
		b.pluginCalls = append(b.pluginCalls, pluginBackendCall{
			Account: account, Name: name, Mode: rawMode(raw), Secret: rawSecret(raw),
		})
		b.mu.Unlock()
		var hookErr error
		if hook != nil {
			hookErr = hook(ctx, account, name, clonePluginRaw(raw))
		} else {
			hookErr = nil
		}
		b.mu.Lock()
		b.active--
		if hookErr == nil {
			if raw == nil {
				delete(b.pluginState[account], name)
			} else {
				b.pluginState[account][name] = clonePluginRaw(raw)
			}
			if b.onApplied != nil {
				b.onApplied()
			}
		}
		b.mu.Unlock()
		if hookErr != nil {
			errs = append(errs, fmt.Errorf("%s: %w", account, hookErr))
		}
	}
	return errors.Join(errs...)
}

func (b *fakeConfigBackend) ReloadSchedulerJobs(ctx context.Context, settings scheduler.ServiceConfig) error {
	b.mu.Lock()
	accounts := append([]string(nil), b.accounts...)
	b.mu.Unlock()
	names := make([]string, 0, len(settings.Jobs))
	for _, job := range settings.Jobs {
		names = append(names, job.Name)
	}
	joined := strings.Join(names, ",")
	var errs []error
	for _, account := range accounts {
		if err := ctx.Err(); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", account, err))
			continue
		}
		b.mu.Lock()
		b.active++
		if b.active > b.maxActive {
			b.maxActive = b.active
		}
		hook := b.onScheduler
		b.schedulerCalls = append(b.schedulerCalls, schedulerBackendCall{Account: account, Jobs: joined})
		b.mu.Unlock()
		var hookErr error
		if hook != nil {
			hookErr = hook(ctx, account, settings)
		}
		b.mu.Lock()
		b.active--
		if hookErr == nil {
			b.jobState[account] = append([]string(nil), names...)
			if b.onApplied != nil {
				b.onApplied()
			}
		}
		b.mu.Unlock()
		if hookErr != nil {
			errs = append(errs, fmt.Errorf("%s: %w", account, hookErr))
		}
	}
	return errors.Join(errs...)
}

func (b *fakeConfigBackend) pluginMode(account, name string) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return rawMode(b.pluginState[account][name])
}

func (b *fakeConfigBackend) jobs(account string) []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.jobState[account]...)
}

func (b *fakeConfigBackend) pluginCallCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.pluginCalls)
}

func (b *fakeConfigBackend) schedulerCallCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.schedulerCalls)
}

func testPluginDescriptor(name string, reloadable bool, validator func(map[string]any) error) func() *plugin.Descriptor {
	return func() *plugin.Descriptor {
		d := &plugin.Descriptor{
			Manifest: plugin.Manifest{
				APIVersion: "v2", Name: name, Version: "1.0.0",
				Scope: plugin.ScopeAccount, Source: plugin.SourceBuiltin, Isolation: plugin.IsolationInProc,
			},
			ValidateConfig: validator,
			Setup:          func(*plugin.Context) (any, error) { return struct{}{}, nil },
		}
		if reloadable {
			d.Reload = func(prev any, _ *plugin.Context) (any, error) { return prev, nil }
		}
		return d
	}
}

func newReloadTestRegistry(t *testing.T) *plugin.Registry {
	t.Helper()
	reg := plugin.NewRegistry()
	validators := map[string]func(map[string]any) error{
		"reloadable": func(cfg map[string]any) error {
			if rawMode(cfg) == "invalid" {
				return fmt.Errorf("invalid mode with secret %v", cfg["secret"])
			}
			return nil
		},
		"p1":          func(map[string]any) error { return nil },
		"p2":          func(map[string]any) error { return nil },
		"restartonly": func(map[string]any) error { return nil },
	}
	for _, name := range []string{"reloadable", "p1", "p2", "restartonly"} {
		if err := reg.Register(testPluginDescriptor(name, name != "restartonly", validators[name])); err != nil {
			t.Fatalf("Register %s: %v", name, err)
		}
	}
	return reg
}

const reloadIntegrationBaseYAML = `
logging:
  level: info
  format: text
reload:
  enabled: false
  interval: 2s
accounts:
  - tenant: default
    platform: onebot
    account: "10001"
    onebot:
      listen: "127.0.0.1:8080"
plugins:
  reloadable:
    mode: old
  p1:
    mode: one
  p2:
    mode: two
  restartonly:
    mode: fixed
scheduler:
  jobs:
    - name: hb
      schedule: "@hourly"
`

type testLogApplier struct {
	mu    sync.Mutex
	calls int
}

func (l *testLogApplier) Apply(LoggingConfig) error {
	l.mu.Lock()
	l.calls++
	l.mu.Unlock()
	return nil
}

func newApplierTestReloader(t *testing.T, path string, initialRaw []byte, reg *plugin.Registry, backend *fakeConfigBackend, log configLogApplier) (*configReloader, *runtimeConfigApplier) {
	t.Helper()
	if err := os.WriteFile(path, initialRaw, 0o600); err != nil {
		t.Fatalf("WriteFile initial: %v", err)
	}
	initialCfg, err := ParseConfig(initialRaw)
	if err != nil {
		t.Fatalf("ParseConfig initial: %v", err)
	}
	applier := &runtimeConfigApplier{
		registry: reg,
		log:      log,
		manager:  func() configApplyBackend { return backend },
	}
	reloader, err := newConfigReloader(reloadOptions{
		Enabled:  false,
		Path:     path,
		Interval: time.Second,
		Logger:   discardLogger(),
		Initial:  initialCfg,
		Classify: applier.Classify,
		Validate: func(next *Config) error {
			if err := next.ValidatePluginNames(reg.Names()); err != nil {
				return err
			}
			return reg.ValidatePluginConfigs(next.Plugins)
		},
		WriteValidate:   func(next *Config) error { return reg.ValidatePluginConfigs(next.Plugins) },
		ApplyTransition: applier.Apply,
		RollbackTransition: func(ctx context.Context, previous, next *Config) error {
			return errors.Join(applier.Rollback(ctx, previous, next), applier.RollbackConfig(previous, next))
		},
		ApplyConfig: applier.ApplyConfig,
	})
	if err != nil {
		t.Fatalf("newConfigReloader: %v", err)
	}
	t.Cleanup(reloader.Close)
	return reloader, applier
}

func replaceYAMLValue(base, old, new string) []byte {
	return []byte(strings.Replace(base, old, new, 1))
}

func replaceYAMLBytes(base []byte, old, new string) []byte {
	return replaceYAMLValue(string(base), old, new)
}

func TestRuntimePluginConfigHotReloadFileAndWriteAPIAcrossAccounts(t *testing.T) {
	base := reloadIntegrationBaseYAML
	path := filepath.Join(t.TempDir(), "config.yaml")
	log := &testLogApplier{}
	initialCfg, err := ParseConfig([]byte(base))
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	backend := newFakeConfigBackend(initialCfg)
	reg := newReloadTestRegistry(t)
	reloader, _ := newApplierTestReloader(t, path, []byte(base), reg, backend, log)

	t.Run("file reload applies only reloadable plugin across accounts", func(t *testing.T) {
		nextRaw := replaceYAMLValue(base, "  reloadable:\n    mode: old", "  reloadable:\n    mode: new")
		if err := os.WriteFile(path, nextRaw, 0o600); err != nil {
			t.Fatalf("WriteFile next: %v", err)
		}
		result, err := reloader.ReloadNow(context.Background())
		if err != nil {
			t.Fatalf("ReloadNow: %v", err)
		}
		if !result.Applied || !slices.Equal(result.AppliedPlugins, []string{"reloadable"}) ||
			!slices.Equal(result.AppliedSections, []string{"plugins"}) ||
			len(result.RestartRequired) != 0 || len(result.RestartRequiredPlugins) != 0 {
			t.Fatalf("ReloadNow result = %+v", result)
		}
		for _, account := range backend.accounts {
			if got := backend.pluginMode(account, "reloadable"); got != "new" {
				t.Fatalf("%s reloadable mode = %q, want new", account, got)
			}
			if got := backend.pluginMode(account, "p1"); got != "one" {
				t.Fatalf("%s p1 unexpectedly changed = %q", account, got)
			}
			if got := backend.pluginMode(account, "restartonly"); got != "fixed" {
				t.Fatalf("%s restartonly unexpectedly changed = %q", account, got)
			}
		}
		health := reloader.Health()
		if !slices.Equal(health.AppliedPlugins, []string{"reloadable"}) ||
			!slices.Equal(health.AppliedSections, []string{"plugins"}) ||
			len(health.RestartRequired) != 0 || health.Error != "" {
			t.Fatalf("health = %+v", health)
		}
		if got := backend.pluginCallCount(); got != 2 {
			t.Fatalf("plugin backend calls = %d, want 2 (one per account)", got)
		}
	})

	var (
		auditMu sync.Mutex
		audits  []control.AuditEvent
	)
	_, apiBase := startConfigWriteControlServer(t, control.Config{
		Node:                   "node-554",
		Addr:                   "127.0.0.1:0",
		Tokens:                 []control.TokenRule{{Name: "owner", Token: "owner-554", Role: control.RoleOwner}},
		Audit:                  func(event control.AuditEvent) { auditMu.Lock(); audits = append(audits, event); auditMu.Unlock() },
		Idempotency:            control.NewMemoryIdempotencyStore(time.Hour),
		ConfigReload:           reloader.ReloadNow,
		ConfigWrite:            reloader.WriteConfig,
		ConfigWriteConditional: reloader.WriteConfigConditional,
		Reload:                 reloader.Health,
	})

	t.Run("PUT config reloads plugin and reports applied/restart-required accurately", func(t *testing.T) {
		nextRaw := replaceYAMLValue(base, "  reloadable:\n    mode: old", "  reloadable:\n    mode: apiv2")
		status, raw, _ := configWriteRequest(t, http.MethodPut, apiBase+"/api/v1/config", "owner-554", "", nextRaw)
		if status != http.StatusOK {
			t.Fatalf("PUT config = %d %s", status, raw)
		}
		var resp control.MutationResponse
		if err := jsonx.Unmarshal(raw, &resp); err != nil {
			t.Fatalf("decode: %v (%s)", err, raw)
		}
		cw := resp.ConfigWrite
		if cw == nil || !cw.Persisted || !cw.Applied ||
			!slices.Equal(cw.AppliedPlugins, []string{"reloadable"}) ||
			!slices.Equal(cw.AppliedSections, []string{"plugins"}) ||
			len(cw.RestartRequired) != 0 || len(cw.RestartRequiredPlugins) != 0 {
			t.Fatalf("config write result = %+v", cw)
		}
		for _, account := range backend.accounts {
			if got := backend.pluginMode(account, "reloadable"); got != "apiv2" {
				t.Fatalf("%s mode = %q", account, got)
			}
		}
		health := decodeConfigReloadHealth(t, apiBase)
		if !slices.Equal(health.AppliedPlugins, []string{"reloadable"}) || len(health.RestartRequiredPlugins) != 0 {
			t.Fatalf("healthz reload status = %+v", health)
		}
		auditMu.Lock()
		defer auditMu.Unlock()
		found := false
		for _, event := range audits {
			if event.Action == "config.write" && event.Result == control.AuditResultSuccess && event.Config != nil {
				found = true
				if !slices.Equal(event.Config.AppliedPlugins, []string{"reloadable"}) {
					t.Fatalf("audit applied plugins = %+v", event.Config)
				}
			}
		}
		if !found {
			t.Fatalf("missing config.write audit: %+v", audits)
		}
	})

	t.Run("plugin without Reload hook reported restart-required", func(t *testing.T) {
		beforeCalls := backend.pluginCallCount()
		nextRaw := replaceYAMLBytes(
			replaceYAMLValue(base, "  reloadable:\n    mode: old", "  reloadable:\n    mode: apiv2"),
			"  restartonly:\n    mode: fixed", "  restartonly:\n    mode: changed")
		status, raw, _ := configWriteRequest(t, http.MethodPut, apiBase+"/api/v1/config", "owner-554", "", nextRaw)
		if status != http.StatusOK {
			t.Fatalf("PUT config = %d %s", status, raw)
		}
		var resp control.MutationResponse
		if err := jsonx.Unmarshal(raw, &resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		cw := resp.ConfigWrite
		if cw == nil || !cw.Persisted || !cw.Applied ||
			!slices.Equal(cw.RestartRequiredPlugins, []string{"restartonly"}) ||
			!slices.Equal(cw.RestartRequired, []string{"plugins"}) ||
			len(cw.AppliedPlugins) != 0 || len(cw.AppliedSections) != 0 {
			t.Fatalf("restart-only plugin result = %+v", cw)
		}
		if len(cw.RestartDiagnostics) == 0 || !strings.Contains(strings.Join(cw.RestartDiagnostics, "|"), "plugins.restartonly:") {
			t.Fatalf("restart diagnostics = %v", cw.RestartDiagnostics)
		}
		if got := backend.pluginCallCount(); got != beforeCalls {
			t.Fatalf("restart-only plugin invoked backend: calls=%d before=%d", got, beforeCalls)
		}
		health := decodeConfigReloadHealth(t, apiBase)
		if !slices.Equal(health.RestartRequiredPlugins, []string{"restartonly"}) {
			t.Fatalf("healthz restart plugins = %+v", health)
		}
	})
}

func TestRuntimePluginReloadValidationFailureAndMultiAccountRollback(t *testing.T) {
	base := reloadIntegrationBaseYAML
	path := filepath.Join(t.TempDir(), "config.yaml")
	log := &testLogApplier{}
	initialCfg, err := ParseConfig([]byte(base))
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	backend := newFakeConfigBackend(initialCfg)
	reg := newReloadTestRegistry(t)
	reloader, _ := newApplierTestReloader(t, path, []byte(base), reg, backend, log)

	t.Run("validation failure rejected before backend and secret redacted", func(t *testing.T) {
		const sentinel = "VALIDATE-SECRET-554"
		nextRaw := replaceYAMLValue(base,
			"  reloadable:\n    mode: old",
			"  reloadable:\n    mode: invalid\n    secret: "+sentinel)
		err := reloader.Reload(nextRaw)
		if err == nil || !strings.Contains(err.Error(), "invalid mode") {
			t.Fatalf("rebuild validation err = %v", err)
		}
		if strings.Contains(err.Error(), sentinel) ||
			(!strings.Contains(err.Error(), "<redacted>") && !strings.Contains(err.Error(), "[redacted]")) {
			t.Fatalf("validation error leaked secret: %v", err)
		}
		if backend.pluginCallCount() != 0 {
			t.Fatalf("validation failure invoked backend %d times", backend.pluginCallCount())
		}
		if strings.Contains(reloader.Health().Error, sentinel) {
			t.Fatalf("health leaked secret: %+v", reloader.Health())
		}
		if reloader.CurrentConfig().Plugins["reloadable"]["mode"] != "old" {
			t.Fatalf("current config changed after rejected validation: %+v", reloader.CurrentConfig().Plugins)
		}
	})

	t.Run("multi-account partial failure rolls back all accounts", func(t *testing.T) {
		const sentinel = "BOOM-SECRET-554"
		backend.mu.Lock()
		backend.onPlugin = func(_ context.Context, account, name string, raw map[string]any) error {
			if name == "reloadable" && rawMode(raw) == "boom" && account == "acct-b" {
				return fmt.Errorf("setup boom with secret %s", rawSecret(raw))
			}
			return nil
		}
		backend.mu.Unlock()
		nextRaw := replaceYAMLValue(base,
			"  reloadable:\n    mode: old",
			"  reloadable:\n    mode: boom\n    secret: "+sentinel)
		err := reloader.Reload(nextRaw)
		if err == nil || !strings.Contains(err.Error(), "plugins.reloadable") || !strings.Contains(err.Error(), "setup boom") {
			t.Fatalf("reload err = %v", err)
		}
		if strings.Contains(err.Error(), sentinel) {
			t.Fatalf("reload error leaked secret: %v", err)
		}
		for _, account := range backend.accounts {
			if got := backend.pluginMode(account, "reloadable"); got != "old" {
				t.Fatalf("%s mode after rollback = %q, want old", account, got)
			}
		}
		if reloader.CurrentConfig().Plugins["reloadable"]["mode"] != "old" {
			t.Fatalf("current config changed after failed apply: %+v", reloader.CurrentConfig().Plugins)
		}
		if strings.Contains(reloader.Health().Error, sentinel) {
			t.Fatalf("health leaked secret: %+v", reloader.Health())
		}
		backend.mu.Lock()
		backend.onPlugin = nil
		backend.mu.Unlock()
		// 失败后修复配置可重试成功（恢复路径）。
		if err := reloader.Reload(replaceYAMLValue(base, "  reloadable:\n    mode: old", "  reloadable:\n    mode: recovered")); err != nil {
			t.Fatalf("retry reload: %v", err)
		}
		for _, account := range backend.accounts {
			if got := backend.pluginMode(account, "reloadable"); got != "recovered" {
				t.Fatalf("%s mode after retry = %q", account, got)
			}
		}
	})
}

func TestRuntimeMultiPluginReloadRollsBackEarlierPlugin(t *testing.T) {
	base := reloadIntegrationBaseYAML
	path := filepath.Join(t.TempDir(), "config.yaml")
	log := &testLogApplier{}
	initialCfg, err := ParseConfig([]byte(base))
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	backend := newFakeConfigBackend(initialCfg)
	reg := newReloadTestRegistry(t)
	reloader, _ := newApplierTestReloader(t, path, []byte(base), reg, backend, log)

	// 成功修改两个可重载插件：按名排序应用并都记录。
	okRaw := replaceYAMLBytes(
		replaceYAMLValue(base, "  p1:\n    mode: one", "  p1:\n    mode: new1"),
		"  p2:\n    mode: two", "  p2:\n    mode: new2")
	if err := reloader.Reload(okRaw); err != nil {
		t.Fatalf("multi-plugin reload: %v", err)
	}
	health := reloader.Health()
	if !slices.Equal(health.AppliedPlugins, []string{"p1", "p2"}) ||
		!slices.Equal(health.AppliedSections, []string{"plugins"}) || len(health.RestartRequired) != 0 {
		t.Fatalf("multi-plugin health = %+v", health)
	}
	for _, account := range backend.accounts {
		if backend.pluginMode(account, "p1") != "new1" || backend.pluginMode(account, "p2") != "new2" {
			t.Fatalf("%s modes = p1:%q p2:%q", account, backend.pluginMode(account, "p1"), backend.pluginMode(account, "p2"))
		}
	}

	// 两个插件同时修改：p2 失败必须回滚已应用的 p1。
	backend.mu.Lock()
	backend.onPlugin = func(_ context.Context, account, name string, raw map[string]any) error {
		if name == "p2" && rawMode(raw) == "bad2" && account == "acct-a" {
			return errors.New("p2 setup rejected")
		}
		return nil
	}
	backend.mu.Unlock()
	failRaw := replaceYAMLBytes(
		replaceYAMLValue(base, "  p1:\n    mode: one", "  p1:\n    mode: fail1"),
		"  p2:\n    mode: two", "  p2:\n    mode: bad2")
	err = reloader.Reload(failRaw)
	if err == nil || !strings.Contains(err.Error(), "plugins.p2") {
		t.Fatalf("multi-plugin failure err = %v", err)
	}
	for _, account := range backend.accounts {
		if got := backend.pluginMode(account, "p1"); got != "new1" {
			t.Fatalf("%s p1 not rolled back = %q, want new1", account, got)
		}
		if got := backend.pluginMode(account, "p2"); got != "new2" {
			t.Fatalf("%s p2 not preserved = %q, want new2", account, got)
		}
	}
	if reloader.CurrentConfig().Plugins["p1"]["mode"] != "new1" ||
		reloader.CurrentConfig().Plugins["p2"]["mode"] != "new2" {
		t.Fatalf("current config changed on failed multi-plugin reload: %+v", reloader.CurrentConfig().Plugins)
	}
	backend.mu.Lock()
	backend.onPlugin = nil
	backend.mu.Unlock()
}

func TestRuntimeSchedulerJobsReloadAtomicRollbackAndRestartClassification(t *testing.T) {
	base := reloadIntegrationBaseYAML
	path := filepath.Join(t.TempDir(), "config.yaml")
	log := &testLogApplier{}
	initialCfg, err := ParseConfig([]byte(base))
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	backend := newFakeConfigBackend(initialCfg)
	reg := newReloadTestRegistry(t)
	reloader, _ := newApplierTestReloader(t, path, []byte(base), reg, backend, log)

	newJobsRaw := replaceYAMLValue(base,
		"  jobs:\n    - name: hb\n      schedule: \"@hourly\"",
		"  jobs:\n    - name: hb\n      schedule: \"@daily\"\n    - name: second\n      schedule: \"@hourly\"")
	if err := reloader.Reload(newJobsRaw); err != nil {
		t.Fatalf("scheduler jobs reload: %v", err)
	}
	health := reloader.Health()
	if !slices.Equal(health.AppliedSections, []string{"scheduler"}) ||
		len(health.RestartRequired) != 0 || health.Error != "" {
		t.Fatalf("scheduler jobs health = %+v", health)
	}
	for _, account := range backend.accounts {
		if got := backend.jobs(account); !slices.Equal(got, []string{"hb", "second"}) {
			t.Fatalf("%s jobs = %v", account, got)
		}
	}
	callsAfterSuccess := backend.schedulerCallCount()
	if callsAfterSuccess != 2 {
		t.Fatalf("scheduler backend calls = %d, want 2", callsAfterSuccess)
	}
	// 相同配置再次 Reload 是幂等 no-op。
	if err := reloader.Reload(newJobsRaw); err != nil {
		t.Fatalf("repeat scheduler reload: %v", err)
	}
	if got := backend.schedulerCallCount(); got != callsAfterSuccess {
		t.Fatalf("repeat reload called backend: %d -> %d", callsAfterSuccess, got)
	}

	// 非 jobs 的 scheduler 字段仍要求重启且不调用事件热替换。
	timezoneRaw := replaceYAMLBytes(newJobsRaw, "scheduler:\n", "scheduler:\n  timezone: Asia/Shanghai\n")
	if err := reloader.Reload(timezoneRaw); err != nil {
		t.Fatalf("scheduler timezone reload: %v", err)
	}
	health = reloader.Health()
	if !slices.Equal(health.RestartRequired, []string{"scheduler"}) ||
		slices.Contains(health.AppliedSections, "scheduler") || health.Error != "" {
		t.Fatalf("scheduler timezone health = %+v", health)
	}
	if got := backend.schedulerCallCount(); got != callsAfterSuccess {
		t.Fatalf("timezone change hot-reloaded scheduler jobs: calls=%d", got)
	}

	// 非法 cron 在 ParseConfig 前拒绝，旧作业/当前配置保持不变。
	invalidRaw := replaceYAMLBytes(newJobsRaw, "schedule: \"@daily\"", "schedule: \"* * *\"")
	if err := reloader.Reload(invalidRaw); err == nil || !strings.Contains(err.Error(), "scheduler.jobs[0].schedule") {
		t.Fatalf("invalid scheduler jobs err = %v", err)
	}
	if reloader.CurrentConfig().Scheduler.Jobs[0].Schedule != "@daily" {
		t.Fatalf("current config changed on invalid jobs: %+v", reloader.CurrentConfig().Scheduler.Jobs)
	}

	// 多账号部分失败：恢复旧作业集合并拒绝配置。
	backend.mu.Lock()
	backend.onScheduler = func(_ context.Context, account string, cfg scheduler.ServiceConfig) error {
		if account == "acct-b" && len(cfg.Jobs) == 1 && cfg.Jobs[0].Name == "boomjob" {
			return errors.New("scheduler setup failed")
		}
		return nil
	}
	backend.mu.Unlock()
	failRaw := replaceYAMLValue(base,
		"  jobs:\n    - name: hb\n      schedule: \"@hourly\"",
		"  jobs:\n    - name: boomjob\n      schedule: \"@daily\"")
	failRaw = replaceYAMLBytes(failRaw, "scheduler:\n", "scheduler:\n  timezone: Asia/Shanghai\n")
	err = reloader.Reload(failRaw)
	if err == nil || !strings.Contains(err.Error(), "scheduler.jobs") {
		t.Fatalf("scheduler failure err = %v", err)
	}
	for _, account := range backend.accounts {
		if got := backend.jobs(account); !slices.Equal(got, []string{"hb", "second"}) {
			t.Fatalf("%s jobs after rollback = %v", account, got)
		}
	}
	if reloader.CurrentConfig().Scheduler.Jobs[0].Schedule != "@daily" {
		t.Fatalf("current config changed after scheduler failure: %+v", reloader.CurrentConfig().Scheduler.Jobs)
	}
	backend.mu.Lock()
	backend.onScheduler = nil
	backend.mu.Unlock()

	// 插件与 scheduler.jobs 同时变更，scheduler 失败时已应用插件也回滚。
	backend.mu.Lock()
	backend.onScheduler = func(_ context.Context, account string, cfg scheduler.ServiceConfig) error {
		if account == "acct-a" && len(cfg.Jobs) == 1 && cfg.Jobs[0].Name == "compound" {
			return errors.New("compound scheduler rejected")
		}
		return nil
	}
	backend.mu.Unlock()
	compound := replaceYAMLBytes(
		replaceYAMLValue(base, "  p1:\n    mode: one", "  p1:\n    mode: compound"),
		"  jobs:\n    - name: hb\n      schedule: \"@hourly\"",
		"  jobs:\n    - name: compound\n      schedule: \"@daily\"")
	compound = replaceYAMLBytes(compound, "scheduler:\n", "scheduler:\n  timezone: Asia/Shanghai\n")
	err = reloader.Reload(compound)
	if err == nil || !strings.Contains(err.Error(), "scheduler.jobs") {
		t.Fatalf("compound reload err = %v", err)
	}
	for _, account := range backend.accounts {
		if got := backend.pluginMode(account, "p1"); got != "one" {
			t.Fatalf("%s p1 after compound rollback = %q, want one", account, got)
		}
		if got := backend.jobs(account); !slices.Equal(got, []string{"hb", "second"}) {
			t.Fatalf("%s jobs after compound rollback = %v", account, got)
		}
	}
	backend.mu.Lock()
	backend.onScheduler = nil
	backend.mu.Unlock()
}

func TestRuntimePluginReloadCancellationAndConcurrentWriteSerialize(t *testing.T) {
	base := reloadIntegrationBaseYAML
	t.Run("canceled reload rolls back applied accounts and keeps old config", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "config.yaml")
		log := &testLogApplier{}
		initialCfg, err := ParseConfig([]byte(base))
		if err != nil {
			t.Fatalf("ParseConfig: %v", err)
		}
		backend := newFakeConfigBackend(initialCfg)
		reg := newReloadTestRegistry(t)
		reloader, _ := newApplierTestReloader(t, path, []byte(base), reg, backend, log)
		entered := make(chan struct{})
		backend.mu.Lock()
		backend.onPlugin = func(ctx context.Context, account, name string, raw map[string]any) error {
			if name == "reloadable" && rawMode(raw) == "cancel" && account == "acct-b" {
				close(entered)
				<-ctx.Done()
				return ctx.Err()
			}
			return nil
		}
		backend.mu.Unlock()
		candidate := replaceYAMLValue(base, "  reloadable:\n    mode: old", "  reloadable:\n    mode: cancel")
		if err := os.WriteFile(path, candidate, 0o600); err != nil {
			t.Fatalf("WriteFile candidate: %v", err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			_, err := reloader.ReloadNow(ctx)
			done <- err
		}()
		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			cancel()
			t.Fatal("cancel hook not entered")
		}
		cancel()
		err = <-done
		if err == nil || !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled reload err = %v, want context.Canceled", err)
		}
		for _, account := range backend.accounts {
			if got := backend.pluginMode(account, "reloadable"); got != "old" {
				t.Fatalf("%s mode after cancellation = %q, want old", account, got)
			}
		}
		if reloader.CurrentConfig().Plugins["reloadable"]["mode"] != "old" {
			t.Fatalf("current config changed on canceled reload: %+v", reloader.CurrentConfig().Plugins)
		}
	})

	t.Run("concurrent file reload and config write serialize", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "config.yaml")
		log := &testLogApplier{}
		initialCfg, err := ParseConfig([]byte(base))
		if err != nil {
			t.Fatalf("ParseConfig: %v", err)
		}
		backend := newFakeConfigBackend(initialCfg)
		reg := newReloadTestRegistry(t)
		reloader, _ := newApplierTestReloader(t, path, []byte(base), reg, backend, log)
		entered := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once
		backend.mu.Lock()
		backend.onPlugin = func(ctx context.Context, account, name string, raw map[string]any) error {
			if name == "reloadable" && rawMode(raw) == "first" && account == "acct-a" {
				once.Do(func() { close(entered) })
				select {
				case <-release:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			return nil
		}
		backend.mu.Unlock()

		rawFirst := replaceYAMLValue(base, "  reloadable:\n    mode: old", "  reloadable:\n    mode: first")
		rawSecond := replaceYAMLValue(base, "  reloadable:\n    mode: old", "  reloadable:\n    mode: second")
		firstDone := make(chan error, 1)
		go func() { firstDone <- reloader.Reload(rawFirst) }()
		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatal("first reload did not enter backend")
		}
		secondDone := make(chan error, 1)
		go func() {
			_, err := reloader.WriteConfig(context.Background(), rawSecond)
			secondDone <- err
		}()
		// 第二个操作必须等待 applyMu；释放后两者串行完成，最终状态为后写入的 second。
		close(release)
		if err := <-firstDone; err != nil {
			t.Fatalf("first reload: %v", err)
		}
		if err := <-secondDone; err != nil {
			t.Fatalf("second write: %v", err)
		}
		if backend.maxActive != 1 {
			t.Fatalf("max concurrent backend reload = %d, want 1", backend.maxActive)
		}
		for _, account := range backend.accounts {
			if got := backend.pluginMode(account, "reloadable"); got != "second" {
				t.Fatalf("%s final mode = %q, want second", account, got)
			}
		}
		if got := reloader.CurrentConfig().Plugins["reloadable"]["mode"]; got != "second" {
			t.Fatalf("current config mode = %v, want second", got)
		}
		onDisk, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("ReadFile: %v", err)
		}
		if !bytes.Equal(onDisk, rawSecond) {
			t.Fatalf("final file does not match second write")
		}
	})
}

func TestRuntimeConfigApplierRecognizesBuiltinWorkflowReloadability(t *testing.T) {
	reg := plugin.NewRegistry()
	if err := reg.Register(workflow.New); err != nil {
		t.Fatalf("Register workflow: %v", err)
	}
	if !reg.SupportsInPlaceReload("workflow") {
		t.Fatal("builtin workflow descriptor should support in-place reload")
	}
	yamlWithWorkflow := func(dryRun bool) []byte {
		return []byte(fmt.Sprintf(`
logging: {level: info, format: text}
reload: {enabled: false, interval: 2s}
accounts:
  - tenant: default
    platform: onebot
    account: "10001"
    onebot: {listen: "127.0.0.1:8080"}
plugins:
  workflow:
    version: 1
    dry_run: %t
    rules: []
scheduler:
  jobs:
    - name: hb
      schedule: "@hourly"
`, dryRun))
	}
	path := filepath.Join(t.TempDir(), "config.yaml")
	log := &testLogApplier{}
	initialCfg, err := ParseConfig(yamlWithWorkflow(false))
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	backend := &fakeConfigBackend{
		accounts:    []string{"acct-a"},
		pluginState: map[string]map[string]map[string]any{"acct-a": {"workflow": clonePluginRaw(initialCfg.Plugins["workflow"])}},
		jobState:    map[string][]string{"acct-a": {"hb"}},
	}
	applier := &runtimeConfigApplier{registry: reg, log: log, manager: func() configApplyBackend { return backend }}
	reloader, err := newConfigReloader(reloadOptions{
		Enabled: false, Path: path, Interval: time.Second, Logger: discardLogger(), Initial: initialCfg,
		Classify: applier.Classify,
		Validate: func(next *Config) error {
			if err := next.ValidatePluginNames(reg.Names()); err != nil {
				return err
			}
			return reg.ValidatePluginConfigs(next.Plugins)
		},
		WriteValidate:   func(next *Config) error { return reg.ValidatePluginConfigs(next.Plugins) },
		ApplyTransition: applier.Apply,
		ApplyConfig:     applier.ApplyConfig,
	})
	if err != nil {
		t.Fatalf("newConfigReloader: %v", err)
	}
	t.Cleanup(reloader.Close)
	if err := os.WriteFile(path, yamlWithWorkflow(false), 0o600); err != nil {
		t.Fatalf("WriteFile initial: %v", err)
	}
	if err := reloader.Reload(yamlWithWorkflow(true)); err != nil {
		t.Fatalf("workflow reload: %v", err)
	}
	health := reloader.Health()
	if !slices.Equal(health.AppliedPlugins, []string{"workflow"}) ||
		!slices.Equal(health.AppliedSections, []string{"plugins"}) || len(health.RestartRequiredPlugins) != 0 {
		t.Fatalf("workflow reload health = %+v", health)
	}
	if got := reloader.CurrentConfig().Plugins["workflow"]["dry_run"]; got != true {
		t.Fatalf("workflow dry_run = %v, want true", got)
	}
}
