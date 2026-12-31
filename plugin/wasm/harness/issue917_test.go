package harness_test

import (
	"context"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/plugin/wasm"
	"github.com/KomeiDiSanXian/remilia/v2/plugin/wasm/harness"
	"github.com/KomeiDiSanXian/remilia/v2/plugin/wasm/sdk"
)

// #917：harness Session/ReloadConfig 与 Project.ValidateConfig 接受 Host 配置层保留键。
func TestHarnessConfigAcceptHostReservedKeys917(t *testing.T) {
	path := writeModule(t, sdk.Module{
		Name:      "reserved-cfg",
		HostCalls: []sdk.HostCall{sdk.ConfigCall()},
		Effects:   []sdk.Effect{sdk.TextEffect("pong")},
	})
	manifest := manifestFor("reserved-cfg", plugin.CapabilityConfig)
	schema := []plugin.ConfigField{
		{Key: "mode", Type: plugin.ConfigTypeString, Default: "safe"},
	}
	sess, err := harness.NewSession(context.Background(), harness.Options{
		Manifest:     manifest,
		ArtifactPath: path,
		ConfigSchema: schema,
		Config:       map[string]any{"enabled": false},
	})
	if err != nil {
		t.Fatalf("NewSession(enabled): %v", err)
	}
	defer func() { _ = sess.Close() }()
	if cfg := sess.Config(); cfg["mode"] != "safe" || cfg["enabled"] != false {
		t.Fatalf("initial config = %#v, want mode=safe enabled=false", cfg)
	}
	res, err := sess.ProcessEvent(context.Background(), sess.MockPlatform().Event(event.KindGroupMessage, "ping"))
	if err != nil {
		t.Fatalf("ProcessEvent: %v", err)
	}
	configCall := findHostCall(res.HostCalls, wasm.HostConfig)
	if configCall == nil || !configCall.OK || !strings.Contains(configCall.Response, `"enabled":false`) ||
		!strings.Contains(configCall.Response, `"mode":"safe"`) {
		t.Fatalf("host_config response = %+v, want enabled=false mode=safe", configCall)
	}

	if err := sess.ReloadConfig(context.Background(), map[string]any{"enabled": true, "mode": "fast"}); err != nil {
		t.Fatalf("ReloadConfig(enabled): %v", err)
	}
	if cfg := sess.Config(); cfg["enabled"] != true || cfg["mode"] != "fast" {
		t.Fatalf("reloaded config = %#v, want enabled=true mode=fast", cfg)
	}
	if err := sess.ReloadConfig(context.Background(), map[string]any{"enabled": true, "mode": "safe", "bogus": true}); err == nil ||
		!strings.Contains(err.Error(), "unknown config key") {
		t.Fatalf("ReloadConfig(unknown) = %v, want unknown config key error", err)
	}
	if cfg := sess.Config(); cfg["enabled"] != true || cfg["mode"] != "fast" {
		t.Fatalf("failed reload changed config = %#v, want previous enabled=true mode=fast", cfg)
	}

	project := &harness.Project{Manifest: manifest, Schema: schema}
	validated, err := project.ValidateConfig(map[string]any{"enabled": false})
	if err != nil {
		t.Fatalf("Project.ValidateConfig(enabled): %v", err)
	}
	if validated["mode"] != "safe" || validated["enabled"] != false {
		t.Fatalf("Project.ValidateConfig result = %#v, want mode=safe enabled=false", validated)
	}
	if _, err := project.ValidateConfig(map[string]any{"enabled": false, "bogus": true}); err == nil ||
		!strings.Contains(err.Error(), "unknown config key") {
		t.Fatalf("Project.ValidateConfig(unknown) = %v, want unknown config key error", err)
	}
}
