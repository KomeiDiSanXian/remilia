package redisstream

import (
	"context"
	"testing"
	"time"
)

// #231：History 按 Stream ID 毫秒时间窗口读取，且不 trim、不推进 commit 水位。
func TestHistoryRange(t *testing.T) {
	ctx := context.Background()
	s, client := testSpool(t)
	if _, err := s.Append(ctx, delivery("a")); err != nil {
		t.Fatalf("Append a: %v", err)
	}
	storedB, err := s.Append(ctx, delivery("b"))
	if err != nil {
		t.Fatalf("Append b: %v", err)
	}
	time.Sleep(5 * time.Millisecond)
	storedC, err := s.Append(ctx, delivery("c"))
	if err != nil {
		t.Fatalf("Append c: %v", err)
	}
	msB, err := streamIDMillis(string(storedB.Pos))
	if err != nil {
		t.Fatalf("streamIDMillis b: %v", err)
	}
	msC, err := streamIDMillis(string(storedC.Pos))
	if err != nil {
		t.Fatalf("streamIDMillis c: %v", err)
	}
	if msC <= msB {
		t.Skipf("stream clock did not advance: b=%d c=%d", msB, msC)
	}

	all, err := s.History(ctx, time.Time{}, time.Time{})
	if err != nil {
		t.Fatalf("History all: %v", err)
	}
	if len(all) != 3 {
		t.Fatalf("History all = %d, want 3", len(all))
	}
	for _, d := range all {
		if d.ReceivedAt.IsZero() {
			t.Fatalf("delivery %s has zero ReceivedAt", d.Receipt)
		}
	}

	window, err := s.History(ctx, time.UnixMilli(msC).UTC(), time.Time{})
	if err != nil {
		t.Fatalf("History window: %v", err)
	}
	if len(window) != 1 || window[0].Receipt != "c" {
		t.Fatalf("History window = %v, want [c]", receipts(window))
	}

	// 已提交记录仍应出现在历史里，且 History 不能改变 commit 水位。
	if err := s.Commit(ctx, "a"); err != nil {
		t.Fatalf("Commit a: %v", err)
	}
	if err := s.Commit(ctx, "b"); err != nil {
		t.Fatalf("Commit b: %v", err)
	}
	watermark := client.Get(ctx, s.commitKey).Val()
	after, err := s.History(ctx, time.Time{}, time.Time{})
	if err != nil {
		t.Fatalf("History after commit: %v", err)
	}
	if len(after) != 3 {
		t.Fatalf("History after commit = %d, want 3", len(after))
	}
	if got := client.Get(ctx, s.commitKey).Val(); got != watermark {
		t.Fatalf("History moved commit watermark: %q -> %q", watermark, got)
	}
}
