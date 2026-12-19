package control

// 回归 #671：并发配置重载期间控制面插件健康/就绪/列表/指标必须使用一致密钥快照脱敏。

// 回归 #606：ConfigSchema 声明的非 Marker 键 secret 必须进入 Extensions.Secrets，
// 并从插件健康、Prometheus 指标 labels/help、admin 路由响应/头、/readyz 等控制面
// 输出中脱敏；普通非 secret 配置保持可见。

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/runtime"
)

func startControlExtensionsSecretFixture606(t *testing.T, secret, public string) (
	*plugin.ExtensionRegistry, *plugin.Host, string,
) {
	t.Helper()
	ext := plugin.NewExtensionRegistry()
	reg := plugin.NewRegistry()
	if err := reg.Register(func() *plugin.Descriptor {
		return &plugin.Descriptor{
			Manifest: plugin.Manifest{
				APIVersion: "v2", Name: "secretext", Version: "1.0.0",
				Scope: plugin.ScopeNode, Source: plugin.SourceBuiltin, Isolation: plugin.IsolationInProc,
			},
			ConfigSchema: []plugin.ConfigField{
				{Key: "auth_value", Type: plugin.ConfigTypeSecret},
				{Key: "signing_material", Type: plugin.ConfigTypeString, Secret: true},
				{Key: "public_value", Type: plugin.ConfigTypeString},
			},
			Setup: func(pctx *plugin.Context) (any, error) {
				auth, _ := pctx.Config["auth_value"].(string)
				signing, _ := pctx.Config["signing_material"].(string)
				pub, _ := pctx.Config["public_value"].(string)
				if err := pctx.Health.Set(plugin.HealthUnhealthy,
					fmt.Sprintf("auth failed for %s / %s public=%s", auth, signing, pub)); err != nil {
					return nil, err
				}
				if err := pctx.Metrics.Add(plugin.MetricFamily{
					Name:   "auth_checks",
					Help:   "checks using " + auth + " signing=" + signing,
					Type:   plugin.MetricGauge,
					Labels: []string{"note"},
					Collect: func(context.Context) ([]plugin.MetricSample, error) {
						return []plugin.MetricSample{
							{Labels: map[string]string{"note": auth + "|" + signing + "|" + pub}, Value: 1},
						}, nil
					},
				}); err != nil {
					return nil, err
				}
				if err := pctx.AdminRoutes.Add(plugin.AdminRoute{
					Method: http.MethodGet, Path: "echo", RequiredRole: plugin.AdminRoleViewer,
					Handler: func(w http.ResponseWriter, _ *http.Request) {
						w.Header().Set("X-Echo-Auth", "header "+auth)
						w.Header().Set("X-Echo-Signing", "header "+signing)
						w.Header().Set("X-Echo-Public", public)
						_, _ = w.Write([]byte("body auth=" + auth + " signing=" + signing + " public=" + pub))
					},
				}); err != nil {
					return nil, err
				}
				return "secretext-instance", nil
			},
		}
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	host, err := plugin.NewHost(plugin.HostConfig{
		Scope: plugin.ScopeNode, Registry: reg, Extensions: ext,
		Config: map[string]map[string]any{
			"secretext": {
				"auth_value":       secret,
				"signing_material": "signing-" + secret,
				"public_value":     public,
			},
		},
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := host.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = host.Stop(context.Background()) })

	cfg := controlExtensionConfig(ext, true)
	cfg.Accounts = func() []runtime.AccountStatus { return nil }
	_, base := startServer(t, cfg)
	return ext, host, base
}

func TestPluginControlSchemaDeclaredSecretsRedactedAllSurfaces606(t *testing.T) {
	const (
		secret = "s3cr3t-declared-value-606"
		public = "PUBLIC-VISIBLE-606"
	)
	ext, host, base := startControlExtensionsSecretFixture606(t, secret, public)
	secrets := ext.Secrets()
	for _, want := range []string{secret, "signing-" + secret} {
		found := false
		for _, got := range secrets {
			if got == want {
				found = true
			}
		}
		if !found {
			t.Fatalf("Extensions.Secrets missing %q: %v", want, secrets)
		}
	}
	for _, got := range secrets {
		if got == public {
			t.Fatalf("Extensions.Secrets included non-secret value %q: %v", public, secrets)
		}
	}

	// 健健康接口：原因中的声明的 secret 必须脱敏，公开字段保持可见。
	status, _, healthBody := doRequest(t, http.MethodGet, base+"/api/v1/plugins/health", testViewerToken, "")
	if status != http.StatusOK {
		t.Fatalf("health status = %d %s", status, healthBody)
	}
	if strings.Contains(healthBody, secret) {
		t.Fatalf("health leaked declared secret: %s", healthBody)
	}
	if !strings.Contains(healthBody, "<redacted>") || !strings.Contains(healthBody, public) {
		t.Fatalf("health missing redaction or public value: %s", healthBody)
	}

	// /metrics：help 与 label 值中的 secret 必须脱敏；公开值仍可见。
	status, _, metricsBody := doRequest(t, http.MethodGet, base+"/metrics", testViewerToken, "")
	if status != http.StatusOK {
		t.Fatalf("metrics status = %d %s", status, metricsBody)
	}
	if strings.Contains(metricsBody, secret) || strings.Contains(metricsBody, "signing-"+secret) {
		t.Fatalf("metrics leaked declared secret: %s", metricsBody)
	}
	if !strings.Contains(metricsBody, "remilia_v2_plugin_secretext_auth_checks") ||
		!strings.Contains(metricsBody, public) {
		t.Fatalf("metrics missing plugin series/public value: %s", metricsBody)
	}
	if !strings.Contains(metricsBody, "<redacted>") && !strings.Contains(metricsBody, "%3Credacted%3E") {
		t.Fatalf("metrics missing redaction: %s", metricsBody)
	}

	// admin 路由响应体与响应头脱敏，公开值保持可见。
	status, headers, routeBody := doRequest(t, http.MethodGet, base+"/api/v1/plugins/secretext/echo", testViewerToken, "")
	if status != http.StatusOK {
		t.Fatalf("admin route status = %d %s", status, routeBody)
	}
	for _, leaked := range []string{routeBody, headers.Get("X-Echo-Auth"), headers.Get("X-Echo-Signing")} {
		if strings.Contains(leaked, secret) || strings.Contains(leaked, "signing-"+secret) {
			t.Fatalf("admin route leaked declared secret: body=%s auth=%q signing=%q",
				routeBody, headers.Get("X-Echo-Auth"), headers.Get("X-Echo-Signing"))
		}
	}
	if !strings.Contains(routeBody, "<redacted>") || !strings.Contains(routeBody, public) ||
		headers.Get("X-Echo-Public") != public {
		t.Fatalf("admin route missing redaction/public: body=%s headers=%v", routeBody, headers)
	}

	// /readyz 复用健康错误文本，也不能泄漏 secret。
	status, _, readyBody := doRequest(t, http.MethodGet, base+"/readyz", "", "")
	if status != http.StatusServiceUnavailable || strings.Contains(readyBody, secret) ||
		!strings.Contains(readyBody, "<redacted>") {
		t.Fatalf("readyz = %d %s", status, readyBody)
	}

	// /api/v1/plugins 列表包含健康原因，同样必须脱敏。
	status, _, listBody := doRequest(t, http.MethodGet, base+"/api/v1/plugins", testViewerToken, "")
	if status != http.StatusOK || strings.Contains(listBody, secret) {
		t.Fatalf("plugins list = %d %s", status, listBody)
	}

	// 重载更新 secret 键值：旧值不再登记，新值立即生效。
	const rotated = "rotated-declared-secret-606"
	if err := host.ReloadPluginConfig(context.Background(), "secretext", map[string]any{
		"auth_value":       rotated,
		"signing_material": "signing-" + rotated,
		"public_value":     public,
	}); err != nil {
		t.Fatalf("ReloadPluginConfig: %v", err)
	}
	rotatedSecrets := ext.Secrets()
	joined := strings.Join(rotatedSecrets, "|")
	if !strings.Contains(joined, rotated) || strings.Contains(joined, secret) {
		t.Fatalf("reloaded Extensions.Secrets = %v", rotatedSecrets)
	}
	_, _, healthBody = doRequest(t, http.MethodGet, base+"/api/v1/plugins/health", testViewerToken, "")
	if strings.Contains(healthBody, rotated) || !strings.Contains(healthBody, "<redacted>") {
		t.Fatalf("health after reload leaked rotated secret: %s", healthBody)
	}
}

func TestPluginControlSchemaDeclaredSecretsConcurrentReload606(t *testing.T) {
	const baseSecret = "concurrent-declared-secret-606"
	_, host, base := startControlExtensionsSecretFixture606(t, baseSecret, "PUBLIC-CONCURRENT-606")
	stop := make(chan struct{})
	var wg sync.WaitGroup
	errCh := make(chan error, 8)
	workers := 4
	for i := range workers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				paths := []string{"/api/v1/plugins/health", "/metrics", "/api/v1/plugins/secretext/echo", "/readyz", "/api/v1/plugins"}
				path := paths[i%len(paths)]
				status, _, body := doRequest(t, http.MethodGet, base+path, testViewerToken, "")
				if status == 0 {
					errCh <- errors.New("unexpected zero status")
					return
				}
				if strings.Contains(body, baseSecret) || strings.Contains(body, "rotated-concurrent-") {
					errCh <- fmt.Errorf("concurrent response %s leaked secret: %s", path, body)
					return
				}
			}
		}(i)
	}
	for i := range 6 {
		rotated := fmt.Sprintf("rotated-concurrent-%d-606", i)
		if err := host.ReloadPluginConfig(context.Background(), "secretext", map[string]any{
			"auth_value":       rotated,
			"signing_material": "signing-" + rotated,
			"public_value":     "PUBLIC-CONCURRENT-606",
		}); err != nil {
			close(stop)
			wg.Wait()
			t.Fatalf("reload %d: %v", i, err)
		}
	}
	close(stop)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		if err != nil {
			t.Fatal(err)
		}
	}
}
