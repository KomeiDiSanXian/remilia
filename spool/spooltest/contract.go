// Package spooltest 提供不同 Spool 后端共享的行为契约测试。
package spooltest

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	deliverywire "github.com/KomeiDiSanXian/remilia/v2/delivery"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
)

// Options 描述一个 Spool 后端的契约差异。
type Options struct {
	// New 返回隔离的 Spool 实例；每个测试调用一次。
	New func(t *testing.T) spool.Spool
	// UnknownCommitReturnsNotFound 为 true 时 Commit 未知 receipt 必须返回 error；
	// 为 false 时视为幂等 no-op（Redis Stream 已提交/已裁剪窗口语义）。
	UnknownCommitReturnsNotFound bool
}

// Delivery 构造用于契约测试的最小 delivery。
func Delivery(receipt string) deliverywire.Delivery {
	return deliverywire.Delivery{
		Receipt: deliverywire.Receipt(receipt),
		Raw:     deliverywire.RawEvent{Payload: []byte(receipt)},
	}
}

// Run 执行共享契约用例。
func Run(t *testing.T, opts Options) {
	t.Helper()
	if opts.New == nil {
		t.Fatal("spooltest: Options.New is required")
	}
	t.Run("AppendDedupAndRead", func(t *testing.T) { AppendDedupAndRead(t, opts.New) })
	t.Run("CommitReplayOutOfOrder", func(t *testing.T) { CommitReplayOutOfOrder(t, opts.New, opts.UnknownCommitReturnsNotFound) })
	t.Run("ContextCancellation", func(t *testing.T) { ContextCancellation(t, opts.New) })
	t.Run("ConcurrentDuplicateReceipt", func(t *testing.T) { ConcurrentDuplicateReceipt(t, opts.New) })
	t.Run("ConcurrentUniqueReceipts", func(t *testing.T) { ConcurrentUniqueReceipts(t, opts.New) })
	t.Run("ValueIsolation", func(t *testing.T) { ValueIsolation(t, opts.New) })
	t.Run("EmptyReceiptAndInvalidPos", func(t *testing.T) { EmptyReceiptAndInvalidPos(t, opts.New) })
	t.Run("Stats", func(t *testing.T) { Stats(t, opts.New) })
}

func AppendDedupAndRead(t *testing.T, newSpool func(*testing.T) spool.Spool) {
	t.Helper()
	ctx := context.Background()
	s := newSpool(t)

	var stored []spool.Stored
	for _, r := range []string{"a", "b", "c"} {
		st, err := s.Append(ctx, Delivery(r))
		if err != nil {
			t.Fatalf("Append(%s): %v", r, err)
		}
		if st.Seq == 0 || st.Pos == "" || st.Receipt != deliverywire.Receipt(r) {
			t.Fatalf("Append(%s) = %+v, want receipt/seq/pos", r, st)
		}
		if len(stored) > 0 && st.Seq <= stored[len(stored)-1].Seq {
			t.Fatalf("Seq not monotonic: %d after %d", st.Seq, stored[len(stored)-1].Seq)
		}
		stored = append(stored, st)
	}
	dup, err := s.Append(ctx, Delivery("b"))
	if err != nil {
		t.Fatalf("duplicate Append: %v", err)
	}
	if dup.Seq != stored[1].Seq || dup.Pos != stored[1].Pos {
		t.Fatalf("duplicate Append = %+v, want same seq/pos as original %+v", dup, stored[1])
	}

	items, err := s.Read(ctx, "")
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if len(items) != 3 {
		t.Fatalf("Read = %d items, want 3", len(items))
	}
	for i, want := range []string{"a", "b", "c"} {
		if string(items[i].Receipt) != want || items[i].Seq != stored[i].Seq {
			t.Fatalf("Read[%d] = receipt=%q seq=%d, want %q/%d", i, items[i].Receipt, items[i].Seq, want, stored[i].Seq)
		}
	}
	rest, err := s.Read(ctx, stored[0].Pos)
	if err != nil {
		t.Fatalf("Read from pos: %v", err)
	}
	if len(rest) != 2 || rest[0].Receipt != "b" || rest[1].Receipt != "c" {
		t.Fatalf("Read(from first) = %v, want [b c]", receipts(rest))
	}
}

func CommitReplayOutOfOrder(t *testing.T, newSpool func(*testing.T) spool.Spool, unknownNotFound bool) {
	t.Helper()
	ctx := context.Background()
	s := newSpool(t)
	for _, r := range []string{"a", "b", "c"} {
		if _, err := s.Append(ctx, Delivery(r)); err != nil {
			t.Fatalf("Append(%s): %v", r, err)
		}
	}
	if err := s.Commit(ctx, "b"); err != nil {
		t.Fatalf("Commit b: %v", err)
	}
	if got := collect(t, ctx, s); !equalReceipts(got, "a", "c") {
		t.Fatalf("Replay after out-of-order b = %v, want [a c]", got)
	}
	if err := s.Commit(ctx, "a"); err != nil {
		t.Fatalf("Commit a: %v", err)
	}
	if got := collect(t, ctx, s); !equalReceipts(got, "c") {
		t.Fatalf("Replay after a = %v, want [c]", got)
	}
	if err := s.Commit(ctx, "c"); err != nil {
		t.Fatalf("Commit c: %v", err)
	}
	if got := collect(t, ctx, s); len(got) != 0 {
		t.Fatalf("Replay after all committed = %v, want empty", got)
	}
	// 重复 Commit 幂等。
	if err := s.Commit(ctx, "c"); err != nil {
		t.Fatalf("repeat Commit c: %v", err)
	}
	err := s.Commit(ctx, "unknown-receipt")
	if unknownNotFound {
		if err == nil {
			t.Fatal("Commit unknown receipt = nil, want not-found error")
		}
	} else if err != nil {
		t.Fatalf("Commit unknown receipt = %v, want idempotent no-op", err)
	}
}

func ContextCancellation(t *testing.T, newSpool func(*testing.T) spool.Spool) {
	t.Helper()
	ctx := context.Background()
	s := newSpool(t)
	st, err := s.Append(ctx, Delivery("a"))
	if err != nil {
		t.Fatalf("Append: %v", err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := s.Append(canceled, Delivery("b")); !errors.Is(err, context.Canceled) {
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
	// 取消不得改变已持久化记录或水位。
	items, err := s.Read(ctx, "")
	if err != nil || len(items) != 1 || items[0].Seq != st.Seq {
		t.Fatalf("Read after canceled ops = %v, err=%v; want one record", receipts(items), err)
	}
	if got := collect(t, ctx, s); len(got) != 1 {
		t.Fatalf("Replay after canceled ops = %v, want [a]", got)
	}
}

func ConcurrentDuplicateReceipt(t *testing.T, newSpool func(*testing.T) spool.Spool) {
	t.Helper()
	ctx := context.Background()
	s := newSpool(t)
	const n = 16
	start := make(chan struct{})
	type res struct {
		st  spool.Stored
		err error
	}
	results := make(chan res, n)
	var wg sync.WaitGroup
	for range n {
		wg.Go(func() {
			<-start
			st, err := s.Append(ctx, Delivery("dup"))
			results <- res{st: st, err: err}
		})
	}
	close(start)
	wg.Wait()
	close(results)
	var first spool.Stored
	count := 0
	for r := range results {
		if r.err != nil {
			t.Fatalf("concurrent Append: %v", r.err)
		}
		if count == 0 {
			first = r.st
		} else if r.st.Seq != first.Seq || r.st.Pos != first.Pos {
			t.Fatalf("duplicate concurrent Append returned %+v, want %+v", r.st, first)
		}
		count++
	}
	if first.Seq == 0 || first.Pos == "" {
		t.Fatalf("stored = %+v, want seq/pos", first)
	}
	items, err := s.Read(ctx, "")
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if len(items) != 1 || items[0].Receipt != "dup" || items[0].Seq != first.Seq {
		t.Fatalf("Read = %+v, want exactly one dup record", items)
	}
	if err := s.Commit(ctx, "dup"); err != nil {
		t.Fatalf("Commit dup: %v", err)
	}
	if got := collect(t, ctx, s); len(got) != 0 {
		t.Fatalf("Replay after commit = %v, want empty", got)
	}
}

func ConcurrentUniqueReceipts(t *testing.T, newSpool func(*testing.T) spool.Spool) {
	t.Helper()
	ctx := context.Background()
	s := newSpool(t)
	const n = 24
	start := make(chan struct{})
	errCh := make(chan error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			_, err := s.Append(ctx, Delivery(fmt.Sprintf("r-%d", i)))
			errCh <- err
		}(i)
	}
	close(start)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		if err != nil {
			t.Fatalf("concurrent Append: %v", err)
		}
	}
	items, err := s.Read(ctx, "")
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if len(items) != n {
		t.Fatalf("Read = %d items, want %d", len(items), n)
	}
	seenReceipts := make(map[deliverywire.Receipt]bool, n)
	seenSeq := make(map[uint64]bool, n)
	for i, d := range items {
		if d.Seq == 0 || d.Pos == "" {
			t.Fatalf("item %d missing seq/pos: %+v", i, d)
		}
		if seenReceipts[d.Receipt] {
			t.Fatalf("duplicate receipt %q in Read", d.Receipt)
		}
		if seenSeq[d.Seq] {
			t.Fatalf("duplicate seq %d in Read", d.Seq)
		}
		if i > 0 && d.Seq <= items[i-1].Seq {
			t.Fatalf("Read seq not ascending: %d after %d", d.Seq, items[i-1].Seq)
		}
		seenReceipts[d.Receipt] = true
		seenSeq[d.Seq] = true
	}
}

func ValueIsolation(t *testing.T, newSpool func(*testing.T) spool.Spool) {
	t.Helper()
	ctx := context.Background()
	s := newSpool(t)
	cursor := deliverywire.Cursor("cur-1")
	d := deliverywire.Delivery{
		Receipt: "iso",
		Raw: deliverywire.RawEvent{
			Payload: []byte("original"),
			Headers: map[string]string{"k": "v"},
		},
		Cursor: &cursor,
	}
	if _, err := s.Append(ctx, d); err != nil {
		t.Fatalf("Append: %v", err)
	}
	// 修改入参不能影响已持久化记录。
	d.Raw.Payload[0] = 'X'
	d.Raw.Headers["k"] = "mutated"
	cursor = "cur-2"

	items, err := s.Read(ctx, "")
	if err != nil || len(items) != 1 {
		t.Fatalf("Read = %+v, err=%v", items, err)
	}
	if got := string(items[0].Raw.Payload); got != "original" {
		t.Fatalf("payload = %q, want original", got)
	}
	if items[0].Raw.Headers["k"] != "v" {
		t.Fatalf("headers = %v, want k=v", items[0].Raw.Headers)
	}
	if items[0].Cursor == nil || *items[0].Cursor != "cur-1" {
		t.Fatalf("cursor = %v, want cur-1", items[0].Cursor)
	}
	// 修改 Read 输出不能影响后续读取。
	items[0].Raw.Payload[0] = 'Y'
	items[0].Raw.Headers["k"] = "out"
	if items[0].Cursor != nil {
		*items[0].Cursor = "cur-out"
	}
	again, err := s.Read(ctx, "")
	if err != nil || len(again) != 1 {
		t.Fatalf("Read 2 = %+v, err=%v", again, err)
	}
	if got := string(again[0].Raw.Payload); got != "original" {
		t.Fatalf("payload after output mutation = %q, want original", got)
	}
	if again[0].Raw.Headers["k"] != "v" {
		t.Fatalf("headers after output mutation = %v, want k=v", again[0].Raw.Headers)
	}
	if again[0].Cursor == nil || *again[0].Cursor != "cur-1" {
		t.Fatalf("cursor after output mutation = %v, want cur-1", again[0].Cursor)
	}
}

func EmptyReceiptAndInvalidPos(t *testing.T, newSpool func(*testing.T) spool.Spool) {
	t.Helper()
	ctx := context.Background()
	s := newSpool(t)
	if _, err := s.Append(ctx, deliverywire.Delivery{}); err == nil {
		t.Fatal("Append(empty receipt) should fail")
	}
	if items, err := s.Read(ctx, ""); err != nil || len(items) != 0 {
		t.Fatalf("Read after failed Append = %+v, %v; want empty", items, err)
	}
	if _, err := s.Append(ctx, Delivery("ok")); err != nil {
		t.Fatalf("Append ok: %v", err)
	}
	if _, err := s.Read(ctx, deliverywire.Pos("not-a-valid-position")); err == nil {
		t.Fatal("Read invalid pos should fail")
	}
}

func Stats(t *testing.T, newSpool func(*testing.T) spool.Spool) {
	t.Helper()
	ctx := context.Background()
	s := newSpool(t)
	if got := s.Stats(); got.Appended != 0 || got.Deduped != 0 || got.Committed != 0 || got.Pending != 0 {
		t.Fatalf("initial Stats = %+v, want zero", got)
	}
	for _, r := range []string{"a", "b"} {
		if _, err := s.Append(ctx, Delivery(r)); err != nil {
			t.Fatalf("Append(%s): %v", r, err)
		}
	}
	if _, err := s.Append(ctx, Delivery("a")); err != nil {
		t.Fatalf("duplicate Append: %v", err)
	}
	if got := s.Stats(); got.Appended != 2 || got.Deduped != 1 || got.Committed != 0 || got.Pending != 2 {
		t.Fatalf("Stats after append = %+v, want appended=2 deduped=1 committed=0 pending=2", got)
	}
	if err := s.Commit(ctx, "a"); err != nil {
		t.Fatalf("Commit a: %v", err)
	}
	// 重复提交必须幂等，不能重复增加 Committed 计数。
	if err := s.Commit(ctx, "a"); err != nil {
		t.Fatalf("repeat Commit a: %v", err)
	}
	if got := s.Stats(); got.Appended != 2 || got.Deduped != 1 || got.Committed != 1 || got.Pending != 1 {
		t.Fatalf("Stats after commit = %+v, want appended=2 deduped=1 committed=1 pending=1", got)
	}
	if pc, ok := s.(spool.PendingCounter); ok {
		n, err := pc.PendingCount(ctx)
		if err != nil || n != 1 {
			t.Fatalf("PendingCount after commit = %d/%v, want 1/nil (#636)", n, err)
		}
		if err := s.Commit(ctx, "b"); err != nil {
			t.Fatalf("Commit b: %v", err)
		}
		n, err = pc.PendingCount(ctx)
		if err != nil || n != 0 {
			t.Fatalf("PendingCount after all committed = %d/%v, want 0/nil (#636)", n, err)
		}
	}
}

func collect(t *testing.T, ctx context.Context, s spool.Spool) []deliverywire.Delivery {
	t.Helper()
	ch, err := s.Replay(ctx)
	if err != nil {
		t.Fatalf("Replay: %v", err)
	}
	var out []deliverywire.Delivery
	for d := range ch {
		out = append(out, d)
	}
	return out
}

func receipts(items []deliverywire.Delivery) []deliverywire.Receipt {
	out := make([]deliverywire.Receipt, len(items))
	for i, d := range items {
		out[i] = d.Receipt
	}
	return out
}

func equalReceipts(items []deliverywire.Delivery, want ...deliverywire.Receipt) bool {
	if len(items) != len(want) {
		return false
	}
	for i := range want {
		if items[i].Receipt != want[i] {
			return false
		}
	}
	return true
}
