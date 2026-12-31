package harness_test

// 回归 #915：DevSession.Reload 跨 config/artifact 轮换保留历史 secret 脱敏，StateSnapshot 同样脱敏。

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/plugin/wasm/harness"
	"github.com/KomeiDiSanXian/remilia/v2/plugin/wasm/sdk"
)

func writeDevProject915(t *testing.T, manifest plugin.Manifest, schema []plugin.ConfigField, config map[string]any) string {
	t.Helper()
	dir := t.TempDir()
	manifestJSON, err := jsonx.MarshalIndent(manifest)
	if err != nil {
		t.Fatalf("marshal manifest: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), manifestJSON, 0o600); err != nil {
		t.Fatalf("write manifest: %v", err)
	}
	schemaJSON, err := jsonx.MarshalIndent(schema)
	if err != nil {
		t.Fatalf("marshal schema: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.schema.json"), schemaJSON, 0o600); err != nil {
		t.Fatalf("write schema: %v", err)
	}
	if err := writeDevConfig915(dir, config); err != nil {
		t.Fatalf("write config: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "plugin.go"), []byte("package main\n"), 0o600); err != nil {
		t.Fatalf("write plugin.go: %v", err)
	}
	return dir
}

func writeDevConfig915(dir string, config map[string]any) error {
	data, err := yaml.Marshal(config)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "config.yaml"), data, 0o600)
}

func devStateValue915(entries []harness.StateEntry, namespace, key string) string {
	for _, entry := range entries {
		if entry.Namespace == namespace && entry.Key == key {
			return entry.Value
		}
	}
	return ""
}

func TestDevSessionReloadAccumulatesSecretRedaction915(t *testing.T) {
	const (
		oldSecret = "dev-old-secret-915"
		newSecret = "dev-new-secret-915"
	)
	manifest := manifestFor("dev-redact-915", plugin.CapabilityConfig, plugin.CapabilityState)
	schema := []plugin.ConfigField{
		{Key: "api_token", Type: plugin.ConfigTypeSecret},
		{Key: "mode", Type: plugin.ConfigTypeString, Default: "safe"},
	}
	dir := writeDevProject915(t, manifest, schema, map[string]any{
		"api_token": oldSecret,
		"mode":      "safe",
	})
	moduleBytes, err := sdk.BuildModule(sdk.Module{
		Name: "dev-redact-915",
		HostCalls: []sdk.HostCall{
			sdk.ConfigCall(),
			sdk.StatePut("kv", "persisted", oldSecret),
		},
		Effects: []sdk.Effect{sdk.TextEffect("pong " + newSecret)},
	})
	if err != nil {
		t.Fatalf("BuildModule: %v", err)
	}
	dev, err := harness.NewDevSession(context.Background(), harness.DevOptions{
		Dir:         dir,
		TempBaseDir: t.TempDir(),
		Seed:        7,
		BuildFunc: func(_ context.Context, outPath string) (string, error) {
			if err := os.WriteFile(outPath, moduleBytes, 0o600); err != nil {
				return "", err
			}
			return "", nil
		},
	})
	if err != nil {
		t.Fatalf("NewDevSession: %v", err)
	}
	t.Cleanup(func() { _ = dev.Close() })
	spec := harness.FixtureEvent{Kind: "group_message", Text: "ping"}
	checkResult := func(label string, secrets ...string) harness.RunResult {
		t.Helper()
		res, err := dev.ProcessEventSpec(context.Background(), spec)
		if err != nil {
			t.Fatalf("%s ProcessEventSpec: %v", label, err)
		}
		raw, err := jsonx.Marshal(res)
		if err != nil {
			t.Fatalf("%s marshal result: %v", label, err)
		}
		harnessSecretLeakCheck915(t, label+" RunResult JSON", string(raw), secrets...)
		if got := devStateValue915(res.State, "kv", "persisted"); got != "[REDACTED]" {
			t.Fatalf("%s state value = %q, want [REDACTED]", label, got)
		}
		return res
	}
	checkSnapshot := func(label string, secrets ...string) {
		t.Helper()
		snapshot := dev.StateSnapshot(context.Background())
		raw, err := jsonx.Marshal(snapshot)
		if err != nil {
			t.Fatalf("%s marshal StateSnapshot: %v", label, err)
		}
		harnessSecretLeakCheck915(t, label+" StateSnapshot", string(raw), secrets...)
		if got := devStateValue915(snapshot, "kv", "persisted"); got != "[REDACTED]" {
			t.Fatalf("%s StateSnapshot value = %q, want [REDACTED]", label, got)
		}
	}

	initial := checkResult("initial", oldSecret)
	if len(initial.Effects) != 1 || len(initial.Effects[0].Message.Segments) != 1 {
		t.Fatalf("initial effects = %+v", initial.Effects)
	}
	checkSnapshot("initial", oldSecret)

	// 配置轮换：旧 secret 保留状态/新 host call 请求与新 secret effect 均脱敏。
	if err := writeDevConfig915(dir, map[string]any{"api_token": newSecret, "mode": "fast"}); err != nil {
		t.Fatalf("write rotated config: %v", err)
	}
	reload, err := dev.Reload(context.Background())
	if err != nil {
		t.Fatalf("Reload config: %v", err)
	}
	if !reload.Changed || !reload.ConfigReloaded || reload.SourceRebuilt {
		t.Fatalf("config reload result = %+v", reload)
	}
	rotated := checkResult("config-rotated", oldSecret, newSecret)
	if len(rotated.Effects) != 1 || rotated.Effects[0].Message.Segments[0].Text != "pong [REDACTED]" {
		t.Fatalf("config-rotated effects = %+v", rotated.Effects)
	}
	checkSnapshot("config-rotated", oldSecret, newSecret)

	// 失败 reload 保留旧/新 secret 脱敏与保留状态。
	if err := writeDevConfig915(dir, map[string]any{
		"api_token":  newSecret,
		"mode":       "fast",
		"unknown_ky": true,
	}); err != nil {
		t.Fatalf("write invalid config: %v", err)
	}
	if _, err := dev.Reload(context.Background()); err == nil {
		t.Fatal("Reload accepted invalid config")
	}
	checkResult("failed-reload", oldSecret, newSecret)
	checkSnapshot("failed-reload", oldSecret, newSecret)

	// artifact/source 重载：新配置仍为 newSecret，但模块仍写入 oldSecret 到状态/host call，
	// 累积模式必须同时保留 oldSecret 与 newSecret。
	if err := writeDevConfig915(dir, map[string]any{"api_token": newSecret, "mode": "fast"}); err != nil {
		t.Fatalf("restore valid config: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "plugin.go"), []byte("package main\n// v2\n"), 0o600); err != nil {
		t.Fatalf("write updated plugin.go: %v", err)
	}
	reload, err = dev.Reload(context.Background())
	if err != nil {
		t.Fatalf("Reload source: %v", err)
	}
	if !reload.Changed || !reload.SourceRebuilt {
		t.Fatalf("source reload result = %+v", reload)
	}
	checkResult("artifact-reloaded", oldSecret, newSecret)
	checkSnapshot("artifact-reloaded", oldSecret, newSecret)
}
