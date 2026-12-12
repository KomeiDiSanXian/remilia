package wal

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func delivery(receipt string) transport.Delivery {
	return transport.Delivery{
		Receipt: transport.Receipt(receipt),
		Raw:     transport.RawEvent{Payload: []byte(receipt)},
	}
}

func TestAppendDedupReopen(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	w, err := Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if _, err := w.Append(ctx, delivery("a")); err != nil {
		t.Fatalf("Append a: %v", err)
	}
	if _, err := w.Append(ctx, delivery("b")); err != nil {
		t.Fatalf("Append b: %v", err)
	}
	if _, err := w.Append(ctx, delivery("a")); err != nil {
		t.Fatalf("Append duplicate: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	w, err = Open(dir)
	if err != nil {
		t.Fatalf("Reopen: %v", err)
	}
	defer w.Close()
	items, err := w.Read(ctx, "")
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("len(items) = %d, want 2", len(items))
	}
	if items[0].Seq != 1 || items[1].Seq != 2 {
		t.Fatalf("unexpected seq: %d %d", items[0].Seq, items[1].Seq)
	}
	if _, err := w.Append(ctx, delivery("c")); err != nil {
		t.Fatalf("Append c: %v", err)
	}
	items, err = w.Read(ctx, "2")
	if err != nil {
		t.Fatalf("Read after append: %v", err)
	}
	if len(items) != 1 || items[0].Receipt != "c" || items[0].Seq != 3 {
		t.Fatalf("unexpected delivery: %+v", items)
	}
}

func TestCommitReplayReopen(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	w, err := Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	for _, r := range []string{"a", "b", "c"} {
		if _, err := w.Append(ctx, delivery(r)); err != nil {
			t.Fatalf("Append(%s): %v", r, err)
		}
	}
	if err := w.Commit(ctx, "a"); err != nil {
		t.Fatalf("Commit a: %v", err)
	}
	if err := w.Commit(ctx, "b"); err != nil {
		t.Fatalf("Commit b: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	w, err = Open(dir)
	if err != nil {
		t.Fatalf("Reopen: %v", err)
	}
	defer w.Close()
	ch, err := w.Replay(ctx)
	if err != nil {
		t.Fatalf("Replay: %v", err)
	}
	var got []transport.Receipt
	for d := range ch {
		got = append(got, d.Receipt)
	}
	if len(got) != 1 || got[0] != "c" {
		t.Fatalf("unexpected replay: %v", got)
	}
	if err := w.Commit(ctx, "c"); err != nil {
		t.Fatalf("Commit c: %v", err)
	}
	ch, err = w.Replay(ctx)
	if err != nil {
		t.Fatalf("Replay after commit: %v", err)
	}
	for range ch {
		t.Fatal("expected no pending deliveries")
	}
}

func TestOutOfOrderCommit(t *testing.T) {
	ctx := context.Background()
	w, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer w.Close()
	for _, r := range []string{"a", "b", "c"} {
		if _, err := w.Append(ctx, delivery(r)); err != nil {
			t.Fatalf("Append(%s): %v", r, err)
		}
	}
	if err := w.Commit(ctx, "c"); err != nil {
		t.Fatalf("Commit c: %v", err)
	}
	ch, err := w.Replay(ctx)
	if err != nil {
		t.Fatalf("Replay: %v", err)
	}
	var got []transport.Receipt
	for d := range ch {
		got = append(got, d.Receipt)
	}
	if len(got) != 2 || got[0] != "a" || got[1] != "b" {
		t.Fatalf("after out-of-order commit c, replay = %v, want [a b]", got)
	}
	if stats := w.Stats(); stats.Pending != 2 {
		t.Fatalf("pending = %d, want 2", stats.Pending)
	}
	if err := w.Commit(ctx, "a"); err != nil {
		t.Fatalf("Commit a: %v", err)
	}
	ch, err = w.Replay(ctx)
	if err != nil {
		t.Fatalf("Replay after a: %v", err)
	}
	got = got[:0]
	for d := range ch {
		got = append(got, d.Receipt)
	}
	if len(got) != 1 || got[0] != "b" {
		t.Fatalf("after commit a, replay = %v, want [b]", got)
	}
	if err := w.Commit(ctx, "b"); err != nil {
		t.Fatalf("Commit b: %v", err)
	}
	ch, err = w.Replay(ctx)
	if err != nil {
		t.Fatalf("Replay after b: %v", err)
	}
	for range ch {
		t.Fatal("expected no pending deliveries")
	}
}

func TestTruncatedTail(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	w, err := Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if _, err := w.Append(ctx, delivery("a")); err != nil {
		t.Fatalf("Append a: %v", err)
	}
	if _, err := w.Append(ctx, delivery("b")); err != nil {
		t.Fatalf("Append b: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	path := filepath.Join(dir, "wal.log")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if err := os.Truncate(path, info.Size()-3); err != nil {
		t.Fatalf("Truncate: %v", err)
	}

	w, err = Open(dir)
	if err != nil {
		t.Fatalf("Open after truncate: %v", err)
	}
	defer w.Close()
	items, err := w.Read(ctx, "")
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if len(items) != 1 || items[0].Receipt != "a" {
		t.Fatalf("unexpected items: %+v", items)
	}
	if _, err := w.Append(ctx, delivery("c")); err != nil {
		t.Fatalf("Append c: %v", err)
	}
	items, err = w.Read(ctx, "")
	if err != nil {
		t.Fatalf("Read after append: %v", err)
	}
	if len(items) != 2 || items[1].Receipt != "c" || items[1].Seq != 2 {
		t.Fatalf("unexpected items after append: %+v", items)
	}
}

func TestClosed(t *testing.T) {
	ctx := context.Background()
	w, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := w.Append(ctx, delivery("a")); err != ErrClosed {
		t.Fatalf("Append after close = %v, want ErrClosed", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}

func TestEmptyReceipt(t *testing.T) {
	w, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer w.Close()
	if _, err := w.Append(context.Background(), transport.Delivery{}); err != ErrEmptyReceipt {
		t.Fatalf("Append empty receipt = %v, want ErrEmptyReceipt", err)
	}
}

func TestConcurrentAppendUniqueAndReplay(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	w, err := Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	const n = 256
	var wg sync.WaitGroup
	seqs := make(chan uint64, n)
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			stored, err := w.Append(ctx, delivery(fmt.Sprintf("r-%d", i)))
			if err != nil {
				errs <- err
				return
			}
			seqs <- stored.Seq
		}(i)
	}
	wg.Wait()
	close(seqs)
	close(errs)
	for err := range errs {
		t.Fatalf("Append: %v", err)
	}
	seen := make(map[uint64]bool, n)
	for seq := range seqs {
		if seen[seq] {
			t.Fatalf("duplicate seq %d", seq)
		}
		seen[seq] = true
	}
	if len(seen) != n {
		t.Fatalf("unique seqs = %d, want %d", len(seen), n)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	w, err = Open(dir)
	if err != nil {
		t.Fatalf("Reopen: %v", err)
	}
	defer w.Close()
	ch, err := w.Replay(ctx)
	if err != nil {
		t.Fatalf("Replay: %v", err)
	}
	count := 0
	for range ch {
		count++
	}
	if count != n {
		t.Fatalf("replayed = %d, want %d", count, n)
	}
}

// #200：appendCh 满（flusher 卡在 fsync）时，Append 必须响应 ctx 取消，
// 而不是一直等队列腾空。
func TestAppendCancelWhileQueueFull(t *testing.T) {
	// 不启动 flusher，直接把队列塞满后验证取消路径。
	w := &WAL{
		byReceipt: make(map[transport.Receipt]*entry),
		appendCh:  make(chan *appendRequest, 1),
		stopCh:    make(chan struct{}),
	}
	w.appendCh <- &appendRequest{delivery: delivery("occupied"), result: make(chan appendResult, 1)}

	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		close(started)
		_, err := w.Append(ctx, delivery("blocked"))
		done <- err
	}()
	<-started
	// 让 Append 走到 select 的发送分支后再取消。
	time.Sleep(20 * time.Millisecond)
	cancel()

	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Append err = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Append blocked on full queue despite canceled context (#200)")
	}
}

// largeDelivery 构造带指定 payload 大小的 delivery，便于把 WAL 写到回收阈值。
func largeDelivery(receipt string, size int) transport.Delivery {
	d := delivery(receipt)
	d.Raw.Payload = bytes.Repeat([]byte("x"), size)
	return d
}

// commitAll 按 Seq 顺序提交 receipt("r-<i>") 形式的记录。
func commitAll(t *testing.T, w *WAL, n int) {
	t.Helper()
	ctx := context.Background()
	for i := 0; i < n; i++ {
		if err := w.Commit(ctx, transport.Receipt(fmt.Sprintf("r-%d", i))); err != nil {
			t.Fatalf("Commit(r-%d): %v", i, err)
		}
	}
}

func walLogSize(t *testing.T, dir string) int64 {
	t.Helper()
	info, err := os.Stat(filepath.Join(dir, "wal.log"))
	if err != nil {
		t.Fatalf("Stat wal.log: %v", err)
	}
	return info.Size()
}

// #213：大量追加并全部提交后，entries/byReceipt/wal.log 都必须被回收；
// 清空日志后重开，Seq 仍从持久化水位之后继续。
func TestCommittedRecordsReclaimed(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	w, err := Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	// 调小阈值，让测试中的提交能触发多次压缩；阈值小于单条记录，
	// 保证最后一次提交也能把仅剩的已提交记录回收干净。
	w.mu.Lock()
	w.compactBytes = 1 << 10
	w.maxBytes = 1 << 20
	w.mu.Unlock()

	const n = 64
	for i := 0; i < n; i++ {
		if _, err := w.Append(ctx, largeDelivery(fmt.Sprintf("r-%d", i), 4<<10)); err != nil {
			t.Fatalf("Append(r-%d): %v", i, err)
		}
	}
	if size := walLogSize(t, dir); size < int64(n*4<<10) {
		t.Fatalf("wal.log = %d bytes, want at least %d before commit", size, n*4<<10)
	}
	commitAll(t, w, n)

	w.mu.Lock()
	entries, receipts, logBytes := len(w.entries), len(w.byReceipt), w.logBytes
	w.mu.Unlock()
	if entries != 0 || receipts != 0 {
		t.Fatalf("committed entries retained: entries=%d byReceipt=%d", entries, receipts)
	}
	if logBytes != 0 {
		t.Fatalf("logBytes = %d, want 0 after reclaim", logBytes)
	}
	if size := walLogSize(t, dir); size != 0 {
		t.Fatalf("wal.log = %d bytes, want 0 after reclaim", size)
	}
	if stats := w.Stats(); stats.Pending != 0 {
		t.Fatalf("pending = %d, want 0", stats.Pending)
	}

	// 日志清空后不能复用已提交的 Seq：commit.json 的 next 必须生效。
	stored, err := w.Append(ctx, delivery("after"))
	if err != nil {
		t.Fatalf("Append after reclaim: %v", err)
	}
	if stored.Seq != n+1 {
		t.Fatalf("seq after reclaim = %d, want %d", stored.Seq, n+1)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	w, err = Open(dir)
	if err != nil {
		t.Fatalf("Reopen: %v", err)
	}
	defer w.Close()
	items, err := w.Read(ctx, "")
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if len(items) != 1 || items[0].Receipt != "after" || items[0].Seq != n+1 {
		t.Fatalf("after reopen = %+v, want receipt=after seq=%d", items, n+1)
	}
}

// #213：压缩只能回收水位以内的记录，未提交记录必须保留且能在重开后 replay。
func TestCompactionKeepsUncommittedAcrossReopen(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	w, err := Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	w.mu.Lock()
	w.compactBytes = 16 << 10
	w.maxBytes = 1 << 20
	w.mu.Unlock()

	const total, committed = 40, 32
	for i := 0; i < total; i++ {
		if _, err := w.Append(ctx, largeDelivery(fmt.Sprintf("r-%d", i), 2<<10)); err != nil {
			t.Fatalf("Append(r-%d): %v", i, err)
		}
	}
	commitAll(t, w, committed)

	w.mu.Lock()
	remaining, receipts := len(w.entries), len(w.byReceipt)
	w.mu.Unlock()
	if remaining >= total {
		t.Fatalf("entries = %d, want < %d after compaction", remaining, total)
	}
	if remaining < total-committed {
		t.Fatalf("entries = %d, want at least %d uncommitted records", remaining, total-committed)
	}
	if receipts != remaining {
		t.Fatalf("byReceipt = %d, want %d", receipts, remaining)
	}
	if stats := w.Stats(); stats.Pending != total-committed {
		t.Fatalf("pending = %d, want %d", stats.Pending, total-committed)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	w, err = Open(dir)
	if err != nil {
		t.Fatalf("Reopen: %v", err)
	}
	defer w.Close()
	if stats := w.Stats(); stats.Pending != total-committed {
		t.Fatalf("pending after reopen = %d, want %d", stats.Pending, total-committed)
	}
	ch, err := w.Replay(ctx)
	if err != nil {
		t.Fatalf("Replay: %v", err)
	}
	var got []string
	for d := range ch {
		got = append(got, string(d.Receipt))
	}
	if len(got) != total-committed {
		t.Fatalf("replayed = %d, want %d (%v)", len(got), total-committed, got)
	}
	for i, receipt := range got {
		want := fmt.Sprintf("r-%d", committed+i)
		if receipt != want {
			t.Fatalf("replay[%d] = %s, want %s", i, receipt, want)
		}
	}
	stored, err := w.Append(ctx, delivery("after"))
	if err != nil {
		t.Fatalf("Append after reopen: %v", err)
	}
	if stored.Seq != total+1 {
		t.Fatalf("seq after reopen = %d, want %d", stored.Seq, total+1)
	}
}

// #213：未提交记录占满配额时返回 ErrQuotaExceeded，且不能产生 Seq 空洞。
func TestAppendQuotaExceeded(t *testing.T) {
	ctx := context.Background()
	w, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer w.Close()
	w.mu.Lock()
	w.maxBytes = 8 << 10
	w.compactBytes = 1 << 30 // 不触发压缩，模拟消费端长期不 commit
	w.mu.Unlock()

	if _, err := w.Append(ctx, largeDelivery("r-0", 4<<10)); err != nil {
		t.Fatalf("Append r-0: %v", err)
	}
	if _, err := w.Append(ctx, largeDelivery("r-1", 4<<10)); !errors.Is(err, ErrQuotaExceeded) {
		t.Fatalf("Append over quota = %v, want ErrQuotaExceeded", err)
	}
	ch, err := w.Replay(ctx)
	if err != nil {
		t.Fatalf("Replay: %v", err)
	}
	count := 0
	for range ch {
		count++
	}
	if count != 1 {
		t.Fatalf("replay after quota rejection = %d, want 1", count)
	}

	// 配额恢复后，被拒绝的记录不得留下空洞：新记录应拿到连续 Seq。
	w.mu.Lock()
	w.maxBytes = 1 << 20
	w.mu.Unlock()
	stored, err := w.Append(ctx, largeDelivery("r-1", 4<<10))
	if err != nil {
		t.Fatalf("Append after quota increase: %v", err)
	}
	if stored.Seq != 2 {
		t.Fatalf("seq after quota rejection = %d, want 2", stored.Seq)
	}
}

// #213：追加触发配额时应先回收已提交记录，而不是直接拒绝。
func TestAppendAtQuotaReclaimsCommitted(t *testing.T) {
	ctx := context.Background()
	w, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer w.Close()
	w.mu.Lock()
	w.maxBytes = 16 << 10
	w.compactBytes = 1 << 30 // 提交时不压缩，强制走配额回收路径
	w.mu.Unlock()

	for _, r := range []string{"r-0", "r-1"} {
		if _, err := w.Append(ctx, largeDelivery(r, 4<<10)); err != nil {
			t.Fatalf("Append(%s): %v", r, err)
		}
	}
	if err := w.Commit(ctx, "r-0"); err != nil {
		t.Fatalf("Commit r-0: %v", err)
	}
	// 第三次追加会超过配额；压缩已提交的 r-0 后应成功。
	if _, err := w.Append(ctx, largeDelivery("r-2", 4<<10)); err != nil {
		t.Fatalf("Append at quota: %v", err)
	}
	w.mu.Lock()
	entries, receipts, logBytes := len(w.entries), len(w.byReceipt), w.logBytes
	limit := w.maxBytes
	w.mu.Unlock()
	if entries != 2 || receipts != 2 {
		t.Fatalf("entries=%d byReceipt=%d, want 2 (r-1, r-2)", entries, receipts)
	}
	if logBytes > limit {
		t.Fatalf("logBytes = %d, want <= quota %d", logBytes, limit)
	}
}

// #213：重启时应回收旧日志中已提交的记录，且 Seq 继续单调递增。
func TestOpenReclaimsCommittedRecords(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	w, err := Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	w.mu.Lock()
	w.compactBytes = 1 << 30 // 关闭提交时压缩，模拟旧版本留下的日志
	w.maxBytes = 1 << 40
	w.mu.Unlock()

	const n = 24
	for i := 0; i < n; i++ {
		if _, err := w.Append(ctx, largeDelivery(fmt.Sprintf("r-%d", i), 64<<10)); err != nil {
			t.Fatalf("Append(r-%d): %v", i, err)
		}
	}
	commitAll(t, w, n)
	w.mu.Lock()
	entries := len(w.entries)
	w.mu.Unlock()
	if entries != n {
		t.Fatalf("entries = %d, want %d with compaction disabled", entries, n)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// 默认阈值下重开：已提交记录超过 1MiB，应在 Open 时被回收。
	w, err = Open(dir)
	if err != nil {
		t.Fatalf("Reopen: %v", err)
	}
	defer w.Close()
	w.mu.Lock()
	entries, logBytes := len(w.entries), w.logBytes
	w.mu.Unlock()
	if entries != 0 || logBytes != 0 {
		t.Fatalf("after reopen entries=%d logBytes=%d, want 0/0", entries, logBytes)
	}
	stored, err := w.Append(ctx, delivery("after"))
	if err != nil {
		t.Fatalf("Append after reopen: %v", err)
	}
	if stored.Seq != n+1 {
		t.Fatalf("seq after reopen = %d, want %d", stored.Seq, n+1)
	}
}

// #213：Open 必须能从压缩中断留下的 wal.log.bak 恢复，并清理 tmp/bak 残留。
func TestRecoverInterruptedCompactionFiles(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	w, err := Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	for _, r := range []string{"a", "b"} {
		if _, err := w.Append(ctx, delivery(r)); err != nil {
			t.Fatalf("Append(%s): %v", r, err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	logPath := filepath.Join(dir, "wal.log")

	// 模拟崩溃：旧日志已 rename 为 bak，新日志尚未换入。
	if err := os.Rename(logPath, logPath+".bak"); err != nil {
		t.Fatalf("rename log to bak: %v", err)
	}
	if err := os.WriteFile(logPath+".tmp", []byte("partial"), 0o600); err != nil {
		t.Fatalf("write tmp: %v", err)
	}
	w, err = Open(dir)
	if err != nil {
		t.Fatalf("Open after interrupted compact: %v", err)
	}
	items, err := w.Read(ctx, "")
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("recovered items = %d, want 2", len(items))
	}
	for _, leftover := range []string{logPath + ".bak", logPath + ".tmp"} {
		if _, err := os.Stat(leftover); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("leftover %s not cleaned up: %v", leftover, err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close after recover: %v", err)
	}

	// 模拟崩溃：新日志已换入，但 bak/tmp 尚未清理；wal.log 必须是权威文件。
	w, err = Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if _, err := w.Append(ctx, delivery("c")); err != nil {
		t.Fatalf("Append c: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := os.WriteFile(logPath+".bak", []byte("stale"), 0o600); err != nil {
		t.Fatalf("write stale bak: %v", err)
	}
	if err := os.WriteFile(logPath+".tmp", []byte("stale"), 0o600); err != nil {
		t.Fatalf("write stale tmp: %v", err)
	}
	w, err = Open(dir)
	if err != nil {
		t.Fatalf("Open with stale leftovers: %v", err)
	}
	defer w.Close()
	items, err = w.Read(ctx, "")
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if len(items) != 3 {
		t.Fatalf("items = %d, want 3", len(items))
	}
	for _, leftover := range []string{logPath + ".bak", logPath + ".tmp"} {
		if _, err := os.Stat(leftover); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("leftover %s not cleaned up: %v", leftover, err)
		}
	}
}

// TestWALUncommittedHeadDoesNotBlockReclaim 覆盖 #261：一个永远不提交的早期记录
// 不能钉住后续已提交记录的回收；配额压力下仍能追加，重启后只重放未提交记录。
func TestWALUncommittedHeadDoesNotBlockReclaim(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	w, err := Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	w.mu.Lock()
	w.maxBytes = 24 << 10
	w.compactBytes = 1 << 30 // 关闭提交时压缩，强制走配额回收路径
	w.mu.Unlock()

	for _, r := range []string{"bad", "ok1", "ok2", "ok3"} {
		if _, err := w.Append(ctx, largeDelivery(r, 4<<10)); err != nil {
			t.Fatalf("Append(%s): %v", r, err)
		}
	}
	for _, r := range []string{"ok1", "ok2", "ok3"} {
		if err := w.Commit(ctx, transport.Receipt(r)); err != nil {
			t.Fatalf("Commit(%s): %v", r, err)
		}
	}
	w.mu.Lock()
	reclaimable, reclaimableCount := w.reclaimableLocked()
	w.mu.Unlock()
	if reclaimable <= 0 || reclaimableCount != 3 {
		t.Fatalf("reclaimable = %d/%d, want >0/3 with an uncommitted head", reclaimable, reclaimableCount)
	}

	// 配额压力：已提交尾部占满配额时必须先回收，而不是 ErrQuotaExceeded。
	if _, err := w.Append(ctx, largeDelivery("ok4", 4<<10)); err != nil {
		t.Fatalf("Append at quota with committed tail: %v", err)
	}
	if err := w.Commit(ctx, "ok4"); err != nil {
		t.Fatalf("Commit(ok4): %v", err)
	}
	w.mu.Lock()
	entries, logBytes, limit := len(w.entries), w.logBytes, w.maxBytes
	receipts := make([]transport.Receipt, 0, len(w.entries))
	for _, e := range w.entries {
		receipts = append(receipts, e.delivery.Receipt)
	}
	w.mu.Unlock()
	if entries != 2 || len(receipts) != 2 || receipts[0] != "bad" || receipts[1] != "ok4" {
		t.Fatalf("entries = %d %v, want [bad ok4] (only the uncommitted head)", entries, receipts)
	}
	if logBytes >= limit {
		t.Fatalf("logBytes = %d, want < quota %d", logBytes, limit)
	}
	if stats := w.Stats(); stats.Pending != 1 || stats.Committed != 4 {
		t.Fatalf("stats = %+v, want pending=1 committed=4", stats)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// 重启/重放：只有 bad 仍未提交。
	w, err = Open(dir)
	if err != nil {
		t.Fatalf("Reopen: %v", err)
	}
	defer w.Close()
	if stats := w.Stats(); stats.Pending != 1 || stats.Committed < 4 {
		t.Fatalf("stats after reopen = %+v, want pending=1 committed>=4", stats)
	}
	ch, err := w.Replay(ctx)
	if err != nil {
		t.Fatalf("Replay: %v", err)
	}
	var got []transport.Receipt
	for d := range ch {
		got = append(got, d.Receipt)
	}
	if len(got) != 1 || got[0] != "bad" {
		t.Fatalf("replay after reopen = %v, want [bad]", got)
	}
}

// TestWALStatsCommittedMonotonic 覆盖 #261：Stats.Committed 是累计计数，
// 压缩和重开都不能让它回退。
func TestWALStatsCommittedMonotonic(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	w, err := Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	w.mu.Lock()
	w.compactBytes = 1 << 10
	w.maxBytes = 1 << 20
	w.mu.Unlock()

	const n = 40
	for i := 0; i < n; i++ {
		if _, err := w.Append(ctx, largeDelivery(fmt.Sprintf("r-%d", i), 2<<10)); err != nil {
			t.Fatalf("Append(r-%d): %v", i, err)
		}
	}
	last := uint64(0)
	for i := 0; i < n; i++ {
		if err := w.Commit(ctx, transport.Receipt(fmt.Sprintf("r-%d", i))); err != nil {
			t.Fatalf("Commit(r-%d): %v", i, err)
		}
		got := w.Stats().Committed
		if got < last {
			t.Fatalf("Stats.Committed went backwards after commit %d: %d -> %d", i, last, got)
		}
		last = got
	}
	if last != n {
		t.Fatalf("Stats.Committed = %d, want %d", last, n)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	w, err = Open(dir)
	if err != nil {
		t.Fatalf("Reopen: %v", err)
	}
	defer w.Close()
	if got := w.Stats().Committed; got < last {
		t.Fatalf("Stats.Committed after reopen = %d, want >= %d", got, last)
	}
	if _, err := w.Append(ctx, delivery("after")); err != nil {
		t.Fatalf("Append after reopen: %v", err)
	}
	if err := w.Commit(ctx, "after"); err != nil {
		t.Fatalf("Commit after reopen: %v", err)
	}
	if got := w.Stats().Committed; got <= last {
		t.Fatalf("Stats.Committed after new commit = %d, want > %d", got, last)
	}
}

func BenchmarkAppendSequential(b *testing.B) {
	w, err := Open(b.TempDir())
	if err != nil {
		b.Fatalf("Open: %v", err)
	}
	defer w.Close()
	ctx := context.Background()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := w.Append(ctx, delivery(fmt.Sprintf("seq-%d", i))); err != nil {
			b.Fatalf("Append: %v", err)
		}
	}
}

func BenchmarkAppendParallel(b *testing.B) {
	w, err := Open(b.TempDir())
	if err != nil {
		b.Fatalf("Open: %v", err)
	}
	defer w.Close()
	ctx := context.Background()
	var counter atomic.Uint64
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			id := counter.Add(1)
			if _, err := w.Append(ctx, delivery(fmt.Sprintf("par-%d", id))); err != nil {
				b.Fatalf("Append: %v", err)
			}
		}
	})
}
