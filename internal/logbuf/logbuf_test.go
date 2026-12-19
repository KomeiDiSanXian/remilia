package logbuf

import (
	"strings"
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
