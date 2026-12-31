package wal

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

// 回归 #888：Inspect 必须把 commit.json 的 Done（水位之上的乱序提交）计入
// Committed，并与运行期 Stats 的 Pending/Committed 一致。
func TestInspectMatchesStatsForOutOfOrderCommits888(t *testing.T) {
	ctx := context.Background()

	t.Run("single out-of-order commit and reopen", func(t *testing.T) {
		dir := t.TempDir()
		w, err := Open(dir)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		for _, receipt := range []string{"a", "b", "c"} {
			if _, err := w.Append(ctx, delivery(receipt)); err != nil {
				t.Fatalf("Append(%s): %v", receipt, err)
			}
		}
		if err := w.Commit(ctx, "b"); err != nil {
			t.Fatalf("Commit(b): %v", err)
		}
		stats := w.Stats()
		if stats.Committed != 1 || stats.Pending != 2 {
			t.Fatalf("pre-fix Stats = %+v, want committed=1 pending=2", stats)
		}
		if err := w.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		info, err := Inspect(dir)
		if err != nil {
			t.Fatalf("Inspect: %v", err)
		}
		if info.Records != 3 || info.Committed != stats.Committed || info.Pending != stats.Pending {
			t.Fatalf("Inspect = %+v, Stats = %+v; want committed=%d pending=%d",
				info, stats, stats.Committed, stats.Pending)
		}
		if info.NextSeq != 3 {
			t.Fatalf("Inspect NextSeq = %d, want 3", info.NextSeq)
		}

		// 重开后 Stats 与 Inspect 仍一致，且乱序提交的 b 不会被重放。
		reopened, err := Open(dir)
		if err != nil {
			t.Fatalf("reopen: %v", err)
		}
		t.Cleanup(func() { _ = reopened.Close() })
		got := reopened.Stats()
		if got.Committed != stats.Committed || got.Pending != stats.Pending {
			t.Fatalf("reopened Stats = %+v, want committed=%d pending=%d", got, stats.Committed, stats.Pending)
		}
		if replayed := replayReceipts(t, reopened); len(replayed) != 2 || replayed[0] != "a" || replayed[1] != "c" {
			t.Fatalf("replay after reopen = %v, want [a c]", replayed)
		}
	})

	t.Run("multiple out-of-order done records", func(t *testing.T) {
		dir := t.TempDir()
		w, err := Open(dir)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		for _, receipt := range []string{"a", "b", "c", "d"} {
			if _, err := w.Append(ctx, delivery(receipt)); err != nil {
				t.Fatalf("Append(%s): %v", receipt, err)
			}
		}
		for _, receipt := range []string{"c", "d"} {
			if err := w.Commit(ctx, transport.Receipt(receipt)); err != nil {
				t.Fatalf("Commit(%s): %v", receipt, err)
			}
		}
		stats := w.Stats()
		if stats.Committed != 2 || stats.Pending != 2 {
			t.Fatalf("Stats = %+v, want committed=2 pending=2", stats)
		}
		if err := w.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		info, err := Inspect(dir)
		if err != nil {
			t.Fatalf("Inspect: %v", err)
		}
		if info.Records != 4 || info.Committed != stats.Committed || info.Pending != stats.Pending {
			t.Fatalf("Inspect = %+v, Stats = %+v; want committed=2 pending=2", info, stats)
		}
	})

	t.Run("all records committed through watermark", func(t *testing.T) {
		dir := t.TempDir()
		w, err := Open(dir)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		for _, receipt := range []string{"a", "b"} {
			if _, err := w.Append(ctx, delivery(receipt)); err != nil {
				t.Fatalf("Append(%s): %v", receipt, err)
			}
		}
		// 乱序提交 b 再提交 a：Done 被连续水位吸收，全部记录提交。
		if err := w.Commit(ctx, "b"); err != nil {
			t.Fatalf("Commit(b): %v", err)
		}
		if err := w.Commit(ctx, "a"); err != nil {
			t.Fatalf("Commit(a): %v", err)
		}
		stats := w.Stats()
		if stats.Committed != 2 || stats.Pending != 0 {
			t.Fatalf("Stats = %+v, want committed=2 pending=0", stats)
		}
		if err := w.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		info, err := Inspect(dir)
		if err != nil {
			t.Fatalf("Inspect: %v", err)
		}
		if info.Records != 2 || info.Committed != 2 || info.Pending != 0 {
			t.Fatalf("Inspect = %+v, want records=2 committed=2 pending=0", info)
		}
	})
}

// 回归 #888：Done 中重复、已低于水位或不对应日志记录的 Seq 不得重复计数或
// 虚增 Committed。
func TestInspectDoneSetDeduplicatesAndIgnoresStaleSeqs888(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	w, err := Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	for _, receipt := range []string{"a", "b", "c"} {
		if _, err := w.Append(ctx, delivery(receipt)); err != nil {
			t.Fatalf("Append(%s): %v", receipt, err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	// 记录 Seq 1..3：水位 1，Done 含已低于水位的 1、重复的 3、以及不存在于日志的 99。
	raw := []byte(`{"seq":1,"next":4,"done":[1,3,3,99],"committed":2}`)
	if err := os.WriteFile(filepath.Join(dir, "commit.json"), raw, 0o600); err != nil {
		t.Fatalf("WriteFile commit.json: %v", err)
	}
	info, err := Inspect(dir)
	if err != nil {
		t.Fatalf("Inspect: %v", err)
	}
	if info.Records != 3 || info.Committed != 2 || info.Pending != 1 {
		t.Fatalf("Inspect = %+v, want records=3 committed=2 pending=1", info)
	}
	if info.NextSeq != 4 {
		t.Fatalf("Inspect NextSeq = %d, want 4", info.NextSeq)
	}

	// 无效 commit.json 仍必须报错（既有行为保持）。
	if err := os.WriteFile(filepath.Join(dir, "commit.json"), []byte("{"), 0o600); err != nil {
		t.Fatalf("WriteFile invalid commit.json: %v", err)
	}
	if _, err := Inspect(dir); err == nil || errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Inspect invalid commit = %v, want decode error", err)
	}
}
