package wal

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func openWALForTest(t *testing.T, cfg Config) *WAL {
	t.Helper()
	if cfg.Dir == "" {
		cfg.Dir = t.TempDir()
	}
	w, err := OpenConfig(cfg)
	if err != nil {
		t.Fatalf("OpenConfig: %v", err)
	}
	t.Cleanup(func() { _ = w.Close() })
	return w
}

func TestWALSyncAndClosedErrors(t *testing.T) {
	ctx := context.Background()
	w := openWALForTest(t, Config{HistoryDir: "-"})
	if _, err := w.Append(ctx, delivery("a")); err != nil {
		t.Fatalf("Append: %v", err)
	}
	if err := w.Sync(); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := w.Sync(); !errors.Is(err, ErrClosed) {
		t.Fatalf("Sync after Close = %v, want ErrClosed", err)
	}
	if err := w.Commit(ctx, "a"); !errors.Is(err, ErrClosed) {
		t.Fatalf("Commit after Close = %v, want ErrClosed", err)
	}
}

func TestWALCommitUnknownReceipt(t *testing.T) {
	w := openWALForTest(t, Config{HistoryDir: "-"})
	err := w.Commit(context.Background(), "missing")
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("Commit unknown = %v, want ErrNotFound", err)
	}
}

func TestWALOpenCorruptState(t *testing.T) {
	ctx := context.Background()
	t.Run("bad-magic", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "wal.log"), []byte("not-a-wal-record"), 0o600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		if _, err := Open(dir); !errors.Is(err, ErrCorrupt) {
			t.Fatalf("Open bad magic = %v, want ErrCorrupt", err)
		}
	})
	t.Run("crc-mismatch", func(t *testing.T) {
		dir := t.TempDir()
		w, err := OpenConfig(Config{Dir: dir, HistoryDir: "-"})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		if _, err := w.Append(ctx, delivery("a")); err != nil {
			t.Fatalf("Append: %v", err)
		}
		if err := w.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		path := filepath.Join(dir, "wal.log")
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("ReadFile: %v", err)
		}
		raw[len(raw)-1] ^= 0xff
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		if _, err := Open(dir); !errors.Is(err, ErrCorrupt) {
			t.Fatalf("Open corrupt crc = %v, want ErrCorrupt", err)
		}
	})
	t.Run("corrupt-commit-json", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "commit.json"), []byte("{not-json"), 0o600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		if _, err := Open(dir); err == nil {
			t.Fatal("Open with corrupt commit.json should fail")
		}
	})
	t.Run("commit-seq-ahead-of-log-legacy", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "commit.json"), []byte(`{"seq":5}`), 0o600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		if _, err := Open(dir); !errors.Is(err, ErrCorrupt) {
			t.Fatalf("Open commit seq ahead = %v, want ErrCorrupt", err)
		}
	})
	t.Run("commit-next-less-than-seq", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "commit.json"), []byte(`{"seq":5,"next":3}`), 0o600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		if _, err := Open(dir); !errors.Is(err, ErrCorrupt) {
			t.Fatalf("Open next<seq = %v, want ErrCorrupt", err)
		}
	})
}

func TestWALWriteFailurePoisonsAppend(t *testing.T) {
	ctx := context.Background()
	w := openWALForTest(t, Config{HistoryDir: "-"})
	// 关闭底层文件句柄，使下一次 flush 的 write 必然失败。
	w.mu.Lock()
	if err := w.file.Close(); err != nil {
		w.mu.Unlock()
		t.Fatalf("close underlying file: %v", err)
	}
	w.mu.Unlock()

	_, err1 := w.Append(ctx, delivery("a"))
	if err1 == nil {
		t.Fatal("Append after file close should fail")
	}
	_, err2 := w.Append(ctx, delivery("b"))
	if err2 == nil {
		t.Fatal("second Append after failure should fail")
	}
	if !errors.Is(err2, err1) && err2.Error() != err1.Error() {
		t.Fatalf("poisoned error changed: %v vs %v", err1, err2)
	}
	if err := w.Sync(); err == nil {
		t.Fatal("Sync on poisoned WAL should fail")
	}
	if stats := w.Stats(); stats.Appended != 0 || stats.Pending != 0 {
		t.Fatalf("stats after failed writes = %+v, want no accepted records", stats)
	}
	items, err := w.Read(ctx, "")
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if len(items) != 0 {
		t.Fatalf("Read after failed writes = %+v, want empty", items)
	}
	if err := w.Close(); err == nil {
		t.Log("WAL Close after file failure returned nil (acceptable)")
	}
}

func TestWALHistoryArchiveFailureAbortsCompaction(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	w := openWALForTest(t, Config{Dir: dir, Now: func() time.Time { return now }})
	w.mu.Lock()
	w.compactBytes = 1
	w.mu.Unlock()

	day := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	if _, err := w.Append(ctx, fixedDelivery("r1", day)); err != nil {
		t.Fatalf("Append: %v", err)
	}
	historyDir := filepath.Join(dir, "history")
	if err := os.RemoveAll(historyDir); err != nil {
		t.Fatalf("RemoveAll history: %v", err)
	}
	if err := os.WriteFile(historyDir, []byte("blocked"), 0o600); err != nil {
		t.Fatalf("WriteFile blocking history path: %v", err)
	}

	// Commit 水位必须持久化成功；归档失败只阻止压缩回收，不能丢记录。
	if err := w.Commit(ctx, "r1"); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	w.mu.Lock()
	entries, logBytes := len(w.entries), w.logBytes
	w.mu.Unlock()
	if entries != 1 || logBytes == 0 {
		t.Fatalf("after failed archive: entries=%d logBytes=%d, want record retained", entries, logBytes)
	}
	if items, err := w.Read(ctx, ""); err != nil || len(items) != 1 || items[0].Receipt != "r1" {
		t.Fatalf("Read after failed archive = %+v, %v; want r1 retained", items, err)
	}
	if got := w.Stats(); got.Committed != 1 || got.Pending != 0 {
		t.Fatalf("stats after failed archive = %+v, want committed=1 pending=0", got)
	}

	// 恢复归档目录后再次提交/压缩应能成功回收并归档。
	if err := os.Remove(historyDir); err != nil {
		t.Fatalf("Remove blocking file: %v", err)
	}
	if err := os.MkdirAll(historyDir, 0o755); err != nil {
		t.Fatalf("MkdirAll history: %v", err)
	}
	if _, err := w.Append(ctx, fixedDelivery("r2", day.Add(time.Minute))); err != nil {
		t.Fatalf("Append r2: %v", err)
	}
	if err := w.Commit(ctx, "r2"); err != nil {
		t.Fatalf("Commit r2: %v", err)
	}
	w.mu.Lock()
	entries = len(w.entries)
	w.mu.Unlock()
	if entries != 0 {
		t.Fatalf("entries after successful compaction = %d, want 0", entries)
	}
	archived, err := os.ReadFile(filepath.Join(historyDir, "2026-12-01.jsonl"))
	if err != nil {
		t.Fatalf("read archive: %v", err)
	}
	if len(archived) == 0 {
		t.Fatal("archive file is empty")
	}
	hist, err := w.History(ctx, time.Time{}, time.Time{})
	if err != nil {
		t.Fatalf("History: %v", err)
	}
	if len(hist) != 2 || hist[0].Receipt != "r1" || hist[1].Receipt != "r2" {
		t.Fatalf("History after archive retry = %v, want [r1 r2]", hist)
	}
}

func TestWALHistoryDisabledAndNegativeRetention(t *testing.T) {
	ctx := context.Background()
	t.Run("disabled", func(t *testing.T) {
		dir := t.TempDir()
		w := openWALForTest(t, Config{Dir: dir, HistoryDir: "-", HistoryRetention: 24 * time.Hour})
		if w.historyDir != "" {
			t.Fatalf("historyDir = %q, want empty when disabled", w.historyDir)
		}
		w.mu.Lock()
		w.compactBytes = 1
		w.mu.Unlock()
		if _, err := w.Append(ctx, fixedDelivery("r1", time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))); err != nil {
			t.Fatalf("Append: %v", err)
		}
		if err := w.Commit(ctx, "r1"); err != nil {
			t.Fatalf("Commit: %v", err)
		}
		if _, err := os.Stat(filepath.Join(dir, "history")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("disabled history directory should not be created: %v", err)
		}
		hist, err := w.History(ctx, time.Time{}, time.Time{})
		if err != nil {
			t.Fatalf("History: %v", err)
		}
		if len(hist) != 0 {
			t.Fatalf("History with disabled archive after compaction = %v, want empty", hist)
		}
		if _, err := w.Append(ctx, delivery("pending")); err != nil {
			t.Fatalf("Append pending: %v", err)
		}
		hist, err = w.History(ctx, time.Time{}, time.Time{})
		if err != nil || len(hist) != 1 || hist[0].Receipt != "pending" {
			t.Fatalf("History live pending = %+v, %v; want [pending]", hist, err)
		}
	})

	t.Run("negative-retention-keeps", func(t *testing.T) {
		dir := t.TempDir()
		historyDir := filepath.Join(dir, "history")
		if err := os.MkdirAll(historyDir, 0o755); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}
		oldPath := filepath.Join(historyDir, "2020-01-01.jsonl")
		if err := os.WriteFile(oldPath, []byte("{}\n"), 0o600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		openWALForTest(t, Config{
			Dir:              dir,
			HistoryRetention: -1,
			Now:              func() time.Time { return time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC) },
		})
		if _, err := os.Stat(oldPath); err != nil {
			t.Fatalf("negative retention should keep old archive: %v", err)
		}
	})
}

func archiveJSONLine(t *testing.T, d transport.Delivery) string {
	t.Helper()
	raw, err := jsonx.Marshal(d)
	if err != nil {
		t.Fatalf("Marshal delivery: %v", err)
	}
	return string(raw)
}

func TestWALHistoryArchiveCorruptionTolerance(t *testing.T) {
	ctx := context.Background()
	at := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	good := fixedDelivery("good", at)

	t.Run("trailing-corrupt-line-tolerated", func(t *testing.T) {
		dir := t.TempDir()
		historyDir := filepath.Join(dir, "history")
		if err := os.MkdirAll(historyDir, 0o755); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}
		content := archiveJSONLine(t, good) + "\n{\"receipt\":\"torn\""
		if err := os.WriteFile(filepath.Join(historyDir, "2026-12-02.jsonl"), []byte(content), 0o600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		if err := os.WriteFile(filepath.Join(historyDir, "ignore.txt"), []byte("ignored"), 0o600); err != nil {
			t.Fatalf("WriteFile ignore: %v", err)
		}
		w := openWALForTest(t, Config{Dir: dir, HistoryRetention: -1, Now: func() time.Time { return at }})
		hist, err := w.History(ctx, time.Time{}, time.Time{})
		if err != nil {
			t.Fatalf("History with trailing corrupt line: %v", err)
		}
		if len(hist) != 1 || hist[0].Receipt != "good" {
			t.Fatalf("History = %v, want [good]", hist)
		}
	})

	t.Run("middle-corrupt-line-errors", func(t *testing.T) {
		dir := t.TempDir()
		historyDir := filepath.Join(dir, "history")
		if err := os.MkdirAll(historyDir, 0o755); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}
		second := fixedDelivery("second", at.Add(time.Minute))
		content := archiveJSONLine(t, good) + "\n{\"broken\"\n" + archiveJSONLine(t, second) + "\n"
		if err := os.WriteFile(filepath.Join(historyDir, "2026-12-02.jsonl"), []byte(content), 0o600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		w := openWALForTest(t, Config{Dir: dir, HistoryRetention: -1, Now: func() time.Time { return at }})
		if _, err := w.History(ctx, time.Time{}, time.Time{}); err == nil {
			t.Fatal("History with corrupt middle line should fail")
		}
		reader, err := OpenHistory(HistoryConfig{Dir: dir})
		if err != nil {
			t.Fatalf("OpenHistory: %v", err)
		}
		if _, err := reader.History(ctx, time.Time{}, time.Time{}); err == nil {
			t.Fatal("HistoryReader with corrupt middle line should fail")
		}
	})
}

func TestWALHistoryZeroTimeOrderingAndWindow(t *testing.T) {
	t1 := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	t2 := t1.Add(time.Hour)
	in := []transport.Delivery{
		{Receipt: "zero", Seq: 1},
		{Receipt: "t2", Seq: 2, ReceivedAt: t2},
		{Receipt: "t1-b", Seq: 4, ReceivedAt: t1},
		{Receipt: "t1-a", Seq: 3, ReceivedAt: t1},
	}
	all := normalizeHistory(in, time.Time{}, time.Time{})
	want := []string{"t1-a", "t1-b", "t2", "zero"}
	if len(all) != len(want) {
		t.Fatalf("normalizeHistory all = %d, want %d", len(all), len(want))
	}
	for i, r := range want {
		if string(all[i].Receipt) != r {
			t.Fatalf("normalizeHistory all[%d] = %q, want %q (order %v)", i, all[i].Receipt, r, all)
		}
	}
	windowed := normalizeHistory(in, t1, t2)
	if len(windowed) != 3 || windowed[0].Receipt != "t1-a" || windowed[1].Receipt != "t1-b" || windowed[2].Receipt != "t2" {
		t.Fatalf("normalizeHistory window = %v, want [t1-a t1-b t2]", windowed)
	}
	// 同 receipt 同时有零值与非零时间副本时，优先保留带时间的副本。
	dedup := normalizeHistory([]transport.Delivery{
		{Receipt: "dup", Seq: 1},
		{Receipt: "dup", Seq: 2, ReceivedAt: t1},
	}, time.Time{}, time.Time{})
	if len(dedup) != 1 || dedup[0].Seq != 2 {
		t.Fatalf("normalizeHistory dedup = %+v, want timed copy seq 2", dedup)
	}

	// 集成：归档中的零值记录只在全量读取时出现，并排在非零记录之后。
	dir := t.TempDir()
	historyDir := filepath.Join(dir, "history")
	if err := os.MkdirAll(historyDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	lines := archiveJSONLine(t, transport.Delivery{Receipt: "old-zero", Seq: 1}) + "\n" +
		archiveJSONLine(t, fixedDelivery("z-late", t2)) + "\n" +
		archiveJSONLine(t, fixedDelivery("z-early", t1)) + "\n"
	if err := os.WriteFile(filepath.Join(historyDir, "2026-12-03.jsonl"), []byte(lines), 0o600); err != nil {
		t.Fatalf("WriteFile archive: %v", err)
	}
	w := openWALForTest(t, Config{Dir: dir, HistoryRetention: -1, Now: func() time.Time { return t2 }})
	hist, err := w.History(context.Background(), time.Time{}, time.Time{})
	if err != nil {
		t.Fatalf("History: %v", err)
	}
	if len(hist) != 3 || hist[0].Receipt != "z-early" || hist[1].Receipt != "z-late" || hist[2].Receipt != "old-zero" {
		t.Fatalf("History all = %v, want [z-early z-late old-zero]", hist)
	}
	windowedHist, err := w.History(context.Background(), t1, t2)
	if err != nil {
		t.Fatalf("History windowed: %v", err)
	}
	if len(windowedHist) != 2 || windowedHist[0].Receipt != "z-early" || windowedHist[1].Receipt != "z-late" {
		t.Fatalf("History windowed = %v, want [z-early z-late]", windowedHist)
	}
}

func TestWALContextCancellationHistory(t *testing.T) {
	w := openWALForTest(t, Config{HistoryDir: "-"})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := w.History(ctx, time.Time{}, time.Time{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("History(canceled) = %v, want context.Canceled", err)
	}
	reader, err := OpenHistory(HistoryConfig{Dir: w.dir})
	if err != nil {
		t.Fatalf("OpenHistory: %v", err)
	}
	if _, err := reader.History(ctx, time.Time{}, time.Time{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("HistoryReader.History(canceled) = %v, want context.Canceled", err)
	}
}

var _ spool.Historian = (*WAL)(nil)
