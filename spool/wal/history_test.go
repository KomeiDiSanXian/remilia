package wal

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

// fixedDelivery 构造带显式入口时间的记录，避免依赖墙钟。
func fixedDelivery(receipt string, at time.Time) transport.Delivery {
	return transport.Delivery{
		Receipt:    transport.Receipt(receipt),
		Raw:        transport.RawEvent{Payload: []byte(receipt)},
		ReceivedAt: at,
	}
}

func openTestWAL(t *testing.T, dir string, now time.Time) *WAL {
	t.Helper()
	w, err := OpenConfig(Config{
		Dir:              dir,
		HistoryRetention: 30 * 24 * time.Hour,
		Now:              func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("OpenConfig: %v", err)
	}
	t.Cleanup(func() { _ = w.Close() })
	return w
}

// #231：压缩时先把已提交记录写入按天归档，再回收；History 不改变水位。
func TestArchiveOnCompactionAndHistoryWindow(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	w := openTestWAL(t, dir, now)
	w.setTestCompactBytes(1)
	w.setTestMaxBytes(1 << 30)

	day1 := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	day2 := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
	for i, at := range []time.Time{day1, day1.Add(time.Minute), day2, day2.Add(time.Minute)} {
		if _, err := w.Append(ctx, fixedDelivery("r-"+string(rune('0'+i)), at)); err != nil {
			t.Fatalf("Append %d: %v", i, err)
		}
		if err := w.Commit(ctx, transport.Receipt("r-"+string(rune('0'+i)))); err != nil {
			t.Fatalf("Commit %d: %v", i, err)
		}
	}
	// 压缩后内存与 wal.log 都应清空，归档按 UTC 日期落盘。
	w.mu.Lock()
	entries, logBytes, committedSeq, nextSeq := len(w.entries), w.logBytes, w.committedSeq, w.nextSeq
	w.mu.Unlock()
	if entries != 0 || logBytes != 0 {
		t.Fatalf("after compaction entries=%d logBytes=%d, want 0/0", entries, logBytes)
	}
	for _, day := range []string{"2026-12-01", "2026-12-02"} {
		path := filepath.Join(dir, "history", day+".jsonl")
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("archive %s: %v", day, err)
		}
		if info.Size() == 0 {
			t.Fatalf("archive %s is empty", day)
		}
	}

	items, err := w.History(ctx, day1, day1.Add(23*time.Hour))
	if err != nil {
		t.Fatalf("History: %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("History(day1) = %d items, want 2", len(items))
	}
	for i, want := range []string{"r-0", "r-1"} {
		if string(items[i].Receipt) != want {
			t.Fatalf("History(day1)[%d] = %q, want %q", i, items[i].Receipt, want)
		}
	}
	all, err := w.History(ctx, day1, day2.Add(23*time.Hour))
	if err != nil {
		t.Fatalf("History(all): %v", err)
	}
	if len(all) != 4 {
		t.Fatalf("History(all) = %d items, want 4", len(all))
	}
	// 读取历史绝不能推进 commit 水位或回收内存。
	w.mu.Lock()
	afterEntries, afterLog, afterCommitted, afterNext := len(w.entries), w.logBytes, w.committedSeq, w.nextSeq
	w.mu.Unlock()
	if afterEntries != entries || afterLog != logBytes || afterCommitted != committedSeq || afterNext != nextSeq {
		t.Fatalf("History changed spool state: entries=%d/%d log=%d/%d committed=%d/%d next=%d/%d",
			afterEntries, entries, afterLog, logBytes, afterCommitted, committedSeq, afterNext, nextSeq)
	}
	// commit.json 也不能被改写。
	commitPath := filepath.Join(dir, "commit.json")
	commitBefore, err := os.ReadFile(commitPath)
	if err != nil {
		t.Fatalf("ReadFile commit: %v", err)
	}
	if _, err := w.History(ctx, day1, day2.Add(23*time.Hour)); err != nil {
		t.Fatalf("History again: %v", err)
	}
	commitAfter, err := os.ReadFile(commitPath)
	if err != nil {
		t.Fatalf("ReadFile commit: %v", err)
	}
	if !bytes.Equal(commitBefore, commitAfter) {
		t.Fatalf("History rewrote commit.json: %s -> %s", commitBefore, commitAfter)
	}

	// 未压缩的未提交记录也必须出现在历史里（与归档合并）。
	if _, err := w.Append(ctx, fixedDelivery("pending", day2.Add(time.Hour))); err != nil {
		t.Fatalf("Append pending: %v", err)
	}
	withPending, err := w.History(ctx, day2, day2.Add(23*time.Hour))
	if err != nil {
		t.Fatalf("History with pending: %v", err)
	}
	if len(withPending) != 3 {
		t.Fatalf("History with pending = %d items, want 3", len(withPending))
	}
}

// #231：只读 HistoryReader 可以在 WAL 打开时读取，且不修改任何文件。
func TestHistoryReaderWhileOpen(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	w := openTestWAL(t, dir, time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC))
	at := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	for i := range 3 {
		d := fixedDelivery("snap-"+string(rune('0'+i)), at.Add(time.Duration(i)*time.Minute))
		if _, err := w.Append(ctx, d); err != nil {
			t.Fatalf("Append: %v", err)
		}
	}
	logBefore := walLogSize(t, dir)

	reader, err := OpenHistory(HistoryConfig{Dir: dir})
	if err != nil {
		t.Fatalf("OpenHistory: %v", err)
	}
	items, err := reader.History(ctx, at, at.Add(time.Hour))
	if err != nil {
		t.Fatalf("History: %v", err)
	}
	if len(items) != 3 {
		t.Fatalf("History = %d items, want 3", len(items))
	}
	if got := walLogSize(t, dir); got != logBefore {
		t.Fatalf("read-only history changed wal.log: %d -> %d", logBefore, got)
	}

	// 目录不存在必须报错，避免误把空报告当成有效回放。
	if _, err := OpenHistory(HistoryConfig{Dir: filepath.Join(dir, "missing")}); err == nil {
		t.Fatal("OpenHistory should fail for missing dir")
	}
}

// #231：保留窗口只删除完全过期的归档文件。
func TestHistoryRetentionPrunesOldArchives(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	historyDir := filepath.Join(dir, "history")
	if err := os.MkdirAll(historyDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	for _, day := range []string{"2026-11-01", "2026-12-09", "2026-12-10"} {
		if err := os.WriteFile(filepath.Join(historyDir, day+".jsonl"), []byte("{}\n"), 0o600); err != nil {
			t.Fatalf("WriteFile %s: %v", day, err)
		}
	}
	if err := os.WriteFile(filepath.Join(historyDir, "keep.txt"), []byte("x"), 0o600); err != nil {
		t.Fatalf("WriteFile keep.txt: %v", err)
	}
	openTestWAL(t, dir, now)
	if _, err := os.Stat(filepath.Join(historyDir, "2026-11-01.jsonl")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("old archive should be pruned, got %v", err)
	}
	for _, name := range []string{"2026-12-09.jsonl", "2026-12-10.jsonl", "keep.txt"} {
		if _, err := os.Stat(filepath.Join(historyDir, name)); err != nil {
			t.Fatalf("%s should be kept: %v", name, err)
		}
	}
}

// #231：Append 在 ReceivedAt 为零时填充入口时间。
func TestAppendSetsReceivedAt(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 11, 1, 2, 3, 0, time.UTC)
	w := openTestWAL(t, t.TempDir(), now)
	items, err := w.Read(ctx, "")
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if len(items) != 0 {
		t.Fatalf("unexpected items: %d", len(items))
	}
	if _, err := w.Append(ctx, delivery("a")); err != nil {
		t.Fatalf("Append: %v", err)
	}
	items, err = w.Read(ctx, "")
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("items = %d, want 1", len(items))
	}
	if !items[0].ReceivedAt.Equal(now) {
		t.Fatalf("ReceivedAt = %v, want %v", items[0].ReceivedAt, now)
	}
}
