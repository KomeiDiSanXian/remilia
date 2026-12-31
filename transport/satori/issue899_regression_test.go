package satori

// #899 回归：message.create 协议返回 Message[]、无频道 guild 事件会话身份、
// 零/缺失 SN 的 WS/webhook 唯一 ID 与 SHA-256 receipt 一致性。

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func newSatoriIssue899Adapter(t *testing.T, serverURL string) *Adapter {
	t.Helper()
	a, err := New(Config{
		Account:   identity.AccountRef{Tenant: "t", Platform: "satori", Account: "1"},
		ServerURL: serverURL,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = a.Close(context.Background()) })
	return a
}

func newSatoriIssue899WebhookAdapter(t *testing.T) *Adapter {
	t.Helper()
	a, err := New(Config{
		Account:    identity.AccountRef{Tenant: "t", Platform: "satori", Account: "1"},
		ServerURL:  "http://127.0.0.1:1",
		Token:      "tok",
		Mode:       "webhook",
		ListenAddr: "127.0.0.1:0",
	})
	if err != nil {
		t.Fatalf("New webhook: %v", err)
	}
	t.Cleanup(func() { _ = a.Close(context.Background()) })
	return a
}

func satoriIssue899Hash(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return "satori:hash:" + hex.EncodeToString(sum[:])
}

func decodeSatoriIssue899(t *testing.T, a *Adapter, receipt, payload string) event.Event {
	t.Helper()
	ev, err := a.Decode(transport.Delivery{
		Receipt: transport.Receipt(receipt),
		Raw:     transport.RawEvent{Payload: []byte(payload)},
	})
	if err != nil {
		t.Fatalf("Decode: %v (payload=%s)", err, payload)
	}
	return ev
}

func TestSatoriSendResultShapes899(t *testing.T) {
	sendEffect := effect.Effect{
		Action:  effect.ActionSend,
		Chat:    event.Chat{ID: "c1"},
		Message: effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: "hi"}}},
	}
	editEffect := effect.Effect{
		Action:  effect.ActionEdit,
		Chat:    event.Chat{ID: "c1"},
		Message: effect.Message{MessageID: "m1", Segments: []event.Segment{{Type: event.SegmentText, Text: "edit"}}},
	}
	deleteEffect := effect.Effect{
		Action:  effect.ActionDelete,
		Chat:    event.Chat{ID: "c1"},
		Message: effect.Message{MessageID: "m1"},
	}
	reactEffect := effect.Effect{
		Action:  effect.ActionReact,
		Chat:    event.Chat{ID: "c1"},
		Message: effect.Message{MessageID: "m1", Segments: []event.Segment{{Type: event.SegmentText, Text: "👍"}}},
	}
	unreactEffect := effect.Effect{
		Action:  effect.ActionReact,
		Chat:    event.Chat{ID: "c1"},
		Message: effect.Message{MessageID: "m1", ReactionRemove: true, Segments: []event.Segment{{Type: event.SegmentText, Text: "👍"}}},
	}

	cases := []struct {
		name        string
		effect      effect.Effect
		method      string
		status      int
		body        string
		wantReceipt transport.Receipt
		wantErr     bool
	}{
		{
			name: "message-create-single-message-array", effect: sendEffect, method: "message.create", status: http.StatusOK,
			body: `[{"id":"m2","content":"x"}]`, wantReceipt: "m2",
		},
		{
			name: "message-create-multiple-messages", effect: sendEffect, method: "message.create", status: http.StatusOK,
			body: `[{"id":"m1","content":"a"},{"id":"m2","content":"b"}]`, wantReceipt: "m1",
		},
		{
			name: "message-create-empty-array", effect: sendEffect, method: "message.create", status: http.StatusOK,
			body: `[]`, wantReceipt: "satori:ok",
		},
		{
			name: "message-create-null", effect: sendEffect, method: "message.create", status: http.StatusOK,
			body: `null`, wantReceipt: "satori:ok",
		},
		{
			name: "message-create-empty-body", effect: sendEffect, method: "message.create", status: http.StatusOK,
			body: ``, wantReceipt: "satori:ok",
		},
		{
			name: "message-create-whitespace-body", effect: sendEffect, method: "message.create", status: http.StatusOK,
			body: " \n\t", wantReceipt: "satori:ok",
		},
		{
			name: "message-create-empty-message-ids", effect: sendEffect, method: "message.create", status: http.StatusOK,
			body: `[{"id":""},{}]`, wantReceipt: "satori:ok",
		},
		{
			name: "message-create-rejects-object-shape", effect: sendEffect, method: "message.create", status: http.StatusOK,
			body: `{"id":"m2"}`, wantErr: true,
		},
		{
			name: "message-create-malformed-json", effect: sendEffect, method: "message.create", status: http.StatusOK,
			body: `[`, wantErr: true,
		},
		{
			name: "message-create-http-error", effect: sendEffect, method: "message.create", status: http.StatusInternalServerError,
			body: `boom`, wantErr: true,
		},
		{
			name: "message-update-empty-body", effect: editEffect, method: "message.update", status: http.StatusOK,
			body: ``, wantReceipt: "satori:ok",
		},
		{
			name: "message-update-null", effect: editEffect, method: "message.update", status: http.StatusOK,
			body: `null`, wantReceipt: "satori:ok",
		},
		{
			name: "message-update-object", effect: editEffect, method: "message.update", status: http.StatusOK,
			body: `{}`, wantReceipt: "satori:ok",
		},
		{
			name: "message-delete-empty-body", effect: deleteEffect, method: "message.delete", status: http.StatusOK,
			body: ``, wantReceipt: "satori:ok",
		},
		{
			name: "message-delete-null", effect: deleteEffect, method: "message.delete", status: http.StatusOK,
			body: `null`, wantReceipt: "satori:ok",
		},
		{
			name: "message-delete-object", effect: deleteEffect, method: "message.delete", status: http.StatusOK,
			body: `{}`, wantReceipt: "satori:ok",
		},
		{
			name: "reaction-create-empty-body", effect: reactEffect, method: "reaction.create", status: http.StatusOK,
			body: ``, wantReceipt: "satori:ok",
		},
		{
			name: "reaction-create-null", effect: reactEffect, method: "reaction.create", status: http.StatusOK,
			body: `null`, wantReceipt: "satori:ok",
		},
		{
			name: "reaction-create-object", effect: reactEffect, method: "reaction.create", status: http.StatusOK,
			body: `{}`, wantReceipt: "satori:ok",
		},
		{
			name: "reaction-delete-empty-body", effect: unreactEffect, method: "reaction.delete", status: http.StatusOK,
			body: ``, wantReceipt: "satori:ok",
		},
		{
			name: "reaction-delete-null", effect: unreactEffect, method: "reaction.delete", status: http.StatusOK,
			body: `null`, wantReceipt: "satori:ok",
		},
		{
			name: "reaction-delete-object", effect: unreactEffect, method: "reaction.delete", status: http.StatusOK,
			body: `{}`, wantReceipt: "satori:ok",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotPath := make(chan string, 1)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotPath <- r.URL.Path
				if tc.status != http.StatusOK {
					w.WriteHeader(tc.status)
				}
				_, _ = w.Write([]byte(tc.body))
			}))
			t.Cleanup(srv.Close)
			a := newSatoriIssue899Adapter(t, srv.URL)
			cmd, err := a.Encode(tc.effect)
			if err != nil {
				t.Fatalf("Encode: %v", err)
			}
			receipt, err := a.Send(context.Background(), cmd)
			if got := <-gotPath; got != "/v1/"+tc.method {
				t.Fatalf("request path = %q, want /v1/%s", got, tc.method)
			}
			if tc.wantErr {
				if err == nil {
					t.Fatalf("Send error = nil, want error (receipt=%q body=%q)", receipt, tc.body)
				}
				if receipt != "" {
					t.Fatalf("Send receipt = %q on error, want empty", receipt)
				}
				return
			}
			if err != nil {
				t.Fatalf("Send: %v (body=%q)", err, tc.body)
			}
			if receipt != tc.wantReceipt {
				t.Fatalf("Send receipt = %q, want %q (body=%q)", receipt, tc.wantReceipt, tc.body)
			}
		})
	}
}

func TestSatoriSendConcurrentDecodeIndependent899(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "read failed", http.StatusBadRequest)
			return
		}
		var params struct {
			Content string `json:"content"`
		}
		if r.URL.Path != "/v1/message.create" || jsonx.Unmarshal(raw, &params) != nil {
			http.Error(w, fmt.Sprintf("bad call path=%q raw=%q", r.URL.Path, raw), http.StatusBadRequest)
			return
		}
		response, err := jsonx.Marshal([]map[string]string{{"id": "r-" + params.Content, "content": "x"}})
		if err != nil {
			http.Error(w, "marshal failed", http.StatusInternalServerError)
			return
		}
		_, _ = w.Write(response)
	}))
	t.Cleanup(srv.Close)
	a := newSatoriIssue899Adapter(t, srv.URL)

	const workers = 12
	results := make(chan struct {
		index   int
		receipt transport.Receipt
		err     error
	}, workers)
	var wg sync.WaitGroup
	for i := range workers {
		cmd, err := a.Encode(effect.Effect{
			Action:  effect.ActionSend,
			Chat:    event.Chat{ID: "c1"},
			Message: effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: fmt.Sprintf("w%d", i)}}},
		})
		if err != nil {
			t.Fatalf("Encode worker %d: %v", i, err)
		}
		wg.Add(1)
		go func(i int, cmd transport.RawCommand) {
			defer wg.Done()
			receipt, err := a.Send(context.Background(), cmd)
			results <- struct {
				index   int
				receipt transport.Receipt
				err     error
			}{index: i, receipt: receipt, err: err}
		}(i, cmd)
	}
	wg.Wait()
	close(results)
	for result := range results {
		want := transport.Receipt(fmt.Sprintf("r-w%d", result.index))
		if result.err != nil || result.receipt != want {
			t.Fatalf("worker %d Send = %q %v, want %q", result.index, result.receipt, result.err, want)
		}
	}
}

func TestSatoriDecodeGuildScopedEventsUniqueChat899(t *testing.T) {
	a := newSatoriIssue899Adapter(t, "http://127.0.0.1:1")
	cases := []struct {
		name       string
		receipt    string
		payload    string
		wantKind   event.Kind
		wantChat   string
		wantParent string
		wantGroup  bool
		wantDM     bool
		wantName   string
		wantSender string
	}{
		{
			name: "guild-member-added-guild-one", receipt: "satori:101",
			payload:  `{"sn":101,"type":"guild-member-added","timestamp":1700000000,"guild":{"id":"g1","name":"Guild One"},"member":{"user":{"id":"u1","name":"alice"}}}`,
			wantKind: event.KindMemberJoin, wantChat: "g1", wantParent: "g1", wantGroup: true, wantName: "Guild One", wantSender: "u1",
		},
		{
			name: "guild-member-updated-guild-one", receipt: "satori:102",
			payload:  `{"sn":102,"type":"guild-member-updated","timestamp":1700000000,"guild":{"id":"g1","name":"Guild One"},"member":{"user":{"id":"u2","name":"bob"}}}`,
			wantKind: event.KindMemberUpdate, wantChat: "g1", wantParent: "g1", wantGroup: true, wantName: "Guild One", wantSender: "u2",
		},
		{
			name: "guild-member-removed-guild-two", receipt: "satori:103",
			payload:  `{"sn":103,"type":"guild-member-removed","timestamp":1700000000,"guild":{"id":"g2","name":"Guild Two"},"member":{"user":{"id":"u3","name":"carol"}}}`,
			wantKind: event.KindMemberLeave, wantChat: "g2", wantParent: "g2", wantGroup: true, wantName: "Guild Two", wantSender: "u3",
		},
		{
			name: "guild-added", receipt: "satori:104",
			payload:  `{"sn":104,"type":"guild-added","timestamp":1700000000,"guild":{"id":"g1","name":"Guild One"}}`,
			wantKind: event.KindBotAdded, wantChat: "g1", wantParent: "g1", wantGroup: true, wantName: "Guild One",
		},
		{
			name: "guild-removed", receipt: "satori:105",
			payload:  `{"sn":105,"type":"guild-removed","timestamp":1700000000,"guild":{"id":"g2","name":"Guild Two"}}`,
			wantKind: event.KindBotRemoved, wantChat: "g2", wantParent: "g2", wantGroup: true, wantName: "Guild Two",
		},
		{
			name: "guild-updated", receipt: "satori:106",
			payload:  `{"sn":106,"type":"guild-updated","timestamp":1700000000,"guild":{"id":"g1","name":"Guild One"}}`,
			wantKind: event.KindGuildChange, wantChat: "g1", wantParent: "g1", wantGroup: true, wantName: "Guild One",
		},
		{
			name: "guild-with-unknown-fields", receipt: "satori:107",
			payload:  `{"sn":107,"type":"guild-member-added","timestamp":1700000000,"guild":{"id":"g4","name":"Guild Four","icon":"https://example.com/i.png","roles":[{"id":"r1"}]},"member":{"user":{"id":"u4"}}}`,
			wantKind: event.KindMemberJoin, wantChat: "g4", wantParent: "g4", wantGroup: true, wantName: "Guild Four", wantSender: "u4",
		},
		{
			name: "channel-with-guild-keeps-channel-id", receipt: "satori:108",
			payload:  `{"sn":108,"type":"channel-updated","timestamp":1700000000,"channel":{"id":"c1","type":0,"name":"general"},"guild":{"id":"g1","name":"Guild One"}}`,
			wantKind: event.KindChannelChange, wantChat: "c1", wantParent: "g1", wantGroup: true, wantName: "general",
		},
		{
			name: "direct-channel-without-guild", receipt: "satori:109",
			payload:  `{"sn":109,"type":"channel-updated","timestamp":1700000000,"channel":{"id":"c2","type":1,"name":"dm"}}`,
			wantKind: event.KindChannelChange, wantChat: "c2", wantGroup: false, wantDM: true, wantName: "dm",
		},
		{
			name: "message-guild-without-channel", receipt: "satori:110",
			payload:  `{"sn":110,"type":"message-created","timestamp":1700000000,"message":{"id":"m1","content":"hi","guild":{"id":"g3","name":"Guild Three"},"user":{"id":"u5","name":"dave"}}}`,
			wantKind: event.KindGroupMessage, wantChat: "g3", wantParent: "g3", wantGroup: true, wantName: "Guild Three", wantSender: "u5",
		},
		{
			name: "unknown-event-without-guild-keeps-fallback", receipt: "satori:111",
			payload:  `{"sn":111,"type":"custom-notice","timestamp":1700000000}`,
			wantKind: event.KindNotice, wantChat: "satori/custom-notice",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ev := decodeSatoriIssue899(t, a, tc.receipt, tc.payload)
			if ev.Kind != tc.wantKind || ev.Chat.ID != tc.wantChat || ev.Chat.ParentID != tc.wantParent ||
				ev.Chat.IsGroup != tc.wantGroup || ev.Chat.IsDM != tc.wantDM || ev.Chat.Name != tc.wantName ||
				ev.Sender.ID != tc.wantSender {
				t.Fatalf("event = kind:%s chat:%+v sender:%q, want kind:%s chat:%+v sender:%q",
					ev.Kind, ev.Chat, ev.Sender.ID, tc.wantKind, event.Chat{
						ID: tc.wantChat, ParentID: tc.wantParent, Name: tc.wantName, IsGroup: tc.wantGroup, IsDM: tc.wantDM,
					}, tc.wantSender)
			}
		})
	}

	g1 := decodeSatoriIssue899(t, a, "satori:201", `{"sn":201,"type":"guild-member-added","guild":{"id":"g1"},"member":{"user":{"id":"u1"}}}`)
	g2 := decodeSatoriIssue899(t, a, "satori:202", `{"sn":202,"type":"guild-member-added","guild":{"id":"g2"},"member":{"user":{"id":"u1"}}}`)
	if g1.Chat.ID == g2.Chat.ID {
		t.Fatalf("distinct guilds collided on Chat.ID %q", g1.Chat.ID)
	}
}

func deliverSatoriWebhook899(t *testing.T, a *Adapter, body string) (int, transport.Delivery, bool) {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/satori/webhook", strings.NewReader(body))
	req.Header.Set("Satori-Opcode", "0")
	req.Header.Set("Authorization", "Bearer tok")
	a.handleWebhook(rec, req)
	select {
	case d := <-a.events:
		return rec.Code, d, true
	default:
		return rec.Code, transport.Delivery{}, false
	}
}

func TestSatoriWebhookNoSNReceiptsAndMalformedSN899(t *testing.T) {
	a := newSatoriIssue899WebhookAdapter(t)
	missingSN := `{"type":"message-created","timestamp":1700000000,"message":{"id":"m-a","content":"alpha","channel":{"id":"c1","type":0},"user":{"id":"u1","name":"alice"}}}`
	zeroSN := `{"sn":0,"type":"message-created","timestamp":1700000000,"message":{"id":"m-b","content":"beta","channel":{"id":"c1","type":0},"user":{"id":"u1","name":"alice"}}}`
	negativeSN := `{"sn":-7,"type":"message-created","timestamp":1700000000,"message":{"id":"m-c","content":"gamma","channel":{"id":"c1","type":0},"user":{"id":"u1","name":"alice"}}}`
	anotherMissingSN := `{"type":"message-created","timestamp":1700000000,"message":{"id":"m-d","content":"delta","channel":{"id":"c1","type":0},"user":{"id":"u1","name":"alice"}}}`
	snEvent := `{"sn":12,"type":"message-created","timestamp":1700000000,"message":{"id":"m-12","content":"sn","channel":{"id":"c1","type":0},"user":{"id":"u1","name":"alice"}}}`

	seenReceipts := make(map[string]string)
	for _, tc := range []struct {
		name    string
		payload string
	}{
		{"missing-sn", missingSN},
		{"zero-sn", zeroSN},
		{"negative-sn", negativeSN},
		{"another-missing-sn", anotherMissingSN},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, delivery, ok := deliverSatoriWebhook899(t, a, tc.payload)
			if code != http.StatusOK || !ok {
				t.Fatalf("webhook status=%d delivered=%v, want 200 delivered", code, ok)
			}
			wantReceipt := satoriIssue899Hash(tc.payload)
			if string(delivery.Receipt) != wantReceipt {
				t.Fatalf("receipt = %q, want SHA-256 %q", delivery.Receipt, wantReceipt)
			}
			decoded, err := hex.DecodeString(strings.TrimPrefix(wantReceipt, "satori:hash:"))
			if err != nil || len(decoded) != sha256.Size || len(strings.TrimPrefix(wantReceipt, "satori:hash:")) != sha256.Size*2 {
				t.Fatalf("receipt hash = %q, want %d-byte hex SHA-256", wantReceipt, sha256.Size)
			}
			if delivery.Cursor != nil {
				t.Fatalf("no-SN cursor = %q, want nil", *delivery.Cursor)
			}
			if prev, exists := seenReceipts[string(delivery.Receipt)]; exists {
				t.Fatalf("distinct payloads %s and %s share receipt %q", prev, tc.name, delivery.Receipt)
			}
			seenReceipts[string(delivery.Receipt)] = tc.name

			ev, err := a.Decode(delivery)
			if err != nil {
				t.Fatalf("Decode: %v", err)
			}
			if ev.ID != string(delivery.Receipt) || ev.DedupKey != string(delivery.Receipt) {
				t.Fatalf("event ID/DedupKey = %q/%q, want receipt %q", ev.ID, ev.DedupKey, delivery.Receipt)
			}
			if err := ev.Validate(); err != nil {
				t.Fatalf("event Validate: %v", err)
			}
		})
	}

	t.Run("repeated-no-sn-payload-stable", func(t *testing.T) {
		code1, first, ok1 := deliverSatoriWebhook899(t, a, missingSN)
		code2, second, ok2 := deliverSatoriWebhook899(t, a, missingSN)
		if code1 != http.StatusOK || code2 != http.StatusOK || !ok1 || !ok2 {
			t.Fatalf("repeat webhook statuses = %d/%d delivered=%v/%v", code1, code2, ok1, ok2)
		}
		if first.Receipt != second.Receipt || string(first.Receipt) != satoriIssue899Hash(missingSN) {
			t.Fatalf("repeat receipts = %q / %q, want stable %q", first.Receipt, second.Receipt, satoriIssue899Hash(missingSN))
		}
		ev1, err := a.Decode(first)
		if err != nil {
			t.Fatalf("Decode first: %v", err)
		}
		ev2, err := a.Decode(second)
		if err != nil {
			t.Fatalf("Decode second: %v", err)
		}
		if ev1.ID != ev2.ID || ev1.DedupKey != ev2.DedupKey {
			t.Fatalf("repeat event identities differ: %q/%q vs %q/%q", ev1.ID, ev1.DedupKey, ev2.ID, ev2.DedupKey)
		}
	})

	t.Run("sn-receipt-unchanged", func(t *testing.T) {
		code, delivery, ok := deliverSatoriWebhook899(t, a, snEvent)
		if code != http.StatusOK || !ok {
			t.Fatalf("SN webhook status=%d delivered=%v", code, ok)
		}
		if delivery.Receipt != "satori:12" || delivery.Cursor == nil || *delivery.Cursor != "satori:12" {
			t.Fatalf("SN delivery = receipt:%q cursor:%v, want satori:12", delivery.Receipt, delivery.Cursor)
		}
		ev, err := a.Decode(delivery)
		if err != nil {
			t.Fatalf("Decode SN: %v", err)
		}
		if ev.ID != "satori:12" || ev.DedupKey != "satori:12" {
			t.Fatalf("SN event ID/DedupKey = %q/%q, want satori:12", ev.ID, ev.DedupKey)
		}
	})

	t.Run("malformed-sn-rejected-without-delivery", func(t *testing.T) {
		malformed := `{"sn":"bad","type":"message-created","timestamp":1700000000,"message":{"id":"m-bad","content":"x","channel":{"id":"c1","type":0},"user":{"id":"u1"}}}`
		code, _, ok := deliverSatoriWebhook899(t, a, malformed)
		if code != http.StatusBadRequest || ok {
			t.Fatalf("malformed SN webhook status=%d delivered=%v, want 400 and no delivery", code, ok)
		}
		if len(a.events) != 0 {
			t.Fatalf("malformed SN enqueued %d event(s)", len(a.events))
		}
		if _, err := a.Decode(transport.Delivery{
			Receipt: "satori:malformed",
			Raw:     transport.RawEvent{Payload: []byte(malformed)},
		}); err == nil {
			t.Fatal("Decode accepted malformed SN")
		}
	})

	t.Run("direct-decode-fallback-receipt", func(t *testing.T) {
		ev, err := a.Decode(transport.Delivery{Raw: transport.RawEvent{Payload: []byte(missingSN)}})
		if err != nil {
			t.Fatalf("Decode without receipt: %v", err)
		}
		want := satoriIssue899Hash(missingSN)
		if ev.ID != want || ev.DedupKey != want {
			t.Fatalf("ID/DedupKey = %q/%q, want SHA-256 receipt %q", ev.ID, ev.DedupKey, want)
		}
	})
}

func TestSatoriWebSocketNoSNReceiptsMatchWebhook899(t *testing.T) {
	missingSN := `{"type":"message-created","timestamp":1700000000,"message":{"id":"m-a","content":"alpha","channel":{"id":"c1","type":0},"user":{"id":"u1","name":"alice"}}}`
	zeroSN := `{"sn":0,"type":"message-created","timestamp":1700000000,"message":{"id":"m-b","content":"beta","channel":{"id":"c1","type":0},"user":{"id":"u1","name":"alice"}}}`
	negativeSN := `{"sn":-3,"type":"message-created","timestamp":1700000000,"message":{"id":"m-c","content":"gamma","channel":{"id":"c1","type":0},"user":{"id":"u1","name":"alice"}}}`
	snEvent := `{"sn":12,"type":"message-created","timestamp":1700000000,"message":{"id":"m-12","content":"sn","channel":{"id":"c1","type":0},"user":{"id":"u1","name":"alice"}}}`
	malformedSN := `{"sn":"bad","type":"message-created","timestamp":1700000000,"message":{"id":"m-bad","content":"x","channel":{"id":"c1","type":0},"user":{"id":"u1"}}}`

	// webhook 模式给出同一负载的 receipt，WS 必须与之一致。
	webhook := newSatoriIssue899WebhookAdapter(t)
	webhookReceipts := make(map[string]transport.Receipt)
	for _, payload := range []string{missingSN, zeroSN, negativeSN, snEvent} {
		code, delivery, ok := deliverSatoriWebhook899(t, webhook, payload)
		if code != http.StatusOK || !ok {
			t.Fatalf("webhook setup status=%d delivered=%v payload=%s", code, ok, payload)
		}
		webhookReceipts[payload] = delivery.Receipt
	}
	if webhookReceipts[snEvent] != "satori:12" {
		t.Fatalf("webhook SN receipt = %q, want satori:12", webhookReceipts[snEvent])
	}
	for _, payload := range []string{missingSN, zeroSN, negativeSN} {
		if want := satoriIssue899Hash(payload); webhookReceipts[payload] != transport.Receipt(want) {
			t.Fatalf("webhook receipt = %q, want %q", webhookReceipts[payload], want)
		}
	}

	writeFrame := func(conn *websocket.Conn, body []byte) bool {
		frame := make([]byte, 0, len(body)+20)
		frame = append(frame, `{"op":0,"body":`...)
		frame = append(frame, body...)
		frame = append(frame, '}')
		return conn.WriteMessage(websocket.TextMessage, frame) == nil
	}
	srv := satoriWSServer(t, func(conn *websocket.Conn, _ int32) {
		_ = readIdentify(t, conn)
		for _, body := range [][]byte{
			[]byte(malformedSN),
			[]byte(missingSN),
			[]byte(missingSN),
			[]byte(zeroSN),
			[]byte(negativeSN),
			[]byte(snEvent),
		} {
			if !writeFrame(conn, body) {
				return
			}
		}
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	})
	a := newSatoriWSAdapter(t, srv.URL, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := a.Connect(ctx); err != nil {
		t.Fatalf("Connect: %v", err)
	}

	wantReceipts := []transport.Receipt{
		webhookReceipts[missingSN],
		webhookReceipts[missingSN],
		webhookReceipts[zeroSN],
		webhookReceipts[negativeSN],
		"satori:12",
	}
	wantPayloads := []string{missingSN, missingSN, zeroSN, negativeSN, snEvent}
	for i, wantReceipt := range wantReceipts {
		items, err := a.Recv(ctx)
		if err != nil {
			t.Fatalf("Recv[%d]: %v", i, err)
		}
		if len(items) != 1 {
			t.Fatalf("Recv[%d] = %d deliveries, want 1", i, len(items))
		}
		d := items[0]
		if d.Receipt != wantReceipt {
			t.Fatalf("Recv[%d] receipt = %q, want %q", i, d.Receipt, wantReceipt)
		}
		if i == len(wantReceipts)-1 {
			if d.Cursor == nil || *d.Cursor != "satori:12" {
				t.Fatalf("SN cursor = %v, want satori:12", d.Cursor)
			}
		} else if d.Cursor != nil {
			t.Fatalf("no-SN cursor[%d] = %q, want nil", i, *d.Cursor)
		}
		if string(d.Raw.Payload) != wantPayloads[i] {
			t.Fatalf("Recv[%d] payload = %s, want %s", i, d.Raw.Payload, wantPayloads[i])
		}
		ev, err := a.Decode(d)
		if err != nil {
			t.Fatalf("Decode[%d]: %v", i, err)
		}
		wantID := string(wantReceipt)
		if i == len(wantReceipts)-1 {
			wantID = "satori:12"
		}
		if ev.ID != wantID || ev.DedupKey != string(wantReceipt) {
			t.Fatalf("Decode[%d] ID/DedupKey = %q/%q, want %q/%q", i, ev.ID, ev.DedupKey, wantID, wantReceipt)
		}
		if err := ev.Validate(); err != nil {
			t.Fatalf("Decode[%d] Validate: %v", i, err)
		}
	}
}
