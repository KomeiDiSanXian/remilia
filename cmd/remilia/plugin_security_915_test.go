package main

// 回归 #915：`remilia plugin dev --json` 输出的 RunResult/CLI JSON 不得泄露 effect 字段中的 secret。

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/plugin/wasm/harness"
	"github.com/KomeiDiSanXian/remilia/v2/plugin/wasm/sdk"
)

func TestPluginDevJSONRedactsEffectSecrets915(t *testing.T) {
	const secret = "cli-effect-secret-\"quoted\"-915"
	response, err := jsonx.Marshal(map[string]any{
		"schema": 1,
		"effects": []any{
			map[string]any{
				"action": "send",
				"chat":   map[string]any{"id": "chat-915", "is_group": true},
				"message": map[string]any{
					"message_id": "message-" + secret,
					"segments": []any{
						map[string]any{
							"type":        "text",
							"text":        "cli-" + secret,
							"user_id":     "user-" + secret,
							"reply_to_id": "reply-" + secret,
							"media_id":    "media-" + secret,
							"extra":       map[string]any{"file_path": "/tmp/" + secret},
						},
					},
					"buttons": []any{
						map[string]any{"label": "btn-" + secret, "url": "https://example.test/" + secret},
					},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("marshal response: %v", err)
	}
	artifact := filepath.Join(t.TempDir(), "plugin.wasm")
	if err := sdk.WriteModule(artifact, sdk.Module{
		Name:         "cli-redact-915",
		ResponseJSON: string(response),
	}); err != nil {
		t.Fatalf("WriteModule: %v", err)
	}
	var manifest plugin.Manifest
	manifest.APIVersion = "v2"
	manifest.Name = "cli-redact-915"
	manifest.Version = "1.0.0"
	manifest.Scope = plugin.ScopeAccount
	manifest.Source = plugin.SourceWASM
	manifest.Isolation = plugin.IsolationSandbox
	manifest.Capabilities = []plugin.Capability{plugin.CapabilityConfig}
	sess, err := harness.NewSession(context.Background(), harness.Options{
		Manifest:     manifest,
		ArtifactPath: artifact,
		ConfigSchema: []plugin.ConfigField{{Key: "api_token", Type: plugin.ConfigTypeSecret}},
		Config:       map[string]any{"api_token": secret},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer func() { _ = sess.Close() }()
	res, err := sess.ProcessEvent(context.Background(), sess.MockPlatform().Event(event.KindGroupMessage, "ping"))
	if err != nil {
		t.Fatalf("ProcessEvent: %v", err)
	}
	var stdout, stderr bytes.Buffer
	if code := outputDevResult(&stdout, &stderr, res, nil, true); code != 0 {
		t.Fatalf("outputDevResult exit=%d stderr=%s", code, stderr.String())
	}
	raw := stdout.String()
	if strings.Contains(raw, secret) {
		t.Fatalf("CLI JSON leaked secret: %s", raw)
	}
	encoded, err := jsonx.Marshal(secret)
	if err == nil && len(encoded) >= 2 {
		escaped := string(encoded[1 : len(encoded)-1])
		if escaped != secret && strings.Contains(raw, escaped) {
			t.Fatalf("CLI JSON leaked JSON-escaped secret: %s", raw)
		}
	}
	var decoded struct {
		harness.RunResult
		RunError string `json:"run_error"`
	}
	if err := jsonx.Unmarshal([]byte(raw), &decoded); err != nil {
		t.Fatalf("parse CLI JSON: %v\n%s", err, raw)
	}
	if len(decoded.Effects) != 1 {
		t.Fatalf("CLI effects = %+v", decoded.Effects)
	}
	eff := decoded.Effects[0]
	if !strings.Contains(eff.Message.MessageID, "[REDACTED]") ||
		len(eff.Message.Segments) != 1 ||
		!strings.Contains(eff.Message.Segments[0].UserID, "[REDACTED]") ||
		!strings.Contains(eff.Message.Segments[0].ReplyToID, "[REDACTED]") ||
		!strings.Contains(eff.Message.Segments[0].MediaID, "[REDACTED]") ||
		!strings.Contains(string(eff.Message.Segments[0].Extra["file_path"]), "[REDACTED]") ||
		len(eff.Message.Buttons) != 1 ||
		!strings.Contains(eff.Message.Buttons[0].Label, "[REDACTED]") ||
		!strings.Contains(eff.Message.Buttons[0].URL, "[REDACTED]") {
		t.Fatalf("CLI effect fields not redacted: %+v", eff)
	}
}
