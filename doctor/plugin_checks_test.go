package doctor

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

func startDoctorExtensionHost(t *testing.T, name string, config map[string]any, register func(pctx *plugin.Context) error) (*plugin.Host, *plugin.ExtensionRegistry) {
	t.Helper()
	ext := plugin.NewExtensionRegistry()
	reg := plugin.NewRegistry()
	if err := reg.Register(func() *plugin.Descriptor {
		return &plugin.Descriptor{
			Manifest: plugin.Manifest{
				APIVersion: "v2",
				Name:       name,
				Version:    "1.0.0",
				Scope:      plugin.ScopeNode,
				Source:     plugin.SourceBuiltin,
				Isolation:  plugin.IsolationInProc,
			},
			Setup: func(pctx *plugin.Context) (any, error) {
				if err := register(pctx); err != nil {
					return nil, err
				}
				return name, nil
			},
		}
	}); err != nil {
		t.Fatalf("Register %s: %v", name, err)
	}
	var plugins map[string]map[string]any
	if config != nil {
		plugins = map[string]map[string]any{name: config}
	}
	host, err := plugin.NewHost(plugin.HostConfig{
		Scope:      plugin.ScopeNode,
		Registry:   reg,
		Config:     plugins,
		Extensions: ext,
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := host.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = host.Stop(context.Background()) })
	return host, ext
}

// TestPluginDoctorChecksAppendStableEntries 覆盖组件契约：注册的插件检查追加到
// 固定检查之后，名称/顺序稳定，未注册插件时不改变既有 10 项报告（#426）。
func TestPluginDoctorChecksAppendStableEntries(t *testing.T) {
	in := baseInput(t)
	if report := Run(context.Background(), in); len(report.Checks) != 12 {
		t.Fatalf("without extensions checks = %d, want 12", len(report.Checks))
	}

	_, ext := startDoctorExtensionHost(t, "ops", nil, func(pctx *plugin.Context) error {
		if err := pctx.DoctorChecks.Add(plugin.DoctorCheck{
			Name: "zeta",
			Check: func(context.Context) plugin.DoctorResult {
				return plugin.DoctorResult{Status: plugin.DoctorPass, Message: "zeta ok", Details: map[string]any{"count": 2}}
			},
		}); err != nil {
			return err
		}
		if err := pctx.DoctorChecks.Add(plugin.DoctorCheck{
			Name: "alpha",
			Check: func(context.Context) plugin.DoctorResult {
				return plugin.DoctorResult{Status: plugin.DoctorSkip, Message: "alpha skipped"}
			},
		}); err != nil {
			return err
		}
		return pctx.DoctorChecks.Add(plugin.DoctorCheck{
			Name: "beta",
			Check: func(context.Context) plugin.DoctorResult {
				return plugin.DoctorResult{
					Status:  plugin.DoctorFail,
					Message: "beta failed",
					Hint:    "fix beta",
					Details: map[string]any{"nested": map[string]any{"queue": "default"}},
				}
			},
		})
	})
	in.Extensions = ext
	report := Run(context.Background(), in)
	if len(report.Checks) != 15 {
		t.Fatalf("checks = %d, want 15", len(report.Checks))
	}
	tail := report.Checks[12:]
	wantNames := []string{"plugin.ops.alpha", "plugin.ops.beta", "plugin.ops.zeta"}
	wantStatuses := []Status{StatusSkip, StatusFail, StatusPass}
	for i := range wantNames {
		if tail[i].Name != wantNames[i] || tail[i].Status != wantStatuses[i] {
			t.Fatalf("tail[%d] = %+v, want name=%s status=%s", i, tail[i], wantNames[i], wantStatuses[i])
		}
	}
	if tail[2].Details["count"] != 2 {
		t.Fatalf("zeta details = %+v", tail[2].Details)
	}
	if report.Summary.Fail != 1 || report.Summary.Skip < 3 || report.Failed() != true {
		// beta 是唯一新增 fail；原有 skip 项保持原位。
		t.Fatalf("summary = %+v, want one failure and plugin skips preserved", report.Summary)
	}
	raw, err := jsonx.Marshal(report)
	if err != nil {
		t.Fatalf("Marshal report: %v", err)
	}
	if !strings.Contains(string(raw), `"plugin.ops.beta"`) {
		t.Fatalf("report JSON missing plugin check: %s", raw)
	}
}

// TestPluginDoctorCheckPanicTimeoutAndSecretRedaction 覆盖故障隔离与脱敏：
// 单个插件检查 panic/超时被记录为稳定条目，不阻止后续检查；panic/输出中的
// 凭据被统一替换为 <redacted>（#426）。
// #729：在 synctest bubble 中用虚拟时钟验证 20ms 插件检查超时，并在 bubble
// 内等待超时 goroutine 退出、执行 Host Stop/Cleanup。
func TestPluginDoctorCheckPanicTimeoutAndSecretRedaction(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const secret = "PLUGIN_DOCTOR_SECRET_42"
		release := make(chan struct{})
		blockDone := make(chan struct{})
		var blockedOnce sync.Once
		t.Cleanup(func() {
			blockedOnce.Do(func() { close(release) })
		})
		var afterRan atomic.Bool
		var panicSawSecret atomic.Bool
		_, ext := startDoctorExtensionHost(t, "ops", map[string]any{"api_key": secret}, func(pctx *plugin.Context) error {
			if err := pctx.DoctorChecks.Add(plugin.DoctorCheck{
				Name:    "blocked",
				Timeout: 20 * time.Millisecond,
				Check: func(context.Context) plugin.DoctorResult {
					<-release
					close(blockDone)
					return plugin.DoctorResult{Status: plugin.DoctorPass, Message: "late"}
				},
			}); err != nil {
				return err
			}
			if err := pctx.DoctorChecks.Add(plugin.DoctorCheck{
				Name: "panics",
				Check: func(context.Context) plugin.DoctorResult {
					panic(fmt.Sprintf("boom token=%s url=https://user:%s@example.test/x?access_token=%s", secret, secret, secret))
				},
			}); err != nil {
				return err
			}
			return pctx.DoctorChecks.Add(plugin.DoctorCheck{
				Name: "after",
				Check: func(context.Context) plugin.DoctorResult {
					afterRan.Store(true)
					panicSawSecret.Store(true)
					return plugin.DoctorResult{
						Status:  plugin.DoctorPass,
						Message: "ok with " + secret,
						Details: map[string]any{"credential": secret},
					}
				},
			})
		})
		in := baseInput(t)
		in.Config.Secrets = []string{secret}
		in.Extensions = ext
		in.Timeout = time.Second
		report := Run(context.Background(), in)
		if !afterRan.Load() {
			t.Fatal("check after panic/timeout did not run")
		}
		if !panicSawSecret.Load() {
			t.Fatal("test fixture did not exercise secret")
		}
		if len(report.Checks) != 15 {
			t.Fatalf("checks = %d, want 15", len(report.Checks))
		}
		blocked := findCheck(t, report, "plugin.ops.blocked")
		if blocked.Status != StatusFail || !strings.Contains(blocked.Message, "timed out") {
			t.Fatalf("blocked check = %+v, want fail timeout", blocked)
		}
		panicked := findCheck(t, report, "plugin.ops.panics")
		if panicked.Status != StatusUnknown || !strings.Contains(panicked.Message, "plugin check panicked") {
			t.Fatalf("panic check = %+v, want unknown panic", panicked)
		}
		after := findCheck(t, report, "plugin.ops.after")
		if after.Status != StatusPass || !strings.Contains(after.Message, Redacted) {
			t.Fatalf("after check = %+v, want pass redacted", after)
		}
		raw, err := jsonx.Marshal(report)
		if err != nil {
			t.Fatalf("Marshal report: %v", err)
		}
		if strings.Contains(string(raw), secret) {
			t.Fatalf("report leaked plugin secret: %s", raw)
		}
		if !strings.Contains(string(raw), Redacted) {
			t.Fatalf("report missing redaction marker: %s", raw)
		}
		blockedOnce.Do(func() { close(release) })
		synctest.Wait()
		select {
		case <-blockDone:
		default:
			t.Fatal("timed-out plugin doctor check goroutine did not exit after release")
		}
	})
}

// TestPluginDoctorDetailsBounded 覆盖输出边界：插件 details 的键数/切片/深度/
// 字符串长度超限时被确定性截断，不放大报告与内存（#426）。
func TestPluginDoctorDetailsBounded(t *testing.T) {
	_, ext := startDoctorExtensionHost(t, "bigops", nil, func(pctx *plugin.Context) error {
		return pctx.DoctorChecks.Add(plugin.DoctorCheck{
			Name:    "details",
			Timeout: time.Second,
			Check: func(context.Context) plugin.DoctorResult {
				details := make(map[string]any, 120)
				for i := range 120 {
					details[fmt.Sprintf("k%03d", i)] = strings.Repeat("v", 2000)
				}
				details["a_list"] = make([]any, 120)
				return plugin.DoctorResult{
					Status:  plugin.DoctorFail,
					Message: strings.Repeat("m", 4000),
					Hint:    strings.Repeat("h", 2000),
					Details: details,
				}
			},
		})
	})
	in := baseInput(t)
	in.Extensions = ext
	report := Run(context.Background(), in)
	check := findCheck(t, report, "plugin.bigops.details")
	if len(check.Message) > maxPluginCheckMessageBytes || len(check.Hint) > maxPluginCheckHintBytes {
		t.Fatalf("message/hint unbounded: msg=%d hint=%d", len(check.Message), len(check.Hint))
	}
	if got := check.Details["_truncated"]; got != true {
		t.Fatalf("details not marked truncated: len=%d", len(check.Details))
	}
	if len(check.Details) > maxPluginCheckDetailItems+1 {
		t.Fatalf("details keys = %d, want bounded", len(check.Details))
	}
	first, ok := check.Details["k000"].(string)
	if !ok || len(first) > maxPluginCheckDetailValue {
		t.Fatalf("detail value unbounded: type=%T len=%d", check.Details["k000"], len(first))
	}
	if list, ok := check.Details["a_list"].([]any); !ok || len(list) > maxPluginCheckDetailItems+1 {
		t.Fatalf("detail list unbounded: %#v", check.Details["a_list"])
	}
}

// TestPluginDoctorChecksFollowLifecycle 覆盖 Reload/Disable/Teardown 对 doctor
// 检查的原子替换与移除，且插件配置密钥在重新加载后继续被脱敏（#426）。
func TestPluginDoctorChecksFollowLifecycle(t *testing.T) {
	const secret = "LIFECYCLE_DOCTOR_SECRET_9"
	var mode atomic.Int32
	var mu sync.Mutex
	host, ext := startDoctorExtensionHost(t, "lifecycle", map[string]any{"token": secret}, func(pctx *plugin.Context) error {
		var result func() plugin.DoctorResult
		mu.Lock()
		modeNow := mode.Load()
		mu.Unlock()
		result = func() plugin.DoctorResult {
			return plugin.DoctorResult{Status: plugin.DoctorFail, Message: fmt.Sprintf("mode=%d leak=%s", modeNow, pctx.Config["token"])}
		}
		return pctx.DoctorChecks.Add(plugin.DoctorCheck{Name: "state", Check: func(context.Context) plugin.DoctorResult { return result() }})
	})
	in := baseInput(t)
	in.Extensions = ext
	report := Run(context.Background(), in)
	if len(report.Checks) != 13 {
		t.Fatalf("checks = %d, want 13", len(report.Checks))
	}
	raw, _ := jsonx.Marshal(report)
	if strings.Contains(string(raw), secret) {
		t.Fatalf("doctor report leaked plugin config secret: %s", raw)
	}

	// Disable 后插件检查消失，恢复原本 10 项。
	if err := host.DisablePlugin(context.Background(), "lifecycle"); err != nil {
		t.Fatalf("DisablePlugin: %v", err)
	}
	report = Run(context.Background(), in)
	if len(report.Checks) != 12 {
		t.Fatalf("checks after disable = %d, want 12", len(report.Checks))
	}
	// Enable 重新注册；重复启停不产生重复项。
	if err := host.EnablePlugin(context.Background(), "lifecycle"); err != nil {
		t.Fatalf("EnablePlugin: %v", err)
	}
	if err := host.DisablePlugin(context.Background(), "lifecycle"); err != nil {
		t.Fatalf("DisablePlugin 2: %v", err)
	}
	if err := host.EnablePlugin(context.Background(), "lifecycle"); err != nil {
		t.Fatalf("EnablePlugin 2: %v", err)
	}
	report = Run(context.Background(), in)
	if len(report.Checks) != 13 {
		t.Fatalf("checks after re-enable = %d, want 13", len(report.Checks))
	}
	if err := host.Stop(context.Background()); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	report = Run(context.Background(), in)
	if len(report.Checks) != 12 {
		t.Fatalf("checks after stop = %d, want 12", len(report.Checks))
	}
}
