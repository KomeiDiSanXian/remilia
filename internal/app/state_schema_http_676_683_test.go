package app

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

func TestExternalPluginsConfigRejectsNonZeroWASMStateSchema676(t *testing.T) {
	for _, version := range []string{"1", "2", "99"} {
		body := externalConfigBase + `
external_plugins:
  - name: echo
    path: ./plugins/echo.wasm
    state_schema_version: ` + version + `
`
		_, err := ParseConfig([]byte(body))
		if err == nil || !strings.Contains(err.Error(), "external_plugins") || !strings.Contains(err.Error(), "echo") ||
			!strings.Contains(err.Error(), "state_schema_version") || !strings.Contains(err.Error(), "migration") {
			t.Fatalf("ParseConfig(state_schema_version=%s) err = %v, want external_plugins/echo/state_schema_version rejection", version, err)
		}
	}
	valid := externalConfigBase + `
external_plugins:
  - name: echo
    path: ./plugins/echo.wasm
    state_schema_version: 0
`
	if _, err := ParseConfig([]byte(valid)); err != nil {
		t.Fatalf("ParseConfig(state_schema_version=0) rejected: %v", err)
	}
	negative := externalConfigBase + `
external_plugins:
  - name: echo
    path: ./plugins/echo.wasm
    state_schema_version: -1
`
	if _, err := ParseConfig([]byte(negative)); err == nil || !strings.Contains(err.Error(), ">= 0") {
		t.Fatalf("ParseConfig(state_schema_version=-1) err = %v, want >= 0 rejection", err)
	}
}

func TestRegisterExternalPluginsRejectsNonZeroStateSchemaBeforeStat676(t *testing.T) {
	cfg := &Config{ExternalPlugins: []ExternalPluginConfig{{
		Name:               "unsupported",
		Path:               filepath.Join(t.TempDir(), "absent.wasm"),
		StateSchemaVersion: 1,
	}}}
	registry := plugin.NewRegistry()
	err := cfg.RegisterExternalPlugins(registry, nil)
	if !errors.Is(err, plugin.ErrStateSchemaMigrationUnsupported) || !strings.Contains(err.Error(), "state_schema_version") {
		t.Fatalf("RegisterExternalPlugins err = %v, want ErrStateSchemaMigrationUnsupported", err)
	}
	if strings.Contains(err.Error(), "not readable") || len(registry.Names()) != 0 {
		t.Fatalf("RegisterExternalPlugins stat-before-reject or registered plugin: err=%v names=%v", err, registry.Names())
	}
}

func TestExternalPluginHTTPAllowPrivateNetworksConfig683(t *testing.T) {
	body := externalConfigBase + `
external_plugins:
  - name: weather
    path: ./plugins/weather.wasm
    capabilities: [http]
    http:
      allowed_hosts: [api.example.com]
      allowed_schemes: [https]
      allowed_methods: [GET]
      allow_private_networks: true
`
	cfg, err := ParseConfig([]byte(body))
	if err != nil {
		t.Fatalf("ParseConfig allow_private_networks: %v", err)
	}
	if len(cfg.ExternalPlugins) != 1 || !cfg.ExternalPlugins[0].HTTP.AllowPrivateNetworks {
		t.Fatalf("parsed external_plugins http = %+v, want AllowPrivateNetworks=true", cfg.ExternalPlugins)
	}
	opts, err := externalPluginOptions(cfg.ExternalPlugins[0], nil, nil, nil)
	if err != nil {
		t.Fatalf("externalPluginOptions: %v", err)
	}
	if !opts.HTTPPolicy.AllowPrivateNetworks {
		t.Fatal("wasm.HTTPPolicy.AllowPrivateNetworks = false, want true")
	}
	defaultBody := externalConfigBase + `
external_plugins:
  - name: weather
    path: ./plugins/weather.wasm
    capabilities: [http]
    http: {allowed_hosts: [api.example.com]}
`
	cfgDefault, err := ParseConfig([]byte(defaultBody))
	if err != nil {
		t.Fatalf("ParseConfig default http: %v", err)
	}
	if cfgDefault.ExternalPlugins[0].HTTP.AllowPrivateNetworks {
		t.Fatal("AllowPrivateNetworks default = true, want deny-by-default false")
	}
}
