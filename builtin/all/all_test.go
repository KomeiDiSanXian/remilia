package all

import (
	"slices"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

// TestFactoriesAreUniqueAndIncludeUpdater 保证分发版工厂清单可注册，并包含 #242
// 新增的 updater（cmd/remilia 与 remilia-replay 共用该清单）。
func TestFactoriesAreUniqueAndIncludeUpdater(t *testing.T) {
	seen := make(map[string]bool)
	for _, factory := range Factories() {
		if factory == nil {
			t.Fatal("nil factory in all.Factories()")
		}
		descriptor := factory()
		if descriptor == nil {
			t.Fatal("factory returned nil descriptor")
		}
		name := descriptor.Manifest.Name
		if name == "" {
			t.Fatalf("factory %T returned empty manifest name", factory)
		}
		if seen[name] {
			t.Fatalf("duplicate plugin factory %q", name)
		}
		seen[name] = true
	}
	if !seen["updater"] {
		t.Fatal("updater factory missing from all.Factories()")
	}
}

// TestBuiltinTypedConfigSchemas809 验证已迁移的内置插件都由单一 Config 结构体派生
// ConfigSchema：键集合符合预期、空配置可通过（默认值/可选字段），未知键被拒绝。
func TestBuiltinTypedConfigSchemas809(t *testing.T) {
	expected := map[string][]string{
		"identity":       {"code_ttl"},
		"ratelimit":      {"per_minute", "per_command", "ban_after", "ban_duration", "warn", "purge_interval"},
		"updater":        {"repo", "channel", "api_base", "allow_prerelease", "allow_downgrade", "checksum", "attestation_command", "api_token", "data_dir", "restart_args", "boot_grace"},
		"antispam":       {"window", "limit", "enabled", "reply"},
		"dice":           {"max_dice", "max_sides"},
		"verifycode":     {"enabled", "timeout", "max_attempts", "action", "mute_duration"},
		"broadcast":      {"groups_only", "max_chats"},
		"keywordfilter":  {"action", "reply", "enabled", "words"},
		"moderation":     {"default_mute", "max_mute"},
		"welcome":        {"message", "enabled", "farewell_message", "farewell_enabled"},
		"subscription":   {"feeds"},
		"customcommands": {"commands"},
		"autoresponder":  {"rules"},
		"permission":     {"roles", "owners", "admins", "trusted"},
		"auditlog":       {"dir", "path", "backend", "retention_days", "retention_interval"},
		"messagelog":     {"dir", "backend", "retention_days", "retention_interval"},
	}
	factories := make(map[string]plugin.Factory)
	for _, factory := range Factories() {
		d := factory()
		factories[d.Manifest.Name] = factory
	}
	for name, wantKeys := range expected {
		t.Run(name, func(t *testing.T) {
			factory, ok := factories[name]
			if !ok {
				t.Fatalf("builtin %q not registered in all.Factories()", name)
			}
			schema := factory().ConfigSchema
			if len(schema) == 0 {
				t.Fatalf("builtin %q has empty ConfigSchema", name)
			}
			gotKeys := make([]string, 0, len(schema))
			for _, field := range schema {
				gotKeys = append(gotKeys, field.Key)
			}
			slices.Sort(gotKeys)
			sortedWant := slices.Clone(wantKeys)
			slices.Sort(sortedWant)
			if !slices.Equal(gotKeys, sortedWant) {
				t.Fatalf("schema keys = %v, want %v", gotKeys, sortedWant)
			}
			if _, err := plugin.ValidateConfig(schema, map[string]any{}); err != nil {
				t.Fatalf("empty config rejected: %v", err)
			}
			if _, err := plugin.ValidateConfig(schema, map[string]any{"__unknown__": true}); err == nil {
				t.Fatal("unknown config key was accepted")
			}
		})
	}
}

// TestBuiltinPreservedConfigSchemaMetadata809 确保既有 schema 的默认值/类型元数据
// 在改为 typed Config 标签后保持等价。
func TestBuiltinPreservedConfigSchemaMetadata809(t *testing.T) {
	byName := make(map[string]plugin.Factory)
	for _, factory := range Factories() {
		d := factory()
		byName[d.Manifest.Name] = factory
	}
	fields := func(name string) map[string]plugin.ConfigField {
		t.Helper()
		out := make(map[string]plugin.ConfigField)
		for _, field := range byName[name]().ConfigSchema {
			out[field.Key] = field
		}
		return out
	}
	identity := fields("identity")["code_ttl"]
	if identity.Type != plugin.ConfigTypeDuration || identity.Default != "10m" ||
		identity.Description != "一次性关联码有效期" {
		t.Fatalf("identity code_ttl = %+v", identity)
	}
	rl := fields("ratelimit")
	if rl["per_minute"].Default != 30 || rl["ban_after"].Default != 5 ||
		rl["ban_duration"].Default != "10m0s" || rl["purge_interval"].Default != "1m0s" ||
		rl["warn"].Default != true || rl["per_command"].Type != plugin.ConfigTypeAny {
		t.Fatalf("ratelimit schema metadata drift: %+v", rl)
	}
	up := fields("updater")
	if up["repo"].Default != "KomeiDiSanXian/remilia" || up["channel"].Default != "stable" ||
		up["api_base"].Default != "https://api.github.com" || up["checksum"].Default != true ||
		up["boot_grace"].Default != "1m0s" || up["allow_prerelease"].Default != false ||
		up["restart_args"].Type != plugin.ConfigTypeStringList {
		t.Fatalf("updater schema metadata drift: %+v", up)
	}
}
