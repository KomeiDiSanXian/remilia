package redisstream

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func atDelivery(receipt string, at time.Time) transport.Delivery {
	d := delivery(receipt)
	d.ReceivedAt = at.UTC()
	return d
}

// xaddAt 直接写入指定 Stream ID 的记录，用于构造“Stream 服务器时间与应用
// ReceivedAt 不在同一毫秒”的回归场景。
func xaddAt(t *testing.T, ctx context.Context, client *redis.Client, streamKey, id string, d transport.Delivery) {
	t.Helper()
	payload, err := jsonx.Marshal(d)
	if err != nil {
		t.Fatalf("Marshal delivery: %v", err)
	}
	if err := client.XAdd(ctx, &redis.XAddArgs{
		Stream: streamKey,
		ID:     id,
		Values: map[string]any{
			"receipt": string(d.Receipt),
			"seq":     1,
			"payload": string(payload),
		},
	}).Err(); err != nil {
		t.Fatalf("XADD %s: %v", id, err)
	}
}

// 纯函数回归：边界必须向两侧各放宽 1ms，低端钳制在 0；零值仍表示开放边界。
func TestHistoryBoundsWiden(t *testing.T) {
	at := time.UnixMilli(1000).UTC()
	if got := historyStart(at); got != "999" {
		t.Fatalf("historyStart = %q, want 999", got)
	}
	if got := historyEnd(at); got != "1001" {
		t.Fatalf("historyEnd = %q, want 1001", got)
	}
	if got := historyStart(time.Time{}); got != "-" {
		t.Fatalf("historyStart(zero) = %q, want -", got)
	}
	if got := historyEnd(time.Time{}); got != "+" {
		t.Fatalf("historyEnd(zero) = %q, want +", got)
	}
	// 1970-01-01T00:00:00Z 的下界不能变成负数。
	if got := historyStart(time.UnixMilli(0).UTC()); got != "0" {
		t.Fatalf("historyStart(epoch) = %q, want 0", got)
	}
}

// #231：History 的 from/to 是闭区间。用显式 Stream ID + ReceivedAt 构造
// 完全确定的边界场景，不依赖客户端/Redis 服务器时钟是否落在同一毫秒。
func TestHistoryRange(t *testing.T) {
	ctx := context.Background()
	s, client := testSpool(t)
	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	for i, receipt := range []string{"a", "b", "c"} {
		at := base.Add(time.Duration(i) * time.Second)
		id := fmt.Sprintf("%d-0", at.UnixMilli())
		xaddAt(t, ctx, client, s.streamKey, id, atDelivery(receipt, at))
	}

	all, err := s.History(ctx, time.Time{}, time.Time{})
	if err != nil {
		t.Fatalf("History all: %v", err)
	}
	if len(all) != 3 {
		t.Fatalf("History all = %d, want 3", len(all))
	}
	for i, want := range []string{"a", "b", "c"} {
		if string(all[i].Receipt) != want {
			t.Fatalf("History all[%d] = %q, want %q", i, all[i].Receipt, want)
		}
		if all[i].ReceivedAt.IsZero() {
			t.Fatalf("delivery %s has zero ReceivedAt", all[i].Receipt)
		}
	}

	// to 恰好等于 c 的 ReceivedAt：c 必须包含（同毫秒内的记录也不能被
	// XRANGE 的结束边界排除）。
	toC := s.HistoryTo(t, ctx, base.Add(2*time.Second))
	if len(toC) != 3 || string(toC[2].Receipt) != "c" {
		t.Fatalf("History(to=c) = %v, want [a b c]", receipts(toC))
	}

	// from == to == b 的时间戳：只返回 b。
	window, err := s.History(ctx, base.Add(time.Second), base.Add(time.Second))
	if err != nil {
		t.Fatalf("History(b,b): %v", err)
	}
	if len(window) != 1 || string(window[0].Receipt) != "b" {
		t.Fatalf("History(b,b) = %v, want [b]", receipts(window))
	}

	// 严格晚于 c：不返回任何记录。
	after, err := s.History(ctx, base.Add(2*time.Second).Add(time.Nanosecond), time.Time{})
	if err != nil {
		t.Fatalf("History(after c): %v", err)
	}
	if len(after) != 0 {
		t.Fatalf("History(after c) = %v, want empty", receipts(after))
	}
}

// #231：History 只读，不能推进 commit 水位；已提交记录仍必须返回。
func TestHistoryAfterCommitDoesNotMoveWatermark(t *testing.T) {
	ctx := context.Background()
	s, client := testSpool(t)
	for _, receipt := range []string{"a", "b"} {
		if _, err := s.Append(ctx, delivery(receipt)); err != nil {
			t.Fatalf("Append %s: %v", receipt, err)
		}
		if err := s.Commit(ctx, transport.Receipt(receipt)); err != nil {
			t.Fatalf("Commit %s: %v", receipt, err)
		}
	}
	watermark := client.Get(ctx, s.commitKey).Val()
	if watermark == "" {
		t.Fatal("commit watermark is empty after commits")
	}
	got, err := s.History(ctx, time.Time{}, time.Time{})
	if err != nil {
		t.Fatalf("History: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("History = %v, want 2 records", receipts(got))
	}
	if now := client.Get(ctx, s.commitKey).Val(); now != watermark {
		t.Fatalf("History moved commit watermark: %q -> %q", watermark, now)
	}
}

// HistoryTo 是测试辅助：查询 to 边界并返回结果。
func (s *Spool) HistoryTo(t *testing.T, ctx context.Context, to time.Time) []transport.Delivery {
	t.Helper()
	out, err := s.History(ctx, time.Time{}, to)
	if err != nil {
		t.Fatalf("History(to=%v): %v", to, err)
	}
	return out
}

// 回归：Redis 会把不完整的结束 ID 解释为 <ms>-0，同毫秒内 seq>0 的记录
// 因此会被漏掉。History 必须用略微放宽的 ID 范围扫描，再用 ReceivedAt
// 做闭区间过滤。
func TestHistoryIncludesSameMillisecondEntryAtTo(t *testing.T) {
	ctx := context.Background()
	s, client := testSpool(t)
	at := time.Now().Add(-time.Hour).UTC().Truncate(time.Millisecond)
	// 故意使用 seq=5：旧的 end=<ms> 边界会解析成 <ms>-0，从而排除该记录。
	id := fmt.Sprintf("%d-5", at.UnixMilli())
	xaddAt(t, ctx, client, s.streamKey, id, atDelivery("same-ms", at))

	got := s.HistoryTo(t, ctx, at)
	if len(got) != 1 || got[0].Receipt != "same-ms" {
		t.Fatalf("History(to=record.ReceivedAt) = %v, want [same-ms]", receipts(got))
	}
	if !got[0].ReceivedAt.Equal(at) {
		t.Fatalf("ReceivedAt = %v, want %v", got[0].ReceivedAt, at)
	}
}

// 回归：应用侧 ReceivedAt 与 Redis 服务器 Stream ID 可能相差 1ms。
// from/to 恰好等于 ReceivedAt 时，放宽后的 XRANGE 边界仍必须命中记录。
func TestHistoryWindowStreamClockSkew(t *testing.T) {
	ctx := context.Background()
	received := time.Now().Add(-2 * time.Hour).UTC().Truncate(time.Millisecond)
	cases := []struct {
		name   string
		from   time.Time
		to     time.Time
		offset time.Duration
	}{
		// 服务器 Stream ID 比 ReceivedAt 慢 1ms：from=ReceivedAt 时，
		// 旧的 from 边界会从 <ms>-0 开始，漏掉 <ms-1>-N。
		{"from-edge", received, time.Time{}, -time.Millisecond},
		// 服务器 Stream ID 比 ReceivedAt 快 1ms：to=ReceivedAt 时，
		// 旧的 to 边界会停在 <ms>-0，漏掉 <ms+1>-0。
		{"to-edge", time.Time{}, received, time.Millisecond},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, client := testSpool(t)
			streamID := fmt.Sprintf("%d-0", received.Add(tc.offset).UnixMilli())
			xaddAt(t, ctx, client, s.streamKey, streamID, atDelivery("skew", received))
			got, err := s.History(ctx, tc.from, tc.to)
			if err != nil {
				t.Fatalf("History: %v", err)
			}
			if len(got) != 1 || got[0].Receipt != "skew" {
				t.Fatalf("History(from=%v,to=%v) = %v, want [skew]", tc.from, tc.to, receipts(got))
			}
		})
	}
}
