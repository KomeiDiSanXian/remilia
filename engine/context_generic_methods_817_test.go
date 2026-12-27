package engine

import (
	"context"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/event"
)

type contextGenericValue817 struct {
	N int
}

// TestContextGenericValueMethods817 验证 GetAs/MustGetAs 泛型方法支持任意值类型，
// 并保持缺失、类型不匹配与 nil Context 的零值/false 安全语义。
func TestContextGenericValueMethods817(t *testing.T) {
	c := NewContext(context.Background(), testEvent(event.KindGroupMessage, "/ping"), nil)
	c.Set("duration", 3*time.Second)
	c.Set("value", contextGenericValue817{N: 7})
	c.Set("ptr", (*contextGenericValue817)(nil))
	if got, ok := c.GetAs[time.Duration]("duration"); !ok || got != 3*time.Second {
		t.Fatalf("GetAs[time.Duration] = %v/%v, want 3s/true", got, ok)
	}
	if got, ok := c.GetAs[contextGenericValue817]("value"); !ok || got.N != 7 {
		t.Fatalf("GetAs[struct] = %+v/%v, want {7}/true", got, ok)
	}
	if got, ok := c.GetAs[*contextGenericValue817]("ptr"); !ok || got != nil {
		t.Fatalf("GetAs[*struct] typed nil = %v/%v, want nil/true", got, ok)
	}
	if got, ok := c.GetAs[int]("value"); ok || got != 0 {
		t.Fatalf("GetAs wrong type = %d/%v, want 0/false", got, ok)
	}
	if got, ok := c.GetAs[string]("missing"); ok || got != "" {
		t.Fatalf("GetAs missing = %q/%v, want empty/false", got, ok)
	}
	if got := c.MustGetAs[time.Duration]("duration"); got != 3*time.Second {
		t.Fatalf("MustGetAs duration = %v, want 3s", got)
	}
	if got := c.MustGetAs[int]("missing"); got != 0 {
		t.Fatalf("MustGetAs missing = %d, want 0", got)
	}
	var nilCtx *Context
	if got, ok := nilCtx.GetAs[int]("value"); ok || got != 0 {
		t.Fatalf("nil GetAs = %d/%v, want 0/false", got, ok)
	}
	if got := nilCtx.MustGetAs[int]("value"); got != 0 {
		t.Fatalf("nil MustGetAs = %d, want 0", got)
	}
}
