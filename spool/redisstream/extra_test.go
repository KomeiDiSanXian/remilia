package redisstream

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func TestRedisStreamQuotaAndDedupAtMaxLen(t *testing.T) {
	ctx := context.Background()
	s, client := testSpoolWith(t, Config{MaxLen: 2, DedupTTL: time.Hour})
	for _, r := range []string{"r1", "r2"} {
		if _, err := s.Append(ctx, delivery(r)); err != nil {
			t.Fatalf("Append(%s): %v", r, err)
		}
	}
	if _, err := s.Append(ctx, delivery("r3")); !errors.Is(err, ErrQuotaExceeded) {
		t.Fatalf("Append over MaxLen = %v, want ErrQuotaExceeded", err)
	}
	if xlen, err := client.XLen(ctx, s.streamKey).Result(); err != nil || xlen != 2 {
		t.Fatalf("stream length = %d, %v; want 2", xlen, err)
	}
	// 容量满时已存在 receipt 的重复 Append 仍然是幂等去重，不受配额拒绝影响。
	dup, err := s.Append(ctx, delivery("r1"))
	if err != nil || dup.Seq != 1 {
		t.Fatalf("duplicate Append at quota = %+v, %v; want seq 1", dup, err)
	}
	// 未提交记录不得被配额逻辑裁剪。
	items, err := collectRead(t, ctx, s)
	if err != nil || len(items) != 2 {
		t.Fatalf("Read at quota = %+v, %v; want 2 records", items, err)
	}
	if got := s.Stats(); got.Appended != 2 || got.Deduped != 1 {
		t.Fatalf("Stats = %+v, want appended=2 deduped=1", got)
	}
}

func collectRead(t *testing.T, ctx context.Context, s *Spool) ([]transport.Delivery, error) {
	t.Helper()
	items, err := s.Read(ctx, "")
	return items, err
}

func TestRedisStreamAuditWindowPositiveRetains(t *testing.T) {
	ctx := context.Background()
	s, client := testSpoolWith(t, Config{AuditWindow: time.Hour, DedupTTL: time.Hour})
	stored, err := s.Append(ctx, delivery("r1"))
	if err != nil {
		t.Fatalf("Append: %v", err)
	}
	if err := s.Commit(ctx, "r1"); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if xlen, err := client.XLen(ctx, s.streamKey).Result(); err != nil || xlen != 1 {
		t.Fatalf("stream length within audit window = %d, %v; want 1", xlen, err)
	}
	if pos := client.XRange(ctx, s.streamKey, "-", "+").Val(); len(pos) != 1 || pos[0].ID != string(stored.Pos) {
		t.Fatalf("retained stream entries = %+v, want original %s", pos, stored.Pos)
	}
	if replayed := collect(t, ctx, s); len(replayed) != 0 {
		t.Fatalf("Replay after commit = %v, want empty", replayed)
	}
	hist, err := s.History(ctx, time.Time{}, time.Time{})
	if err != nil || len(hist) != 1 || hist[0].Receipt != "r1" {
		t.Fatalf("History within audit window = %+v, %v; want [r1]", hist, err)
	}
	// 重复 commit 幂等且不重复计数。
	if err := s.Commit(ctx, "r1"); err != nil {
		t.Fatalf("repeat Commit: %v", err)
	}
	if got := s.Stats(); got.Committed != 1 || got.Pending != 0 {
		t.Fatalf("Stats after repeat commit = %+v, want committed=1 pending=0", got)
	}
}

func TestRedisStreamPaginationAndScanFallback(t *testing.T) {
	ctx := context.Background()
	s, client := testSpoolWith(t, Config{ReplayBatch: 2, DedupTTL: time.Hour, AuditWindow: time.Hour})
	const n = 7
	for i := range n {
		if _, err := s.Append(ctx, delivery(fmt.Sprintf("r-%d", i))); err != nil {
			t.Fatalf("Append(%d): %v", i, err)
		}
	}
	// Read 单页最多 replayBatch 条，需按 Pos 翻页读取全部。
	var page []transport.Delivery
	from := transport.Pos("")
	for {
		items, err := s.Read(ctx, from)
		if err != nil {
			t.Fatalf("Read(%q): %v", from, err)
		}
		if len(items) == 0 {
			break
		}
		if len(items) > 2 {
			t.Fatalf("Read page = %d items, want <= ReplayBatch(2)", len(items))
		}
		page = append(page, items...)
		from = items[len(items)-1].Pos
	}
	if len(page) != n {
		t.Fatalf("paged Read = %d items, want %d", len(page), n)
	}
	// Replay 与 History 必须跨页遍历全部记录。
	replayed := collect(t, ctx, s)
	if len(replayed) != n {
		t.Fatalf("Replay = %d items, want %d", len(replayed), n)
	}
	for i, d := range replayed {
		if d.Seq != uint64(i+1) {
			t.Fatalf("Replay[%d].Seq = %d, want %d", i, d.Seq, i+1)
		}
	}
	hist, err := s.History(ctx, time.Time{}, time.Time{})
	if err != nil || len(hist) != n {
		t.Fatalf("History = %d items, %v; want %d", len(hist), err, n)
	}

	// 删除 dedup 与 ridx，走 scanReceipt 分页扫描兜底 Commit。
	target := transport.Receipt(fmt.Sprintf("r-%d", 4))
	if err := client.Del(ctx, s.dedupKey+string(target), s.ridxKey).Err(); err != nil {
		t.Fatalf("Del dedup/ridx: %v", err)
	}
	if err := s.Commit(ctx, target); err != nil {
		t.Fatalf("Commit via scan fallback: %v", err)
	}
	replayed = collect(t, ctx, s)
	if len(replayed) != n-1 {
		t.Fatalf("Replay after fallback commit = %d items, want %d", len(replayed), n-1)
	}
	for _, d := range replayed {
		if d.Receipt == target {
			t.Fatalf("receipt %q still replayed after fallback commit", target)
		}
	}
}

func TestRedisStreamMalformedPayloadAndReceivedAtFallback(t *testing.T) {
	ctx := context.Background()
	t.Run("malformed-payload", func(t *testing.T) {
		s, client := testSpool(t)
		if err := client.XAdd(ctx, &redis.XAddArgs{
			Stream: s.streamKey,
			ID:     "1000-0",
			Values: map[string]any{"receipt": "bad", "seq": 1, "payload": "{not-json"},
		}).Err(); err != nil {
			t.Fatalf("XAdd: %v", err)
		}
		if _, err := s.Read(ctx, ""); err == nil {
			t.Fatal("Read malformed payload should fail")
		}
		if _, err := s.Replay(ctx); err == nil {
			t.Fatal("Replay malformed payload should fail")
		}
		if _, err := s.History(ctx, time.Time{}, time.Time{}); err == nil {
			t.Fatal("History malformed payload should fail")
		}
	})

	t.Run("missing-payload-field", func(t *testing.T) {
		s, client := testSpool(t)
		if err := client.XAdd(ctx, &redis.XAddArgs{
			Stream: s.streamKey,
			ID:     "1000-0",
			Values: map[string]any{"receipt": "bad", "seq": 1},
		}).Err(); err != nil {
			t.Fatalf("XAdd: %v", err)
		}
		if _, err := s.Read(ctx, ""); err == nil {
			t.Fatal("Read missing payload should fail")
		}
	})

	t.Run("received-at-from-stream-id", func(t *testing.T) {
		s, client := testSpool(t)
		d := transport.Delivery{Receipt: "fallback", Raw: transport.RawEvent{Payload: []byte("x")}}
		payload, err := jsonx.Marshal(d)
		if err != nil {
			t.Fatalf("Marshal: %v", err)
		}
		id := "1700000000123-0"
		if err := client.XAdd(ctx, &redis.XAddArgs{
			Stream: s.streamKey,
			ID:     id,
			Values: map[string]any{"receipt": "fallback", "seq": 3, "payload": string(payload)},
		}).Err(); err != nil {
			t.Fatalf("XAdd: %v", err)
		}
		items, err := s.Read(ctx, "")
		if err != nil || len(items) != 1 {
			t.Fatalf("Read = %+v, %v", items, err)
		}
		want := time.UnixMilli(1700000000123).UTC()
		if !items[0].ReceivedAt.Equal(want) {
			t.Fatalf("ReceivedAt = %v, want %v", items[0].ReceivedAt, want)
		}
		if items[0].Seq != 3 || items[0].Pos != transport.Pos(id) {
			t.Fatalf("delivery = %+v, want seq 3 pos %s", items[0], id)
		}
	})
}

func TestRedisStreamValidationAndContextCancellation(t *testing.T) {
	ctx := context.Background()
	s, _ := testSpool(t)
	if _, err := s.Append(ctx, transport.Delivery{}); !errors.Is(err, ErrEmptyReceipt) {
		t.Fatalf("Append empty receipt = %v, want ErrEmptyReceipt", err)
	}
	if err := s.Commit(ctx, ""); !errors.Is(err, ErrEmptyReceipt) {
		t.Fatalf("Commit empty receipt = %v, want ErrEmptyReceipt", err)
	}
	if _, err := s.Append(ctx, delivery("a")); err != nil {
		t.Fatalf("Append: %v", err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := s.Append(canceled, delivery("b")); !errors.Is(err, context.Canceled) {
		t.Fatalf("Append(canceled) = %v, want context.Canceled", err)
	}
	if _, err := s.Read(canceled, ""); !errors.Is(err, context.Canceled) {
		t.Fatalf("Read(canceled) = %v, want context.Canceled", err)
	}
	if err := s.Commit(canceled, "a"); !errors.Is(err, context.Canceled) {
		t.Fatalf("Commit(canceled) = %v, want context.Canceled", err)
	}
	if _, err := s.Replay(canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("Replay(canceled) = %v, want context.Canceled", err)
	}
	if _, err := s.History(canceled, time.Time{}, time.Time{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("History(canceled) = %v, want context.Canceled", err)
	}
}
