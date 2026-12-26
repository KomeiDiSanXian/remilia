package fileoutbox

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"go.opentelemetry.io/otel/trace"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
)

func TestFileOutboxReplyPolicyAndExpiredReplies(t *testing.T) {
	t.Run("fallback-active", func(t *testing.T) {
		ctx := context.Background()
		var calls int
		var fallback effect.Effect
		o, err := OpenAndStart(ctx, Config{
			Dir:         t.TempDir(),
			Workers:     1,
			ReplyPolicy: effect.ReplyPolicyFallbackActive,
			MaxAttempts: 3,
			Send: func(_ context.Context, e effect.Effect) error {
				calls++
				if calls == 1 {
					return effect.ErrReplyWindowExpired
				}
				fallback = e
				return nil
			},
		})
		if err != nil {
			t.Fatalf("OpenAndStart: %v", err)
		}
		e := eff("fb", "s")
		e.ReplyTo = "passive"
		if err := o.Enqueue(ctx, e); err != nil {
			t.Fatalf("Enqueue: %v", err)
		}
		if err := o.Close(ctx); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if calls != 2 || fallback.ReplyTo != "" {
			t.Fatalf("calls=%d fallback.ReplyTo=%q, want 2 and cleared", calls, fallback.ReplyTo)
		}
		if got := o.ExpiredReplies(); got != 0 {
			t.Fatalf("ExpiredReplies = %d, want 0", got)
		}
	})

	t.Run("expired-dead-lettered", func(t *testing.T) {
		ctx := context.Background()
		var calls int
		var deadErr error
		o, err := OpenAndStart(ctx, Config{
			Dir:         t.TempDir(),
			Workers:     1,
			MaxAttempts: 3,
			Send: func(context.Context, effect.Effect) error {
				calls++
				return effect.ErrReplyWindowExpired
			},
			OnDeadLetter: func(_ effect.Effect, err error) { deadErr = err },
		})
		if err != nil {
			t.Fatalf("OpenAndStart: %v", err)
		}
		if err := o.Enqueue(ctx, eff("exp", "s")); err != nil {
			t.Fatalf("Enqueue: %v", err)
		}
		if err := o.Close(ctx); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if calls != 1 || !errors.Is(deadErr, effect.ErrReplyWindowExpired) {
			t.Fatalf("calls=%d deadErr=%v, want 1 and ErrReplyWindowExpired", calls, deadErr)
		}
		if got := o.ExpiredReplies(); got != 1 {
			t.Fatalf("ExpiredReplies = %d, want 1", got)
		}
	})
}

func TestFileOutboxInvalidConfig(t *testing.T) {
	ctx := context.Background()
	if _, err := Open(ctx, Config{Send: func(context.Context, effect.Effect) error { return nil }}); err == nil {
		t.Fatal("empty dir should fail")
	}
	if _, err := Open(ctx, Config{Dir: t.TempDir()}); err == nil {
		t.Fatal("missing send should fail")
	}
	if _, err := Open(ctx, Config{
		Dir:         t.TempDir(),
		Send:        func(context.Context, effect.Effect) error { return nil },
		ReplyPolicy: effect.ReplyPolicy("invalid"),
	}); err == nil {
		t.Fatal("invalid reply policy should fail")
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := OpenAndStart(canceled, Config{
		Dir:  t.TempDir(),
		Send: func(context.Context, effect.Effect) error { return nil },
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("OpenAndStart(canceled) = %v, want context.Canceled", err)
	}
}

func TestFileOutboxReopenRetentionEvictionAndUnsupportedLegacyCommit(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	oldAt := time.Unix(1000, 0).UTC()
	// seq1: 普通旧 commit（时间戳远早于保留窗口）→ 丢弃且不重放。
	// seq2: 预发布 8 字节 commit 帧（无时间戳）→ #679 起不再接受，按损坏帧恢复；
	//       对应效果未受支持提交保护，按 at-least-once 重放。
	// seq4: 未提交效果 → 重放。
	// 用 encodeSeq 填充 seq=2 的大端字节。
	legacyPayload := encodeSeq(2)

	logData := append(effectFrameBytes(t, 1, eff("old-sent", "s")),
		encodeFrame(frameCommit, encodeCommit(1, oldAt))...)
	logData = append(logData, effectFrameBytes(t, 2, eff("old-legacy", "s"))...)
	logData = append(logData, encodeFrame(frameCommit, legacyPayload)...)
	logData = append(logData, effectFrameBytes(t, 4, eff("pending", "s"))...)
	if err := os.WriteFile(filepath.Join(dir, "outbox.log"), logData, 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	sent := make(chan string, 8)
	o, err := OpenAndStart(ctx, Config{
		Dir:           dir,
		Workers:       1,
		DoneRetention: time.Hour,
		Send: func(_ context.Context, e effect.Effect) error {
			sent <- e.DedupKey
			return nil
		},
	})
	if err != nil {
		t.Fatalf("OpenAndStart: %v", err)
	}
	gotReplay := map[string]int{}
	for range 2 {
		select {
		case got := <-sent:
			gotReplay[got]++
		case <-time.After(2 * time.Second):
			t.Fatalf("replayed effects = %v, want old-legacy + pending", gotReplay)
		}
	}
	if gotReplay["old-legacy"] != 1 || gotReplay["pending"] != 1 || gotReplay["old-sent"] != 0 {
		t.Fatalf("replayed effects = %v, want old-legacy=1 pending=1 old-sent=0", gotReplay)
	}
	if err := o.WaitIdle(ctx); err != nil {
		t.Fatalf("WaitIdle after replay: %v", err)
	}
	// WaitIdle 返回后所有 replay 已处理完：不得再有多余重放。
	select {
	case got := <-sent:
		t.Fatalf("unexpected extra replay: %q", got)
	default:
	}
	// 旧 commit 已被逐出保留窗口：相同 DedupKey 可再次入队并发送。
	if err := o.Enqueue(ctx, eff("old-sent", "s")); err != nil {
		t.Fatalf("Enqueue old-sent: %v", err)
	}
	select {
	case got := <-sent:
		if got != "old-sent" {
			t.Fatalf("sent = %q, want old-sent", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("re-enqueued old-sent was not sent")
	}
	if err := o.WaitIdle(ctx); err != nil {
		t.Fatalf("WaitIdle after old-sent: %v", err)
	}
	if err := o.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	// 重写后的日志只包含受支持的 16 字节 commit 帧，不含 8 字节预发布 commit 帧。
	frames := readLogFrames(t, dir)
	for _, fr := range frames {
		if fr.typ == frameCommit && len(fr.payload) != commitPayload {
			t.Fatalf("unsupported legacy commit frame retained: seq=%d len=%d", fr.seq, len(fr.payload))
		}
		if fr.seq == 1 {
			t.Fatalf("evicted seq1 frame retained: typ=%d seq=%d", fr.typ, fr.seq)
		}
	}
	// 重新打开不应重放任何已提交记录。
	replayed := make(chan string, 4)
	o2, err := OpenAndStart(ctx, Config{
		Dir:           dir,
		Workers:       1,
		DoneRetention: time.Hour,
		Send: func(_ context.Context, e effect.Effect) error {
			replayed <- e.DedupKey
			return nil
		},
	})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if err := o2.WaitIdle(ctx); err != nil {
		t.Fatalf("WaitIdle reopen: %v", err)
	}
	select {
	case got := <-replayed:
		t.Fatalf("replayed committed effect after reopen: %q", got)
	default:
	}
	if err := o2.Close(ctx); err != nil {
		t.Fatalf("Close 2: %v", err)
	}
}

func TestFileOutboxRejectsLegacyCommitPayload679(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	logData := append(effectFrameBytes(t, 1, eff("legacy-commit", "s")),
		encodeFrame(frameCommit, encodeSeq(1))...)
	logData = append(logData, effectFrameBytes(t, 2, eff("pending", "s"))...)
	if err := os.WriteFile(filepath.Join(dir, "outbox.log"), logData, 0o600); err != nil {
		t.Fatal(err)
	}
	sent := make(chan string, 4)
	o, err := OpenAndStart(ctx, Config{
		Dir: dir, Workers: 1, DoneRetention: time.Hour,
		Send: func(_ context.Context, e effect.Effect) error { sent <- e.DedupKey; return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = o.Close(context.Background()) }()
	got := map[string]int{}
	for range 2 {
		select {
		case key := <-sent:
			got[key]++
		case <-time.After(2 * time.Second):
			t.Fatalf("replayed = %v, want both effects replayed (legacy commit rejected)", got)
		}
	}
	if got["legacy-commit"] != 1 || got["pending"] != 1 {
		t.Fatalf("replayed = %v, want legacy-commit=1 pending=1", got)
	}
	if err := o.WaitIdle(ctx); err != nil {
		t.Fatal(err)
	}
	for _, fr := range readLogFrames(t, dir) {
		if fr.typ == frameCommit && len(fr.payload) == 8 {
			t.Fatalf("8-byte legacy commit frame survived rewrite: seq=%d", fr.seq)
		}
	}
}

func effectFrameBytes(t *testing.T, seq uint64, e effect.Effect) []byte {
	t.Helper()
	return effectFrame(t, seq, e)
}

func TestFileOutboxDuplicateSeqFramesKeepFirst(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	logData := append(effectFrameBytes(t, 1, eff("first", "s")),
		effectFrameBytes(t, 1, eff("second", "s"))...)
	if err := os.WriteFile(filepath.Join(dir, "outbox.log"), logData, 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	sent := make(chan string, 4)
	o, err := OpenAndStart(ctx, Config{
		Dir:     dir,
		Workers: 1,
		Send: func(_ context.Context, e effect.Effect) error {
			sent <- e.DedupKey
			return nil
		},
	})
	if err != nil {
		t.Fatalf("OpenAndStart: %v", err)
	}
	select {
	case got := <-sent:
		if got != "first" {
			t.Fatalf("replayed = %q, want first", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("first effect was not replayed")
	}
	if err := o.WaitIdle(ctx); err != nil {
		t.Fatalf("WaitIdle: %v", err)
	}
	select {
	case got := <-sent:
		t.Fatalf("duplicate seq frame replayed: %q", got)
	default:
	}
	if err := o.Enqueue(ctx, eff("third", "s")); err != nil {
		t.Fatalf("Enqueue third: %v", err)
	}
	select {
	case got := <-sent:
		if got != "third" {
			t.Fatalf("sent = %q, want third", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("third effect was not sent")
	}
	if err := o.WaitIdle(ctx); err != nil {
		t.Fatalf("WaitIdle third: %v", err)
	}
	if err := o.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	frames := readLogFrames(t, dir)
	var effectSeqs []uint64
	for _, fr := range frames {
		if fr.typ == frameEffect {
			effectSeqs = append(effectSeqs, fr.seq)
		}
	}
	// 保留 first(seq1) 与 third(seq2)。
	if len(effectSeqs) != 2 || effectSeqs[0] != 1 || effectSeqs[1] != 2 {
		t.Fatalf("effect seqs after compaction = %v, want [1 2]", effectSeqs)
	}
}

func TestFileOutboxTracePropagation(t *testing.T) {
	ctx := context.Background()
	traceID := trace.TraceID{7, 8, 9}
	spanID := trace.SpanID{10, 11, 12}
	spanCtx := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID:    traceID,
		SpanID:     spanID,
		TraceFlags: trace.FlagsSampled,
	})
	enqueueCtx := trace.ContextWithSpanContext(ctx, spanCtx)
	got := make(chan trace.SpanContext, 1)
	o, err := OpenAndStart(ctx, Config{
		Dir:     t.TempDir(),
		Workers: 1,
		Send: func(sendCtx context.Context, _ effect.Effect) error {
			got <- trace.SpanContextFromContext(sendCtx)
			return nil
		},
	})
	if err != nil {
		t.Fatalf("OpenAndStart: %v", err)
	}
	if err := o.Enqueue(enqueueCtx, eff("trace", "s")); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	select {
	case sc := <-got:
		if sc.TraceID() != traceID || sc.SpanID() != spanID {
			t.Fatalf("send span = %s/%s, want %s/%s", sc.TraceID(), sc.SpanID(), traceID, spanID)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for send")
	}
	if err := o.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestFileOutboxWaitIdleCanceledContext(t *testing.T) {
	ctx := context.Background()
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	o, err := OpenAndStart(ctx, Config{
		Dir:     t.TempDir(),
		Workers: 1,
		Send: func(context.Context, effect.Effect) error {
			once.Do(func() { close(started) })
			<-release
			return nil
		},
	})
	if err != nil {
		t.Fatalf("OpenAndStart: %v", err)
	}
	if err := o.Enqueue(ctx, eff("a", "s")); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	<-started
	waitCtx, cancel := context.WithCancel(ctx)
	cancel()
	if err := o.WaitIdle(waitCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("WaitIdle(canceled) = %v, want context.Canceled", err)
	}
	close(release)
	if err := o.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestFileOutboxMultiShardFIFOParallel(t *testing.T) {
	ctx := context.Background()
	started := make(chan string, 2)
	release := make(chan struct{})
	var mu sync.Mutex
	order := make(map[string][]string)
	first := map[string]bool{}
	o, err := OpenAndStart(ctx, Config{
		Dir:     t.TempDir(),
		Workers: 2,
		Send: func(_ context.Context, e effect.Effect) error {
			key := e.DedupKey
			shard := e.ShardKey
			mu.Lock()
			isFirst := !first[shard]
			first[shard] = true
			order[shard] = append(order[shard], key)
			mu.Unlock()
			if isFirst {
				started <- shard
				<-release
			}
			return nil
		},
	})
	if err != nil {
		t.Fatalf("OpenAndStart: %v", err)
	}
	for _, x := range []struct{ key, shard string }{
		{"a1", "s1"}, {"a2", "s1"}, {"b1", "s2"}, {"b2", "s2"},
	} {
		if err := o.Enqueue(ctx, eff(x.key, x.shard)); err != nil {
			t.Fatalf("Enqueue %s: %v", x.key, err)
		}
	}
	seen := map[string]bool{}
	for range 2 {
		select {
		case shard := <-started:
			seen[shard] = true
		case <-time.After(2 * time.Second):
			close(release)
			t.Fatalf("shards did not start in parallel; started=%v", seen)
		}
	}
	close(release)
	if !seen["s1"] || !seen["s2"] {
		t.Fatalf("started shards = %v, want s1 and s2", seen)
	}
	if err := o.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if got := order["s1"]; len(got) != 2 || got[0] != "a1" || got[1] != "a2" {
		t.Fatalf("shard s1 order = %v, want [a1 a2]", got)
	}
	if got := order["s2"]; len(got) != 2 || got[0] != "b1" || got[1] != "b2" {
		t.Fatalf("shard s2 order = %v, want [b1 b2]", got)
	}
}

func TestFileOutboxCloseDuringRetryLeavesEffectForReplay(t *testing.T) {
	// #729：使用 synctest 虚拟 RetryDelay 与通道屏障，Close 必须立即唤醒退避等待。
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		dir := t.TempDir()
		var calls int
		var mu sync.Mutex
		started := make(chan struct{}, 1)
		o, err := OpenAndStart(ctx, Config{
			Dir:         dir,
			Workers:     1,
			MaxAttempts: 5,
			RetryDelay:  time.Hour,
			Send: func(context.Context, effect.Effect) error {
				mu.Lock()
				calls++
				mu.Unlock()
				select {
				case started <- struct{}{}:
				default:
				}
				return errors.New("transient")
			},
		})
		if err != nil {
			t.Fatalf("OpenAndStart: %v", err)
		}
		defer func() { _ = o.Close(context.Background()) }()
		if err := o.Enqueue(ctx, eff("retry-me", "s")); err != nil {
			t.Fatalf("Enqueue: %v", err)
		}
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("send did not start")
		}
		done := make(chan error, 1)
		go func() { done <- o.Close(ctx) }()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("Close: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("Close hung in RetryDelay sleep instead of waking on close signal")
		}
		mu.Lock()
		gotCalls := calls
		mu.Unlock()
		if gotCalls != 1 {
			t.Fatalf("send calls after Close = %d, want 1 (no retry after close)", gotCalls)
		}

		// 未 commit 的效果必须仍在日志中，重开后重放。
		replayed := make(chan string, 2)
		o2, err := OpenAndStart(ctx, Config{
			Dir:     dir,
			Workers: 1,
			Send: func(_ context.Context, e effect.Effect) error {
				replayed <- e.DedupKey
				return nil
			},
		})
		if err != nil {
			t.Fatalf("reopen: %v", err)
		}
		defer func() { _ = o2.Close(context.Background()) }()
		select {
		case got := <-replayed:
			if got != "retry-me" {
				t.Fatalf("replayed = %q, want retry-me", got)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("uncommitted effect was not replayed after reopen")
		}
		if err := o2.Close(ctx); err != nil {
			t.Fatalf("Close 2: %v", err)
		}
	})
}

func TestFileOutboxEnqueueValidation(t *testing.T) {
	ctx := context.Background()
	o, err := OpenAndStart(ctx, Config{
		Dir:  t.TempDir(),
		Send: func(context.Context, effect.Effect) error { return nil },
	})
	if err != nil {
		t.Fatalf("OpenAndStart: %v", err)
	}
	if err := o.Enqueue(ctx, effect.Effect{ShardKey: "s"}); err == nil || !strings.Contains(err.Error(), "dedup") {
		t.Fatalf("Enqueue missing dedup = %v, want dedup error", err)
	}
	if err := o.Enqueue(ctx, effect.Effect{ID: "x", DedupKey: "x"}); err == nil || !strings.Contains(err.Error(), "shard") {
		t.Fatalf("Enqueue missing shard = %v, want shard error", err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := o.Enqueue(canceled, eff("a", "s")); !errors.Is(err, context.Canceled) {
		t.Fatalf("Enqueue(canceled) = %v, want context.Canceled", err)
	}
	if err := o.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
}
