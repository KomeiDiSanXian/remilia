package qq

// ws_intents_877_test.go 回归 #877：默认 WS intents 包含 INTERACTION(1<<26)，
// 缺少权限的 4014 关闭给出可操作错误。

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
	"github.com/gorilla/websocket"
)

// TestQQWSDefaultIntentsInteraction877 验证默认 Identify 携带 INTERACTION 位，
// 并可用默认配置接收 INTERACTION_CREATE 事件；显式 qq.intents 仍可去掉该位。
func TestQQWSDefaultIntentsInteraction877(t *testing.T) {
	if defaultIntents&interactionIntent == 0 {
		t.Fatalf("defaultIntents = %#x missing INTERACTION 1<<26", defaultIntents)
	}
	if privilegedIntents&interactionIntent != 0 {
		t.Fatalf("privilegedIntents should not include default INTERACTION bit: %#x", privilegedIntents)
	}

	t.Run("default-identify-has-interaction", func(t *testing.T) {
		gateway := newQQWS853Gateway(t, func(conn *websocket.Conn, _ int32) bool {
			return writeWSFrame(conn, map[string]any{
				"op": 0, "s": 1, "t": "READY",
				"d": map[string]any{"session_id": "sess-interaction-877"},
			})
		})
		a := newQQWS853Adapter(t, gateway.srv, nil)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := a.Connect(ctx); err != nil {
			t.Fatalf("Connect: %v", err)
		}
		defer func() { _ = a.Close(context.Background()) }()
		select {
		case auth := <-gateway.auths:
			if auth.Op != 2 || auth.D.Intents&interactionIntent == 0 {
				t.Fatalf("Identify auth = %+v, want op2 with INTERACTION bit", auth)
			}
			if auth.D.Intents != defaultIntents {
				t.Fatalf("Identify intents = %#x, want default %#x", auth.D.Intents, defaultIntents)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for Identify frame")
		}
	})

	t.Run("explicit-intents-can-omit-interaction", func(t *testing.T) {
		gateway := newQQWS853Gateway(t, func(conn *websocket.Conn, _ int32) bool {
			return writeWSFrame(conn, map[string]any{
				"op": 0, "s": 1, "t": "READY",
				"d": map[string]any{"session_id": "sess-explicit-877"},
			})
		})
		withoutInteraction := defaultIntents &^ interactionIntent
		a := newQQWS853Adapter(t, gateway.srv, func(cfg *Config) { cfg.Intents = withoutInteraction })
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := a.Connect(ctx); err != nil {
			t.Fatalf("Connect: %v", err)
		}
		defer func() { _ = a.Close(context.Background()) }()
		select {
		case auth := <-gateway.auths:
			if auth.Op != 2 || auth.D.Intents != withoutInteraction || auth.D.Intents&interactionIntent != 0 {
				t.Fatalf("Identify auth = %+v, want explicit intents without INTERACTION", auth)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for Identify frame")
		}
	})

	// 默认配置可解码 INTERACTION_CREATE（type=11）并保留按钮路由 token。
	t.Run("decode-interaction-with-default-config", func(t *testing.T) {
		a, err := New(Config{
			Account:   identity.AccountRef{Tenant: "t", Platform: "qq", Account: "1"},
			AppID:     "app",
			AppSecret: "secret",
			Mode:      "ws",
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		payload := `{"op":0,"id":"evt-int-877","t":"INTERACTION_CREATE","d":{` +
			`"id":"interaction-877","type":11,"group_openid":"g1","group_member_openid":"u1",` +
			`"data":{"type":11,"resolved":{"button_data":"/live_cb","button_id":"b1","message_id":"m1"}}}}`
		ev, err := a.Decode(transport.Delivery{
			Receipt: "r-int-877",
			Raw:     transport.RawEvent{Payload: []byte(payload)},
		})
		if err != nil {
			t.Fatalf("Decode: %v", err)
		}
		if ev.Kind != event.KindInteraction || ev.NativeID != "interaction-877" {
			t.Fatalf("event = %+v", ev)
		}
		if len(ev.Segments) == 0 || ev.Segments[0].Type != event.SegmentText || ev.Segments[0].Text != "/live_cb" {
			t.Fatalf("segments = %+v, want button token text", ev.Segments)
		}
	})

	t.Run("4014-actionable-error", func(t *testing.T) {
		err := &qqWSCloseError{op: "read", code: 4014, text: "invalid intents"}
		msg := err.Error()
		if !strings.Contains(msg, "4014") || !strings.Contains(msg, "qq.intents") || !strings.Contains(msg, "1<<26") {
			t.Fatalf("4014 error = %q, want actionable qq.intents/1<<26 guidance", msg)
		}
	})
}
