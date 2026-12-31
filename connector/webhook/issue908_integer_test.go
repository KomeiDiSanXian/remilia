package webhook

// #908 回归：webhook 集成链路（签名校验 → JSON 精确解码 → 映射模板 →
// DedupKey/Receipt）必须保留 64 位整数 ID。

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/KomeiDiSanXian/remilia/v2/connector"
)

func TestWebhookPreservesExactIntegerIDInMappingAndDedupKey908(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := baseConfig()
		cfg.Mapping = connector.Mapping{
			Kind:     "notice",
			ChatID:   `chat-{{ .id }}`,
			UserID:   `user-{{ .sender_id }}`,
			Text:     `{{ toJSON .payload }}`,
			NativeID: `{{ .id }}`,
		}
		src := newInMemoryTestSource(t, cfg)
		body := []byte(`{"kind":"notice","id":9007199254740993,"sender_id":9007199254740995,"ratio":1.5}`)
		req := signedRequest(context.Background(), body, testSecret, webhookNow(), "application/json")
		w, done, d := issueRequest(t, src, req)

		ev, err := connector.NewCodec(nil).Decode(d)
		if err != nil {
			t.Fatalf("Decode: %v", err)
		}
		if ev.NativeID != "9007199254740993" || ev.Chat.ID != "chat-9007199254740993" ||
			ev.Sender.ID != "user-9007199254740995" {
			t.Fatalf("event identity = %+v, want exact integer IDs", ev)
		}
		if len(ev.Segments) != 1 || !strings.Contains(ev.Segments[0].Text, `"id":9007199254740993`) ||
			!strings.Contains(ev.Segments[0].Text, `"ratio":1.5`) {
			t.Fatalf("segments = %+v, want exact JSON numbers", ev.Segments)
		}
		if strings.Contains(ev.Segments[0].Text, "9007199254740992") {
			t.Fatalf("segment text contains float64-rounded id: %s", ev.Segments[0].Text)
		}
		wantDedup := connector.MakeDedupKey(testAccount(), "ci", "chat-9007199254740993", "9007199254740993")
		if ev.DedupKey != wantDedup || string(d.Receipt) != wantDedup {
			t.Fatalf("DedupKey=%q receipt=%q, want %q", ev.DedupKey, d.Receipt, wantDedup)
		}
		if err := src.Ack(context.Background(), d.Receipt); err != nil {
			t.Fatalf("Ack: %v", err)
		}
		waitHandlerDone(t, done)
		if w.Code() != http.StatusOK {
			t.Fatalf("status = %d body=%q, want 200", w.Code(), w.BodyString())
		}
	})
}
