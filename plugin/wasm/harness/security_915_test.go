package harness_test

// 回归 #915：harness RunResult/CLI JSON 全字段脱敏，配置/产物轮换累积保留旧 secret。

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/plugin/wasm"
	"github.com/KomeiDiSanXian/remilia/v2/plugin/wasm/harness"
	"github.com/KomeiDiSanXian/remilia/v2/plugin/wasm/sdk"
)

func harnessSecretLeakCheck915(t *testing.T, label, text string, secrets ...string) {
	t.Helper()
	for _, secret := range secrets {
		if secret == "" {
			continue
		}
		if strings.Contains(text, secret) {
			t.Fatalf("%s leaked secret %q: %s", label, secret, text)
		}
		encoded, err := jsonx.Marshal(secret)
		if err != nil || len(encoded) < 2 {
			continue
		}
		escaped := string(encoded[1 : len(encoded)-1])
		if escaped != secret && strings.Contains(text, escaped) {
			t.Fatalf("%s leaked JSON-escaped secret %q: %s", label, escaped, text)
		}
	}
}

func TestHarnessRunResultRedactsSecrets915(t *testing.T) {
	const (
		secret     = "harness-secret-\"quoted\"-915"
		heuristic  = "harness-heuristic-secret-915"
		httpSecret = "harness-http-secret-915"
	)
	path := writeModule(t, sdk.Module{
		Name: "redact-915",
		HostCalls: []sdk.HostCall{
			sdk.ConfigCall(),
			sdk.StatePut("kv", "token", secret),
			sdk.AuditCall(fmt.Sprintf(`{"action":"probe","content":%q,"meta":{"token":%q}}`, heuristic, secret)),
			sdk.LogCall(1, "log "+secret),
		},
		Effects: []sdk.Effect{sdk.TextEffect("pong " + secret)},
	})
	schema := []plugin.ConfigField{
		{Key: "api_token", Type: plugin.ConfigTypeSecret},
		{Key: "service_token", Type: plugin.ConfigTypeString},
		{Key: "mode", Type: plugin.ConfigTypeString, Default: "safe"},
	}
	sess, err := harness.NewSession(context.Background(), harness.Options{
		Manifest:     manifestFor("redact-915", plugin.CapabilityConfig, plugin.CapabilityState, plugin.CapabilityAudit),
		ArtifactPath: path,
		ConfigSchema: schema,
		Config:       map[string]any{"api_token": secret, "service_token": heuristic},
		HTTPPolicy: wasm.HTTPPolicy{
			Secrets: map[string]string{"api_key": httpSecret},
		},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer func() { _ = sess.Close() }()

	res, err := sess.ProcessEvent(context.Background(), sess.MockPlatform().Event(event.KindGroupMessage, "ping"))
	if err != nil {
		t.Fatalf("ProcessEvent: %v", err)
	}
	rawResult, err := jsonx.Marshal(res)
	if err != nil {
		t.Fatalf("marshal result: %v", err)
	}
	harnessSecretLeakCheck915(t, "RunResult JSON", string(rawResult), secret, heuristic, httpSecret)
	for i, call := range res.HostCalls {
		harnessSecretLeakCheck915(t, fmt.Sprintf("HostCalls[%d]", i), call.Request+call.Response+call.Error, secret, heuristic, httpSecret)
	}
	configCall := findHostCall(res.HostCalls, wasm.HostConfig)
	if configCall == nil || !configCall.OK {
		t.Fatalf("config call = %+v", configCall)
	}
	if !strings.Contains(configCall.Response, `"api_token":"[REDACTED]"`) ||
		!strings.Contains(configCall.Response, `"service_token":"[REDACTED]"`) ||
		!strings.Contains(configCall.Response, `"mode":"safe"`) {
		t.Fatalf("config call response = %+v", configCall)
	}
	if len(res.State) != 1 || res.State[0].Key != "token" || res.State[0].Value != "[REDACTED]" {
		t.Fatalf("state snapshot = %+v, want redacted secret value", res.State)
	}
	if len(res.Effects) != 1 || len(res.Effects[0].Message.Segments) != 1 ||
		res.Effects[0].Message.Segments[0].Text != "pong [REDACTED]" {
		t.Fatalf("effects = %+v, want redacted effect text", res.Effects)
	}
	if len(res.Audits) != 1 {
		t.Fatalf("audits = %+v", res.Audits)
	}
	auditRaw, err := jsonx.Marshal(res.Audits[0])
	if err != nil {
		t.Fatalf("marshal audit: %v", err)
	}
	harnessSecretLeakCheck915(t, "audit", string(auditRaw), secret, heuristic, httpSecret)
}

func TestHarnessRunResultRedactsAllEffectStringFields915(t *testing.T) {
	const (
		secret     = "effect-secret-\"quoted\"-915"
		heuristic  = "effect-heuristic-secret-915"
		mediaToken = "9999999999999999999999999999999999999999999999999999999999999999"
	)
	response := map[string]any{
		"schema": 1,
		"effects": []any{
			map[string]any{
				"id":       "effect-" + secret,
				"group_id": "group-" + secret,
				"reply_to": "reply-" + secret,
				"target":   "target-" + secret,
				"action":   "send",
				"chat": map[string]any{
					"id":        "chat-" + secret,
					"parent_id": "parent-" + secret,
					"name":      "chatname-" + secret,
					"union_id":  "union-" + secret,
					"is_group":  true,
				},
				"message": map[string]any{
					"message_id":      "message-" + secret,
					"media_hash":      mediaToken,
					"markdown":        "markdown-" + secret,
					"suggest_prompts": []any{"prompt-" + secret},
					"segments": []any{
						map[string]any{
							"type":        "text",
							"text":        "text-" + secret,
							"url":         "https://example.test/segment/" + secret,
							"name":        "segname-" + secret,
							"reply_to_id": "segreply-" + secret,
							"user_id":     "seguser-" + secret,
							"face_id":     "segface-" + secret,
							"media_id":    "segmedia-" + secret,
							"media_hash":  mediaToken,
							"mime":        "text/" + secret,
							"extra": map[string]any{
								"file_path": "/tmp/" + secret,
								"nested":    map[string]any{"value": heuristic},
							},
						},
					},
					"forward": []any{
						map[string]any{
							"chat_id": "fchat-" + secret,
							"user_id": "fuser-" + secret,
							"name":    "fname-" + secret,
							"segments": []any{
								map[string]any{"type": "text", "text": "forward-" + secret},
							},
						},
					},
					"buttons": []any{
						map[string]any{
							"id":            "button-" + secret,
							"label":         "label-" + secret,
							"url":           "https://example.test/button/" + secret,
							"command":       "/cmd-" + secret,
							"style":         "link",
							"emoji":         "emoji-" + secret,
							"visited_label": "visited-" + secret,
							"group_id":      "bgroup-" + secret,
							"modal": map[string]any{
								"content":      "modal-" + secret,
								"confirm_text": "confirm-" + secret,
								"cancel_text":  "cancel-" + secret,
							},
							"permission": map[string]any{
								"type":     0,
								"user_ids": []any{"user-" + secret},
								"role_ids": []any{"role-" + secret},
							},
						},
					},
					"embeds": []any{
						map[string]any{
							"title":         "title-" + secret,
							"description":   "description-" + secret,
							"url":           "https://example.test/embed/" + secret,
							"image_url":     "https://example.test/image/" + secret,
							"thumbnail_url": "https://example.test/thumb/" + secret,
							"footer_text":   "footer-" + secret,
							"fields": []any{
								map[string]any{"name": "fieldname-" + secret, "value": "fieldvalue-" + secret},
							},
						},
					},
					"markdown_template": map[string]any{
						"id": "template-" + secret,
						"params": []any{
							map[string]any{"key": "paramkey-" + secret, "values": []any{"paramvalue-" + secret}},
						},
					},
					"ark": map[string]any{
						"template_id": 23,
						"fields": []any{
							map[string]any{
								"key":   "arkkey-" + secret,
								"value": "arkvalue-" + secret,
								"objects": []any{
									map[string]any{
										"fields": []any{
											map[string]any{"key": "nestedkey-" + secret, "value": "nestedvalue-" + secret},
										},
									},
								},
							},
						},
					},
					"stream": map[string]any{"id": "stream-" + secret, "seq": 0, "final": true},
					"card": map[string]any{
						"title":       "cardtitle-" + secret,
						"description": "carddesc-" + secret,
						"url":         "https://example.test/card/" + secret,
						"image_url":   "https://example.test/cardimage/" + secret,
					},
				},
			},
		},
	}
	responseJSON, err := jsonx.Marshal(response)
	if err != nil {
		t.Fatalf("marshal response: %v", err)
	}
	path := writeModule(t, sdk.Module{
		Name:         "effect-redact-915",
		ResponseJSON: string(responseJSON),
	})
	sess, err := harness.NewSession(context.Background(), harness.Options{
		Manifest:     manifestFor("effect-redact-915", plugin.CapabilityConfig),
		ArtifactPath: path,
		ConfigSchema: []plugin.ConfigField{
			{Key: "api_token", Type: plugin.ConfigTypeSecret},
			{Key: "media_token", Type: plugin.ConfigTypeSecret},
			{Key: "service_token", Type: plugin.ConfigTypeString},
		},
		Config: map[string]any{
			"api_token":     secret,
			"media_token":   mediaToken,
			"service_token": heuristic,
		},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer func() { _ = sess.Close() }()
	res, err := sess.ProcessProactive(context.Background(), sess.MockPlatform().Event(event.KindGroupMessage, "ping"))
	if err != nil {
		t.Fatalf("ProcessProactive: %v", err)
	}
	raw, err := jsonx.Marshal(res)
	if err != nil {
		t.Fatalf("marshal result: %v", err)
	}
	harnessSecretLeakCheck915(t, "RunResult JSON", string(raw), secret, heuristic, mediaToken)
	if len(res.Effects) != 1 {
		t.Fatalf("effects = %d, want 1", len(res.Effects))
	}
	eff := res.Effects[0]
	if !strings.Contains(eff.ID, "[REDACTED]") || !strings.Contains(eff.GroupID, "[REDACTED]") ||
		!strings.Contains(eff.ReplyTo, "[REDACTED]") || !strings.Contains(eff.Target, "[REDACTED]") ||
		!strings.Contains(eff.Chat.ID, "[REDACTED]") || !strings.Contains(eff.Chat.Name, "[REDACTED]") ||
		!strings.Contains(eff.ShardKey, "[REDACTED]") {
		t.Fatalf("effect identity/chat fields not redacted: %+v", eff)
	}
	if eff.Message.MessageID != "message-[REDACTED]" || eff.Message.MediaHash != "[REDACTED]" ||
		eff.Message.Markdown != "markdown-[REDACTED]" {
		t.Fatalf("message scalar fields not redacted: %+v", eff.Message)
	}
	if len(eff.Message.Segments) != 1 {
		t.Fatalf("segments = %+v", eff.Message.Segments)
	}
	seg := eff.Message.Segments[0]
	if seg.UserID != "seguser-[REDACTED]" || seg.ReplyToID != "segreply-[REDACTED]" ||
		seg.MediaID != "segmedia-[REDACTED]" || seg.MediaHash != "[REDACTED]" ||
		seg.Extra == nil || !strings.Contains(string(seg.Extra["file_path"]), "[REDACTED]") ||
		strings.Contains(string(seg.Extra["nested"]), heuristic) {
		t.Fatalf("segment fields/extra not redacted: %+v", seg)
	}
	if len(eff.Message.Buttons) != 1 || eff.Message.Buttons[0].Label != "label-[REDACTED]" ||
		!strings.Contains(eff.Message.Buttons[0].URL, "[REDACTED]") ||
		eff.Message.Buttons[0].Modal == nil || !strings.Contains(eff.Message.Buttons[0].Modal.Content, "[REDACTED]") ||
		eff.Message.Buttons[0].Permission == nil || !strings.Contains(eff.Message.Buttons[0].Permission.UserIDs[0], "[REDACTED]") {
		t.Fatalf("button fields not redacted: %+v", eff.Message.Buttons)
	}
	if len(eff.Message.Embeds) != 1 || !strings.Contains(eff.Message.Embeds[0].Title, "[REDACTED]") ||
		len(eff.Message.Embeds[0].Fields) != 1 || !strings.Contains(eff.Message.Embeds[0].Fields[0].Value, "[REDACTED]") {
		t.Fatalf("embed fields not redacted: %+v", eff.Message.Embeds)
	}
	if eff.Message.Card == nil || !strings.Contains(eff.Message.Card.Title, "[REDACTED]") ||
		eff.Message.MarkdownTemplate == nil || !strings.Contains(eff.Message.MarkdownTemplate.ID, "[REDACTED]") ||
		len(eff.Message.MarkdownTemplate.Params) != 1 || !strings.Contains(eff.Message.MarkdownTemplate.Params[0].Key, "[REDACTED]") ||
		eff.Message.ARK == nil || !strings.Contains(eff.Message.ARK.Fields[0].Value, "[REDACTED]") ||
		eff.Message.Stream == nil || !strings.Contains(eff.Message.Stream.ID, "[REDACTED]") {
		t.Fatalf("card/template/ark/stream fields not redacted: %+v", eff.Message)
	}
	if len(eff.Message.Forward) != 1 || !strings.Contains(eff.Message.Forward[0].Name, "[REDACTED]") ||
		!strings.Contains(eff.Message.Forward[0].Segments[0].Text, "[REDACTED]") ||
		len(eff.Message.SuggestPrompts) != 1 || !strings.Contains(eff.Message.SuggestPrompts[0], "[REDACTED]") {
		t.Fatalf("forward/suggest fields not redacted: %+v", eff.Message)
	}
}

func TestHarnessSecretRotationAccumulatesRedactionAcrossReloads915(t *testing.T) {
	const (
		oldSecret   = "old-secret-\"v1\"-915"
		newSecret   = "new-secret-\"v2\"-915"
		thirdSecret = "third-secret-\"v3\"-915"
	)
	schema := []plugin.ConfigField{
		{Key: "api_token", Type: plugin.ConfigTypeSecret},
		{Key: "mode", Type: plugin.ConfigTypeString, Default: "safe"},
	}
	firstArtifact := writeModule(t, sdk.Module{
		Name: "rotate-915",
		HostCalls: []sdk.HostCall{
			sdk.ConfigCall(),
			sdk.StatePut("kv", "written", newSecret),
			sdk.AuditCall(fmt.Sprintf(`{"action":"rotate","content":%q,"meta":{"v":%q}}`, newSecret, oldSecret)),
		},
		Effects: []sdk.Effect{sdk.TextEffect("pong " + newSecret)},
	})
	manifest := manifestFor("rotate-915",
		plugin.CapabilityConfig, plugin.CapabilityState, plugin.CapabilityAudit)
	sess, err := harness.NewSession(context.Background(), harness.Options{
		Manifest:     manifest,
		ArtifactPath: firstArtifact,
		ConfigSchema: schema,
		Config:       map[string]any{"api_token": oldSecret},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer func() { _ = sess.Close() }()
	if err := sess.SeedState(context.Background(), []harness.StateEntry{
		{Namespace: "kv", Key: "persisted", Value: oldSecret},
	}); err != nil {
		t.Fatalf("SeedState: %v", err)
	}
	process := func(checkSecrets ...string) harness.RunResult {
		t.Helper()
		res, err := sess.ProcessEvent(context.Background(), sess.MockPlatform().Event(event.KindGroupMessage, "ping"))
		if err != nil {
			t.Fatalf("ProcessEvent: %v", err)
		}
		raw, err := jsonx.Marshal(res)
		if err != nil {
			t.Fatalf("marshal result: %v", err)
		}
		harnessSecretLeakCheck915(t, "run result", string(raw), checkSecrets...)
		return res
	}
	stateValue := func(res harness.RunResult, key string) string {
		t.Helper()
		for _, entry := range res.State {
			if entry.Namespace == "kv" && entry.Key == key {
				return entry.Value
			}
		}
		t.Fatalf("state entry kv/%s missing in %+v", key, res.State)
		return ""
	}

	// 初始配置只配置 oldSecret；保留状态中的 oldSecret 必须脱敏。
	initial := process(oldSecret)
	if got := stateValue(initial, "persisted"); got != "[REDACTED]" {
		t.Fatalf("initial persisted state = %q, want redacted", got)
	}

	// 轮换到 newSecret：旧 secret 保留状态与新 secret 新效果/新状态均不得泄露。
	if err := sess.ReloadConfig(context.Background(), map[string]any{"api_token": newSecret, "mode": "fast"}); err != nil {
		t.Fatalf("ReloadConfig: %v", err)
	}
	rotated := process(oldSecret, newSecret)
	if got := stateValue(rotated, "persisted"); got != "[REDACTED]" {
		t.Fatalf("post-rotation persisted old secret = %q, want redacted", got)
	}
	if got := stateValue(rotated, "written"); got != "[REDACTED]" {
		t.Fatalf("post-rotation new secret state = %q, want redacted", got)
	}
	if len(rotated.Effects) != 1 || rotated.Effects[0].Message.Segments[0].Text != "pong [REDACTED]" {
		t.Fatalf("post-rotation effects = %+v, want redacted new secret text", rotated.Effects)
	}
	configCall := findHostCall(rotated.HostCalls, wasm.HostConfig)
	if configCall == nil || !configCall.OK || !strings.Contains(configCall.Response, `"api_token":"[REDACTED]"`) {
		t.Fatalf("post-rotation config call = %+v, want redacted api_token", configCall)
	}
	if len(rotated.Audits) != 1 {
		t.Fatalf("post-rotation audits = %+v", rotated.Audits)
	}

	// 失败 reload 保留当前配置、旧/新 secret 的累积脱敏与保留状态。
	if err := sess.ReloadConfig(context.Background(), map[string]any{"api_token": newSecret, "mode": "bad", "extra": true}); err == nil {
		t.Fatal("ReloadConfig accepted invalid config")
	}
	failedReload := process(oldSecret, newSecret)
	if got := stateValue(failedReload, "persisted"); got != "[REDACTED]" {
		t.Fatalf("post-failed-reload persisted old secret = %q, want redacted", got)
	}
	if got := stateValue(failedReload, "written"); got != "[REDACTED]" {
		t.Fatalf("post-failed-reload new secret state = %q, want redacted", got)
	}

	// ReloadArtifact 轮换到 thirdSecret：旧、新、第三个 secret 均须持续脱敏。
	secondArtifact := writeModule(t, sdk.Module{
		Name: "rotate-915",
		HostCalls: []sdk.HostCall{
			sdk.ConfigCall(),
			sdk.StatePut("kv", "written2", thirdSecret),
		},
		Effects: []sdk.Effect{sdk.TextEffect("artifact " + thirdSecret)},
	})
	if err := sess.ReloadArtifact(context.Background(), secondArtifact, manifest, map[string]any{
		"api_token": thirdSecret,
		"mode":      "artifact",
	}); err != nil {
		t.Fatalf("ReloadArtifact: %v", err)
	}
	artifactRotated := process(oldSecret, newSecret, thirdSecret)
	if got := stateValue(artifactRotated, "persisted"); got != "[REDACTED]" {
		t.Fatalf("post-artifact persisted old secret = %q, want redacted", got)
	}
	if got := stateValue(artifactRotated, "written"); got != "[REDACTED]" {
		t.Fatalf("post-artifact retained new secret = %q, want redacted", got)
	}
	if got := stateValue(artifactRotated, "written2"); got != "[REDACTED]" {
		t.Fatalf("post-artifact third secret = %q, want redacted", got)
	}
	if len(artifactRotated.Effects) != 1 || artifactRotated.Effects[0].Message.Segments[0].Text != "artifact [REDACTED]" {
		t.Fatalf("post-artifact effects = %+v, want redacted third secret text", artifactRotated.Effects)
	}
	configCall = findHostCall(artifactRotated.HostCalls, wasm.HostConfig)
	if configCall == nil || !configCall.OK || !strings.Contains(configCall.Response, `"api_token":"[REDACTED]"`) {
		t.Fatalf("post-artifact config call = %+v, want redacted api_token", configCall)
	}
}
