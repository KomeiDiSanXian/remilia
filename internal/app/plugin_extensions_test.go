package app

import (
	"context"
	"log/slog"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

// TestBuildOfflineSharesPluginExtensions 覆盖接线：Deps.Extensions 传入账号 Host，
// 插件 Setup 注册的扩展在 Close/Stop 后原子移除（#426）。
func TestBuildOfflineSharesPluginExtensions(t *testing.T) {
	cfg, ac := baseConfig(t.TempDir())
	codec, err := BuildCodec(ac)
	if err != nil {
		t.Fatalf("BuildCodec: %v", err)
	}
	reg := plugin.NewRegistry()
	if err := reg.Register(func() *plugin.Descriptor {
		return &plugin.Descriptor{
			Manifest: plugin.Manifest{
				APIVersion: "v2",
				Name:       "extwire",
				Version:    "1.0.0",
				Scope:      plugin.ScopeAccount,
				Source:     plugin.SourceBuiltin,
				Isolation:  plugin.IsolationInProc,
			},
			Setup: func(pctx *plugin.Context) (any, error) {
				if err := pctx.Metrics.Add(plugin.MetricFamily{
					Name: "wire_gauge",
					Help: "Wiring test gauge",
					Type: plugin.MetricGauge,
					Collect: func(context.Context) ([]plugin.MetricSample, error) {
						return []plugin.MetricSample{{Value: 1}}, nil
					},
				}); err != nil {
					return nil, err
				}
				if err := pctx.DoctorChecks.Add(plugin.DoctorCheck{
					Name: "wire",
					Check: func(context.Context) plugin.DoctorResult {
						return plugin.DoctorResult{Status: plugin.DoctorPass, Message: "ok"}
					},
				}); err != nil {
					return nil, err
				}
				return "extwire-instance", nil
			},
		}
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	ext := plugin.NewExtensionRegistry()
	account, err := BuildOffline(context.Background(), cfg, ac, Deps{
		Registry:   reg,
		Logger:     slog.Default(),
		Extensions: ext,
	}, OfflineOptions{Emitter: &captureEmitter{}, Codec: codec})
	if err != nil {
		t.Fatalf("BuildOffline: %v", err)
	}
	if account.Host.Extensions() != ext {
		t.Fatal("account Host did not use shared ExtensionRegistry")
	}
	metrics := ext.PluginMetrics()
	if len(metrics) != 1 || metrics[0].Name != "remilia_v2_plugin_extwire_wire_gauge" ||
		metrics[0].Scope != plugin.ScopeAccount {
		t.Fatalf("published metrics = %+v", metrics)
	}
	if checks := ext.DoctorChecks(); len(checks) != 1 || checks[0].Name != "plugin.extwire.default/terminal/local.wire" {
		t.Fatalf("published doctor checks = %+v", checks)
	}
	if err := account.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if len(ext.PluginMetrics()) != 0 || len(ext.DoctorChecks()) != 0 {
		t.Fatalf("extensions survived Close: metrics=%d checks=%d", len(ext.PluginMetrics()), len(ext.DoctorChecks()))
	}
}

// TestLoadConfigAdminPluginHealthAffectsReady 覆盖可选配置
// admin.plugin_health_affects_ready 的缺省（false）与显式开启（#426）。
func TestLoadConfigAdminPluginHealthAffectsReady(t *testing.T) {
	def, err := LoadConfig(writeConfigFile(t, adminBaseConfig))
	if err != nil {
		t.Fatalf("LoadConfig default: %v", err)
	}
	if def.Admin.PluginHealthAffectsReady {
		t.Fatal("plugin_health_affects_ready should default false")
	}
	enabled, err := LoadConfig(writeConfigFile(t, adminBaseConfig+`
admin:
  listen: "127.0.0.1:8090"
  plugin_health_affects_ready: true
`))
	if err != nil {
		t.Fatalf("LoadConfig enabled: %v", err)
	}
	if !enabled.Admin.PluginHealthAffectsReady {
		t.Fatal("plugin_health_affects_ready: true not loaded")
	}
}
