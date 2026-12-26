package plugin

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/clock"
)

func testMetricFamily(name string, value float64) MetricFamily {
	return MetricFamily{
		Name: name,
		Help: "Test metric " + name,
		Type: MetricGauge,
		Collect: func(context.Context) ([]MetricSample, error) {
			return []MetricSample{{Value: value}}, nil
		},
	}
}

func newExtensionValidationSession(t *testing.T, scope Scope) (*Host, *extensionSession) {
	t.Helper()
	reg := NewRegistry()
	cfg := HostConfig{Scope: ScopeNode, Registry: reg, Extensions: NewExtensionRegistry()}
	if scope == ScopeAccount {
		ref := identityForTest()
		cfg.Scope = ScopeAccount
		cfg.Account = &ref
	}
	h, err := NewHost(cfg)
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	return h, h.newExtensionSession("ops", false)
}

// TestPluginMetricDoctorAndRouteValidation 覆盖单元校验：指标/doctor/admin 路由
// 的空值、通配符、保留标签、敏感标签、重复注册与上限都在注册阶段被拒绝（#426）。
func TestPluginMetricDoctorAndRouteValidation(t *testing.T) {
	_, session := newExtensionValidationSession(t, ScopeNode)
	metrics := &MetricsRegistrar{session: session}
	checks := &DoctorRegistrar{session: session}
	routes := &AdminRouteRegistrar{session: session}
	health := &HealthRegistrar{session: session}

	// nil 注册器必须安全且无副作用。
	var nilMetrics *MetricsRegistrar
	var nilHealth *HealthRegistrar
	var nilChecks *DoctorRegistrar
	var nilRoutes *AdminRouteRegistrar
	if err := nilMetrics.Add(testMetricFamily("ok", 1)); err != nil {
		t.Fatalf("nil Metrics.Add = %v", err)
	}
	if err := nilHealth.Set(HealthHealthy, "ok"); err != nil {
		t.Fatalf("nil Health.Set = %v", err)
	}
	if err := nilChecks.Add(DoctorCheck{Name: "ok", Check: func(context.Context) DoctorResult {
		return DoctorResult{Status: DoctorPass}
	}}); err != nil {
		t.Fatalf("nil DoctorChecks.Add = %v", err)
	}
	if err := nilRoutes.Add(AdminRoute{Method: http.MethodGet, Path: "ok", RequiredRole: AdminRoleViewer, Handler: func(http.ResponseWriter, *http.Request) {}}); err != nil {
		t.Fatalf("nil AdminRoutes.Add = %v", err)
	}

	validMetric := testMetricFamily("queue_depth", 3)
	validMetric.Labels = []string{"queue", "class"}
	baseCases := []struct {
		name string
		edit func(*MetricFamily)
	}{
		{"empty name", func(m *MetricFamily) { m.Name = "" }},
		{"bad name", func(m *MetricFamily) { m.Name = "Queue-Depth" }},
		{"empty help", func(m *MetricFamily) { m.Help = " " }},
		{"bad type", func(m *MetricFamily) { m.Type = "histogram" }},
		{"nil collect", func(m *MetricFamily) { m.Collect = nil }},
		{"reserved label", func(m *MetricFamily) { m.Labels = []string{"account"} }},
		{"secret label", func(m *MetricFamily) { m.Labels = []string{"api_token"} }},
		{"duplicate label", func(m *MetricFamily) { m.Labels = []string{"queue", "queue"} }},
		{"invalid label", func(m *MetricFamily) { m.Labels = []string{"Bad-Label"} }},
	}
	for _, tc := range baseCases {
		family := validMetric
		tc.edit(&family)
		err := metrics.Add(family)
		if !errors.Is(err, ErrExtensionInvalid) {
			t.Fatalf("metric %s error = %v, want ErrExtensionInvalid", tc.name, err)
		}
	}
	manyLabels := make([]string, MaxPluginMetricLabels+1)
	for i := range manyLabels {
		manyLabels[i] = fmt.Sprintf("label_%d", i)
	}
	tooManyLabels := validMetric
	tooManyLabels.Labels = manyLabels
	if err := metrics.Add(tooManyLabels); !errors.Is(err, ErrExtensionInvalid) {
		t.Fatalf("too many labels error = %v", err)
	}
	if err := metrics.Add(validMetric); err != nil {
		t.Fatalf("valid metric Add: %v", err)
	}
	stored := session.metrics["queue_depth"]
	if len(stored.Labels) != 2 || stored.Labels[0] != "class" || stored.Labels[1] != "queue" {
		t.Fatalf("stored labels = %v, want sorted [class queue]", stored.Labels)
	}
	if err := metrics.Add(validMetric); !errors.Is(err, ErrExtensionDuplicate) {
		t.Fatalf("duplicate metric error = %v, want ErrExtensionDuplicate", err)
	}
	for i := range MaxPluginMetricFamilies {
		name := fmt.Sprintf("family_%d", i)
		if i == 0 {
			continue // queue_depth already registered
		}
		if err := metrics.Add(testMetricFamily(name, float64(i))); err != nil {
			t.Fatalf("metric %s Add: %v", name, err)
		}
	}
	extra := testMetricFamily("one_too_many", 1)
	if err := metrics.Add(extra); !errors.Is(err, ErrExtensionInvalid) {
		t.Fatalf("metric over limit error = %v, want ErrExtensionInvalid", err)
	}

	// Health 状态校验与原因截断。
	for _, state := range []HealthState{"", "ok", "HEALTHY"} {
		if err := health.Set(state, "why"); !errors.Is(err, ErrExtensionInvalid) {
			t.Fatalf("health state %q error = %v", state, err)
		}
	}
	if err := health.Set(HealthUnhealthy, "   "); !errors.Is(err, ErrExtensionInvalid) {
		t.Fatalf("unhealthy without reason error = %v", err)
	}
	if err := health.Set(HealthDegraded, ""); !errors.Is(err, ErrExtensionInvalid) {
		t.Fatalf("degraded without reason error = %v", err)
	}
	if err := health.Set(HealthHealthy, ""); err != nil {
		t.Fatalf("healthy empty reason: %v", err)
	}
	longReason := strings.Repeat("x", MaxPluginHealthReasonBytes+100)
	if err := health.Set(HealthDegraded, longReason); err != nil {
		t.Fatalf("long reason Set: %v", err)
	}
	if session.health == nil || session.health.State != HealthDegraded || len(session.health.Reason) != MaxPluginHealthReasonBytes {
		t.Fatalf("stored health = %+v, want bounded degraded", session.health)
	}

	// Doctor 检查校验与超时钳制。
	passCheck := func(context.Context) DoctorResult { return DoctorResult{Status: DoctorPass, Message: "ok"} }
	if err := checks.Add(DoctorCheck{Name: "", Check: passCheck}); !errors.Is(err, ErrExtensionInvalid) {
		t.Fatalf("empty doctor name error = %v", err)
	}
	if err := checks.Add(DoctorCheck{Name: "Bad", Check: passCheck}); !errors.Is(err, ErrExtensionInvalid) {
		t.Fatalf("bad doctor name error = %v", err)
	}
	if err := checks.Add(DoctorCheck{Name: "nil", Check: nil}); !errors.Is(err, ErrExtensionInvalid) {
		t.Fatalf("nil doctor Check error = %v", err)
	}
	if err := checks.Add(DoctorCheck{Name: "negative", Timeout: -time.Second, Check: passCheck}); !errors.Is(err, ErrExtensionInvalid) {
		t.Fatalf("negative doctor timeout error = %v", err)
	}
	if err := checks.Add(DoctorCheck{Name: "slow", Timeout: time.Hour, Check: passCheck}); err != nil {
		t.Fatalf("slow doctor Add: %v", err)
	}
	if got := session.checks["slow"].Timeout; got != MaxPluginDoctorCheckTimeout {
		t.Fatalf("clamped doctor timeout = %s, want %s", got, MaxPluginDoctorCheckTimeout)
	}
	if err := checks.Add(DoctorCheck{Name: "slow", Check: passCheck}); !errors.Is(err, ErrExtensionDuplicate) {
		t.Fatalf("duplicate doctor check error = %v", err)
	}
	for i := 1; i < MaxPluginDoctorChecks; i++ {
		if err := checks.Add(DoctorCheck{Name: fmt.Sprintf("check_%d", i), Check: passCheck}); err != nil {
			t.Fatalf("doctor Add %d: %v", i, err)
		}
	}
	if err := checks.Add(DoctorCheck{Name: "one_too_many", Check: passCheck}); !errors.Is(err, ErrExtensionInvalid) {
		t.Fatalf("doctor over limit error = %v", err)
	}

	// Admin 路由校验：空/通配符/穿越/保留前缀/未知方法/缺角色/nil handler 全部拒绝。
	handler := func(http.ResponseWriter, *http.Request) {}
	validRoute := AdminRoute{Method: http.MethodGet, Path: "status", RequiredRole: AdminRoleViewer, Handler: handler}
	routeCases := []struct {
		name  string
		route AdminRoute
	}{
		{"empty path", AdminRoute{Method: "GET", Path: "", RequiredRole: AdminRoleViewer, Handler: handler}},
		{"leading slash", AdminRoute{Method: "GET", Path: "/status", RequiredRole: AdminRoleViewer, Handler: handler}},
		{"trailing slash", AdminRoute{Method: "GET", Path: "status/", RequiredRole: AdminRoleViewer, Handler: handler}},
		{"wildcard star", AdminRoute{Method: "GET", Path: "status/*", RequiredRole: AdminRoleViewer, Handler: handler}},
		{"wildcard brace", AdminRoute{Method: "GET", Path: "status/{id}", RequiredRole: AdminRoleViewer, Handler: handler}},
		{"query", AdminRoute{Method: "GET", Path: "status?x=1", RequiredRole: AdminRoleViewer, Handler: handler}},
		{"dotdot", AdminRoute{Method: "GET", Path: "../status", RequiredRole: AdminRoleViewer, Handler: handler}},
		{"reserved reload", AdminRoute{Method: "POST", Path: "reload", RequiredRole: AdminRoleOperator, Handler: handler}},
		{"reserved accounts", AdminRoute{Method: "GET", Path: "accounts/x", RequiredRole: AdminRoleViewer, Handler: handler}},
		{"empty method", AdminRoute{Method: "", Path: "status", RequiredRole: AdminRoleViewer, Handler: handler}},
		{"wildcard method", AdminRoute{Method: "*", Path: "status", RequiredRole: AdminRoleViewer, Handler: handler}},
		{"unknown method", AdminRoute{Method: "TRACE", Path: "status", RequiredRole: AdminRoleViewer, Handler: handler}},
		{"missing role", AdminRoute{Method: "GET", Path: "status", RequiredRole: "", Handler: handler}},
		{"unknown role", AdminRoute{Method: "GET", Path: "status", RequiredRole: "admin", Handler: handler}},
		{"nil handler", AdminRoute{Method: "GET", Path: "status", RequiredRole: AdminRoleViewer, Handler: nil}},
		{"negative timeout", AdminRoute{Method: "GET", Path: "status", RequiredRole: AdminRoleViewer, Timeout: -time.Second, Handler: handler}},
	}
	for _, tc := range routeCases {
		if err := routes.Add(tc.route); !errors.Is(err, ErrExtensionInvalid) {
			t.Fatalf("route %s error = %v, want ErrExtensionInvalid", tc.name, err)
		}
	}
	clamped := validRoute
	clamped.Method = "get"
	clamped.Timeout = time.Hour
	if err := routes.Add(clamped); err != nil {
		t.Fatalf("valid route Add: %v", err)
	}
	key := routeMapKey("GET", "/api/v1/plugins/ops/status")
	reg, ok := session.routes[key]
	if !ok || reg.functionPath() != "/api/v1/plugins/ops/status" {
		t.Fatalf("stored route = %+v ok=%v", reg, ok)
	}
	if reg.route.Method != "GET" || reg.route.Timeout != MaxPluginAdminRouteTimeout {
		t.Fatalf("normalized route = %+v", reg.route)
	}
	if err := routes.Add(validRoute); !errors.Is(err, ErrExtensionDuplicate) {
		t.Fatalf("duplicate route error = %v", err)
	}
	for i := 1; i < MaxPluginAdminRoutes; i++ {
		r := validRoute
		r.Path = fmt.Sprintf("route_%d", i)
		if err := routes.Add(r); err != nil {
			t.Fatalf("route Add %d: %v", i, err)
		}
	}
	overflow := validRoute
	overflow.Path = "one_too_many"
	if err := routes.Add(overflow); !errors.Is(err, ErrExtensionInvalid) {
		t.Fatalf("route over limit error = %v", err)
	}

	// 会话关闭后迟到注册必须被拒绝。
	session.close(false)
	if err := metrics.Add(testMetricFamily("late", 1)); !errors.Is(err, ErrExtensionClosed) {
		t.Fatalf("closed session metric error = %v, want ErrExtensionClosed", err)
	}
	if err := checks.Add(DoctorCheck{Name: "late", Check: passCheck}); !errors.Is(err, ErrExtensionClosed) {
		t.Fatalf("closed session doctor error = %v, want ErrExtensionClosed", err)
	}
	if err := routes.Add(AdminRoute{Method: "GET", Path: "late", RequiredRole: AdminRoleViewer, Handler: handler}); !errors.Is(err, ErrExtensionClosed) {
		t.Fatalf("closed session route error = %v, want ErrExtensionClosed", err)
	}
	if err := health.Set(HealthHealthy, "late"); !errors.Is(err, ErrExtensionClosed) {
		t.Fatalf("closed session health error = %v, want ErrExtensionClosed", err)
	}
}

// functionPath 兼容测试中读取 adminRouteRegistration。
func (r adminRouteRegistration) functionPath() string { return r.fullPath }

func TestPluginConfigSecretsNested(t *testing.T) {
	cfg := map[string]any{
		"mode":    "active",
		"api_key": "secret-api-key-value",
		"nested": map[string]any{
			"password": "nested-password-value",
			"api_keys": []any{"Bearer bearer-secret-value"},
		},
		"labels": []any{"plain-public-value"},
		"short":  "abc",
		"token":  "abc",
	}
	got := ConfigSecrets(cfg)
	joined := strings.Join(got, "|")
	for _, want := range []string{"secret-api-key-value", "nested-password-value", "bearer-secret-value"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("ConfigSecrets missing %q in %v", want, got)
		}
	}
	if strings.Contains(joined, "plain-public-value") || strings.Contains(joined, "|abc|") {
		t.Fatalf("ConfigSecrets over-collected: %v", got)
	}
}

// extensionTestPlugin 是可跨生命周期替换实例的测试插件。
type extensionTestPlugin struct {
	health *HealthRegistrar
	value  string
}

// TestPluginExtensionLifecycleMatrix 覆盖组件契约：Setup/Activate/Reload/Disable/
// Enable/Teardown 对指标、健康、doctor 与 admin 路由的原子注册/替换/清理（#426）。
func TestPluginExtensionLifecycleMatrix(t *testing.T) {
	ctx := context.Background()
	ext := NewExtensionRegistry()
	reg := NewRegistry()
	var (
		reloadMode   atomic.Int32
		reloadValue  atomic.Value
		setupHealth  atomic.Pointer[HealthRegistrar]
		reloadCalls  atomic.Int32
		reloadFailed atomic.Bool
	)
	reloadValue.Store("v1")

	if err := reg.Register(func() *Descriptor {
		return &Descriptor{
			Manifest: testManifest("ops", ScopeNode),
			Setup: func(pctx *Context) (any, error) {
				health := pctx.Health
				setupHealth.Store(health)
				if err := health.Set(HealthHealthy, "booted"); err != nil {
					return nil, err
				}
				if err := pctx.Metrics.Add(MetricFamily{
					Name:   "jobs_pending",
					Help:   "Pending jobs",
					Type:   MetricGauge,
					Labels: []string{"queue"},
					Collect: func(context.Context) ([]MetricSample, error) {
						return []MetricSample{{Labels: map[string]string{"queue": "default"}, Value: 1}}, nil
					},
				}); err != nil {
					return nil, err
				}
				if err := pctx.DoctorChecks.Add(DoctorCheck{
					Name: "queue",
					Check: func(context.Context) DoctorResult {
						return DoctorResult{Status: DoctorPass, Message: "queue ok"}
					},
				}); err != nil {
					return nil, err
				}
				if err := pctx.AdminRoutes.Add(AdminRoute{
					Method:       http.MethodGet,
					Path:         "status",
					RequiredRole: AdminRoleViewer,
					Handler: func(w http.ResponseWriter, _ *http.Request) {
						_, _ = w.Write([]byte("status-v1"))
					},
				}); err != nil {
					return nil, err
				}
				return &extensionTestPlugin{health: health, value: "v1"}, nil
			},
			Activate: func(pctx *Context) error {
				// Setup 捕获的 Health 句柄在 Activate 提交后仍应指向当前生效注册。
				if err := pctx.Health.Set(HealthDegraded, "activating"); err != nil {
					return err
				}
				return nil
			},
			Reload: func(prev any, pctx *Context) (any, error) {
				reloadCalls.Add(1)
				mode := reloadMode.Load()
				// 失败重载先注册半成品再返回错误，验证整批回滚。
				if reloadFailed.CompareAndSwap(true, false) {
					if err := pctx.Metrics.Add(testMetricFamily("reload_leak_metric", 99)); err != nil {
						return prev, err
					}
					if err := pctx.AdminRoutes.Add(AdminRoute{
						Method: http.MethodGet, Path: "leak", RequiredRole: AdminRoleViewer,
						Handler: func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("leak")) },
					}); err != nil {
						return prev, err
					}
					if err := pctx.Health.Set(HealthUnhealthy, "failed reload health"); err != nil {
						return prev, err
					}
					return &extensionTestPlugin{health: pctx.Health, value: "bad"}, errors.New("reload boom")
				}
				if err := pctx.Health.Set(HealthHealthy, fmt.Sprintf("reload-%d", mode)); err != nil {
					return prev, err
				}
				if err := pctx.DoctorChecks.Add(DoctorCheck{
					Name: "queue",
					Check: func(context.Context) DoctorResult {
						return DoctorResult{Status: DoctorPass, Message: fmt.Sprintf("queue ok %d", mode)}
					},
				}); err != nil {
					return prev, err
				}
				if err := pctx.AdminRoutes.Add(AdminRoute{
					Method:       http.MethodGet,
					Path:         "status",
					RequiredRole: AdminRoleViewer,
					Handler: func(w http.ResponseWriter, _ *http.Request) {
						_, _ = w.Write([]byte(fmt.Sprintf("status-v%d", mode)))
					},
				}); err != nil {
					return prev, err
				}
				return &extensionTestPlugin{health: pctx.Health, value: fmt.Sprintf("v%d", mode)}, nil
			},
		}
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}

	h, err := NewHost(HostConfig{Scope: ScopeNode, Registry: reg, Extensions: ext, Primitives: clock.Deterministic(1)})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if got := len(ext.PluginMetrics()); got != 1 {
		t.Fatalf("metrics after Start = %d, want 1", got)
	}
	if got := len(ext.Health()); got != 1 || ext.Health()[0].State != HealthDegraded || ext.Health()[0].Reason != "activating" {
		t.Fatalf("health after Start = %+v, want degraded activating", ext.Health())
	}
	if got := len(ext.DoctorChecks()); got != 1 || ext.DoctorChecks()[0].Name != "plugin.ops.queue" {
		t.Fatalf("doctor checks after Start = %+v", ext.DoctorChecks())
	}
	route, ok := ext.LookupAdminRoute(http.MethodGet, "/api/v1/plugins/ops/status")
	if !ok || route.RequiredRole != AdminRoleViewer {
		t.Fatalf("route after Start = %+v ok=%v", route, ok)
	}
	rec := httptest.NewRecorder()
	route.Handler(rec, httptest.NewRequest(http.MethodGet, route.Path, nil))
	if rec.Body.String() != "status-v1" {
		t.Fatalf("initial route body = %q", rec.Body.String())
	}

	// Setup 捕获的 Health 句柄在 Activate 提交后仍然有效（跟随后继会话）。
	healthHandle := setupHealth.Load()
	if healthHandle == nil {
		t.Fatal("Setup did not capture Health registrar")
	}
	if err := healthHandle.Set(HealthUnhealthy, "runtime issue"); err != nil {
		t.Fatalf("captured health handle after Activate: %v", err)
	}
	if got := ext.Health()[0]; got.State != HealthUnhealthy || got.Reason != "runtime issue" {
		t.Fatalf("health after captured handle Set = %+v", got)
	}
	if err := healthHandle.Set(HealthHealthy, "recovered"); err != nil {
		t.Fatalf("recover health: %v", err)
	}

	// 失败的原位 Reload 保留旧实例与旧注册。
	reloadFailed.Store(true)
	if err := h.ReloadPlugin(ctx, "ops"); err == nil || !strings.Contains(err.Error(), "reload boom") {
		t.Fatalf("failed reload err = %v, want reload boom", err)
	}
	if len(ext.PluginMetrics()) != 1 || ext.PluginMetrics()[0].Name != "remilia_v2_plugin_ops_jobs_pending" {
		t.Fatalf("metrics after failed reload = %+v", ext.PluginMetrics())
	}
	if route, ok := ext.LookupAdminRoute(http.MethodGet, "/api/v1/plugins/ops/leak"); ok {
		t.Fatalf("failed reload leaked route: %+v", route)
	}
	if got := ext.Health()[0]; got.State != HealthHealthy || got.Reason != "recovered" {
		t.Fatalf("health after failed reload = %+v, want previous healthy", got)
	}
	if got := ext.DoctorChecks()[0]; !strings.Contains(got.Check(ctx).Message, "queue ok") || strings.Contains(got.Check(ctx).Message, "queue ok 1") {
		t.Fatalf("doctor check changed after failed reload: %+v", got.Check(ctx))
	}

	// 成功原地 Reload：原子替换路由/handler 与健康，不产生重复项。
	reloadMode.Store(2)
	if err := h.ReloadPlugin(ctx, "ops"); err != nil {
		t.Fatalf("reload: %v", err)
	}
	if len(ext.PluginMetrics()) != 1 || len(ext.DoctorChecks()) != 1 || len(ext.AdminRoutes()) != 1 || len(ext.Health()) != 1 {
		t.Fatalf("duplicates after reload: metrics=%d checks=%d routes=%d health=%d",
			len(ext.PluginMetrics()), len(ext.DoctorChecks()), len(ext.AdminRoutes()), len(ext.Health()))
	}
	route, ok = ext.LookupAdminRoute(http.MethodGet, "/api/v1/plugins/ops/status")
	if !ok {
		t.Fatal("route missing after reload")
	}
	rec = httptest.NewRecorder()
	route.Handler(rec, httptest.NewRequest(http.MethodGet, route.Path, nil))
	if rec.Body.String() != "status-v2" {
		t.Fatalf("reloaded route body = %q, want status-v2", rec.Body.String())
	}
	if got := ext.Health()[0]; got.State != HealthHealthy || got.Reason != "reload-2" {
		t.Fatalf("health after reload = %+v", got)
	}
	if got := ext.DoctorChecks()[0].Check(ctx); !strings.Contains(got.Message, "queue ok 2") {
		t.Fatalf("doctor check after reload = %+v", got)
	}
	// 新实例的 Health 句柄有效；旧的 Setup 句柄在实例替换后失效。
	if err := healthHandle.Set(HealthDegraded, "stale old instance"); !errors.Is(err, ErrExtensionClosed) {
		t.Fatalf("stale Setup health handle error = %v, want ErrExtensionClosed", err)
	}

	// 重复 Reload 同一注册不累积条目或状态。
	for i := range 10 {
		reloadMode.Store(int32(i))
		if err := h.ReloadPlugin(ctx, "ops"); err != nil {
			t.Fatalf("reload cycle %d: %v", i, err)
		}
		if len(ext.PluginMetrics()) != 1 || len(ext.DoctorChecks()) != 1 || len(ext.AdminRoutes()) != 1 || len(ext.Health()) != 1 {
			t.Fatalf("cycle %d accumulated registrations", i)
		}
	}

	// Disable 移除全部注册与会话；旧 Health 句柄失效。
	if err := h.DisablePlugin(ctx, "ops"); err != nil {
		t.Fatalf("DisablePlugin: %v", err)
	}
	if len(ext.PluginMetrics()) != 0 || len(ext.DoctorChecks()) != 0 || len(ext.AdminRoutes()) != 0 || len(ext.Health()) != 0 {
		t.Fatalf("registrations survived disable: %+v %+v %+v %+v",
			ext.PluginMetrics(), ext.DoctorChecks(), ext.AdminRoutes(), ext.Health())
	}
	if _, ok := ext.LookupAdminRoute(http.MethodGet, "/api/v1/plugins/ops/status"); ok {
		t.Fatal("route survived disable")
	}

	// Enable 重建新实例，注册恢复且无重复。
	if err := h.EnablePlugin(ctx, "ops"); err != nil {
		t.Fatalf("EnablePlugin: %v", err)
	}
	if len(ext.PluginMetrics()) != 1 || len(ext.DoctorChecks()) != 1 || len(ext.AdminRoutes()) != 1 || len(ext.Health()) != 1 {
		t.Fatalf("registrations after enable: metrics=%d checks=%d routes=%d health=%d",
			len(ext.PluginMetrics()), len(ext.DoctorChecks()), len(ext.AdminRoutes()), len(ext.Health()))
	}
	if err := h.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if len(ext.PluginMetrics()) != 0 || len(ext.DoctorChecks()) != 0 || len(ext.AdminRoutes()) != 0 || len(ext.Health()) != 0 {
		t.Fatal("registrations survived teardown")
	}
}

// TestPluginExtensionFailedSetupRollbackAndTimeout 覆盖故障路径：Setup 失败与
// Setup 超时后的迟到注册不会留下孤儿指标/检查/路由，恢复后可重新启动（#426）。
func TestPluginExtensionFailedSetupRollbackAndTimeout(t *testing.T) {
	ctx := context.Background()
	t.Run("setup error rolls back staged registrations", func(t *testing.T) {
		ext := NewExtensionRegistry()
		reg := NewRegistry()
		if err := reg.Register(func() *Descriptor {
			return &Descriptor{
				Manifest: testManifest("broken", ScopeNode),
				Setup: func(pctx *Context) (any, error) {
					if err := pctx.Metrics.Add(testMetricFamily("orphan_metric", 1)); err != nil {
						return nil, err
					}
					if err := pctx.AdminRoutes.Add(AdminRoute{
						Method: http.MethodGet, Path: "orphan", RequiredRole: AdminRoleViewer,
						Handler: func(http.ResponseWriter, *http.Request) {},
					}); err != nil {
						return nil, err
					}
					if err := pctx.Health.Set(HealthHealthy, "orphan"); err != nil {
						return nil, err
					}
					return nil, errors.New("setup boom")
				},
			}
		}); err != nil {
			t.Fatalf("Register: %v", err)
		}
		h, err := NewHost(HostConfig{Scope: ScopeNode, Registry: reg, Extensions: ext})
		if err != nil {
			t.Fatalf("NewHost: %v", err)
		}
		if err := h.Start(ctx); err == nil || !strings.Contains(err.Error(), "setup boom") {
			t.Fatalf("Start err = %v, want setup boom", err)
		}
		if len(ext.PluginMetrics()) != 0 || len(ext.AdminRoutes()) != 0 || len(ext.Health()) != 0 || len(ext.DoctorChecks()) != 0 {
			t.Fatalf("failed setup leaked registrations: %+v", ext.AdminRoutes())
		}
	})

	t.Run("failed activate removes setup registrations", func(t *testing.T) {
		ext := NewExtensionRegistry()
		reg := NewRegistry()
		if err := reg.Register(func() *Descriptor {
			return &Descriptor{
				Manifest: testManifest("actfail", ScopeNode),
				Setup: func(pctx *Context) (any, error) {
					if err := pctx.Metrics.Add(testMetricFamily("before_activate", 1)); err != nil {
						return nil, err
					}
					return "inst", nil
				},
				Activate: func(pctx *Context) error {
					if err := pctx.AdminRoutes.Add(AdminRoute{
						Method: http.MethodGet, Path: "act", RequiredRole: AdminRoleViewer,
						Handler: func(http.ResponseWriter, *http.Request) {},
					}); err != nil {
						return err
					}
					return errors.New("activate boom")
				},
			}
		}); err != nil {
			t.Fatalf("Register: %v", err)
		}
		h, err := NewHost(HostConfig{Scope: ScopeNode, Registry: reg, Extensions: ext})
		if err != nil {
			t.Fatalf("NewHost: %v", err)
		}
		if err := h.Start(ctx); err == nil || !strings.Contains(err.Error(), "activate boom") {
			t.Fatalf("Start err = %v, want activate boom", err)
		}
		if len(ext.PluginMetrics()) != 0 || len(ext.AdminRoutes()) != 0 {
			t.Fatalf("failed activate leaked registrations: metrics=%d routes=%d", len(ext.PluginMetrics()), len(ext.AdminRoutes()))
		}
	})

	t.Run("setup timeout fences late registration", func(t *testing.T) {
		// #729：仅该子测试为纯内存超时围栏路径，使用 synctest 气泡验证。
		synctest.Test(t, func(t *testing.T) {
			ext := NewExtensionRegistry()
			reg := NewRegistry()
			hooks, cancels := manualTimeoutHook()
			var attempts atomic.Int32
			release := make(chan struct{})
			var releaseOnce sync.Once
			releaseNow := func() { releaseOnce.Do(func() { close(release) }) }
			started := make(chan struct{})
			lateResult := make(chan []error, 1)
			cleared := make(chan string, 1)
			if err := reg.Register(func() *Descriptor {
				return &Descriptor{
					Manifest: testManifest("slowops", ScopeNode),
					Setup: func(pctx *Context) (any, error) {
						if err := pctx.Metrics.Add(testMetricFamily("early_timeout", 1)); err != nil {
							return nil, err
						}
						if attempts.Add(1) == 1 {
							close(started)
							<-release
							lateResult <- []error{
								pctx.Metrics.Add(testMetricFamily("late_timeout", 2)),
								pctx.DoctorChecks.Add(DoctorCheck{Name: "late_check", Check: func(context.Context) DoctorResult {
									return DoctorResult{Status: DoctorPass}
								}}),
								pctx.AdminRoutes.Add(AdminRoute{
									Method: http.MethodGet, Path: "late", RequiredRole: AdminRoleViewer,
									Handler: func(http.ResponseWriter, *http.Request) {},
								}),
								pctx.Health.Set(HealthHealthy, "late health"),
							}
							return &extensionTestPlugin{}, nil
						}
						if err := pctx.AdminRoutes.Add(AdminRoute{
							Method: http.MethodGet, Path: "after", RequiredRole: AdminRoleViewer,
							Handler: func(http.ResponseWriter, *http.Request) {},
						}); err != nil {
							return nil, err
						}
						return &extensionTestPlugin{}, nil
					},
				}
			}); err != nil {
				t.Fatalf("Register: %v", err)
			}
			h, err := newHostWithHooks(HostConfig{Scope: ScopeNode, Registry: reg, Extensions: ext, SetupTimeout: time.Second}, hooks)
			if err != nil {
				t.Fatalf("newHostWithHooks: %v", err)
			}
			t.Cleanup(func() {
				releaseNow()
				for {
					select {
					case cancel := <-cancels:
						cancel()
					default:
						_ = h.Stop(context.Background())
						return
					}
				}
			})
			h.onLateSetupClear = func(name string) { cleared <- name }
			startErr := make(chan error, 1)
			go func() { startErr <- h.Start(ctx) }()
			select {
			case <-started:
			case <-time.After(2 * time.Second):
				t.Fatal("setup did not start")
			}
			cancel := <-cancels
			cancel()
			err = <-startErr
			if err == nil || !errors.Is(err, context.Canceled) {
				t.Fatalf("timeout Start err = %v, want context.Canceled", err)
			}
			if len(ext.PluginMetrics()) != 0 {
				t.Fatalf("timed-out setup leaked metric: %+v", ext.PluginMetrics())
			}
			releaseNow()
			select {
			case lateErrs := <-lateResult:
				for i, lateErr := range lateErrs {
					if !errors.Is(lateErr, ErrExtensionClosed) {
						t.Fatalf("late registration %d error = %v, want ErrExtensionClosed", i, lateErr)
					}
				}
			case <-time.After(2 * time.Second):
				t.Fatal("late setup did not finish")
			}
			select {
			case got := <-cleared:
				if got != "slowops" {
					t.Fatalf("cleared plugin = %q", got)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("late setup clear hook did not fire")
			}
			if len(ext.PluginMetrics()) != 0 || len(ext.AdminRoutes()) != 0 {
				t.Fatal("timed-out setup left orphan registrations")
			}
			if err := h.Start(ctx); err != nil {
				t.Fatalf("restart after timeout: %v", err)
			}
			if len(ext.PluginMetrics()) != 1 || ext.PluginMetrics()[0].Name != "remilia_v2_plugin_slowops_early_timeout" {
				t.Fatalf("metrics after recovery = %+v", ext.PluginMetrics())
			}
			if len(ext.AdminRoutes()) != 1 {
				t.Fatalf("admin routes after recovery = %+v", ext.AdminRoutes())
			}
			if err := h.Stop(ctx); err != nil {
				t.Fatalf("Stop: %v", err)
			}
			if len(ext.PluginMetrics()) != 0 || len(ext.AdminRoutes()) != 0 {
				t.Fatal("registrations survived Stop")
			}
		})
	})
}

// TestPluginExtensionConflictDetection 覆盖跨实例冲突：不同插件清洗后同名指标名、
// 同名插件不同 schema 指标、以及重复 admin 路由都会被拒绝并保持原子性（#426）。
func TestPluginExtensionConflictDetection(t *testing.T) {
	ctx := context.Background()
	startHost := func(t *testing.T, ext *ExtensionRegistry, pluginName string, family MetricFamily, routePath string) (*Host, error) {
		t.Helper()
		reg := NewRegistry()
		if err := reg.Register(func() *Descriptor {
			return &Descriptor{
				Manifest: testManifest(pluginName, ScopeNode),
				Setup: func(pctx *Context) (any, error) {
					if family.Name != "" {
						if err := pctx.Metrics.Add(family); err != nil {
							return nil, err
						}
					}
					if routePath != "" {
						if err := pctx.AdminRoutes.Add(AdminRoute{
							Method: http.MethodGet, Path: routePath, RequiredRole: AdminRoleViewer,
							Handler: func(http.ResponseWriter, *http.Request) {},
						}); err != nil {
							return nil, err
						}
					}
					return "inst", nil
				},
			}
		}); err != nil {
			t.Fatalf("Register %s: %v", pluginName, err)
		}
		h, err := NewHost(HostConfig{Scope: ScopeNode, Registry: reg, Extensions: ext})
		if err != nil {
			t.Fatalf("NewHost %s: %v", pluginName, err)
		}
		return h, h.Start(ctx)
	}
	t.Cleanup(func() {})

	ext := NewExtensionRegistry()
	h1, err := startHost(t, ext, "a-b", testMetricFamily("depth", 1), "")
	if err != nil {
		t.Fatalf("start first: %v", err)
	}
	// a_b 与 a-b 清洗后的指标全名相同（remilia_v2_plugin_a_b_depth），拒绝。
	h2, err := startHost(t, ext, "a_b", testMetricFamily("depth", 1), "")
	if err == nil || !errors.Is(err, ErrExtensionConflict) {
		t.Fatalf("sanitized metric collision err = %v, want ErrExtensionConflict", err)
	}
	if len(ext.PluginMetrics()) != 1 {
		t.Fatalf("collision changed active metrics: %+v", ext.PluginMetrics())
	}
	_ = h2
	if err := h1.Stop(ctx); err != nil {
		t.Fatalf("stop first: %v", err)
	}

	// 同名插件两个 Host（不同注册表）同指标不同 schema 冲突；相同 schema 可合并。
	ext2 := NewExtensionRegistry()
	hSame1, err := startHost(t, ext2, "multi", testMetricFamily("depth", 1), "")
	if err != nil {
		t.Fatalf("start multi 1: %v", err)
	}
	conflictFamily := testMetricFamily("depth", 2)
	conflictFamily.Help = "Other help"
	hConflict, err := startHost(t, ext2, "multi", conflictFamily, "")
	if err == nil || !errors.Is(err, ErrExtensionConflict) {
		t.Fatalf("schema conflict err = %v, want ErrExtensionConflict", err)
	}
	_ = hConflict
	hSame2, err := startHost(t, ext2, "multi", testMetricFamily("depth", 2), "")
	if err != nil {
		t.Fatalf("compatible multi second host: %v", err)
	}
	if len(ext2.PluginMetrics()) != 2 {
		t.Fatalf("compatible multi metrics = %d, want 2 owners", len(ext2.PluginMetrics()))
	}
	if err := hSame1.Stop(ctx); err != nil {
		t.Fatalf("stop multi 1: %v", err)
	}
	if err := hSame2.Stop(ctx); err != nil {
		t.Fatalf("stop multi 2: %v", err)
	}

	// 同名插件两个 Host 注册相同 admin 路由冲突。
	ext3 := NewExtensionRegistry()
	r1, err := startHost(t, ext3, "router", MetricFamily{}, "status")
	if err != nil {
		t.Fatalf("start router 1: %v", err)
	}
	r2, err := startHost(t, ext3, "router", MetricFamily{}, "status")
	if err == nil || !errors.Is(err, ErrExtensionConflict) {
		t.Fatalf("duplicate route err = %v, want ErrExtensionConflict", err)
	}
	if _, ok := ext3.LookupAdminRoute(http.MethodGet, "/api/v1/plugins/router/status"); !ok {
		t.Fatal("first route lost after rejected conflict")
	}
	_ = r2
	if err := r1.Stop(ctx); err != nil {
		t.Fatalf("stop router: %v", err)
	}
}

// TestPluginExtensionAccountScopeNamespace 覆盖 account scope 的命名空间：
// admin 路由带 /accounts/<key> 前缀，doctor 检查名包含账号段（#426）。
func TestPluginExtensionAccountScopeNamespace(t *testing.T) {
	ctx := context.Background()
	ext := NewExtensionRegistry()
	reg := NewRegistry()
	if err := reg.Register(func() *Descriptor {
		return &Descriptor{
			Manifest: testManifest("accountops", ScopeAccount),
			Setup: func(pctx *Context) (any, error) {
				if err := pctx.AdminRoutes.Add(AdminRoute{
					Method: http.MethodGet, Path: "status", RequiredRole: AdminRoleViewer,
					Handler: func(http.ResponseWriter, *http.Request) {},
				}); err != nil {
					return nil, err
				}
				if err := pctx.DoctorChecks.Add(DoctorCheck{
					Name: "state", Check: func(context.Context) DoctorResult { return DoctorResult{Status: DoctorPass} },
				}); err != nil {
					return nil, err
				}
				if err := pctx.Health.Set(HealthHealthy, "ok"); err != nil {
					return nil, err
				}
				return "inst", nil
			},
		}
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	account := identityForTest()
	h, err := NewHost(HostConfig{Scope: ScopeAccount, Account: &account, Registry: reg, Extensions: ext})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = h.Stop(ctx) }()
	wantRoute := "/api/v1/plugins/accountops/accounts/t/p/a/status"
	if _, ok := ext.LookupAdminRoute(http.MethodGet, wantRoute); !ok {
		t.Fatalf("account route missing %q: %+v", wantRoute, ext.AdminRoutes())
	}
	checks := ext.DoctorChecks()
	if len(checks) != 1 || checks[0].Name != "plugin.accountops.t/p/a.state" {
		t.Fatalf("account doctor checks = %+v", checks)
	}
	health := ext.Health()
	if len(health) != 1 || health[0].Account != "t/p/a" || health[0].Scope != ScopeAccount {
		t.Fatalf("account health = %+v", health)
	}
}

// TestPluginExtensionConcurrentHealthAndReload 覆盖并发：外部健康句柄与
// Reload/Disable 并发调用时无数据竞争，停止后所有句柄 fail closed。
func TestPluginExtensionConcurrentHealthAndReload(t *testing.T) {
	ctx := context.Background()
	ext := NewExtensionRegistry()
	reg := NewRegistry()
	var healthHandle atomic.Pointer[HealthRegistrar]
	if err := reg.Register(func() *Descriptor {
		return &Descriptor{
			Manifest: testManifest("concurrentops", ScopeNode),
			Setup: func(pctx *Context) (any, error) {
				healthHandle.Store(pctx.Health)
				if err := pctx.Health.Set(HealthHealthy, "ready"); err != nil {
					return nil, err
				}
				if err := pctx.Metrics.Add(testMetricFamily("ticks", 1)); err != nil {
					return nil, err
				}
				return &extensionTestPlugin{health: pctx.Health}, nil
			},
			Reload: func(prev any, pctx *Context) (any, error) {
				if err := pctx.Health.Set(HealthHealthy, "reloaded"); err != nil {
					return prev, err
				}
				return &extensionTestPlugin{health: pctx.Health}, nil
			},
		}
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	h, err := NewHost(HostConfig{Scope: ScopeNode, Registry: reg, Extensions: ext})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	handle := healthHandle.Load()
	if handle == nil {
		t.Fatal("health handle not captured")
	}
	if err := handle.Set(HealthHealthy, "warmup"); err != nil {
		t.Fatalf("warmup health set: %v", err)
	}
	barrier := make(chan struct{})
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			<-barrier
			for i := range 20 {
				err := handle.Set(HealthHealthy, fmt.Sprintf("concurrent-%d", i))
				switch {
				case err == nil:
				case errors.Is(err, ErrExtensionClosed):
					// Reload 替换实例后旧句柄按设计失效。
				default:
					t.Errorf("unexpected Set err: %v", err)
				}
				_ = ext.Health()
				_ = ext.PluginMetrics()
			}
		})
	}
	wg.Go(func() {
		<-barrier
		for range 10 {
			if err := h.ReloadPlugin(ctx, "concurrentops"); err != nil {
				t.Errorf("ReloadPlugin: %v", err)
			}
		}
	})
	wg.Go(func() {
		<-barrier
		if entries := ext.Health(); len(entries) > 1 {
			t.Errorf("health entries duplicated: %+v", entries)
		}
	})
	close(barrier)
	wg.Wait()
	if err := h.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if got := ext.Health(); len(got) != 0 {
		t.Fatalf("health survived Stop: %+v", got)
	}
	if err := handle.Set(HealthHealthy, "after-stop"); !errors.Is(err, ErrExtensionClosed) {
		t.Fatalf("handle after Stop err = %v, want ErrExtensionClosed", err)
	}
}
