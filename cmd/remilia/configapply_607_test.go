package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/egress"
	"github.com/KomeiDiSanXian/remilia/v2/secret"
)

func configRollbackRaw(root, level, format, workflowRev, egressSecret string) []byte {
	return []byte(fmt.Sprintf(`version: 1
logging:
  level: %s
  format: %s
reload:
  enabled: false
  interval: 2s
egress:
  enabled: true
  dlq_dir: %q
  subscriptions:
    - name: audit
      url: "https://hooks.example.com/remilia"
      secret: %q
accounts:
  - tenant: default
    platform: onebot
    account: "10001"
    onebot: {mode: reverse, listen: "127.0.0.1:18080"}
plugins:
  workflow:
    revision: %q
`, level, format, filepath.Join(root, "dlq"), egressSecret, workflowRev))
}

func cloneWorkflowMap(raw map[string]any) map[string]any {
	if raw == nil {
		return nil
	}
	out := make(map[string]any, len(raw))
	maps.Copy(out, raw)
	return out
}

type rollbackWorkflowRecorder struct {
	mu      sync.Mutex
	current map[string]any
	present bool
	calls   []map[string]any
	fail    func(map[string]any) error
}

func newRollbackWorkflowRecorder(initial map[string]any, present bool) *rollbackWorkflowRecorder {
	return &rollbackWorkflowRecorder{current: cloneWorkflowMap(initial), present: present}
}

func (r *rollbackWorkflowRecorder) reload(_ context.Context, raw map[string]any) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, cloneWorkflowMap(raw))
	if r.fail != nil {
		if err := r.fail(raw); err != nil {
			return err
		}
	}
	r.current = cloneWorkflowMap(raw)
	r.present = raw != nil
	return nil
}

func (r *rollbackWorkflowRecorder) state() (map[string]any, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return cloneWorkflowMap(r.current), r.present
}

func (r *rollbackWorkflowRecorder) callCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.calls)
}

type flakySecretSink struct {
	secret   atomic.Value
	failNext atomic.Bool
	failErr  error
}

func newFlakySecretSink(initial string) *flakySecretSink {
	s := &flakySecretSink{failErr: errors.New("injected sink secret update failure")}
	s.secret.Store(initial)
	return s
}

func (s *flakySecretSink) Deliver(context.Context, egress.Delivery) error { return nil }
func (s *flakySecretSink) Close(context.Context) error                    { return nil }
func (s *flakySecretSink) UpdateSecret(secret string) error {
	if strings.TrimSpace(secret) == "" {
		return errors.New("empty secret")
	}
	if s.failNext.CompareAndSwap(true, false) {
		return s.failErr
	}
	s.secret.Store(secret)
	return nil
}
func (s *flakySecretSink) currentSecret() string {
	value, _ := s.secret.Load().(string)
	return value
}

func newRollbackTestApplier(t *testing.T, initialRaw []byte, sink *flakySecretSink) (*configReloader, *logManager, *rollbackWorkflowRecorder, *atomic.Bool, *configRuntimeApplier) {
	t.Helper()
	initial, err := ParseConfig(initialRaw)
	if err != nil {
		t.Fatalf("ParseConfig initial: %v", err)
	}
	console := &bytes.Buffer{}
	logMgr, err := newLogManager(initial.Logging, console, nil)
	if err != nil {
		t.Fatalf("newLogManager: %v", err)
	}
	t.Cleanup(func() { _ = logMgr.Close() })
	var dispatcher *egress.Dispatcher
	if sink != nil {
		settings, settingsErr := initial.EgressSettings()
		if settingsErr != nil {
			t.Fatalf("EgressSettings: %v", settingsErr)
		}
		dispatcher, err = egress.New(settings, egress.WithSinkFactory(func(egress.Subscription) (egress.Sink, error) {
			return sink, nil
		}))
		if err != nil {
			t.Fatalf("egress.New: %v", err)
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			_ = dispatcher.Close(ctx)
		})
	}
	workflow, present := workflowFromConfig(initial)
	recorder := newRollbackWorkflowRecorder(workflow, present)
	controller := newConfigRuntimeApplier(
		initial,
		logMgr,
		dispatcher,
		secret.NewRegistry(initial.SecretValues()...),
		func() bool { return true },
		recorder.reload,
	)
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, initialRaw, 0o600); err != nil {
		t.Fatalf("WriteFile initial config: %v", err)
	}
	var failApplyConfig atomic.Bool
	r, err := newConfigReloader(reloadOptions{
		Enabled:           false,
		Path:              path,
		Interval:          time.Second,
		Logger:            discardLogger(),
		Initial:           initial,
		ApplyWithRollback: controller.ApplyWithRollback,
		ApplyConfig: func(previous, next *Config) error {
			if failApplyConfig.Load() {
				return fmt.Errorf("injected apply config failure for secret %s", next.Egress.Subscriptions[0].Secret)
			}
			return controller.ApplyConfig(previous, next)
		},
	})
	if err != nil {
		t.Fatalf("newConfigReloader: %v", err)
	}
	t.Cleanup(func() { r.Close() })
	return r, logMgr, recorder, &failApplyConfig, controller
}

func workflowRevision(t *testing.T, cfg *Config) string {
	t.Helper()
	raw, ok := cfg.Plugins["workflow"]
	if !ok {
		t.Fatal("workflow config missing")
	}
	rev, _ := raw["revision"].(string)
	return rev
}

// TestRejectedReloadRollsBackApplySideEffects607 覆盖 #607：Apply 成功而
// ApplyConfig 失败时，logging、workflow 规则与 appliedWorkflow 基线必须回滚；
// 重试同一语义配置必须重新应用，不能因陈旧基线跳过。
func TestRejectedReloadRollsBackApplySideEffects607(t *testing.T) {
	cases := []struct {
		name        string
		nextRaw     func(root string) []byte
		wantLogging LoggingConfig
		workflowRev string
		expectApply bool
	}{
		{
			name: "logging-only",
			nextRaw: func(root string) []byte {
				return configRollbackRaw(root, "debug", "json", "1", "old-egress-secret-607")
			},
			wantLogging: LoggingConfig{Level: "debug", Format: "json"},
			workflowRev: "1",
			expectApply: true,
		},
		{
			name: "workflow-only",
			nextRaw: func(root string) []byte {
				return configRollbackRaw(root, "info", "text", "2", "old-egress-secret-607")
			},
			wantLogging: LoggingConfig{Level: "info", Format: "text"},
			workflowRev: "2",
			expectApply: true,
		},
		{
			name: "logging-and-workflow",
			nextRaw: func(root string) []byte {
				return configRollbackRaw(root, "warn", "json", "2", "old-egress-secret-607")
			},
			wantLogging: LoggingConfig{Level: "warn", Format: "json"},
			workflowRev: "2",
			expectApply: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			initialRaw := configRollbackRaw(root, "info", "text", "1", "old-egress-secret-607")
			r, logMgr, wf, failApplyConfig, _ := newRollbackTestApplier(t, initialRaw, nil)
			initial := r.CurrentConfig()
			nextRaw := tc.nextRaw(root)
			failApplyConfig.Store(true)

			err := r.Reload(nextRaw)
			if err == nil {
				t.Fatal("Reload should fail when ApplyConfig fails")
			}
			if !strings.Contains(err.Error(), "apply secrets") || !strings.Contains(err.Error(), "<redacted>") {
				t.Fatalf("reload error = %v, want apply secrets with redacted secret", err)
			}
			if strings.Contains(err.Error(), "new-egress-secret") || strings.Contains(err.Error(), "old-egress-secret-607") {
				t.Fatalf("reload error leaked egress secret: %v", err)
			}
			if got := r.CurrentConfig(); got != initial {
				t.Fatalf("CurrentConfig changed on rejected reload")
			}
			if got := logMgr.Config(); got != initial.Logging {
				t.Fatalf("logging side effect not rolled back: got %+v want %+v", got, initial.Logging)
			}
			if state, present := wf.state(); !present || state["revision"] != "1" {
				t.Fatalf("workflow state not rolled back: state=%v present=%v", state, present)
			}
			r.mu.Lock()
			lastApplied := r.lastApplied
			r.mu.Unlock()
			if lastApplied != nil {
				t.Fatalf("lastApplied set on rejected reload: %q", lastApplied)
			}

			// 同一语义配置（仅增加注释改变原始字节）重试：必须重新应用并到达
			// 期望的 logging/workflow 状态，证明回滚恢复了基线。
			failApplyConfig.Store(false)
			retryRaw := append(append([]byte(nil), nextRaw...), []byte("\n# retry after rollback\n")...)
			beforeCalls := wf.callCount()
			if err := r.Reload(retryRaw); err != nil {
				t.Fatalf("retry Reload: %v", err)
			}
			if got := logMgr.Config(); got != tc.wantLogging {
				t.Fatalf("logging after retry = %+v, want %+v", got, tc.wantLogging)
			}
			if rt := r.CurrentConfig(); rt.Logging != tc.wantLogging || workflowRevision(t, rt) != tc.workflowRev {
				t.Fatalf("current config after retry = %+v", rt)
			}
			state, present := wf.state()
			if !present || state["revision"] != tc.workflowRev {
				t.Fatalf("workflow after retry = %v present=%v, want rev=%s", state, present, tc.workflowRev)
			}
			if tc.name == "workflow-only" || tc.name == "logging-and-workflow" {
				if wf.callCount() <= beforeCalls {
					t.Fatal("retry did not re-apply workflow config (stale appliedWorkflow baseline?)")
				}
			}
		})
	}
}

func TestRejectedReloadEgressSecretFailureRollsBackAndRetries607(t *testing.T) {
	root := t.TempDir()
	initialRaw := configRollbackRaw(root, "info", "text", "1", "old-egress-secret-607")
	sink := newFlakySecretSink("old-egress-secret-607")
	r, logMgr, wf, _, controller := newRollbackTestApplier(t, initialRaw, sink)
	initial := r.CurrentConfig()
	nextRaw := configRollbackRaw(root, "debug", "json", "2", "new-egress-secret-607")
	// 让 controller.ApplyConfig 走真实 egress.UpdateSecrets，并由 sink 首次失败。
	r.applyConfig = controller.ApplyConfig
	sink.failNext.Store(true)

	err := r.Reload(nextRaw)
	if err == nil {
		t.Fatal("Reload should fail when egress sink UpdateSecret fails")
	}
	if !strings.Contains(err.Error(), "apply secrets") || !strings.Contains(err.Error(), "injected sink secret update failure") {
		t.Fatalf("reload error = %v", err)
	}
	if got := logMgr.Config(); got != initial.Logging {
		t.Fatalf("logging not rolled back on egress failure: %+v", got)
	}
	if state, present := wf.state(); !present || state["revision"] != "1" {
		t.Fatalf("workflow not rolled back on egress failure: %v present=%v", state, present)
	}
	if got := sink.currentSecret(); got != "old-egress-secret-607" {
		t.Fatalf("egress secret after failed rotation = %q, want old", got)
	}
	if got := r.CurrentConfig(); got != initial {
		t.Fatalf("CurrentConfig changed on rejected egress rotation")
	}
	retryRaw := append(append([]byte(nil), nextRaw...), []byte("\n# retry egress rotation\n")...)
	if err := r.Reload(retryRaw); err != nil {
		t.Fatalf("retry Reload after egress failure: %v", err)
	}
	if got := logMgr.Config(); got.Format != "json" || got.Level != "debug" {
		t.Fatalf("logging after egress retry = %+v", got)
	}
	if state, present := wf.state(); !present || state["revision"] != "2" {
		t.Fatalf("workflow after egress retry = %v present=%v", state, present)
	}
	if got := sink.currentSecret(); got != "new-egress-secret-607" {
		t.Fatalf("egress secret after retry = %q, want new", got)
	}
}

func TestRejectedReloadLegacyApplyRollbackFallback607(t *testing.T) {
	initialRaw := configWriteBody("info", "text", "old-onebot-token")
	initial, err := ParseConfig(initialRaw)
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	var mu sync.Mutex
	applied := initial.Logging
	r, err := newConfigReloader(reloadOptions{
		Enabled:  false,
		Path:     filepath.Join(t.TempDir(), "config.yaml"),
		Interval: time.Second,
		Logger:   discardLogger(),
		Initial:  initial,
		Apply: func(next *Config) error {
			mu.Lock()
			applied = next.Logging
			mu.Unlock()
			return nil
		},
		ApplyConfig: func(*Config, *Config) error {
			return errors.New("injected secrets apply failure")
		},
	})
	if err != nil {
		t.Fatalf("newConfigReloader: %v", err)
	}
	nextRaw := configWriteBody("debug", "json", "new-onebot-token")
	if err := r.Reload(nextRaw); err == nil {
		t.Fatal("Reload should fail when ApplyConfig fails")
	}
	mu.Lock()
	got := applied
	mu.Unlock()
	if got != initial.Logging {
		t.Fatalf("legacy Apply side effect not rolled back: got %+v want %+v", got, initial.Logging)
	}
}

func TestRejectedWriteConfigRollsBackFileAndRuntime607(t *testing.T) {
	root := t.TempDir()
	initialRaw := configRollbackRaw(root, "info", "text", "1", "old-egress-secret-607")
	r, logMgr, wf, failApplyConfig, _ := newRollbackTestApplier(t, initialRaw, nil)
	initial := r.CurrentConfig()
	nextRaw := configRollbackRaw(root, "debug", "json", "2", "new-egress-secret-607")
	failApplyConfig.Store(true)
	if _, err := r.WriteConfig(context.Background(), nextRaw); err == nil {
		t.Fatal("WriteConfig should fail when ApplyConfig fails")
	}
	fileRaw, err := os.ReadFile(r.path)
	if err != nil {
		t.Fatalf("ReadFile config: %v", err)
	}
	if !bytes.Equal(fileRaw, initialRaw) {
		t.Fatalf("config file changed after rejected write:\n%s", fileRaw)
	}
	if got := logMgr.Config(); got != initial.Logging {
		t.Fatalf("logging not rolled back on rejected write: %+v", got)
	}
	if state, present := wf.state(); !present || state["revision"] != "1" {
		t.Fatalf("workflow not rolled back on rejected write: %v present=%v", state, present)
	}
	if got := r.CurrentConfig(); got != initial {
		t.Fatal("CurrentConfig changed on rejected write")
	}
	failApplyConfig.Store(false)
	if _, err := r.WriteConfig(context.Background(), nextRaw); err != nil {
		t.Fatalf("retry WriteConfig: %v", err)
	}
	fileRaw, err = os.ReadFile(r.path)
	if err != nil {
		t.Fatalf("ReadFile config after retry: %v", err)
	}
	if !bytes.Equal(fileRaw, nextRaw) {
		t.Fatalf("config file not persisted after retry")
	}
	if got := logMgr.Config(); got.Level != "debug" || got.Format != "json" {
		t.Fatalf("logging after retry = %+v", got)
	}
	if state, present := wf.state(); !present || state["revision"] != "2" {
		t.Fatalf("workflow after retry = %v present=%v", state, present)
	}
}

func TestRejectedReloadSurfacesRollbackFailure607(t *testing.T) {
	root := t.TempDir()
	initialRaw := configRollbackRaw(root, "info", "text", "1", "old-egress-secret-607")
	r, logMgr, wf, failApplyConfig, _ := newRollbackTestApplier(t, initialRaw, nil)
	failApplyConfig.Store(true)
	wf.mu.Lock()
	wf.fail = func(raw map[string]any) error {
		if raw != nil && raw["revision"] == "1" {
			return errors.New("restore workflow rejected")
		}
		return nil
	}
	wf.mu.Unlock()
	nextRaw := configRollbackRaw(root, "debug", "json", "2", "new-egress-secret-607")
	err := r.Reload(nextRaw)
	if err == nil {
		t.Fatal("Reload should fail with rollback failure")
	}
	if !strings.Contains(err.Error(), "rollback failed") || !strings.Contains(err.Error(), "restore plugins.workflow") {
		t.Fatalf("reload error = %v, want explicit rollback failure", err)
	}
	if got := logMgr.Config(); got != r.CurrentConfig().Logging {
		t.Fatalf("logging rollback failed before workflow failure: %+v", got)
	}
}
