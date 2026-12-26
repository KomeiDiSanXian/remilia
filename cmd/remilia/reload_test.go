package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/control"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/runtime"
)

// reloadConfigBody 返回一份最小可校验配置；level/format 用于构造变化。
func reloadConfigBody(level, format string) []byte {
	return []byte(fmt.Sprintf(`logging:
  level: %s
  format: %s
reload:
  enabled: true
  interval: 1s
accounts:
  - account: "10001"
    onebot: {listen: "127.0.0.1:8080"}
`, level, format))
}

// reloadConfigBodyWithSections 在最小可校验配置后附加额外顶层配置段。
func reloadConfigBodyWithSections(level, format, extra string) []byte {
	return append(reloadConfigBody(level, format), []byte(extra)...)
}

// reloadConfigBodyWithFile 返回带 logging.file 的配置。
func reloadConfigBodyWithFile(level, format, file string) []byte {
	return []byte(fmt.Sprintf(`logging:
  level: %s
  format: %s
  file: %q
reload:
  enabled: true
  interval: 1s
accounts:
  - account: "10001"
    onebot: {listen: "127.0.0.1:8080"}
`, level, format, file))
}

// discardLogger 让测试不向 stderr 输出。
func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// loggingRecorder 记录被应用的 logging 配置，并可注入失败。
type loggingRecorder struct {
	mu        sync.Mutex
	applied   []LoggingConfig
	failOn    string
	appliedCh chan struct{}
}

func (r *loggingRecorder) apply(cfg *Config) error {
	r.mu.Lock()
	r.applied = append(r.applied, cfg.Logging)
	ch := r.appliedCh
	r.mu.Unlock()
	if ch != nil {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
	if r.failOn != "" && cfg.Logging.Level == r.failOn {
		return fmt.Errorf("injected failure for level %s", cfg.Logging.Level)
	}
	return nil
}

func (r *loggingRecorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.applied)
}

func (r *loggingRecorder) last() LoggingConfig {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.applied[len(r.applied)-1]
}

// newTestReloader 构造一个指向真实临时文件的监听器。
func newTestReloader(t *testing.T, path string, initial *Config, rec *loggingRecorder, debounce time.Duration) *configReloader {
	t.Helper()
	r, err := newConfigReloader(reloadOptions{
		Enabled:  true,
		Path:     path,
		Interval: 10 * time.Millisecond,
		Debounce: debounce,
		Logger:   discardLogger(),
		Initial:  initial,
		Apply:    rec.apply,
	})
	if err != nil {
		t.Fatalf("newConfigReloader: %v", err)
	}
	return r
}

func parseBody(t *testing.T, body []byte) *Config {
	t.Helper()
	cfg, err := ParseConfig(body)
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	return cfg
}

func TestConfigReloaderAppliesValidChange(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	initial := reloadConfigBody("info", "text")
	if err := os.WriteFile(path, initial, 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	rec := &loggingRecorder{}
	r := newTestReloader(t, path, parseBody(t, initial), rec, 5*time.Millisecond)

	next := reloadConfigBody("debug", "json")
	if err := r.Reload(next); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	if rec.count() != 1 {
		t.Fatalf("apply count = %d, want 1", rec.count())
	}
	if got := rec.last(); got.Level != "debug" || got.Format != "json" {
		t.Fatalf("applied logging = %+v", got)
	}
	status := r.Health()
	if status.Error != "" || status.LastSuccess.IsZero() || status.LastAttempt.IsZero() {
		t.Fatalf("unexpected health status: %+v", status)
	}
}

// TestConfigReloaderRejectsInvalidAndKeepsOld 覆盖验收项：非法配置被拒绝且旧配置保持生效。
func TestConfigReloaderRejectsInvalidAndKeepsOld(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	initial := reloadConfigBody("info", "text")
	if err := os.WriteFile(path, initial, 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	rec := &loggingRecorder{}
	r := newTestReloader(t, path, parseBody(t, initial), rec, 0)
	before := r.Health()

	invalid := []byte("logging: [unterminated\naccounts: []\n")
	if err := r.Reload(invalid); err == nil {
		t.Fatal("invalid YAML should be rejected")
	}
	if rec.count() != 0 {
		t.Fatalf("apply must not run for invalid config, count = %d", rec.count())
	}
	status := r.Health()
	if status.Error == "" {
		t.Fatal("health error should be recorded")
	}
	if !status.LastSuccess.Equal(before.LastSuccess) {
		t.Fatal("last success must not change on rejected config")
	}

	// 相同内容不会重复解析/告警。
	if err := r.Reload(invalid); err == nil {
		t.Fatal("cached rejection should still return an error")
	}
	if rec.count() != 0 {
		t.Fatalf("apply count after duplicate rejection = %d", rec.count())
	}

	// 修好后正常应用，并清空错误。
	if err := r.Reload(reloadConfigBody("warn", "json")); err != nil {
		t.Fatalf("Reload after fix: %v", err)
	}
	if got := r.Health(); got.Error != "" || rec.count() != 1 || rec.last().Level != "warn" {
		t.Fatalf("unexpected state after fix: health=%+v applied=%d", got, rec.count())
	}
}

// TestConfigReloaderRejectsValidationError 覆盖校验失败（而非 YAML 语法）的回滚。
func TestConfigReloaderRejectsValidationError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	initial := reloadConfigBody("info", "text")
	if err := os.WriteFile(path, initial, 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	rec := &loggingRecorder{}
	r := newTestReloader(t, path, parseBody(t, initial), rec, 0)

	err := r.Reload(reloadConfigBody("verbose", "text"))
	if err == nil || !strings.Contains(err.Error(), "logging.level") {
		t.Fatalf("validation error = %v, want logging.level", err)
	}
	if rec.count() != 0 || r.Health().Error == "" {
		t.Fatalf("rejected config must not be applied: %+v", r.Health())
	}
}

// TestConfigReloaderRejectsRegistryValidationError 覆盖启动路径附加校验
// （plugins.* 必须匹配已注册 manifest）同样参与热加载回滚。
func TestConfigReloaderRejectsRegistryValidationError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	initial := reloadConfigBody("info", "text")
	if err := os.WriteFile(path, initial, 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	rec := &loggingRecorder{}
	r, err := newConfigReloader(reloadOptions{
		Enabled:  true,
		Path:     path,
		Interval: 10 * time.Millisecond,
		Logger:   discardLogger(),
		Initial:  parseBody(t, initial),
		Apply:    rec.apply,
		Validate: func(*Config) error {
			return fmt.Errorf("config: plugins.bogus has no registered plugin manifest")
		},
	})
	if err != nil {
		t.Fatalf("newConfigReloader: %v", err)
	}
	if err := r.Reload(reloadConfigBody("warn", "text")); err == nil {
		t.Fatal("registry validation error should reject config")
	}
	if rec.count() != 0 {
		t.Fatalf("apply must not run after registry validation failure: %d", rec.count())
	}
	if status := r.Health(); !strings.Contains(status.Error, "plugins.bogus") {
		t.Fatalf("health error = %q", status.Error)
	}
}

// TestConfigReloaderApplyFailureRollsBack 覆盖 handler/文件应用失败时的回滚。
func TestConfigReloaderApplyFailureRollsBack(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	initial := reloadConfigBody("info", "text")
	if err := os.WriteFile(path, initial, 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	rec := &loggingRecorder{failOn: "error"}
	r := newTestReloader(t, path, parseBody(t, initial), rec, 0)
	before := r.Health()

	err := r.Reload(reloadConfigBody("error", "text"))
	if err == nil || !strings.Contains(err.Error(), "apply") {
		t.Fatalf("apply failure = %v", err)
	}
	status := r.Health()
	if status.Error == "" {
		t.Fatal("apply failure should be recorded")
	}
	if !status.LastSuccess.Equal(before.LastSuccess) {
		t.Fatal("last success must not change after apply failure")
	}
	// 相同内容不会反复触发 apply。
	if err := r.Reload(reloadConfigBody("error", "text")); err == nil {
		t.Fatal("cached apply failure should return an error")
	}
	if rec.count() != 1 {
		t.Fatalf("apply count = %d, want 1", rec.count())
	}
}

func TestConfigReloaderIgnoresIdenticalContent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	initial := reloadConfigBody("info", "text")
	if err := os.WriteFile(path, initial, 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	rec := &loggingRecorder{}
	r := newTestReloader(t, path, parseBody(t, initial), rec, 0)

	if err := r.Reload(initial); err != nil {
		t.Fatalf("Reload identical: %v", err)
	}
	if rec.count() != 0 {
		t.Fatalf("identical content applied %d times", rec.count())
	}
	if got := r.Health(); !got.LastAttempt.IsZero() {
		t.Fatalf("identical content should not count as an attempt: %+v", got)
	}

	changed := reloadConfigBody("warn", "text")
	if err := r.Reload(changed); err != nil {
		t.Fatalf("Reload changed: %v", err)
	}
	if err := r.Reload(changed); err != nil {
		t.Fatalf("Reload duplicate: %v", err)
	}
	if rec.count() != 1 {
		t.Fatalf("apply count = %d, want 1", rec.count())
	}
}

// TestConfigReloaderWatcherAppliesFileChange 走真实文件读取路径。
func TestConfigReloaderWatcherAppliesFileChange(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	initial := reloadConfigBody("info", "text")
	if err := os.WriteFile(path, initial, 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	rec := &loggingRecorder{}
	r := newTestReloader(t, path, parseBody(t, initial), rec, 5*time.Millisecond)
	ctx := t.Context()
	r.Start(ctx)
	defer r.Close()

	if err := os.WriteFile(path, reloadConfigBody("debug", "json"), 0o600); err != nil {
		t.Fatalf("WriteFile change: %v", err)
	}
	waitFor(t, 3*time.Second, func() bool { return rec.count() == 1 })
	if got := rec.last(); got.Level != "debug" || got.Format != "json" {
		t.Fatalf("applied logging = %+v", got)
	}
	if status := r.Health(); status.Error != "" {
		t.Fatalf("reload error: %v", status.Error)
	}
}

// sequenceReader 按顺序返回预置内容，之后重复最后一项，用于确定性防抖测试。
type sequenceReader struct {
	mu         sync.Mutex
	values     [][]byte
	index      int
	readSignal chan struct{}
}

func (s *sequenceReader) read(string) ([]byte, error) {
	s.mu.Lock()
	var value []byte
	if len(s.values) == 0 {
		s.mu.Unlock()
		return nil, os.ErrNotExist
	}
	if s.index < len(s.values)-1 {
		value = s.values[s.index]
		s.index++
	} else {
		value = s.values[len(s.values)-1]
	}
	signal := s.readSignal
	s.mu.Unlock()
	if signal != nil {
		select {
		case signal <- struct{}{}:
		default:
		}
	}
	return value, nil
}

// TestConfigReloaderDebouncesRapidWrites 确认防抖窗口内只应用最终内容。
func TestConfigReloaderDebouncesRapidWrites(t *testing.T) {
	// #729：防抖测试使用内存读取器与手动 ticker，放入 synctest 气泡避免真实超时等待。
	synctest.Test(t, func(t *testing.T) {
		first := reloadConfigBody("debug", "text")
		second := reloadConfigBody("warn", "json")
		ticks := make(chan time.Time)
		var stopOnce sync.Once
		stopped := make(chan struct{})
		reader := &sequenceReader{values: [][]byte{first, second}, readSignal: make(chan struct{}, 16)}
		rec := &loggingRecorder{appliedCh: make(chan struct{}, 4)}
		r, err := newConfigReloader(reloadOptions{
			Enabled:  true,
			Path:     "config.yaml",
			Interval: time.Hour,
			Debounce: time.Hour,
			Logger:   discardLogger(),
			Initial:  parseBody(t, first),
			Apply:    rec.apply,
			ReadFile: reader.read,
			NewTicker: func(time.Duration) (<-chan time.Time, func()) {
				return ticks, func() { stopOnce.Do(func() { close(stopped) }) }
			},
			WaitDebounce: func(ctx context.Context, _ time.Duration) bool {
				select {
				case <-ctx.Done():
					return false
				default:
					return true
				}
			},
		})
		if err != nil {
			t.Fatalf("newConfigReloader: %v", err)
		}
		ctx := t.Context()
		r.Start(ctx)
		defer r.Close()

		sendTick := func() {
			t.Helper()
			select {
			case ticks <- time.Time{}:
			case <-time.After(5 * time.Second):
				t.Fatal("watcher did not receive tick (deadlock guard)")
			}
		}
		// 第一次轮询读取 first，settle 再读到 second，第二轮 settle 稳定后应用 second。
		sendTick()
		select {
		case <-rec.appliedCh:
		case <-time.After(5 * time.Second):
			t.Fatal("rapid writes were not applied (deadlock guard)")
		}
		if rec.count() != 1 {
			t.Fatalf("apply count after rapid writes = %d, want 1", rec.count())
		}
		if got := rec.last(); got.Level != "warn" || got.Format != "json" {
			t.Fatalf("applied logging = %+v, want final content", got)
		}
		// 第二次 tick 读取相同内容不得再次应用；第三次 tick 阻塞确认上一轮已完成。
		sendTick()
		select {
		case <-reader.readSignal:
		case <-time.After(5 * time.Second):
			t.Fatal("watcher did not read stable content")
		}
		sendTick()
		if rec.count() != 1 {
			t.Fatalf("rapid writes applied %d times, want 1", rec.count())
		}
	})
}

func TestConfigReloaderDisabledIsNoop(t *testing.T) {
	reader := &sequenceReader{values: [][]byte{reloadConfigBody("debug", "text")}}
	rec := &loggingRecorder{}
	var tickerCreated atomic.Int32
	r, err := newConfigReloader(reloadOptions{
		Enabled:  false,
		Path:     "config.yaml",
		Interval: 5 * time.Millisecond,
		Logger:   discardLogger(),
		Apply:    rec.apply,
		ReadFile: reader.read,
		NewTicker: func(time.Duration) (<-chan time.Time, func()) {
			tickerCreated.Add(1)
			ticks := make(chan time.Time)
			return ticks, func() {}
		},
	})
	if err != nil {
		t.Fatalf("newConfigReloader: %v", err)
	}
	r.Start(context.Background())
	defer r.Close()

	if got := tickerCreated.Load(); got != 0 {
		t.Fatalf("disabled reloader started %d tickers, want 0", got)
	}
	if rec.count() != 0 {
		t.Fatalf("disabled reloader applied %d changes", rec.count())
	}
	if status := r.Health(); status.Enabled {
		t.Fatalf("disabled reloader health enabled = true: %+v", status)
	}
}

func TestConfigReloaderReadErrorKeepsOldConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	initial := reloadConfigBody("info", "text")
	if err := os.WriteFile(path, initial, 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	rec := &loggingRecorder{}
	r := newTestReloader(t, path, parseBody(t, initial), rec, 0)
	ctx := t.Context()
	r.Start(ctx)
	defer r.Close()

	if err := os.Remove(path); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	waitFor(t, 2*time.Second, func() bool { return r.Health().Error != "" })
	if rec.count() != 0 {
		t.Fatalf("read error applied %d changes", rec.count())
	}
}

// TestConfigReloaderAppliesLoggingToManager 覆盖 watcher 与日志管理器的真实集成：
// 文件变化后 level/format/file 全部生效，且旧 logger 引用继续可用。
func TestConfigReloaderAppliesLoggingToManager(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	initial := reloadConfigBody("info", "text")
	if err := os.WriteFile(path, initial, 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	console := &bytes.Buffer{}
	logMgr, err := newLogManager(LoggingConfig{Level: "info", Format: "text"}, console, nil)
	if err != nil {
		t.Fatalf("newLogManager: %v", err)
	}
	defer func() { _ = logMgr.Close() }()
	logger := logMgr.Logger()

	r, err := newConfigReloader(reloadOptions{
		Enabled:  true,
		Path:     path,
		Interval: 10 * time.Millisecond,
		Debounce: 5 * time.Millisecond,
		Logger:   discardLogger(),
		Initial:  parseBody(t, initial),
		Apply: func(next *Config) error {
			if next.Logging == logMgr.Config() {
				return nil
			}
			return logMgr.Apply(next.Logging)
		},
	})
	if err != nil {
		t.Fatalf("newConfigReloader: %v", err)
	}
	ctx := t.Context()
	r.Start(ctx)
	defer r.Close()

	logPath := filepath.Join(dir, "logs", "reload.log")
	if err := os.WriteFile(path, reloadConfigBodyWithFile("debug", "json", logPath), 0o600); err != nil {
		t.Fatalf("WriteFile change: %v", err)
	}
	waitFor(t, 3*time.Second, func() bool {
		got := logMgr.Config()
		return got.Level == "debug" && got.Format == "json" && got.File == logPath
	})
	logger.Debug("hot-reloaded")
	if !strings.Contains(console.String(), `"msg":"hot-reloaded"`) {
		t.Fatalf("console did not use JSON after reload:\n%s", console.String())
	}
	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read log file: %v", err)
	}
	if !strings.Contains(string(raw), `"msg":"hot-reloaded"`) {
		t.Fatalf("log file missing hot-reloaded entry:\n%s", raw)
	}
}

// TestReloadFailureLeavesReadinessUnchanged 覆盖 admin 行为：
// 失败的重载只写 /healthz 的 config_reload，不改变 /readyz。
func TestReloadFailureLeavesReadinessUnchanged(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	initial := reloadConfigBody("info", "text")
	if err := os.WriteFile(path, initial, 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	rec := &loggingRecorder{}
	r := newTestReloader(t, path, parseBody(t, initial), rec, 0)

	admin, err := control.New(control.Config{
		Node:     "node-a",
		Addr:     "127.0.0.1:0",
		Accounts: func() []runtime.AccountStatus { return nil },
		Ready:    func(context.Context) error { return nil },
		Reload:   r.Health,
	})
	if err != nil {
		t.Fatalf("control.New: %v", err)
	}
	if err := admin.Start(); err != nil {
		t.Fatalf("admin.Start: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = admin.Stop(ctx)
	})
	base := "http://" + admin.Addr()

	if err := r.Reload([]byte("logging: [unterminated\n")); err == nil {
		t.Fatal("invalid config should be rejected")
	}
	status, body := getJSON(t, base+"/healthz")
	if status != http.StatusOK || !strings.Contains(body, `"config_reload"`) || !strings.Contains(body, `"error"`) {
		t.Fatalf("healthz after failed reload = %d %s", status, body)
	}
	if status, body := getJSON(t, base+"/readyz"); status != http.StatusOK {
		t.Fatalf("readyz after failed reload = %d %s", status, body)
	}

	if err := r.Reload(reloadConfigBody("debug", "json")); err != nil {
		t.Fatalf("Reload valid: %v", err)
	}
	status, body = getJSON(t, base+"/healthz")
	if status != http.StatusOK || !strings.Contains(body, `"last_success"`) || strings.Contains(body, `"error"`) {
		t.Fatalf("healthz after successful reload = %d %s", status, body)
	}
	if status, body := getJSON(t, base+"/readyz"); status != http.StatusOK {
		t.Fatalf("readyz after successful reload = %d %s", status, body)
	}
}

func TestRestartOnlyChanges(t *testing.T) {
	base := &Config{
		Version: 1,
		Accounts: []AccountConfig{{
			Tenant: "default", Platform: "onebot", Account: "10001",
		}},
		Logging: LoggingConfig{Level: "info", Format: "text"},
	}
	if got := restartOnlyChanges(base, base); len(got) != 0 {
		t.Fatalf("no changes reported %v", got)
	}

	hot := *base
	hot.Logging = LoggingConfig{Level: "debug", Format: "json", File: "logs/x.log"}
	if got := restartOnlyChanges(base, &hot); len(got) != 0 {
		t.Fatalf("logging change reported restart-only fields: %v", got)
	}

	cases := []struct {
		name   string
		mutate func(*Config)
		want   string
	}{
		{"node", func(c *Config) { c.Node.ID = "other" }, "node"},
		{"accounts", func(c *Config) { c.Accounts[0].Account = "10002" }, "accounts"},
		{"ha", func(c *Config) { c.HA.Mode = "standalone" }, "ha"},
		{"state", func(c *Config) { c.State.Backend = "file" }, "state"},
		{"admin", func(c *Config) { c.Admin.Listen = "127.0.0.1:8091" }, "admin"},
		{"observability", func(c *Config) { c.Observability.Tracing.Enabled = true }, "observability"},
		{"plugins", func(c *Config) { c.Plugins = map[string]map[string]any{"ping": {"enabled": false}} }, "plugins"},
		{"reload", func(c *Config) { c.Reload.Interval = "5s" }, "reload"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			next := *base
			next.Accounts = append([]AccountConfig(nil), base.Accounts...)
			tc.mutate(&next)
			got := restartOnlyChanges(base, &next)
			if !containsString(got, tc.want) {
				t.Fatalf("restartOnlyChanges = %v, want %q", got, tc.want)
			}
		})
	}
}

func containsString(list []string, want string) bool {
	return slices.Contains(list, want)
}

func waitFor(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("condition not met before timeout")
}

func getJSON(t *testing.T, url string) (int, string) {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return resp.StatusCode, string(body)
}

func TestReloadNowWhenPollingDisabled(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	initial := reloadConfigBody("info", "text")
	if err := os.WriteFile(path, initial, 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	rec := &loggingRecorder{}
	r, err := newConfigReloader(reloadOptions{
		Enabled:  false,
		Path:     path,
		Interval: time.Second,
		Logger:   discardLogger(),
		Initial:  parseBody(t, initial),
		Apply:    rec.apply,
	})
	if err != nil {
		t.Fatalf("newConfigReloader: %v", err)
	}
	next := reloadConfigBody("debug", "json")
	if err := os.WriteFile(path, next, 0o600); err != nil {
		t.Fatalf("WriteFile next: %v", err)
	}
	result, err := r.ReloadNow(context.Background())
	if err != nil {
		t.Fatalf("ReloadNow: %v", err)
	}
	if !result.Applied || rec.count() != 1 || rec.last().Level != "debug" {
		t.Fatalf("result = %+v applied=%d last=%+v", result, rec.count(), rec.last())
	}
	if result.Status.LastSuccess.IsZero() || result.Status.LastAttempt.IsZero() {
		t.Fatalf("status = %+v", result.Status)
	}

	if err := os.WriteFile(path, []byte("{not yaml"), 0o600); err != nil {
		t.Fatalf("WriteFile bad: %v", err)
	}
	result, err = r.ReloadNow(context.Background())
	if err == nil {
		t.Fatal("invalid config should be rejected")
	}
	if result.Applied || rec.count() != 1 || result.Status.Error == "" {
		t.Fatalf("rejected result = %+v applied=%d last=%+v", result, rec.count(), rec.last())
	}
}

// decodeConfigReloadHealth 读取 /healthz 的 config_reload 快照并校验可解析。
func decodeConfigReloadHealth(t *testing.T, base string) control.ReloadStatus {
	t.Helper()
	status, body := getJSON(t, base+"/healthz")
	if status != http.StatusOK {
		t.Fatalf("GET /healthz = %d %s", status, body)
	}
	var payload struct {
		ConfigReload *control.ReloadStatus `json:"config_reload"`
	}
	if err := jsonx.Unmarshal([]byte(body), &payload); err != nil {
		t.Fatalf("decode /healthz: %v (%s)", err, body)
	}
	if payload.ConfigReload == nil {
		t.Fatalf("/healthz missing config_reload: %s", body)
	}
	return *payload.ConfigReload
}

// TestConfigReloaderWatcherReportsSchedulerRestartRequired 覆盖轮询监听路径：
// 修改 scheduler.* 后配置被接受必然导致 restart_required 报告 scheduler，
// 不得静默当作已应用；可抓住 configSectionSpecs 漏掉 scheduler 的错误实现。
func TestConfigReloaderWatcherReportsSchedulerRestartRequired(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	initialRaw := reloadConfigBody("info", "text")
	if err := os.WriteFile(path, initialRaw, 0o600); err != nil {
		t.Fatalf("WriteFile initial: %v", err)
	}
	nextRaw := reloadConfigBodyWithSections("info", "text", `scheduler:
  timezone: Asia/Shanghai
  max_jobs: 10
`)
	rec := &loggingRecorder{}
	ticks := make(chan time.Time)
	r, err := newConfigReloader(reloadOptions{
		Enabled:   true,
		Path:      path,
		Interval:  time.Hour,
		Debounce:  0,
		Logger:    discardLogger(),
		Initial:   parseBody(t, initialRaw),
		Apply:     rec.apply,
		NewTicker: func(time.Duration) (<-chan time.Time, func()) { return ticks, func() {} },
	})
	if err != nil {
		t.Fatalf("newConfigReloader: %v", err)
	}
	r.Start(t.Context())
	t.Cleanup(r.Close)

	if err := os.WriteFile(path, nextRaw, 0o600); err != nil {
		t.Fatalf("WriteFile next: %v", err)
	}
	select {
	case ticks <- time.Time{}:
	case <-time.After(5 * time.Second):
		t.Fatal("watcher did not receive tick (deadlock guard)")
	}
	waitFor(t, 3*time.Second, func() bool {
		status := r.Health()
		return status.Error == "" && slices.Contains(status.RestartRequired, "scheduler")
	})
	status := r.Health()
	if !slices.Equal(status.RestartRequired, []string{"scheduler"}) {
		t.Fatalf("watcher restart_required = %v, want [scheduler]", status.RestartRequired)
	}
	if len(status.RestartDiagnostics) != 1 || !strings.Contains(status.RestartDiagnostics[0], "scheduler:") ||
		!strings.Contains(status.RestartDiagnostics[0], "restart required") {
		t.Fatalf("watcher restart diagnostics = %v", status.RestartDiagnostics)
	}
	current := r.CurrentConfig()
	if current == nil || current.Scheduler.Timezone != "Asia/Shanghai" || current.Scheduler.MaxJobs != 10 {
		t.Fatalf("watcher current scheduler = %+v", current)
	}
	if got := rec.count(); got != 1 {
		t.Fatalf("watcher apply calls = %d, want 1", got)
	}
}

// TestConfigReloaderReloadNowReportsSchedulerAndReplayRestartRequired 覆盖手动/
// 轮询共用 ReloadNow 路径与 /healthz 快照：scheduler 与 replay 变化都必须进入
// restart_required，并在重启后的新基线中清空。错误实现：漏掉 scheduler/replay
// spec 时 result/health 的 restart_required 为空、断言失败。
func TestConfigReloaderReloadNowReportsSchedulerAndReplayRestartRequired(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	initialRaw := reloadConfigBody("info", "text")
	if err := os.WriteFile(path, initialRaw, 0o600); err != nil {
		t.Fatalf("WriteFile initial: %v", err)
	}
	rec := &loggingRecorder{}
	r, err := newConfigReloader(reloadOptions{
		Enabled:  false,
		Path:     path,
		Interval: time.Second,
		Logger:   discardLogger(),
		Initial:  parseBody(t, initialRaw),
		Apply:    rec.apply,
	})
	if err != nil {
		t.Fatalf("newConfigReloader: %v", err)
	}
	t.Cleanup(r.Close)

	admin, err := control.New(control.Config{
		Node:     "node-a",
		Addr:     "127.0.0.1:0",
		Accounts: func() []runtime.AccountStatus { return nil },
		Ready:    func(context.Context) error { return nil },
		Reload:   r.Health,
	})
	if err != nil {
		t.Fatalf("control.New: %v", err)
	}
	if err := admin.Start(); err != nil {
		t.Fatalf("admin.Start: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = admin.Stop(ctx)
	})
	base := "http://" + admin.Addr()

	schedulerRaw := reloadConfigBodyWithSections("info", "text", `scheduler:
  timezone: Asia/Shanghai
  max_jobs: 10
`)
	if err := os.WriteFile(path, schedulerRaw, 0o600); err != nil {
		t.Fatalf("WriteFile scheduler: %v", err)
	}
	result, err := r.ReloadNow(context.Background())
	if err != nil {
		t.Fatalf("ReloadNow scheduler: %v", err)
	}
	if !result.Applied || !slices.Equal(result.RestartRequired, []string{"scheduler"}) ||
		!slices.Equal(result.Status.RestartRequired, []string{"scheduler"}) || result.Status.Error != "" ||
		result.Status.LastSuccess.IsZero() {
		t.Fatalf("ReloadNow scheduler result = %+v", result)
	}
	if len(result.RestartDiagnostics) != 1 || !strings.Contains(result.RestartDiagnostics[0], "scheduler:") ||
		!strings.Contains(result.RestartDiagnostics[0], "restart required") {
		t.Fatalf("ReloadNow scheduler diagnostics = %v", result.RestartDiagnostics)
	}
	health := decodeConfigReloadHealth(t, base)
	if !slices.Equal(health.RestartRequired, []string{"scheduler"}) || len(health.RestartDiagnostics) != 1 ||
		!strings.Contains(health.RestartDiagnostics[0], "scheduler:") || health.Error != "" {
		t.Fatalf("healthz scheduler status = %+v", health)
	}
	healthAgain := decodeConfigReloadHealth(t, base)
	if !slices.Equal(healthAgain.RestartRequired, health.RestartRequired) ||
		!slices.Equal(healthAgain.RestartDiagnostics, health.RestartDiagnostics) || healthAgain.Error != health.Error {
		t.Fatalf("repeated healthz changed: %+v -> %+v", health, healthAgain)
	}

	replayRaw := reloadConfigBodyWithSections("info", "text", `scheduler:
  timezone: Asia/Shanghai
  max_jobs: 10
replay:
  deterministic: true
  seed: 7
  virtual_start: "2026-01-01"
  virtual_end: "2026-01-02"
`)
	if err := os.WriteFile(path, replayRaw, 0o600); err != nil {
		t.Fatalf("WriteFile replay: %v", err)
	}
	result, err = r.ReloadNow(context.Background())
	if err != nil {
		t.Fatalf("ReloadNow replay: %v", err)
	}
	if !result.Applied || !slices.Equal(result.RestartRequired, []string{"replay"}) ||
		!slices.Equal(result.Status.RestartRequired, []string{"replay"}) || result.Status.Error != "" {
		t.Fatalf("ReloadNow replay result = %+v", result)
	}
	if len(result.RestartDiagnostics) != 1 || !strings.Contains(result.RestartDiagnostics[0], "replay:") ||
		!strings.Contains(result.RestartDiagnostics[0], "restart required") {
		t.Fatalf("ReloadNow replay diagnostics = %v", result.RestartDiagnostics)
	}
	health = decodeConfigReloadHealth(t, base)
	if !slices.Equal(health.RestartRequired, []string{"replay"}) || len(health.RestartDiagnostics) != 1 ||
		!strings.Contains(health.RestartDiagnostics[0], "replay:") || health.Error != "" {
		t.Fatalf("healthz replay status = %+v", health)
	}

	// 重启后以持久化配置为新基线，restart_required 快照清空。
	restarted, err := newConfigReloader(reloadOptions{
		Enabled:  false,
		Path:     path,
		Interval: time.Second,
		Logger:   discardLogger(),
		Initial:  parseBody(t, replayRaw),
	})
	if err != nil {
		t.Fatalf("newConfigReloader restarted: %v", err)
	}
	if got := restarted.Health().RestartRequired; len(got) != 0 {
		t.Fatalf("restarted health restart_required = %v, want empty", got)
	}
	restartedResult, err := restarted.ReloadNow(context.Background())
	if err != nil {
		t.Fatalf("restarted ReloadNow: %v", err)
	}
	if len(restartedResult.RestartRequired) != 0 || len(restartedResult.Status.RestartRequired) != 0 {
		t.Fatalf("restarted ReloadNow result = %+v, want no restart required", restartedResult)
	}
}
