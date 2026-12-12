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
