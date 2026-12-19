package logbuf

import (
	"fmt"
	"strings"
	"sync"
	"testing"
)

func TestBufferKeepsTail(t *testing.T) {
	b := New(3)
	if _, err := b.Write([]byte("a\nb\nc\nd\n")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	tail := b.Tail(2)
	if len(tail) != 2 || tail[0] != "c" || tail[1] != "d" {
		t.Fatalf("tail = %+v", tail)
	}
	if b.Len() != 3 {
		t.Fatalf("len = %d", b.Len())
	}
	// 部分行不应提前出现。
	if _, err := b.Write([]byte("e")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if strings.Join(b.Tail(1), "") != "d" {
		t.Fatalf("partial leaked: %+v", b.Tail(3))
	}
}

func TestBufferSubscribeBoundedNonBlockingAndUnsubscribe(t *testing.T) {
	b := New(10)
	ch, cancel := b.Subscribe(1)
	if ch == nil {
		t.Fatal("Subscribe returned nil channel")
	}
	// 慢订阅者：缓冲只有 1，写入多行必须立即返回且只保留第一条。
	if _, err := b.Write([]byte("one\ntwo\nthree\n")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	select {
	case line := <-ch:
		if line != "one" {
			t.Fatalf("first line = %q", line)
		}
	default:
		t.Fatal("buffered line missing")
	}
	// 取消后通道关闭且重复取消安全；后续写入不阻塞。
	cancel()
	cancel()
	if _, ok := <-ch; ok {
		t.Fatal("channel not closed after cancel")
	}
	if _, err := b.Write([]byte("after\n")); err != nil {
		t.Fatalf("Write after cancel: %v", err)
	}
	// 订阅者上限：其余通道返回 nil。
	var cancels []func()
	for i := range maxSubscribers {
		c, cfn := b.Subscribe(4)
		if c == nil {
			t.Fatalf("subscription %d rejected below limit", i)
		}
		cancels = append(cancels, cfn)
	}
	if c, cfn := b.Subscribe(4); c != nil {
		t.Fatal("subscription above limit should return nil")
	} else {
		cfn()
	}
	for _, cfn := range cancels {
		cfn()
	}
}

func TestBufferNilReceiverSubscribe(t *testing.T) {
	var b *Buffer
	ch, cancel := b.Subscribe(4)
	if ch != nil {
		t.Fatal("nil buffer returned channel")
	}
	cancel()
}

// TestBufferAccountViewIsolatesAndBounds563 验证账号视图只包含本账号条目、
// 全局未标记日志不进入账号视图、容量上限仍然生效且按账号独立处理跨写入的部分行。
func TestBufferAccountViewIsolatesAndBounds563(t *testing.T) {
	root := New(5)
	viewA := root.AccountView("t/p/a")
	viewB := root.AccountView("t/p/b")
	if _, err := root.Write([]byte("global-unscoped\n")); err != nil {
		t.Fatalf("global Write: %v", err)
	}
	if _, err := viewA.Write([]byte("a-partial")); err != nil {
		t.Fatalf("viewA partial: %v", err)
	}
	if _, err := viewB.Write([]byte("b-line\n")); err != nil {
		t.Fatalf("viewB Write: %v", err)
	}
	if _, err := viewA.Write([]byte("-done\n")); err != nil {
		t.Fatalf("viewA complete: %v", err)
	}
	if got := viewA.Tail(10); len(got) != 1 || got[0] != "a-partial-done" {
		t.Fatalf("viewA tail = %#v, want only a-partial-done", got)
	}
	if got := viewB.Tail(10); len(got) != 1 || got[0] != "b-line" {
		t.Fatalf("viewB tail = %#v, want only b-line", got)
	}
	if got := root.Tail(10); len(got) != 3 {
		t.Fatalf("root tail = %#v, want all process-wide 3 lines", got)
	}
	if viewA.Len() != 1 || viewB.Len() != 1 || root.Len() != 3 {
		t.Fatalf("lens = root:%d a:%d b:%d", root.Len(), viewA.Len(), viewB.Len())
	}

	// 空账号键 fail-closed：既读不到全局日志也写不进去。
	denied := root.AccountView("")
	if _, err := denied.Write([]byte("should-not-store\n")); err != nil {
		t.Fatalf("denied Write: %v", err)
	}
	if denied.Len() != 0 || len(denied.Tail(10)) != 0 {
		t.Fatalf("denied view exposed entries: len=%d tail=%#v", denied.Len(), denied.Tail(10))
	}

	// 容量上限：根缓冲最多 5 行，所有条目（含账号标记）总计不超过上限。
	for i := range 10 {
		if _, err := viewA.Write([]byte(fmt.Sprintf("a-%d\n", i))); err != nil {
			t.Fatalf("viewA fill %d: %v", i, err)
		}
	}
	if root.Len() != 5 {
		t.Fatalf("root Len = %d, want bounded 5", root.Len())
	}
	if viewA.Len() > 5 || viewB.Len() > 5 {
		t.Fatalf("account views escaped root bound: a=%d b=%d", viewA.Len(), viewB.Len())
	}
	for _, line := range viewA.Tail(10) {
		if strings.Contains(line, "b-line") || strings.Contains(line, "global-unscoped") {
			t.Fatalf("viewA leaked cross-account/global line %q", line)
		}
	}
	// 高流量 A 写满全局环形缓冲后，B 的旧条目可被全局上限淘汰，但不会串入 A；
	// 之后 B 的新日志仍只出现在 B 视图。
	if got := viewB.Tail(10); len(got) != 0 {
		t.Fatalf("viewB after global wrap = %#v, want no A/global leakage", got)
	}
	if _, err := viewB.Write([]byte("b-new\n")); err != nil {
		t.Fatalf("viewB write after wrap: %v", err)
	}
	if got := viewB.Tail(10); len(got) != 1 || got[0] != "b-new" {
		t.Fatalf("viewB after new write = %#v", got)
	}
	for _, line := range viewA.Tail(10) {
		if strings.Contains(line, "b-new") {
			t.Fatalf("viewA leaked new B line %q", line)
		}
	}
}

// TestBufferAccountViewSubscribeFilters563 验证账号视图订阅只收到本账号新行，
// 根订阅仍收到全部进程日志。
func TestBufferAccountViewSubscribeFilters563(t *testing.T) {
	root := New(20)
	viewA := root.AccountView("t/p/a")
	viewB := root.AccountView("t/p/b")
	chA, cancelA := viewA.Subscribe(4)
	chB, cancelB := viewB.Subscribe(4)
	chAll, cancelAll := root.Subscribe(8)
	if chA == nil || chB == nil || chAll == nil {
		t.Fatal("Subscribe returned nil channel")
	}
	t.Cleanup(func() {
		cancelA()
		cancelB()
		cancelAll()
	})
	if _, err := viewA.Write([]byte("a-event\n")); err != nil {
		t.Fatalf("viewA Write: %v", err)
	}
	if _, err := viewB.Write([]byte("b-event\n")); err != nil {
		t.Fatalf("viewB Write: %v", err)
	}
	if _, err := root.Write([]byte("global-event\n")); err != nil {
		t.Fatalf("root Write: %v", err)
	}
	if got := <-chA; got != "a-event" {
		t.Fatalf("chA first = %q", got)
	}
	select {
	case extra := <-chA:
		t.Fatalf("chA received cross line %q", extra)
	default:
	}
	if got := <-chB; got != "b-event" {
		t.Fatalf("chB first = %q", got)
	}
	for i, want := range []string{"a-event", "b-event", "global-event"} {
		if got := <-chAll; got != want {
			t.Fatalf("chAll[%d] = %q, want %q", i, got, want)
		}
	}
}

// TestBufferAccountViewConcurrentReadsWrites563 在 -race 下验证并发写入/读取
// 不丢本账号条目、不串账号。
func TestBufferAccountViewConcurrentReadsWrites563(t *testing.T) {
	root := New(5000)
	viewA := root.AccountView("t/p/a")
	viewB := root.AccountView("t/p/b")
	const perAccount = 100
	start := make(chan struct{})
	var wg sync.WaitGroup
	for _, view := range []*Buffer{viewA, viewB} {
		for w := range 2 {
			wg.Add(1)
			go func(view *Buffer, worker int) {
				defer wg.Done()
				<-start
				for i := range perAccount / 2 {
					_, _ = view.Write([]byte(fmt.Sprintf("%s-w%d-%d\n", view.account, worker, i)))
				}
			}(view, w)
		}
	}
	for range 4 {
		wg.Go(func() {
			<-start
			for range 50 {
				_ = viewA.Tail(20)
				_ = viewB.Len()
			}
		})
	}
	close(start)
	wg.Wait()
	if viewA.Len() != perAccount || viewB.Len() != perAccount {
		t.Fatalf("lens = a:%d b:%d, want %d each", viewA.Len(), viewB.Len(), perAccount)
	}
	for _, line := range viewA.Tail(perAccount) {
		if !strings.HasPrefix(line, "t/p/a-") {
			t.Fatalf("viewA contains foreign line %q", line)
		}
	}
	for _, line := range viewB.Tail(perAccount) {
		if !strings.HasPrefix(line, "t/p/b-") {
			t.Fatalf("viewB contains foreign line %q", line)
		}
	}
}
