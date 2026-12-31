package qq

// passive_dedup_test.go 回归 #878：QQ 被动回复同 msg_id+msg_seq 去重错误
// 40054005 应按幂等成功处理，不进入重试/DLQ。

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/effect/fileoutbox"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

const qqDedupBody878 = `{"message":"消息被去重，请检查请求msgseq","code":40054005,"err_code":40054005,"trace_id":"trace-878"}`

func qqTextEffect878(replyTo string, chat event.Chat, text string) effect.Effect {
	return effect.Effect{
		ID:       "eff-878-" + chat.ID,
		DedupKey: "effect:878:" + chat.ID,
		ShardKey: "shard:" + chat.ID,
		Action:   effect.ActionSend,
		ReplyTo:  replyTo,
		Chat:     chat,
		Message:  effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: text}}},
	}
}

func qqDecodePassiveBody878(t *testing.T, raw []byte) (string, uint64) {
	t.Helper()
	var body struct {
		MsgID  string `json:"msg_id"`
		MsgSeq uint64 `json:"msg_seq"`
	}
	if err := jsonx.Unmarshal(raw, &body); err != nil {
		t.Fatalf("decode message body %s: %v", raw, err)
	}
	return body.MsgID, body.MsgSeq
}

// TestQQDuplicatePassiveReplyIdempotent878 覆盖 C2C/群文本、媒体、流式与 typing
// 路径：平台对同 msg_id+msg_seq 返回 40054005 时归一化为幂等成功；其他业务码
// 和主动消息的同类错误仍返回错误。
func TestQQDuplicatePassiveReplyIdempotent878(t *testing.T) {
	for _, tc := range []struct {
		name string
		chat event.Chat
		path string
	}{
		{"c2c", event.Chat{ID: "u1", IsDM: true}, "/v2/users/u1/messages"},
		{"group", event.Chat{ID: "g1", IsGroup: true}, "/v2/groups/g1/messages"},
	} {
		t.Run("text-passive-"+tc.name, func(t *testing.T) {
			var calls atomic.Int32
			a, log := newQQGroupAdapter830(t, time.Unix(1700000000, 0), func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) == 1 {
					_, _ = w.Write([]byte(`{"id":"sent-878"}`))
					return
				}
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(qqDedupBody878))
			})
			a.putTicket("r-878", "msg-878", "", time.Minute)
			eff := qqTextEffect878("r-878", tc.chat, "idempotent reply")
			cmd1, err := a.Encode(eff)
			if err != nil {
				t.Fatalf("Encode first: %v", err)
			}
			cmd2, err := a.Encode(eff)
			if err != nil {
				t.Fatalf("Encode retry: %v", err)
			}
			if string(cmd1.Payload) != string(cmd2.Payload) {
				t.Fatalf("retry payload changed:\n%s\n%s", cmd1.Payload, cmd2.Payload)
			}
			receipt, err := a.Send(context.Background(), cmd1)
			if err != nil || receipt != "sent-878" {
				t.Fatalf("first Send = %q %v, want sent-878", receipt, err)
			}
			receipt, err = a.Send(context.Background(), cmd2)
			if err != nil {
				t.Fatalf("duplicate Send should be idempotent success, got %v", err)
			}
			if receipt == "" {
				t.Fatal("duplicate Send returned empty receipt")
			}
			reqs := qqRequests830(log)
			if len(reqs) != 2 || reqs[0].Path != tc.path || reqs[1].Path != tc.path {
				t.Fatalf("requests = %+v, want 2 to %s", reqs, tc.path)
			}
			if string(reqs[0].Body) != string(reqs[1].Body) {
				t.Fatalf("retry body changed:\n%s\n%s", reqs[0].Body, reqs[1].Body)
			}
			msgID, seq := qqDecodePassiveBody878(t, reqs[1].Body)
			if msgID != "msg-878" || seq != 1 {
				t.Fatalf("retry msg_id/seq = %q/%d, want msg-878/1", msgID, seq)
			}
		})
	}

	t.Run("media-passive", func(t *testing.T) {
		var messageCalls atomic.Int32
		a, log := newQQGroupAdapter830(t, time.Unix(1700000000, 0), func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v2/groups/g1/files":
				_, _ = w.Write([]byte(`{"file_info":"file-info-878"}`))
			case "/v2/groups/g1/messages":
				if messageCalls.Add(1) == 1 {
					_, _ = w.Write([]byte(`{"id":"media-878"}`))
					return
				}
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(qqDedupBody878))
			default:
				http.NotFound(w, r)
			}
		})
		a.putTicket("r-media", "msg-media-878", "", time.Minute)
		eff := effect.Effect{
			ID: "eff-media-878", DedupKey: "effect:media:878", ShardKey: "shard:g1",
			Action: effect.ActionSend, ReplyTo: "r-media",
			Chat: event.Chat{ID: "g1", IsGroup: true},
			Message: effect.Message{Segments: []event.Segment{
				{Type: event.SegmentText, Text: "caption"},
				{Type: event.SegmentImage, URL: "https://example.com/a.png"},
			}},
		}
		cmd1, err := a.Encode(eff)
		if err != nil {
			t.Fatalf("Encode media: %v", err)
		}
		cmd2, err := a.Encode(eff)
		if err != nil {
			t.Fatalf("Encode media retry: %v", err)
		}
		if _, err := a.Send(context.Background(), cmd1); err != nil {
			t.Fatalf("first media Send: %v", err)
		}
		if _, err := a.Send(context.Background(), cmd2); err != nil {
			t.Fatalf("duplicate media Send should be idempotent success: %v", err)
		}
		if messageCalls.Load() != 2 {
			t.Fatalf("message POST calls = %d, want 2", messageCalls.Load())
		}
		reqs := qqRequests830(log)
		var bodies [][]byte
		for _, req := range reqs {
			if req.Path == "/v2/groups/g1/messages" {
				bodies = append(bodies, req.Body)
			}
		}
		if len(bodies) != 2 {
			t.Fatalf("message bodies = %d, want 2", len(bodies))
		}
		msgID, seq := qqDecodePassiveBody878(t, bodies[1])
		if msgID != "msg-media-878" || seq != 1 {
			t.Fatalf("media retry msg_id/seq = %q/%d", msgID, seq)
		}
	})

	t.Run("stream-passive", func(t *testing.T) {
		var calls atomic.Int32
		a, _ := newQQGroupAdapter830(t, time.Unix(1700000000, 0), func(w http.ResponseWriter, r *http.Request) {
			if calls.Add(1) == 1 {
				_, _ = w.Write([]byte(`{"id":"stream-878"}`))
				return
			}
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(qqDedupBody878))
		})
		a.putTicket("r-stream", "msg-stream-878", "", time.Minute)
		eff := effect.Effect{
			ID: "eff-stream-878", DedupKey: "effect:stream:878", ShardKey: "shard:u1",
			Action: effect.ActionSend, ReplyTo: "r-stream",
			Chat: event.Chat{ID: "u1", IsDM: true},
			Message: effect.Message{
				Stream:   &effect.StreamSpec{ID: "stream-logical-878", Seq: 0, Final: true},
				Markdown: "partial",
			},
		}
		cmd1, err := a.Encode(eff)
		if err != nil {
			t.Fatalf("Encode stream: %v", err)
		}
		cmd2, err := a.Encode(eff)
		if err != nil {
			t.Fatalf("Encode stream retry: %v", err)
		}
		if receipt, err := a.Send(context.Background(), cmd1); err != nil || receipt != "stream-878" {
			t.Fatalf("first stream Send = %q %v", receipt, err)
		}
		if _, err := a.Send(context.Background(), cmd2); err != nil {
			t.Fatalf("duplicate stream Send should be idempotent success: %v", err)
		}
		if calls.Load() != 2 {
			t.Fatalf("stream calls = %d, want 2", calls.Load())
		}
	})

	t.Run("typing-duplicate", func(t *testing.T) {
		a, _ := newQQGroupAdapter830(t, time.Unix(1700000000, 0), func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(qqDedupBody878))
		})
		a.putTicketForChat("r-typing", "msg-typing-878", "", "u1", true, time.Minute)
		if err := a.SendTyping(context.Background(), "u1"); err != nil {
			t.Fatalf("duplicate typing should succeed: %v", err)
		}
	})

	t.Run("other-business-error-remains-error", func(t *testing.T) {
		a, _ := newQQGroupAdapter830(t, time.Unix(1700000000, 0), func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"message":"bad msg_id","code":40034005,"err_code":40034005,"trace_id":"trace-878-other"}`))
		})
		a.putTicket("r-other", "msg-other-878", "", time.Minute)
		cmd, err := a.Encode(qqTextEffect878("r-other", event.Chat{ID: "g1", IsGroup: true}, "hi"))
		if err != nil {
			t.Fatalf("Encode: %v", err)
		}
		receipt, err := a.Send(context.Background(), cmd)
		if err == nil || receipt != "" || !strings.Contains(err.Error(), "40034005") {
			t.Fatalf("Send = %q %v, want error containing 40034005", receipt, err)
		}
		if !strings.Contains(err.Error(), "trace-878-other") {
			t.Fatalf("error lost trace/body: %v", err)
		}
	})

	t.Run("active-duplicate-code-remains-error", func(t *testing.T) {
		a, _ := newQQGroupAdapter830(t, time.Unix(1700000000, 0), func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(qqDedupBody878))
		})
		cmd, err := a.Encode(effect.Effect{
			Action: effect.ActionSend, Chat: event.Chat{ID: "g1", IsGroup: true},
			Message: effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: "active"}}},
		})
		if err != nil {
			t.Fatalf("Encode: %v", err)
		}
		if _, err := a.Send(context.Background(), cmd); err == nil {
			t.Fatal("active message 40054005 should remain an error (no msg_seq scope)")
		}
	})

	t.Run("helper-scope", func(t *testing.T) {
		statusErr := &qqAPIStatusError{status: http.StatusBadRequest, body: qqDedupBody878}
		if !qqDuplicatePassiveReply(statusErr, map[string]any{"msg_id": "m", "msg_seq": float64(1)}) {
			t.Fatal("expected duplicate passive classification")
		}
		if qqDuplicatePassiveReply(statusErr, map[string]any{"msg_id": "m"}) {
			t.Fatal("missing msg_seq must not be classified as passive duplicate")
		}
		if qqDuplicatePassiveReply(statusErr, map[string]any{"msg_seq": float64(1)}) {
			t.Fatal("missing msg_id must not be classified as passive duplicate")
		}
		if qqDuplicatePassiveReply(errors.New("other"), map[string]any{"msg_id": "m", "msg_seq": float64(1)}) {
			t.Fatal("unrelated error must not be classified as duplicate")
		}
	})
}

// TestQQPassiveDedupOutboxNoDeadLetter878 模拟“平台已接受首次发送但响应丢失”，
// outbox 重试同一 Effect 时平台返回 40054005；断言不进入死信且两次请求使用
// 完全相同的 msg_id+msg_seq（平台侧只产生一条逻辑消息）。
func TestQQPassiveDedupOutboxNoDeadLetter878(t *testing.T) {
	var (
		mu       sync.Mutex
		attempts int
		msgIDs   []string
		msgSeqs  []uint64
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/getAppAccessToken") {
			_, _ = w.Write([]byte(`{"access_token":"tok-878","expires_in":"7200"}`))
			return
		}
		if r.URL.Path != "/v2/groups/g1/messages" {
			http.NotFound(w, r)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		msgID, seq := qqDecodePassiveBody878(t, raw)
		mu.Lock()
		attempts++
		attempt := attempts
		msgIDs = append(msgIDs, msgID)
		msgSeqs = append(msgSeqs, seq)
		mu.Unlock()
		if attempt == 1 {
			// 模拟平台已收到并处理、但响应在返回途中丢失。
			hj, ok := w.(http.Hijacker)
			if !ok {
				t.Error("response writer does not support hijacking")
				return
			}
			conn, _, err := hj.Hijack()
			if err != nil {
				t.Errorf("hijack: %v", err)
				return
			}
			_ = conn.Close()
			return
		}
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(qqDedupBody878))
	}))
	t.Cleanup(srv.Close)

	a, err := New(Config{
		Account:    identity.AccountRef{Tenant: "t", Platform: "qq", Account: "1"},
		AppID:      "app",
		AppSecret:  "secret-878",
		BaseURL:    srv.URL,
		TokenURL:   srv.URL + "/app/getAppAccessToken",
		ListenAddr: "127.0.0.1:0",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	a.putTicket("r-outbox-878", "msg-outbox-878", "", time.Minute)

	var deadLetters atomic.Int32
	outbox, err := fileoutbox.OpenAndStart(context.Background(), fileoutbox.Config{
		Dir:         t.TempDir(),
		Workers:     1,
		QueueSize:   8,
		MaxAttempts: 3,
		RetryDelay:  0,
		ReplyPolicy: effect.ReplyPolicyFail,
		Send: func(ctx context.Context, e effect.Effect) error {
			cmd, err := a.Encode(e)
			if err != nil {
				return err
			}
			_, err = a.Send(ctx, cmd)
			return err
		},
		OnDeadLetter: func(effect.Effect, error) {
			deadLetters.Add(1)
		},
	})
	if err != nil {
		t.Fatalf("OpenAndStart: %v", err)
	}
	t.Cleanup(func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = outbox.Close(closeCtx)
	})

	eff := qqTextEffect878("r-outbox-878", event.Chat{ID: "g1", IsGroup: true}, "dedup retry")
	if err := outbox.Enqueue(context.Background(), eff); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	waitCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := outbox.WaitIdle(waitCtx); err != nil {
		t.Fatalf("WaitIdle: %v", err)
	}
	closeCtx, closeCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer closeCancel()
	if err := outbox.Close(closeCtx); err != nil {
		t.Fatalf("Close: %v", err)
	}

	if got := deadLetters.Load(); got != 0 {
		t.Fatalf("dead letters = %d, want 0", got)
	}
	mu.Lock()
	gotAttempts := attempts
	gotIDs := append([]string(nil), msgIDs...)
	gotSeqs := append([]uint64(nil), msgSeqs...)
	mu.Unlock()
	if gotAttempts != 2 {
		t.Fatalf("attempts = %d, want 2 (lost response + dedup retry): ids=%v seqs=%v", gotAttempts, gotIDs, gotSeqs)
	}
	if len(gotIDs) != 2 || gotIDs[0] != "msg-outbox-878" || gotIDs[1] != "msg-outbox-878" ||
		gotSeqs[0] != 1 || gotSeqs[1] != 1 {
		t.Fatalf("retry identity = ids %v seqs %v, want msg-outbox-878/1 twice", gotIDs, gotSeqs)
	}
}
