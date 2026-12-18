package control

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/runtime"
)

const (
	testViewerToken   = "viewer-token-secret-426"
	testOperatorToken = "operator-token-secret-426"
	testOwnerToken    = "owner-token-secret-426"
)

func controlExtensionConfig(ext *plugin.ExtensionRegistry, affectsReady bool) Config {
	return Config{
		Node: "node-a",
		Addr: "127.0.0.1:0",
		Tokens: []TokenRule{
			{Name: "viewer", Token: testViewerToken, Role: RoleViewer},
			{Name: "operator", Token: testOperatorToken, Role: RoleOperator},
			{Name: "owner", Token: testOwnerToken, Role: RoleOwner},
		},
		Accounts:                 func() []runtime.AccountStatus { return nil },
		Extensions:               ext,
		PluginHealthAffectsReady: affectsReady,
	}
}

func doRequest(t *testing.T, method, url, token, body string) (int, http.Header, string) {
	t.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, url, reader)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return resp.StatusCode, resp.Header, string(raw)
}

func TestPluginControlMetricsHealthAndRBACRoutes(t *testing.T) {
	const configSecret = "PLUGIN_CONFIG_SECRET_426"
	ext := plugin.NewExtensionRegistry()
	var healthHandle *plugin.HealthRegistrar
	var routeHits atomic.Int32
	reg := plugin.NewRegistry()
	regCfg := map[string]map[string]any{"ops": {"api_key": configSecret}}
	if err := reg.Register(func() *plugin.Descriptor {
		return &plugin.Descriptor{
			Manifest: plugin.Manifest{
				APIVersion: "v2", Name: "ops", Version: "1.0.0",
				Scope: plugin.ScopeNode, Source: plugin.SourceBuiltin, Isolation: plugin.IsolationInProc,
			},
			Setup: func(pctx *plugin.Context) (any, error) {
				healthHandle = pctx.Health
				if err := pctx.Health.Set(plugin.HealthHealthy, "all good "+configSecret); err != nil {
					return nil, err
				}
				if err := pctx.Metrics.Add(plugin.MetricFamily{
					Name:   "jobs_pending",
					Help:   "Pending jobs " + testOperatorToken,
					Type:   plugin.MetricGauge,
					Labels: []string{"queue", "note"},
					Collect: func(context.Context) ([]plugin.MetricSample, error) {
						return []plugin.MetricSample{
							{Labels: map[string]string{"queue": "default", "note": "leak " + configSecret}, Value: 3},
							{Labels: map[string]string{"queue": "slow", "note": testViewerToken}, Value: 1},
							{Labels: map[string]string{"queue": "default", "note": "leak " + configSecret}, Value: 5},
						}, nil
					},
				}); err != nil {
					return nil, err
				}
				if err := pctx.Metrics.Add(plugin.MetricFamily{
					Name: "panicking",
					Help: "Panicking collector",
					Type: plugin.MetricGauge,
					Collect: func(context.Context) ([]plugin.MetricSample, error) {
						panic("collector boom " + testOwnerToken)
					},
				}); err != nil {
					return nil, err
				}
				if err := pctx.Metrics.Add(plugin.MetricFamily{
					Name: "blocking",
					Help: "Blocking collector",
					Type: plugin.MetricGauge,
					Collect: func(ctx context.Context) ([]plugin.MetricSample, error) {
						<-ctx.Done()
						return nil, ctx.Err()
					},
				}); err != nil {
					return nil, err
				}
				if err := pctx.Metrics.Add(plugin.MetricFamily{
					Name:   "many",
					Help:   "High cardinality collector",
					Type:   plugin.MetricGauge,
					Labels: []string{"shard"},
					Collect: func(context.Context) ([]plugin.MetricSample, error) {
						out := make([]plugin.MetricSample, 0, plugin.MaxPluginMetricSamples+50)
						for i := range plugin.MaxPluginMetricSamples + 50 {
							out = append(out, plugin.MetricSample{
								Labels: map[string]string{"shard": fmt.Sprintf("%03d", i)}, Value: float64(i),
							})
						}
						return out, nil
					},
				}); err != nil {
					return nil, err
				}
				routes := []plugin.AdminRoute{
					{
						Method: http.MethodGet, Path: "status", RequiredRole: plugin.AdminRoleViewer,
						Handler: func(w http.ResponseWriter, r *http.Request) {
							routeHits.Add(1)
							if r.URL.Query().Get("secret") != "" {
								w.Header().Set("X-Reflected", testViewerToken)
								_, _ = w.Write([]byte("body token=" + testViewerToken + " cfg=" + configSecret))
								return
							}
							_, _ = w.Write([]byte("viewer-ok"))
						},
					},
					{
						Method: http.MethodGet, Path: "operator", RequiredRole: plugin.AdminRoleOperator,
						Handler: func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("operator-ok")) },
					},
					{
						Method: http.MethodGet, Path: "owner", RequiredRole: plugin.AdminRoleOwner,
						Handler: func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("owner-ok")) },
					},
					{
						Method: http.MethodPost, Path: "upload", RequiredRole: plugin.AdminRoleOperator,
						Handler: func(w http.ResponseWriter, r *http.Request) {
							if r.URL.Query().Get("password") == "boom" {
								panic("handler boom " + testOperatorToken)
							}
							raw, err := io.ReadAll(r.Body)
							if err != nil {
								http.Error(w, err.Error(), http.StatusBadRequest)
								return
							}
							_, _ = w.Write([]byte(fmt.Sprintf("len=%d", len(raw))))
						},
					},
					{
						Method: http.MethodGet, Path: "big", RequiredRole: plugin.AdminRoleViewer,
						Handler: func(w http.ResponseWriter, _ *http.Request) {
							_, _ = w.Write(bytes.Repeat([]byte("x"), plugin.MaxPluginAdminResponseBytes+10))
						},
					},
					{
						Method: http.MethodGet, Path: "slow", RequiredRole: plugin.AdminRoleViewer,
						Timeout: 20 * time.Millisecond,
						Handler: func(w http.ResponseWriter, r *http.Request) {
							<-r.Context().Done()
							w.WriteHeader(http.StatusOK)
						},
					},
				}
				for _, route := range routes {
					if err := pctx.AdminRoutes.Add(route); err != nil {
						return nil, err
					}
				}
				return "ops-instance", nil
			},
		}
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	host, err := plugin.NewHost(plugin.HostConfig{
		Scope: plugin.ScopeNode, Registry: reg, Config: regCfg, Extensions: ext,
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := host.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = host.Stop(context.Background()) })

	cfg := controlExtensionConfig(ext, false)
	cfg.PluginMetricTimeout = 20 * time.Millisecond
	_, base := startServer(t, cfg)

	// /metrics 合并插件指标，标签脱敏/限长/去重/基数截断，panic/timeout 采集隔离。
	status, _, body := doRequest(t, http.MethodGet, base+"/metrics", testViewerToken, "")
	if status != http.StatusOK {
		t.Fatalf("metrics status = %d %s", status, body)
	}
	for _, secret := range []string{configSecret, testViewerToken, testOperatorToken, testOwnerToken} {
		if strings.Contains(body, secret) {
			t.Fatalf("metrics leaked secret %q: %s", secret, body)
		}
	}
	if !strings.Contains(body, "remilia_v2_plugin_ops_jobs_pending") {
		t.Fatalf("plugin metric missing from /metrics: %s", body)
	}
	if !strings.Contains(body, `queue="default"`) || !strings.Contains(body, `node="node-a"`) ||
		!strings.Contains(body, `plugin="ops"`) || !strings.Contains(body, `scope="node"`) {
		t.Fatalf("plugin metric labels missing: %s", body)
	}
	if strings.Contains(body, "panicking") || strings.Contains(body, "blocking") {
		t.Fatalf("panicking/blocking collectors leaked metrics: %s", body)
	}
	// 重复标签集去重后同一序列只输出一次，且不会因覆盖/冲突使 gather 失败（状态 200）。
	if got := strings.Count(body, "remilia_v2_plugin_ops_many{"); got > plugin.MaxPluginMetricSamples {
		t.Fatalf("high cardinality metric samples = %d, want <= %d", got, plugin.MaxPluginMetricSamples)
	}
	if got := strings.Count(body, "remilia_v2_plugin_ops_jobs_pending{"); got != 2 {
		t.Fatalf("jobs_pending series = %d, want 2 (deduped)", got)
	}
	if !strings.Contains(body, "leak %3Credacted%3E") && !strings.Contains(body, "leak <redacted>") {
		t.Fatalf("label value not redacted: %s", body)
	}

	// 健康读接口：按 token 鉴权，viewer 可读；未带 token 401。
	if status, _, _ := doRequest(t, http.MethodGet, base+"/api/v1/plugins/health", "", ""); status != http.StatusUnauthorized {
		t.Fatalf("health without token = %d, want 401", status)
	}
	status, _, healthBody := doRequest(t, http.MethodGet, base+"/api/v1/plugins/health", testViewerToken, "")
	if status != http.StatusOK {
		t.Fatalf("health status = %d %s", status, healthBody)
	}
	var healthResp pluginHealthResponse
	if err := jsonx.Unmarshal([]byte(healthBody), &healthResp); err != nil {
		t.Fatalf("decode health: %v (%s)", err, healthBody)
	}
	if len(healthResp.Plugins) != 1 || healthResp.Plugins[0].Plugin != "ops" ||
		healthResp.Plugins[0].State != plugin.HealthHealthy {
		t.Fatalf("health response = %+v", healthResp)
	}
	if strings.Contains(healthBody, configSecret) || !strings.Contains(healthBody, "<redacted>") {
		t.Fatalf("health reason not redacted: %s", healthBody)
	}

	// RBAC 矩阵：viewer/operator/owner 对 viewer/operator/owner 路由的访问。
	tokenByRole := map[string]string{
		"none": "", "viewer": testViewerToken, "operator": testOperatorToken, "owner": testOwnerToken,
	}
	routeCases := []struct {
		path string
		want map[string]int
	}{
		{"/api/v1/plugins/ops/status", map[string]int{"none": 401, "viewer": 200, "operator": 200, "owner": 200}},
		{"/api/v1/plugins/ops/operator", map[string]int{"none": 401, "viewer": 403, "operator": 200, "owner": 200}},
		{"/api/v1/plugins/ops/owner", map[string]int{"none": 401, "viewer": 403, "operator": 403, "owner": 200}},
	}
	for _, tc := range routeCases {
		for role, token := range tokenByRole {
			status, _, body := doRequest(t, http.MethodGet, base+tc.path, token, "")
			if status != tc.want[role] {
				t.Fatalf("GET %s as %s = %d (%s), want %d", tc.path, role, status, body, tc.want[role])
			}
			if status == http.StatusForbidden && !strings.Contains(body, `"forbidden"`) {
				t.Fatalf("forbidden body = %s", body)
			}
		}
	}
	if routeHits.Load() == 0 {
		t.Fatal("route handler was never hit")
	}

	// 未授权尝试会写审计且不泄露 token。
	auditCh := make(chan AuditEvent, 16)
	cfgAudit := controlExtensionConfig(ext, false)
	cfgAudit.Audit = func(event AuditEvent) { auditCh <- event }
	_, baseAudit := startServer(t, cfgAudit)
	if status, _, _ := doRequest(t, http.MethodGet, baseAudit+"/api/v1/plugins/ops/owner", testViewerToken, ""); status != http.StatusForbidden {
		t.Fatalf("owner route as viewer = %d", status)
	}
	select {
	case event := <-auditCh:
		if event.Result != AuditResultDenied || event.Status != http.StatusForbidden ||
			event.Action != "plugin.route.ops" || strings.Contains(event.Target, testViewerToken) {
			t.Fatalf("denied audit event = %+v", event)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no audit event for denied plugin route")
	}

	// 响应体/头脱敏与通用凭据形态脱敏。
	status, headers, secretBody := doRequest(t, http.MethodGet, base+"/api/v1/plugins/ops/status?secret=1", testViewerToken, "")
	if status != http.StatusOK {
		t.Fatalf("secret route status = %d %s", status, secretBody)
	}
	for _, secret := range []string{testViewerToken, configSecret} {
		if strings.Contains(secretBody, secret) || strings.Contains(headers.Get("X-Reflected"), secret) {
			t.Fatalf("admin route leaked secret %q: body=%s header=%s", secret, secretBody, headers.Get("X-Reflected"))
		}
	}
	if !strings.Contains(secretBody, "<redacted>") || !strings.Contains(headers.Get("X-Reflected"), "<redacted>") {
		t.Fatalf("admin route response missing redaction: body=%s header=%q", secretBody, headers.Get("X-Reflected"))
	}

	// 写路由：viewer 被全局写下限拒绝；operator 通过；body 上限；panic 隔离并脱敏。
	if status, _, _ := doRequest(t, http.MethodPost, base+"/api/v1/plugins/ops/upload", testViewerToken, "x"); status != http.StatusForbidden {
		t.Fatalf("viewer POST = %d, want 403", status)
	}
	if status, _, body := doRequest(t, http.MethodPost, base+"/api/v1/plugins/ops/upload", testOperatorToken, "hello"); status != http.StatusOK || body != "len=5" {
		t.Fatalf("operator POST = %d %s", status, body)
	}
	huge := strings.Repeat("a", plugin.MaxPluginAdminRequestBodyBytes+1)
	if status, _, body := doRequest(t, http.MethodPost, base+"/api/v1/plugins/ops/upload", testOperatorToken, huge); status != http.StatusRequestEntityTooLarge || !strings.Contains(body, "request_too_large") {
		t.Fatalf("oversized request = %d %s", status, body)
	}
	status, _, panicBody := doRequest(t, http.MethodPost, base+"/api/v1/plugins/ops/upload?password=boom", testOperatorToken, "x")
	if status != http.StatusInternalServerError || !strings.Contains(panicBody, "plugin_panic") {
		t.Fatalf("panic route = %d %s", status, panicBody)
	}
	if strings.Contains(panicBody, testOperatorToken) || !strings.Contains(panicBody, "<redacted>") {
		t.Fatalf("panic route not redacted: %s", panicBody)
	}

	// 响应过大与超时（panic/timeout 隔离）。
	if status, _, body := doRequest(t, http.MethodGet, base+"/api/v1/plugins/ops/big", testViewerToken, ""); status != http.StatusBadGateway || !strings.Contains(body, "plugin_response_too_large") {
		t.Fatalf("oversized response = %d %s", status, body)
	}
	if status, _, body := doRequest(t, http.MethodGet, base+"/api/v1/plugins/ops/slow", testViewerToken, ""); status != http.StatusGatewayTimeout || !strings.Contains(body, "timeout") {
		t.Fatalf("slow route = %d %s", status, body)
	}
	// server 在 panic/超时后仍健康可用。
	if status, _, _ := doRequest(t, http.MethodGet, base+"/healthz", "", ""); status != http.StatusOK {
		t.Fatalf("healthz after faults = %d", status)
	}

	// 健康状态更新、就绪隔离与显式配置。
	if err := healthHandle.Set(plugin.HealthUnhealthy, "queue stuck token "+testOwnerToken); err != nil {
		t.Fatalf("set unhealthy: %v", err)
	}
	if status, _, body := doRequest(t, http.MethodGet, base+"/readyz", "", ""); status != http.StatusOK {
		t.Fatalf("readyz with unhealthy plugin and default config = %d %s, want 200", status, body)
	}
	_, baseReady := startServer(t, controlExtensionConfig(ext, true))
	if status, _, body := doRequest(t, http.MethodGet, baseReady+"/readyz", "", ""); status != http.StatusServiceUnavailable ||
		!strings.Contains(body, "unhealthy") || strings.Contains(body, testOwnerToken) || !strings.Contains(body, "<redacted>") {
		t.Fatalf("readyz with explicit plugin health = %d %s", status, body)
	}
	if status, _, _ := doRequest(t, http.MethodGet, baseReady+"/healthz", "", ""); status != http.StatusOK {
		t.Fatalf("healthz with unhealthy plugin = %d, want 200", status)
	}
	if err := healthHandle.Set(plugin.HealthDegraded, "degraded only"); err != nil {
		t.Fatalf("set degraded: %v", err)
	}
	if status, _, body := doRequest(t, http.MethodGet, baseReady+"/readyz", "", ""); status != http.StatusOK {
		t.Fatalf("readyz with degraded plugin = %d %s, want 200", status, body)
	}
	// 超长原因在 health 与 readyz 中均有界。
	longReason := strings.Repeat("r", plugin.MaxPluginHealthReasonBytes*2)
	if err := healthHandle.Set(plugin.HealthUnhealthy, longReason); err != nil {
		t.Fatalf("set long unhealthy: %v", err)
	}
	status, _, longBody := doRequest(t, http.MethodGet, baseReady+"/api/v1/plugins/health", testViewerToken, "")
	if status != http.StatusOK {
		t.Fatalf("health long status = %d", status)
	}
	var longResp pluginHealthResponse
	if err := jsonx.Unmarshal([]byte(longBody), &longResp); err != nil {
		t.Fatalf("decode long health: %v", err)
	}
	if len(longResp.Plugins) != 1 || len(longResp.Plugins[0].Reason) > plugin.MaxPluginHealthReasonBytes {
		t.Fatalf("long health reason unbounded: %d", len(longResp.Plugins[0].Reason))
	}
}

// TestPluginControlLifecycleReloadDisableAndConcurrency 覆盖集成/故障：
// 插件 Reload 替换路由与指标、失败 Reload 保留旧注册、Disable/Stop 清理，
// 并发请求与重载无竞态；同时验证旧健康句柄在停止后失效（#426）。
func TestPluginControlLifecycleReloadDisableAndConcurrency(t *testing.T) {
	ext := plugin.NewExtensionRegistry()
	reg := plugin.NewRegistry()
	var version atomic.Int32
	var failReload atomic.Bool
	var healthHandle *plugin.HealthRegistrar
	var healthMu sync.Mutex
	if err := reg.Register(func() *plugin.Descriptor {
		return &plugin.Descriptor{
			Manifest: plugin.Manifest{
				APIVersion: "v2", Name: "lifecycle", Version: "1.0.0",
				Scope: plugin.ScopeNode, Source: plugin.SourceBuiltin, Isolation: plugin.IsolationInProc,
			},
			Setup: func(pctx *plugin.Context) (any, error) {
				v := version.Load()
				healthMu.Lock()
				healthHandle = pctx.Health
				healthMu.Unlock()
				if err := pctx.Health.Set(plugin.HealthHealthy, fmt.Sprintf("v%d", v)); err != nil {
					return nil, err
				}
				if err := registerLifecycleExtensions(pctx, v); err != nil {
					return nil, err
				}
				return fmt.Sprintf("inst-v%d", v), nil
			},
			Reload: func(prev any, pctx *plugin.Context) (any, error) {
				if failReload.Load() {
					if err := pctx.Metrics.Add(plugin.MetricFamily{
						Name: "lifecycle_leak", Help: "should roll back", Type: plugin.MetricGauge,
						Collect: func(context.Context) ([]plugin.MetricSample, error) {
							return []plugin.MetricSample{{Value: 1}}, nil
						},
					}); err != nil {
						return prev, err
					}
					return prev, errors.New("reload rejected")
				}
				v := version.Add(1)
				if err := pctx.Health.Set(plugin.HealthHealthy, fmt.Sprintf("v%d", v)); err != nil {
					return prev, err
				}
				if err := registerLifecycleExtensions(pctx, v); err != nil {
					return prev, err
				}
				return fmt.Sprintf("inst-v%d", v), nil
			},
		}
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	host, err := plugin.NewHost(plugin.HostConfig{Scope: plugin.ScopeNode, Registry: reg, Extensions: ext})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := host.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = host.Stop(context.Background()) })
	_, base := startServer(t, controlExtensionConfig(ext, false))

	status, _, body := doRequest(t, http.MethodGet, base+"/api/v1/plugins/lifecycle/version", testViewerToken, "")
	if status != http.StatusOK || body != "version=0" {
		t.Fatalf("initial route = %d %s", status, body)
	}
	_, _, metricsBody := doRequest(t, http.MethodGet, base+"/metrics", testViewerToken, "")
	if !strings.Contains(metricsBody, "remilia_v2_plugin_lifecycle_version_info") ||
		!strings.Contains(metricsBody, `version="0"`) {
		t.Fatalf("initial metric missing: %s", metricsBody)
	}

	// 失败 Reload 保留旧路由/指标，不泄露 staged 指标。
	failReload.Store(true)
	if err := host.ReloadPlugin(context.Background(), "lifecycle"); err == nil {
		t.Fatal("failed reload succeeded")
	}
	failReload.Store(false)
	status, _, body = doRequest(t, http.MethodGet, base+"/api/v1/plugins/lifecycle/version", testViewerToken, "")
	if status != http.StatusOK || body != "version=0" {
		t.Fatalf("route after failed reload = %d %s", status, body)
	}
	_, _, metricsBody = doRequest(t, http.MethodGet, base+"/metrics", testViewerToken, "")
	if strings.Contains(metricsBody, "lifecycle_leak") || !strings.Contains(metricsBody, `version="0"`) {
		t.Fatalf("metrics after failed reload = %s", metricsBody)
	}

	// 成功 Reload 替换路由和指标值。
	if err := host.ReloadPlugin(context.Background(), "lifecycle"); err != nil {
		t.Fatalf("reload: %v", err)
	}
	status, _, body = doRequest(t, http.MethodGet, base+"/api/v1/plugins/lifecycle/version", testViewerToken, "")
	if status != http.StatusOK || body != "version=1" {
		t.Fatalf("route after reload = %d %s", status, body)
	}
	_, _, metricsBody = doRequest(t, http.MethodGet, base+"/metrics", testViewerToken, "")
	if !strings.Contains(metricsBody, `version="1"`) || strings.Contains(metricsBody, `version="0"`) {
		t.Fatalf("metric after reload not replaced: %s", metricsBody)
	}

	// 并发请求与重载不产生竞态/500；随后 Disable 返回 404。
	stop := make(chan struct{})
	var wg sync.WaitGroup
	errCh := make(chan string, 32)
	for range 4 {
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				resp, err := http.Get(base + "/api/v1/plugins/lifecycle/version")
				if err != nil {
					errCh <- err.Error()
					return
				}
				raw, _ := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				if resp.StatusCode != http.StatusUnauthorized {
					errCh <- fmt.Sprintf("unexpected status %d: %s", resp.StatusCode, raw)
					return
				}
			}
		})
	}
	// 使用带 token 的并发读，验证 200 且内容为合法版本。
	for range 4 {
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				req, _ := http.NewRequest(http.MethodGet, base+"/api/v1/plugins/lifecycle/version", nil)
				req.Header.Set("Authorization", "Bearer "+testViewerToken)
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					errCh <- err.Error()
					return
				}
				raw, _ := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				if resp.StatusCode != http.StatusOK || !strings.HasPrefix(string(raw), "version=") {
					errCh <- fmt.Sprintf("unexpected status %d: %s", resp.StatusCode, raw)
					return
				}
			}
		})
	}
	for i := range 8 {
		if err := host.ReloadPlugin(context.Background(), "lifecycle"); err != nil {
			t.Fatalf("concurrent reload %d: %v", i, err)
		}
	}
	close(stop)
	wg.Wait()
	close(errCh)
	for msg := range errCh {
		t.Fatalf("concurrent request failed: %s", msg)
	}
	if err := host.DisablePlugin(context.Background(), "lifecycle"); err != nil {
		t.Fatalf("DisablePlugin: %v", err)
	}
	if status, _, _ := doRequest(t, http.MethodGet, base+"/api/v1/plugins/lifecycle/version", testViewerToken, ""); status != http.StatusNotFound {
		t.Fatalf("route after disable = %d, want 404", status)
	}
	_, _, metricsBody = doRequest(t, http.MethodGet, base+"/metrics", testViewerToken, "")
	if strings.Contains(metricsBody, "remilia_v2_plugin_lifecycle_") {
		t.Fatalf("metric survived disable: %s", metricsBody)
	}
	healthMu.Lock()
	handle := healthHandle
	healthMu.Unlock()
	if err := handle.Set(plugin.HealthHealthy, "after disable"); !errors.Is(err, plugin.ErrExtensionClosed) {
		t.Fatalf("old health handle after disable = %v, want ErrExtensionClosed", err)
	}
	if status, _, healthBody := doRequest(t, http.MethodGet, base+"/api/v1/plugins/health", testViewerToken, ""); status != http.StatusOK || !strings.Contains(healthBody, `"plugins":[]`) {
		t.Fatalf("health after disable = %d %s", status, healthBody)
	}
}

func registerLifecycleExtensions(pctx *plugin.Context, version int32) error {
	if err := pctx.Metrics.Add(plugin.MetricFamily{
		Name:   "version_info",
		Help:   "Plugin version gauge",
		Type:   plugin.MetricGauge,
		Labels: []string{"version"},
		Collect: func(context.Context) ([]plugin.MetricSample, error) {
			return []plugin.MetricSample{{Labels: map[string]string{"version": fmt.Sprintf("%d", version)}, Value: 1}}, nil
		},
	}); err != nil {
		return err
	}
	return pctx.AdminRoutes.Add(plugin.AdminRoute{
		Method: http.MethodGet, Path: "version", RequiredRole: plugin.AdminRoleViewer,
		Handler: func(w http.ResponseWriter, _ *http.Request) {
			_, _ = fmt.Fprintf(w, "version=%d", version)
		},
	})
}

// TestPluginAdminRouteRBACMatrixHTTPTest 通过 httptest 覆盖 owner/operator/viewer
// 角色矩阵与路由冲突清理（#426）。
func TestPluginAdminRouteRBACMatrixHTTPTest(t *testing.T) {
	ext := plugin.NewExtensionRegistry()
	reg := plugin.NewRegistry()
	if err := reg.Register(func() *plugin.Descriptor {
		return &plugin.Descriptor{
			Manifest: plugin.Manifest{
				APIVersion: "v2", Name: "rbacops", Version: "1.0.0",
				Scope: plugin.ScopeNode, Source: plugin.SourceBuiltin, Isolation: plugin.IsolationInProc,
			},
			Setup: func(pctx *plugin.Context) (any, error) {
				routes := []plugin.AdminRoute{
					{Method: http.MethodGet, Path: "viewer", RequiredRole: plugin.AdminRoleViewer,
						Handler: func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("viewer")) }},
					{Method: http.MethodGet, Path: "operator", RequiredRole: plugin.AdminRoleOperator,
						Handler: func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("operator")) }},
					{Method: http.MethodGet, Path: "owner", RequiredRole: plugin.AdminRoleOwner,
						Handler: func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("owner")) }},
				}
				for _, route := range routes {
					if err := pctx.AdminRoutes.Add(route); err != nil {
						return nil, err
					}
				}
				return "rbacops", nil
			},
		}
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	host, err := plugin.NewHost(plugin.HostConfig{Scope: plugin.ScopeNode, Registry: reg, Extensions: ext})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := host.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = host.Stop(context.Background()) })

	server, err := New(controlExtensionConfig(ext, false))
	if err != nil {
		t.Fatalf("control.New: %v", err)
	}
	ts := httptest.NewServer(server.http.Handler)
	t.Cleanup(ts.Close)

	matrix := []struct {
		path                    string
		viewer, operator, owner int
	}{
		{"/api/v1/plugins/rbacops/viewer", 200, 200, 200},
		{"/api/v1/plugins/rbacops/operator", 403, 200, 200},
		{"/api/v1/plugins/rbacops/owner", 403, 403, 200},
	}
	tokens := map[string]string{"": "", "viewer": testViewerToken, "operator": testOperatorToken, "owner": testOwnerToken}
	for _, row := range matrix {
		want := map[string]int{"": 401, "viewer": row.viewer, "operator": row.operator, "owner": row.owner}
		for role, token := range tokens {
			req, err := http.NewRequest(http.MethodGet, ts.URL+row.path, nil)
			if err != nil {
				t.Fatalf("NewRequest: %v", err)
			}
			if token != "" {
				req.Header.Set("Authorization", "Bearer "+token)
			}
			resp, err := ts.Client().Do(req)
			if err != nil {
				t.Fatalf("GET %s as %s: %v", row.path, role, err)
			}
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != want[role] {
				t.Fatalf("GET %s as %s = %d %s, want %d", row.path, role, resp.StatusCode, body, want[role])
			}
		}
	}
}

// TestPluginControlExtensionsNilCompatibility 验证未配置 Extensions 时新端点不存在，
// 既有 admin/doctor/health 行为保持不变（#426）。
func TestPluginControlExtensionsNilCompatibility(t *testing.T) {
	cfg := Config{Node: "node-a", Addr: "127.0.0.1:0", Accounts: func() []runtime.AccountStatus { return nil }}
	_, base := startServer(t, cfg)
	if status, _, _ := doRequest(t, http.MethodGet, base+"/api/v1/plugins/health", "", ""); status != http.StatusNotFound {
		t.Fatalf("plugin health without extensions = %d, want 404", status)
	}
	if status, _, _ := doRequest(t, http.MethodGet, base+"/api/v1/plugins/ops/status", "", ""); status != http.StatusNotFound {
		t.Fatalf("plugin route without extensions = %d, want 404", status)
	}
	if status, _, body := doRequest(t, http.MethodGet, base+"/metrics", "", ""); status != http.StatusOK || !strings.Contains(body, "remilia_v2_build_info") {
		t.Fatalf("baseline metrics = %d %s", status, body)
	}
}
