package dxacceptance

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/plugin/plugintest"
)

func TestConfigAndManifestUnit(t *testing.T) {
	desc := New()
	if err := desc.Manifest.Validate(); err != nil {
		t.Fatalf("Manifest.Validate: %v", err)
	}
	if desc.Manifest.APIVersion != plugin.APIVersion ||
		desc.Manifest.Source != plugin.SourceNative ||
		desc.Manifest.Isolation != plugin.IsolationInProc {
		t.Fatalf("manifest identity = %+v", desc.Manifest)
	}
	if !desc.Manifest.HasCapability(plugin.CapabilityConfig) || !desc.Manifest.HasCapability(plugin.CapabilityState) {
		t.Fatalf("manifest capabilities = %v", desc.Manifest.Capabilities)
	}
	if len(desc.Manifest.Deps) != 1 || desc.Manifest.Deps[0] != StoragePluginName {
		t.Fatalf("manifest deps = %v, want required %q", desc.Manifest.Deps, StoragePluginName)
	}
	if len(desc.Manifest.OptionalDeps) != 1 || desc.Manifest.OptionalDeps[0] != "metrics" {
		t.Fatalf("manifest optional deps = %v, want metrics", desc.Manifest.OptionalDeps)
	}
	if err := plugin.ValidateConfigSchema(desc.ConfigSchema); err != nil {
		t.Fatalf("ConfigSchema invalid: %v", err)
	}

	cfg, err := plugin.DecodeConfig[Config](map[string]any{})
	if err != nil {
		t.Fatalf("DecodeConfig defaults: %v", err)
	}
	if cfg.Greeting != "hello" || cfg.Timeout != 3*time.Second {
		t.Fatalf("default config = %+v", cfg)
	}
	cfg, err = plugin.DecodeConfig[Config](map[string]any{"greeting": "hi", "timeout": "2s", "token": "tok-secret"})
	if err != nil {
		t.Fatalf("DecodeConfig override: %v", err)
	}
	if cfg.Greeting != "hi" || cfg.Timeout != 2*time.Second || cfg.Token != "tok-secret" {
		t.Fatalf("override config = %+v", cfg)
	}
	if _, err := plugin.DecodeConfig[Config](map[string]any{"greeting": 123}); err == nil || !strings.Contains(err.Error(), `config key "greeting"`) {
		t.Fatalf("invalid config err = %v", err)
	}
}

func TestPluginIntegrationWithPlugintest(t *testing.T) {
	env := plugintest.New(t, plugintest.WithConfig(PluginName, map[string]any{"greeting": "hi"}))
	if err := env.Install(NewStorage()); err != nil {
		t.Fatalf("Install storage: %v", err)
	}
	if err := env.Install(New()); err != nil {
		t.Fatalf("Install dx-acceptance: %v", err)
	}
	if err := env.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if _, ok := env.Service("metrics"); ok {
		t.Fatal("optional dependency metrics unexpectedly present")
	}
	if err := env.SendMessage("/dx Remilia"); err != nil {
		t.Fatalf("SendMessage: %v", err)
	}
	env.AssertReply("hi, Remilia [storage:v1]")
	store := env.PluginState(PluginName)
	raw, err := store.Get(context.Background(), PluginName, "count")
	if err != nil || string(raw) != "1" {
		t.Fatalf("state count = %q, %v, want 1", raw, err)
	}
	raw, err = store.Get(context.Background(), PluginName, "last_reply")
	if err != nil || string(raw) != "hi, Remilia [storage:v1]" {
		t.Fatalf("state last_reply = %q, %v", raw, err)
	}

	env.Outbox().Reset()
	if err := env.ReloadConfig(PluginName, map[string]any{"greeting": "welcome"}); err != nil {
		t.Fatalf("ReloadConfig: %v", err)
	}
	if err := env.SendGroupMessage("chat-2", "/dx Remilia"); err != nil {
		t.Fatalf("SendGroupMessage after reload: %v", err)
	}
	env.AssertReply("welcome, Remilia [storage:v1]")
	raw, err = store.Get(context.Background(), PluginName, "count")
	if err != nil || string(raw) != "2" {
		t.Fatalf("state count after reload = %q, %v, want 2", raw, err)
	}

	env.Outbox().Reset()
	if err := env.ReloadConfig(PluginName, map[string]any{"greeting": 123}); err == nil {
		t.Fatal("invalid ReloadConfig unexpectedly succeeded")
	}
	if err := env.SendPrivateMessage("dm-1", "/dx"); err != nil {
		t.Fatalf("SendPrivateMessage after failed reload: %v", err)
	}
	env.AssertReply("welcome, world [storage:v1]")
	raw, err = store.Get(context.Background(), PluginName, "count")
	if err != nil || string(raw) != "3" {
		t.Fatalf("state count after failed reload = %q, %v, want 3", raw, err)
	}

	// 必选依赖在运行期被停用必须拒绝，而不是让依赖方拿着失效实例继续运行。
	if err := env.Disable(StoragePluginName); err == nil || !strings.Contains(err.Error(), "required by") {
		t.Fatalf("Disable(storage) err = %v, want required-by refusal", err)
	}
	if err := env.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestRequiredDependencyMissingFailsStart(t *testing.T) {
	env := plugintest.New(t)
	if err := env.Install(New()); err != nil {
		t.Fatalf("Install: %v", err)
	}
	err := env.Start()
	if err == nil || !strings.Contains(err.Error(), "missing") || !strings.Contains(err.Error(), StoragePluginName) {
		t.Fatalf("Start without required dependency err = %v", err)
	}
}
