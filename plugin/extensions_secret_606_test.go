package plugin

// 回归 #606：ConfigTypeSecret / Secret:true 任意键名配置值必须进入扩展会话
// 脱敏集合，并在重载/并发读取时保持有界一致；旧的无 schema 启发式保持不变。

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/clock"
)

func TestConfigSecretsWithSchemaDeclaredSecretAnyKey606(t *testing.T) {
	schema := []ConfigField{
		{Key: "auth_value", Type: ConfigTypeSecret},
		{Key: "signing_material", Type: ConfigTypeString, Secret: true},
		{Key: "limits_extra", Type: ConfigTypeInt, Secret: true},
		{Key: "list_material", Type: ConfigTypeStringList, Secret: true},
		{Key: "empty_secret", Type: ConfigTypeSecret},
		{Key: "public", Type: ConfigTypeString},
		{Key: "api_token", Type: ConfigTypeString},
	}
	cfg := map[string]any{
		"auth_value":       "s3cr3t-declared-value-606",
		"signing_material": "sign-material-sentinel-606",
		"limits_extra":     987654321,
		"list_material":    []string{"list-secret-a-606", "list-secret-b-606"},
		"empty_secret":     "",
		"public":           "visible-normal-value-606",
		"api_token":        "heuristic-token-value-606",
	}

	declared := ConfigSchemaSecrets(cfg, schema)
	for _, want := range []string{
		"s3cr3t-declared-value-606",
		"sign-material-sentinel-606",
		"987654321",
		"list-secret-a-606",
		"list-secret-b-606",
	} {
		if !containsString(declared, want) {
			t.Fatalf("ConfigSchemaSecrets missing %q in %v", want, declared)
		}
	}
	for _, unwanted := range []string{"visible-normal-value-606", "heuristic-token-value-606"} {
		if containsString(declared, unwanted) {
			t.Fatalf("ConfigSchemaSecrets over-collected %q in %v", unwanted, declared)
		}
	}
	if !sort.StringsAreSorted(declared) {
		t.Fatalf("ConfigSchemaSecrets not sorted: %v", declared)
	}

	combined := ConfigSecretsWithSchema(cfg, schema)
	for _, want := range []string{
		"s3cr3t-declared-value-606",
		"sign-material-sentinel-606",
		"987654321",
		"list-secret-a-606",
		"list-secret-b-606",
		"heuristic-token-value-606",
	} {
		if !containsString(combined, want) {
			t.Fatalf("ConfigSecretsWithSchema missing %q in %v", want, combined)
		}
	}
	if containsString(combined, "visible-normal-value-606") {
		t.Fatalf("ConfigSecretsWithSchema over-collected public value: %v", combined)
	}

	heuristic := ConfigSecrets(cfg)
	if containsString(heuristic, "s3cr3t-declared-value-606") || containsString(heuristic, "sign-material-sentinel-606") {
		t.Fatalf("legacy heuristic unexpectedly collected declared-only secret: %v", heuristic)
	}
	if !containsString(heuristic, "heuristic-token-value-606") {
		t.Fatalf("legacy heuristic regressed: %v", heuristic)
	}
}

func containsString(values []string, target string) bool {
	return slices.Contains(values, target)
}

type extensionSecretProbe struct {
	mu      sync.Mutex
	health  *HealthRegistrar
	config  map[string]any
	version atomic.Int32
}

func TestExtensionsSecretsSchemaDeclaredReloadDisableAndConcurrent606(t *testing.T) {
	ctx := context.Background()
	ext := NewExtensionRegistry()
	reg := NewRegistry()
	var probe extensionSecretProbe
	if err := reg.Register(func() *Descriptor {
		return &Descriptor{
			Manifest: Manifest{
				APIVersion: "v2", Name: "secretops", Version: "1.0.0",
				Scope: ScopeAccount, Source: SourceBuiltin, Isolation: IsolationInProc,
			},
			ConfigSchema: []ConfigField{
				{Key: "auth_value", Type: ConfigTypeSecret, Required: true},
				{Key: "public", Type: ConfigTypeString},
			},
			Setup: func(pctx *Context) (any, error) {
				v := probe.version.Add(1)
				cfgCopy := make(map[string]any, len(pctx.Config))
				maps.Copy(cfgCopy, pctx.Config)
				probe.mu.Lock()
				probe.health = pctx.Health
				probe.config = cfgCopy
				probe.mu.Unlock()
				secret, _ := pctx.Config["auth_value"].(string)
				if err := pctx.Health.Set(HealthUnhealthy, "v"+time.Unix(int64(v), 0).Format("05")+" auth failed for "+secret); err != nil {
					return nil, err
				}
				for i := range 4 {
					if err := pctx.Metrics.Add(MetricFamily{
						Name:   "probe_" + string(rune('a'+i)),
						Help:   "probe help " + secret,
						Type:   MetricGauge,
						Labels: []string{"note"},
						Collect: func(context.Context) ([]MetricSample, error) {
							return []MetricSample{{Labels: map[string]string{"note": "label " + secret}, Value: 1}}, nil
						},
					}); err != nil {
						return nil, err
					}
				}
				return "secretops-" + string(rune('0'+len(secret)%10)), nil
			},
		}
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	account := identityForTest()
	const firstSecret = "s3cr3t-first-value-606"
	host, err := NewHost(HostConfig{
		Scope: ScopeAccount, Account: &account, Registry: reg, Extensions: ext,
		Config: map[string]map[string]any{
			"secretops": {"auth_value": firstSecret, "public": "public-visible-606"},
		},
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := host.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = host.Stop(context.Background()) })

	if got := ext.Secrets(); !containsString(got, firstSecret) {
		t.Fatalf("Extensions.Secrets missing declared secret %q: %v", firstSecret, got)
	}
	if got := ext.Secrets(); containsString(got, "public-visible-606") {
		t.Fatalf("Extensions.Secrets leaked public value: %v", got)
	}

	// 并行读取 Secrets/Health/PluginMetrics/AdminRoutes 与重复重载，验证快照安全、
	// 无竞态且没有重复/无界增长。
	stop := make(chan struct{})
	var wg sync.WaitGroup
	var errCh = make(chan string, 16)
	readers := []func(){
		func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				_ = ext.Secrets()
			}
		},
		func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				_ = ext.Health()
			}
		},
		func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				_ = ext.PluginMetrics()
			}
		},
	}
	for _, fn := range readers {
		wg.Add(1)
		go func(fn func()) {
			defer wg.Done()
			fn()
		}(fn)
	}
	for i := range 6 {
		newSecret := "s3cr3t-reloaded-" + string(rune('a'+i)) + "-606"
		if err := host.ReloadPluginConfig(ctx, "secretops", map[string]any{
			"auth_value": newSecret,
			"public":     "public-visible-606",
		}); err != nil {
			close(stop)
			wg.Wait()
			t.Fatalf("ReloadPluginConfig %d: %v", i, err)
		}
		secrets := ext.Secrets()
		if !containsString(secrets, newSecret) {
			close(stop)
			wg.Wait()
			t.Fatalf("after reload %d Secrets missing %q: %v", i, newSecret, secrets)
		}
		if i > 0 {
			old := "s3cr3t-reloaded-" + string(rune('a'+i-1)) + "-606"
			if containsString(secrets, old) {
				close(stop)
				wg.Wait()
				t.Fatalf("after reload %d old secret %q still registered: %v", i, old, secrets)
			}
		}
	}
	close(stop)
	wg.Wait()
	close(errCh)
	for msg := range errCh {
		t.Fatal(msg)
	}
	secrets := ext.Secrets()
	seen := make(map[string]int)
	for _, s := range secrets {
		seen[s]++
		if seen[s] > 1 {
			t.Fatalf("duplicate secret in Extensions.Secrets: %q (%v)", s, secrets)
		}
	}
	if len(secrets) != 1 {
		t.Fatalf("Extensions.Secrets growth = %d entries: %v", len(secrets), secrets)
	}

	// 失败的重载保留旧配置与旧脱敏集合。
	lastSecret := secrets[0]
	if err := host.ReloadPluginConfig(ctx, "secretops", map[string]any{"public": "missing-required"}); err == nil {
		t.Fatal("invalid reload succeeded")
	}
	if got := ext.Secrets(); len(got) != 1 || got[0] != lastSecret {
		t.Fatalf("failed reload changed secrets = %v, want [%s]", got, lastSecret)
	}

	if err := host.DisablePlugin(ctx, "secretops"); err != nil {
		t.Fatalf("DisablePlugin: %v", err)
	}
	if got := ext.Secrets(); len(got) != 0 {
		t.Fatalf("disabled plugin secrets retained = %v", got)
	}
}

func TestExtensionsSecretsSchemaLessFallbackHeuristic606(t *testing.T) {
	ctx := context.Background()
	ext := NewExtensionRegistry()
	reg := NewRegistry()
	if err := reg.Register(func() *Descriptor {
		return &Descriptor{
			Manifest: Manifest{
				APIVersion: "v2", Name: "legacyops", Version: "1.0.0",
				Scope: ScopeNode, Source: SourceBuiltin, Isolation: IsolationInProc,
			},
			Setup: func(pctx *Context) (any, error) {
				if err := pctx.Health.Set(HealthHealthy, "ok"); err != nil {
					return nil, err
				}
				return "legacy", nil
			},
		}
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	const heuristicSecret = "legacy-api-token-606"
	host, err := NewHost(HostConfig{
		Scope: ScopeNode, Registry: reg, Extensions: ext,
		Config: map[string]map[string]any{
			"legacyops": {"api_token": heuristicSecret, "public": "legacy-public-606"},
		},
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := host.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = host.Stop(context.Background()) })
	got := ext.Secrets()
	if !containsString(got, heuristicSecret) {
		t.Fatalf("schema-less heuristic secret missing: %v", got)
	}
	if containsString(got, "legacy-public-606") {
		t.Fatalf("schema-less heuristic over-collected public: %v", got)
	}
}

// TestExtensionsSecretsNewSessionUsesRegistrySchemaThroughHost606 覆盖 host 向
// extensionSession 传递 schema 的接线（即使 Host.configs 尚未预热）。
func TestExtensionsSecretsNewSessionUsesRegistrySchemaThroughHost606(t *testing.T) {
	reg := NewRegistry()
	if err := reg.Register(func() *Descriptor {
		return &Descriptor{
			Manifest: Manifest{
				APIVersion: "v2", Name: "wired", Version: "1.0.0",
				Scope: ScopeNode, Source: SourceBuiltin, Isolation: IsolationInProc,
			},
			ConfigSchema: []ConfigField{{Key: "auth_value", Type: ConfigTypeSecret}},
			Setup: func(pctx *Context) (any, error) {
				if err := pctx.Health.Set(HealthUnhealthy, "failed for "+pctx.Config["auth_value"].(string)); err != nil {
					return nil, err
				}
				return "wired", nil
			},
		}
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	ext := NewExtensionRegistry()
	const secret = "wired-secret-value-606"
	host, err := NewHost(HostConfig{
		Scope: ScopeNode, Registry: reg, Extensions: ext,
		Config: map[string]map[string]any{"wired": {"auth_value": secret}},
		Primitives: clock.Source{Clock: clock.Func(func() time.Time {
			return time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
		})},
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := host.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = host.Stop(context.Background()) })
	health := ext.Health()
	if len(health) != 1 || strings.Contains(health[0].Reason, secret) || !strings.Contains(health[0].Reason, "<redacted>") {
		t.Fatalf("health reason not redacted at ingest = %+v", health)
	}
	if !containsString(health[0].Secrets, secret) {
		t.Fatalf("health entry secrets = %v, want %q", health[0].Secrets, secret)
	}
	if !containsString(ext.Secrets(), secret) {
		t.Fatalf("Extensions.Secrets = %v, want %q", ext.Secrets(), secret)
	}
}

// TestPluginLoggerRedactsSchemaDeclaredSecrets606 验证插件日志（消息/属性/错误/分组）
// 同样脱敏任意键名的 ConfigSchema secret，普通字段保持可见。
func TestPluginLoggerRedactsSchemaDeclaredSecrets606(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	reg := NewRegistry()
	const secret = "logger-declared-secret-606"
	if err := reg.Register(func() *Descriptor {
		return &Descriptor{
			Manifest: Manifest{
				APIVersion: "v2", Name: "logops", Version: "1.0.0",
				Scope: ScopeNode, Source: SourceBuiltin, Isolation: IsolationInProc,
			},
			ConfigSchema: []ConfigField{
				{Key: "auth_value", Type: ConfigTypeSecret},
				{Key: "public_value", Type: ConfigTypeString},
			},
			Setup: func(pctx *Context) (any, error) {
				if pctx.Logger == nil {
					return nil, fmt.Errorf("missing logger")
				}
				pctx.Logger.Warn("auth failed for "+secret,
					"auth_value", secret,
					"public_value", "LOGGER-PUBLIC-606",
					"error", fmt.Errorf("upstream rejected %s", secret),
					"config_map", map[string]any{"auth_value": secret, "public": "LOGGER-PUBLIC-606"},
					slog.Group("nested", "value", secret),
				)
				return "logops", nil
			},
		}
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	host, err := NewHost(HostConfig{
		Scope: ScopeNode, Registry: reg, Logger: logger,
		Config: map[string]map[string]any{
			"logops": {"auth_value": secret, "public_value": "LOGGER-PUBLIC-606"},
		},
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := host.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = host.Stop(context.Background()) })
	out := buf.String()
	if strings.Contains(out, secret) {
		t.Fatalf("plugin logger leaked declared secret: %s", out)
	}
	for _, want := range []string{"[REDACTED]", "LOGGER-PUBLIC-606", "plugin=logops", "scope=node"} {
		if !strings.Contains(out, want) {
			t.Fatalf("plugin logger output missing %q: %s", want, out)
		}
	}
}
