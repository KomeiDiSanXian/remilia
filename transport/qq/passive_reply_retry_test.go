package qq

// passive_reply_retry_test.go 锁定 #592：同一个被动回复效果（同一 Effect
// 身份）在 outbox/网络重试中重复编码必须复用相同 msg_seq；不同效果仍按
// 被动窗口分配递增序号，校验失败不消耗序号，并发编码安全。

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/effect/fileoutbox"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func seedQQPassiveReplyTicket(t *testing.T, a *Adapter, receipt, msgID string) {
	t.Helper()
	payload := []byte(`{"op":0,"id":"evt-seed","t":"GROUP_AT_MESSAGE_CREATE","d":{"id":"` + msgID + `",` +
		`"content":"<@!bot> ping","timestamp":"2026-12-19T00:00:00Z","group_openid":"g1",` +
		`"author":{"member_openid":"u1"}}}`)
	ev, err := a.Decode(transport.Delivery{
		Receipt: transport.Receipt(receipt),
		Raw:     transport.RawEvent{Payload: payload},
	})
	if err != nil {
		t.Fatalf("Decode seed event: %v", err)
	}
	if ev.Kind != event.KindGroupMessage {
		t.Fatalf("seed event kind = %q, want group message", ev.Kind)
	}
}

func qqPassiveReplyEffect(replyTo, id, text string) effect.Effect {
	return effect.Effect{
		ID:       "eff-" + id,
		DedupKey: "effect:" + id,
		ShardKey: "shard:g1",
		Action:   effect.ActionSend,
		ReplyTo:  replyTo,
		Chat:     event.Chat{ID: "g1", IsGroup: true},
		Message: effect.Message{
			Segments: []event.Segment{{Type: event.SegmentText, Text: text}},
		},
	}
}

func parseQQPassiveReplySeq(t *testing.T, cmd transport.RawCommand) (string, uint64) {
	t.Helper()
	var call struct {
		Params struct {
			MsgID  string `json:"msg_id"`
			MsgSeq uint64 `json:"msg_seq"`
		} `json:"params"`
	}
	if err := jsonx.Unmarshal(cmd.Payload, &call); err != nil {
		t.Fatalf("decode command payload %s: %v", cmd.Payload, err)
	}
	return call.Params.MsgID, call.Params.MsgSeq
}

// TestQQPassiveReplySameEffectReusesMsgSeq592 回归 #592：同一 Effect 重复编码
// （含经 JSON 持久化往返后模拟 outbox 重试）必须得到完全一致的 payload 与
// msg_seq；同一 ticket 上的不同效果仍获得不同且递增的序号。
func TestQQPassiveReplySameEffectReusesMsgSeq592(t *testing.T) {
	a, _ := newAdapter(t, &fakeQQ{})
	now := time.Unix(1700000000, 0)
	a.now = func() time.Time { return now }
	seedQQPassiveReplyTicket(t, a, "r1", "msg-1")

	eff := qqPassiveReplyEffect("r1", "one", "pong")
	first, err := a.Encode(eff)
	if err != nil {
		t.Fatalf("Encode first: %v", err)
	}
	msgID, seq := parseQQPassiveReplySeq(t, first)
	if msgID != "msg-1" || seq != 1 {
		t.Fatalf("first passive reply = msg_id %q seq %d, want msg-1/1", msgID, seq)
	}

	second, err := a.Encode(eff)
	if err != nil {
		t.Fatalf("Encode retry: %v", err)
	}
	if !bytes.Equal(first.Payload, second.Payload) {
		t.Fatalf("same effect re-encode payload changed:\nfirst  = %s\nsecond = %s", first.Payload, second.Payload)
	}
	_, retrySeq := parseQQPassiveReplySeq(t, second)
	if retrySeq != seq {
		t.Fatalf("same effect retry msg_seq = %d, want %d (idempotent retry)", retrySeq, seq)
	}

	// 模拟 outbox 将 Effect 放盘后重新读出再编码。
	persistedRaw, err := jsonx.Marshal(eff)
	if err != nil {
		t.Fatalf("marshal effect: %v", err)
	}
	var persisted effect.Effect
	if err := jsonx.Unmarshal(persistedRaw, &persisted); err != nil {
		t.Fatalf("unmarshal effect: %v", err)
	}
	restored, err := a.Encode(persisted)
	if err != nil {
		t.Fatalf("Encode restored effect: %v", err)
	}
	if !bytes.Equal(first.Payload, restored.Payload) {
		t.Fatalf("outbox-restored effect payload changed:\nfirst   = %s\nrestored = %s", first.Payload, restored.Payload)
	}

	// 同一 ticket 上的不同效果（即便正文完全相同）仍必须得到不同序号。
	other := qqPassiveReplyEffect("r1", "two", "pong")
	otherCmd, err := a.Encode(other)
	if err != nil {
		t.Fatalf("Encode distinct effect: %v", err)
	}
	_, otherSeq := parseQQPassiveReplySeq(t, otherCmd)
	if otherSeq != 2 {
		t.Fatalf("distinct effect msg_seq = %d, want 2", otherSeq)
	}
	otherAgain, err := a.Encode(other)
	if err != nil {
		t.Fatalf("Encode distinct effect retry: %v", err)
	}
	if !bytes.Equal(otherCmd.Payload, otherAgain.Payload) {
		t.Fatalf("distinct effect retry payload changed:\nfirst = %s\nretry = %s", otherCmd.Payload, otherAgain.Payload)
	}
	firstAgain, err := a.Encode(eff)
	if err != nil {
		t.Fatalf("Encode first effect after distinct: %v", err)
	}
	_, seqAfter := parseQQPassiveReplySeq(t, firstAgain)
	if seqAfter != 1 {
		t.Fatalf("first effect msg_seq after other effect = %d, want 1", seqAfter)
	}

	// 未填 ID/DedupKey 的 Effect 按内容指纹保持同值幂等。
	noID := qqPassiveReplyEffect("r1", "", "pong")
	noID.ID = ""
	noID.DedupKey = ""
	noID.ShardKey = ""
	noIDFirst, err := a.Encode(noID)
	if err != nil {
		t.Fatalf("Encode no-ID effect: %v", err)
	}
	noIDSecond, err := a.Encode(noID)
	if err != nil {
		t.Fatalf("Encode no-ID effect retry: %v", err)
	}
	if !bytes.Equal(noIDFirst.Payload, noIDSecond.Payload) {
		t.Fatalf("no-ID same effect re-encode changed:\nfirst = %s\nretry = %s", noIDFirst.Payload, noIDSecond.Payload)
	}
	_, noIDSeq := parseQQPassiveReplySeq(t, noIDFirst)
	if noIDSeq != 3 {
		t.Fatalf("no-ID effect msg_seq = %d, want 3", noIDSeq)
	}
}

// TestQQPassiveReplyConcurrentEffects592 回归 #592：并发编码同一 ticket 时，
// 同一效果的不同 goroutine 得到相同序号，不同效果得到两两不同的序号集合。
func TestQQPassiveReplyConcurrentEffects592(t *testing.T) {
	a, _ := newAdapter(t, &fakeQQ{})
	now := time.Unix(1700000000, 0)
	a.now = func() time.Time { return now }
	seedQQPassiveReplyTicket(t, a, "r1", "msg-concurrent")

	const effectCount = 16
	type result struct {
		index int
		seq   uint64
		err   error
	}
	results := make(chan result, effectCount*2)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range effectCount {
		eff := qqPassiveReplyEffect("r1", fmt.Sprintf("concurrent-%d", i), "same body")
		for range 2 {
			wg.Add(1)
			go func(index int, e effect.Effect) {
				defer wg.Done()
				<-start
				cmd, err := a.Encode(e)
				if err != nil {
					results <- result{index: index, err: err}
					return
				}
				var call struct {
					Params struct {
						MsgSeq uint64 `json:"msg_seq"`
					} `json:"params"`
				}
				if err := jsonx.Unmarshal(cmd.Payload, &call); err != nil {
					results <- result{index: index, err: err}
					return
				}
				results <- result{index: index, seq: call.Params.MsgSeq}
			}(i, eff)
		}
	}
	close(start)
	wg.Wait()
	close(results)

	perEffect := make(map[int]uint64, effectCount)
	perSeq := make(map[uint64]int, effectCount)
	for res := range results {
		if res.err != nil {
			t.Fatalf("concurrent Encode effect %d: %v", res.index, res.err)
		}
		if prev, ok := perEffect[res.index]; ok && prev != res.seq {
			t.Fatalf("same concurrent effect %d got different seqs %d and %d", res.index, prev, res.seq)
		}
		perEffect[res.index] = res.seq
		perSeq[res.seq]++
	}
	if len(perEffect) != effectCount {
		t.Fatalf("encoded effects = %d, want %d", len(perEffect), effectCount)
	}
	if len(perSeq) != effectCount {
		t.Fatalf("distinct msg_seq count = %d, want %d: %+v", len(perSeq), effectCount, perSeq)
	}
	for seq, count := range perSeq {
		if count != 2 {
			t.Fatalf("msg_seq %d used %d times, want 2 (same effect twice)", seq, count)
		}
	}
	for i := uint64(1); i <= effectCount; i++ {
		if perSeq[i] != 2 {
			t.Fatalf("expected contiguous msg_seq 1..%d, missing or unexpected %d: %+v", effectCount, i, perSeq)
		}
	}
}

// TestQQPassiveReplyFailedEncodeDoesNotAdvance592 回归 #592：编码/校验失败
// 与过期 ticket 不得消耗序号或留下序号缓存条目；后续有效效果从 1 开始。
func TestQQPassiveReplyFailedEncodeDoesNotAdvance592(t *testing.T) {
	a, _ := newAdapter(t, &fakeQQ{})
	now := time.Unix(1700000000, 0)
	a.now = func() time.Time { return now }
	seedQQPassiveReplyTicket(t, a, "r1", "msg-1")

	empty := effect.Effect{
		ID:       "eff-empty",
		DedupKey: "effect:empty",
		ShardKey: "shard:g1",
		Action:   effect.ActionSend,
		ReplyTo:  "r1",
		Chat:     event.Chat{ID: "g1", IsGroup: true},
	}
	if _, err := a.Encode(empty); err == nil {
		t.Fatal("Encode empty content = nil, want validation error")
	}
	if got := a.SeqCacheSize(); got != 0 {
		t.Fatalf("seq cache after validation failure = %d, want 0", got)
	}

	unsupported := empty
	unsupported.ID = "eff-react"
	unsupported.DedupKey = "effect:react"
	unsupported.Action = effect.ActionReact
	unsupported.Message = effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: "x"}}}
	if _, err := a.Encode(unsupported); !errors.Is(err, transport.ErrNotSupported) {
		t.Fatalf("Encode unsupported action err = %v, want ErrNotSupported", err)
	}
	if got := a.SeqCacheSize(); got != 0 {
		t.Fatalf("seq cache after unsupported action = %d, want 0", got)
	}

	if _, err := a.Encode(qqPassiveReplyEffect("missing-ticket", "missing", "x")); !errors.Is(err, effect.ErrReplyWindowExpired) {
		t.Fatalf("Encode missing ticket err = %v, want ErrReplyWindowExpired", err)
	}
	if got := a.SeqCacheSize(); got != 0 {
		t.Fatalf("seq cache after missing ticket = %d, want 0", got)
	}

	// 无效 UTF-8 会在序号分配后的 JSON 序列化阶段失败，必须回滚本次分配。
	if _, err := a.Encode(qqPassiveReplyEffect("r1", "invalid-utf8", string([]byte{0xff}))); err == nil {
		t.Fatal("Encode invalid UTF-8 = nil, want marshal error")
	}
	if got := a.SeqCacheSize(); got != 0 {
		t.Fatalf("seq cache after marshal failure = %d, want 0", got)
	}

	valid := qqPassiveReplyEffect("r1", "valid", "pong")
	cmd, err := a.Encode(valid)
	if err != nil {
		t.Fatalf("Encode valid effect: %v", err)
	}
	_, seq := parseQQPassiveReplySeq(t, cmd)
	if seq != 1 {
		t.Fatalf("valid effect msg_seq after failures = %d, want 1", seq)
	}

	now = now.Add(groupC2CPassiveTTL + time.Second)
	if _, err := a.Encode(valid); !errors.Is(err, effect.ErrReplyWindowExpired) {
		t.Fatalf("Encode expired ticket err = %v, want ErrReplyWindowExpired", err)
	}
	if got := a.SeqCacheSize(); got != 0 {
		t.Fatalf("seq cache after ticket expiry = %d, want 0", got)
	}
}

// TestQQPassiveReplyOutboxRetryReusesMsgSeq592 回归 #592（集成）：真实
// fileoutbox 首次发送收到 500 后重试，重新 Encode 同一个 Effect 必须复用
// 相同的 msg_id+msg_seq，平台只收到一个逻辑被动回复序号。
func TestQQPassiveReplyOutboxRetryReusesMsgSeq592(t *testing.T) {
	var (
		mu       sync.Mutex
		attempts int
		msgIDs   []string
		msgSeqs  []uint64
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/getAppAccessToken"):
			_, _ = w.Write([]byte(`{"access_token":"tok","expires_in":"7200"}`))
		case r.URL.Path == "/v2/groups/g1/messages":
			raw, _ := io.ReadAll(r.Body)
			var body struct {
				MsgID  string `json:"msg_id"`
				MsgSeq uint64 `json:"msg_seq"`
			}
			if err := jsonx.Unmarshal(raw, &body); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			mu.Lock()
			attempts++
			attempt := attempts
			msgIDs = append(msgIDs, body.MsgID)
			msgSeqs = append(msgSeqs, body.MsgSeq)
			mu.Unlock()
			if attempt == 1 {
				http.Error(w, `{"message":"temporary failure"}`, http.StatusInternalServerError)
				return
			}
			_, _ = w.Write([]byte(`{"id":"accepted-1"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	a, err := New(Config{
		Account:    identity.AccountRef{Tenant: "t", Platform: "qq", Account: "1"},
		AppID:      "app",
		AppSecret:  "secret",
		BaseURL:    srv.URL,
		TokenURL:   srv.URL + "/app/getAppAccessToken",
		ListenAddr: "127.0.0.1:0",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	seedQQPassiveReplyTicket(t, a, "r-outbox", "msg-outbox")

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
	})
	if err != nil {
		t.Fatalf("OpenAndStart: %v", err)
	}
	t.Cleanup(func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = outbox.Close(closeCtx)
	})

	eff := qqPassiveReplyEffect("r-outbox", "outbox-one", "retry me")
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

	mu.Lock()
	gotAttempts := attempts
	gotIDs := append([]string(nil), msgIDs...)
	gotSeqs := append([]uint64(nil), msgSeqs...)
	mu.Unlock()
	if gotAttempts != 2 {
		t.Fatalf("message attempts = %d, want 2 (initial + retry): ids=%v seqs=%v", gotAttempts, gotIDs, gotSeqs)
	}
	if len(gotIDs) != 2 || len(gotSeqs) != 2 {
		t.Fatalf("recorded requests = ids %v seqs %v, want 2 each", gotIDs, gotSeqs)
	}
	if gotIDs[0] != "msg-outbox" || gotIDs[1] != "msg-outbox" {
		t.Fatalf("msg_id attempts = %v, want both msg-outbox", gotIDs)
	}
	if gotSeqs[0] != 1 || gotSeqs[1] != 1 {
		t.Fatalf("msg_seq attempts = %v, want both 1 (outbox retry must reuse deterministic encode)", gotSeqs)
	}
}
