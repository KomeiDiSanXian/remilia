package wal

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func soakWALDelivery(receipt string, payloadSize int, receivedAt time.Time) transport.Delivery {
	payload := bytes.Repeat([]byte("w"), payloadSize)
	return transport.Delivery{
		Receipt:    transport.Receipt(receipt),
		ReceivedAt: receivedAt,
		Raw:        transport.RawEvent{Payload: payload},
	}
}

// TestWALSoakCompactionAndHistoryBounds 覆盖 WAL 持续 append/commit 下的
// 压缩、历史归档与保留期边界：固定 96 条带时间戳记录，compactBytes 很小以
// 强制反复压缩；不变量：wal.log 被回收为 0 字节、内存 entries 清空、
// 历史文件完整归档 96 条、超过保留期的旧归档在打开时删除。
func TestWALSoakCompactionAndHistoryBounds(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	historyDir := filepath.Join(dir, "history")
	if err := os.MkdirAll(historyDir, 0o755); err != nil {
		t.Fatalf("MkdirAll history: %v", err)
	}
	oldLine, err := jsonx.Marshal(soakWALDelivery("old", 8, time.Date(2025, 12, 1, 0, 0, 0, 0, time.UTC)))
	if err != nil {
		t.Fatalf("marshal old: %v", err)
	}
	recentLine, err := jsonx.Marshal(soakWALDelivery("recent", 8, time.Date(2026, 1, 9, 0, 0, 0, 0, time.UTC)))
	if err != nil {
		t.Fatalf("marshal recent: %v", err)
	}
	oldPath := filepath.Join(historyDir, "2025-12-01.jsonl")
	recentPath := filepath.Join(historyDir, "2026-01-09.jsonl")
	if err := os.WriteFile(oldPath, append(oldLine, '\n'), 0o600); err != nil {
		t.Fatalf("write old history: %v", err)
	}
	if err := os.WriteFile(recentPath, append(recentLine, '\n'), 0o600); err != nil {
		t.Fatalf("write recent history: %v", err)
	}

	now := time.Date(2026, 1, 10, 12, 0, 0, 0, time.UTC)
	cfg := Config{
		Dir:              dir,
		HistoryDir:       historyDir,
		HistoryRetention: 48 * time.Hour,
		Now:              func() time.Time { return now },
	}
	w, err := OpenConfig(cfg)
	if err != nil {
		t.Fatalf("OpenConfig: %v", err)
	}
	t.Cleanup(func() { _ = w.Close() })
	if _, err := os.Stat(oldPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expired history file retained: %v", err)
	}
	if _, err := os.Stat(recentPath); err != nil {
		t.Fatalf("recent history file removed: %v", err)
	}
	w.mu.Lock()
	w.compactBytes = 4 << 10
	w.maxBytes = 1 << 20
	w.mu.Unlock()

	const n = 96
	for i := range n {
		receipt := fmt.Sprintf("soak-%03d", i)
		if _, err := w.Append(ctx, soakWALDelivery(receipt, 256, now)); err != nil {
			t.Fatalf("Append(%s): %v", receipt, err)
		}
		if err := w.Commit(ctx, transport.Receipt(receipt)); err != nil {
			t.Fatalf("Commit(%s): %v", receipt, err)
		}
	}
	stats := w.Stats()
	if stats.Pending != 0 || stats.Committed != n {
		t.Fatalf("stats = %+v, want pending=0 committed=%d", stats, n)
	}
	w.mu.Lock()
	entries, receipts, logBytes := len(w.entries), len(w.byReceipt), w.logBytes
	compactThreshold := w.compactBytes
	w.mu.Unlock()
	if entries != receipts {
		t.Fatalf("entries=%d receipts=%d, want equal", entries, receipts)
	}
	if logBytes >= compactThreshold {
		t.Fatalf("logBytes = %d, want < compactBytes %d after interleaved append/commit", logBytes, compactThreshold)
	}
	info, err := os.Stat(filepath.Join(dir, "wal.log"))
	if err != nil {
		t.Fatalf("stat wal.log: %v", err)
	}
	if info.Size() != logBytes {
		t.Fatalf("wal.log size = %d, want %d", info.Size(), logBytes)
	}

	// 再追加一批未提交记录后统一提交：全部可回收，压缩必须把日志清空。
	const batch = 32
	for i := range batch {
		receipt := fmt.Sprintf("batch-%02d", i)
		if _, err := w.Append(ctx, soakWALDelivery(receipt, 256, now)); err != nil {
			t.Fatalf("Append(%s): %v", receipt, err)
		}
	}
	for i := range batch {
		if err := w.Commit(ctx, transport.Receipt(fmt.Sprintf("batch-%02d", i))); err != nil {
			t.Fatalf("Commit(batch-%02d): %v", i, err)
		}
	}
	w.mu.Lock()
	entries, receipts, logBytes = len(w.entries), len(w.byReceipt), w.logBytes
	w.mu.Unlock()
	if entries != 0 || receipts != 0 || logBytes != 0 {
		t.Fatalf("after full compaction entries=%d receipts=%d logBytes=%d, want 0/0/0", entries, receipts, logBytes)
	}
	info, err = os.Stat(filepath.Join(dir, "wal.log"))
	if err != nil {
		t.Fatalf("stat wal.log: %v", err)
	}
	if info.Size() != 0 {
		t.Fatalf("wal.log size = %d, want 0 after full compaction", info.Size())
	}
	historyRaw, err := os.ReadFile(filepath.Join(historyDir, "2026-01-10.jsonl"))
	if err != nil {
		t.Fatalf("read archived history: %v", err)
	}
	if got := bytes.Count(historyRaw, []byte("\n")); got != n+batch {
		t.Fatalf("archived lines = %d, want %d", got, n+batch)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// 推进时钟后重新打开，保留期裁剪必须删除全部过期归档文件。
	now = now.Add(30 * 24 * time.Hour)
	reopened, err := OpenConfig(cfg)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = reopened.Close() }()
	entriesInHistory, err := os.ReadDir(historyDir)
	if err != nil {
		t.Fatalf("ReadDir history: %v", err)
	}
	for _, ent := range entriesInHistory {
		if strings.HasSuffix(ent.Name(), ".jsonl") {
			t.Fatalf("expired history file %s retained after reopen", ent.Name())
		}
	}
}

// TestWALSoakBacklogQuotaAndRecovery 覆盖未提交 backlog 达到磁盘配额上限后的
// 背压与恢复：不变量：ErrQuotaExceeded 出现前未提交记录数/日志大小不超过
// maxBytes；按顺序提交 backlog 后 Pending 清零、Replay 为空，提高配额后
// 追加成功且 Seq 连续。
func TestWALSoakBacklogQuotaAndRecovery(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	w, err := Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = w.Close() }()
	const limit = 32 << 10
	w.mu.Lock()
	w.maxBytes = limit
	w.compactBytes = 1 << 30 // 禁用压缩，确保在配额边界观察 backlog
	w.mu.Unlock()

	var receipts []transport.Receipt
	hitQuota := false
	for i := range 200 {
		receipt := transport.Receipt(fmt.Sprintf("backlog-%03d", i))
		_, err := w.Append(ctx, soakWALDelivery(string(receipt), 1<<10, time.Time{}))
		if errors.Is(err, ErrQuotaExceeded) {
			hitQuota = true
			break
		}
		if err != nil {
			t.Fatalf("Append(%s): %v", receipt, err)
		}
		receipts = append(receipts, receipt)
	}
	if !hitQuota || len(receipts) == 0 {
		t.Fatalf("quota test: hitQuota=%v accepted=%d", hitQuota, len(receipts))
	}
	stats := w.Stats()
	if stats.Pending != uint64(len(receipts)) {
		t.Fatalf("pending = %d, want %d", stats.Pending, len(receipts))
	}
	w.mu.Lock()
	logBytes := w.logBytes
	w.mu.Unlock()
	if logBytes > limit {
		t.Fatalf("logBytes = %d, exceeds maxBytes %d", logBytes, limit)
	}
	if info, err := os.Stat(filepath.Join(dir, "wal.log")); err != nil || info.Size() > limit {
		t.Fatalf("wal.log size = %v (err=%v), exceeds maxBytes %d", info, err, limit)
	}

	for _, receipt := range receipts {
		if err := w.Commit(ctx, receipt); err != nil {
			t.Fatalf("Commit(%s): %v", receipt, err)
		}
	}
	if stats := w.Stats(); stats.Pending != 0 {
		t.Fatalf("pending after commit drain = %d, want 0", stats.Pending)
	}
	ch, err := w.Replay(ctx)
	if err != nil {
		t.Fatalf("Replay: %v", err)
	}
	for range ch {
		t.Fatal("unexpected pending delivery after full commit")
	}

	// 提高配额并向已提交日志追加，确认配额拒绝后状态可恢复且 Seq 连续。
	w.mu.Lock()
	w.maxBytes = 2 << 20
	w.mu.Unlock()
	after, err := w.Append(ctx, soakWALDelivery("after-recovery", 512, time.Time{}))
	if err != nil {
		t.Fatalf("Append after recovery: %v", err)
	}
	if after.Seq != uint64(len(receipts))+1 {
		t.Fatalf("seq after recovery = %d, want %d", after.Seq, len(receipts)+1)
	}
	if err := w.Commit(ctx, after.Receipt); err != nil {
		t.Fatalf("Commit after recovery: %v", err)
	}
	if stats := w.Stats(); stats.Pending != 0 {
		t.Fatalf("pending after recovery commit = %d, want 0", stats.Pending)
	}
}
