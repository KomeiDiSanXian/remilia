package app

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/plugin/trust"
)

const externalConfigBase = `
accounts:
  - account: "10001"
    onebot: {listen: "127.0.0.1:8080"}
`

func TestExternalPluginsConfigValidation(t *testing.T) {
	cases := []struct {
		name string
		body string
		ok   bool
	}{
		{
			name: "valid",
			body: externalConfigBase + `
external_plugins:
  - name: echo
    path: ./plugins/echo.wasm
    version: 1.2.3
    scope: node
    events: [group_message, notice]
`,
			ok: true,
		},
		{
			name: "valid capabilities limits and http policy",
			body: externalConfigBase + `
external_plugins:
  - name: weather
    path: ./plugins/weather.wasm
    version: 1.2.3
    scope: node
    events: [group_message, notice]
    capabilities: [state, config, scheduler, audit, http, media, i18n]
    limits:
      memory_limit_pages: 128
      call_timeout: 2s
      response_size_max: 65536
      max_module_bytes: 1048576
      max_concurrency: 4
    http:
      allowed_hosts: [api.example.com, "127.0.0.1:8080"]
      allowed_schemes: [https, http]
      allowed_methods: [GET, POST]
      allowed_headers: [Accept, Content-Type]
      max_request_bytes: 1024
      max_response_bytes: 4096
      timeout: 3s
      secrets:
        api_key: "secret-value"
`,
			ok: true,
		},
		{
			name: "unknown capability",
			body: externalConfigBase + `
external_plugins:
  - {name: echo, path: ./a.wasm, capabilities: [network]}
`,
		},
		{
			name: "duplicate capability",
			body: externalConfigBase + `
external_plugins:
  - {name: echo, path: ./a.wasm, capabilities: [state, state]}
`,
		},
		{
			name: "invalid call timeout",
			body: externalConfigBase + `
external_plugins:
  - name: echo
    path: ./a.wasm
    limits: {call_timeout: never}
`,
		},
		{
			name: "non positive call timeout",
			body: externalConfigBase + `
external_plugins:
  - name: echo
    path: ./a.wasm
    limits: {call_timeout: 0s}
`,
		},
		{
			name: "negative module limit",
			body: externalConfigBase + `
external_plugins:
  - name: echo
    path: ./a.wasm
    limits: {max_module_bytes: -1}
`,
		},
		{
			name: "too many memory pages",
			body: externalConfigBase + `
external_plugins:
  - name: echo
    path: ./a.wasm
    limits: {memory_limit_pages: 999999}
`,
		},
		{
			name: "too many concurrent calls",
			body: externalConfigBase + `
external_plugins:
  - name: echo
    path: ./a.wasm
    limits: {max_concurrency: 100000}
`,
		},
		{
			name: "invalid http scheme",
			body: externalConfigBase + `
external_plugins:
  - name: echo
    path: ./a.wasm
    capabilities: [http]
    http: {allowed_hosts: [api.example.com], allowed_schemes: [ftp]}
`,
		},
		{
			name: "invalid http header",
			body: externalConfigBase + `
external_plugins:
  - name: echo
    path: ./a.wasm
    capabilities: [http]
    http: {allowed_hosts: [api.example.com], allowed_headers: ["Bad Header"]}
`,
		},
		{
			name: "forbidden http header",
			body: externalConfigBase + `
external_plugins:
  - name: echo
    path: ./a.wasm
    capabilities: [http]
    http: {allowed_hosts: [api.example.com], allowed_headers: [Host]}
`,
		},
		{
			name: "invalid http timeout",
			body: externalConfigBase + `
external_plugins:
  - name: echo
    path: ./a.wasm
    capabilities: [http]
    http: {allowed_hosts: [api.example.com], timeout: -1s}
`,
		},
		{
			name: "invalid http secret",
			body: externalConfigBase + `
external_plugins:
  - name: echo
    path: ./a.wasm
    capabilities: [http]
    http:
      allowed_hosts: [api.example.com]
      secrets:
        api_key: "line1\nline2"
`,
		},
		{
			name: "unknown nested limit field",
			body: externalConfigBase + `
external_plugins:
  - name: echo
    path: ./a.wasm
    limits: {bogus: 1}
`,
		},
		{
			name: "invalid config schema type",
			body: externalConfigBase + `
external_plugins:
  - name: echo
    path: ./a.wasm
    config_schema:
      - {key: mode, type: bogus}
`,
		},
		{
			name: "missing-path",
			body: externalConfigBase + `
external_plugins:
  - name: echo
`,
		},
		{
			name: "missing-name",
			body: externalConfigBase + `
external_plugins:
  - path: ./echo.wasm
`,
		},
		{
			name: "duplicate-name",
			body: externalConfigBase + `
external_plugins:
  - {name: echo, path: ./a.wasm}
  - {name: echo, path: ./b.wasm}
`,
		},
		{
			name: "reserved-name",
			body: externalConfigBase + `
external_plugins:
  - {name: trust, path: ./a.wasm}
`,
		},
		{
			name: "bad-scope",
			body: externalConfigBase + `
external_plugins:
  - {name: echo, path: ./a.wasm, scope: galaxy}
`,
		},
		{
			name: "bad-event-kind",
			body: externalConfigBase + `
external_plugins:
  - {name: echo, path: ./a.wasm, events: [group_mesage]}
`,
		},
		{
			name: "unknown-field",
			body: externalConfigBase + `
external_plugins:
  - {name: echo, path: ./a.wasm, isolation: sandbox}
`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseConfig([]byte(tc.body))
			if tc.ok && err != nil {
				t.Fatalf("ParseConfig: %v", err)
			}
			if !tc.ok && err == nil {
				t.Fatal("ParseConfig accepted invalid external_plugins")
			}
		})
	}
}

func TestExternalPluginsConfigRejectsInvalidNames609(t *testing.T) {
	invalid := []string{"../evil", "foo/bar", `foo\bar`, "foo:bar", ".hidden", "-bad", "_bad", "foo..bar", "trust", "registry"}
	for _, name := range invalid {
		t.Run(name, func(t *testing.T) {
			body := externalConfigBase + `
external_plugins:
  - name: "` + strings.ReplaceAll(name, `\`, `\\`) + `"
    path: ./a.wasm
`
			if _, err := ParseConfig([]byte(body)); err == nil {
				t.Fatalf("ParseConfig accepted external plugin name %q", name)
			}
		})
	}
	for _, name := range []string{"echo", "echo-demo", "echo.demo", "echo_demo2", "A1"} {
		body := externalConfigBase + `
external_plugins:
  - name: ` + name + `
    path: ./a.wasm
`
		if _, err := ParseConfig([]byte(body)); err != nil {
			t.Fatalf("ParseConfig rejected valid external plugin name %q: %v", name, err)
		}
	}
}

func TestExternalScopeDefaultsToAccount(t *testing.T) {
	if got := externalScope(""); got != plugin.ScopeAccount {
		t.Fatalf("externalScope(\"\") = %q, want account", got)
	}
	if got := externalScope("node"); got != plugin.ScopeNode {
		t.Fatalf("externalScope(node) = %q", got)
	}
	if got := externalVersion(""); got != DefaultExternalPluginVersion {
		t.Fatalf("externalVersion(\"\") = %q", got)
	}
}

func TestRegisterExternalPluginsMissingModule(t *testing.T) {
	registry := plugin.NewRegistry()
	cfg := &Config{ExternalPlugins: []ExternalPluginConfig{
		{Name: "missing", Path: filepath.Join(t.TempDir(), "absent.wasm")},
	}}
	err := cfg.RegisterExternalPlugins(registry, nil)
	if err == nil {
		t.Fatal("RegisterExternalPlugins accepted missing module")
	}
	if !strings.Contains(err.Error(), "missing") || !strings.Contains(err.Error(), "absent.wasm") {
		t.Fatalf("error = %v, want plugin name and path", err)
	}
	if names := registry.Names(); len(names) != 0 {
		t.Fatalf("registry names = %v", names)
	}
}

func TestRegisterExternalPluginsRejectsBrokenModule(t *testing.T) {
	path := filepath.Join(t.TempDir(), "broken.wasm")
	if err := os.WriteFile(path, []byte("not wasm"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	registry := plugin.NewRegistry()
	cfg := &Config{ExternalPlugins: []ExternalPluginConfig{{Name: "broken", Path: path, Version: "1.0.0"}}}
	err := cfg.RegisterExternalPlugins(registry, nil)
	if err == nil {
		t.Fatal("RegisterExternalPlugins accepted broken module")
	}
	if !strings.Contains(err.Error(), "broken") || !strings.Contains(err.Error(), "compile") {
		t.Fatalf("error = %v, want plugin name and compile details", err)
	}
}

func TestRegisterExternalPluginsEnforcesTrust(t *testing.T) {
	path := filepath.Join(t.TempDir(), "echo.wasm")
	if err := os.WriteFile(path, []byte("not wasm"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	registry := plugin.NewRegistry()
	registry.SetTrustPolicy(&trust.Policy{Lockfile: trust.NewLockfile()})
	cfg := &Config{ExternalPlugins: []ExternalPluginConfig{{Name: "unsigned", Path: path}}}
	err := cfg.RegisterExternalPlugins(registry, nil)
	if err == nil {
		t.Fatal("RegisterExternalPlugins bypassed trust policy")
	}
	if !strings.Contains(err.Error(), "unsigned") || !strings.Contains(err.Error(), "lockfile") {
		t.Fatalf("error = %v, want trust details", err)
	}
	if names := registry.Names(); len(names) != 0 {
		t.Fatalf("registry names = %v", names)
	}
}
