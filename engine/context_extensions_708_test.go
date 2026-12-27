package engine

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/command"
	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
)

type extValue708 struct {
	N int
}

type extOther708 string

type box708 struct {
	N int
}

func TestExtensionsTypedStore708(t *testing.T) {
	var nilExt *Extensions
	if _, ok := nilExt.Get(reflect.TypeFor[int]()); ok {
		t.Fatal("nil Extensions.Get returned ok")
	}
	if _, ok := nilExt.GetTyped[int](); ok {
		t.Fatal("nil Extensions.GetTyped returned ok")
	}
	nilExt.Set(reflect.TypeFor[int](), 1)
	nilExt.SetTyped(1)
	nilExt.Delete(reflect.TypeFor[int]())
	nilExt.DeleteTyped[int]()
	if got := nilExt.GetOrInit(reflect.TypeFor[int](), func() any { return 1 }); got != nil {
		t.Fatalf("nil GetOrInit = %v", got)
	}
	if got := nilExt.GetOrInitTyped(func() int { return 1 }); got != 0 {
		t.Fatalf("nil GetOrInitTyped = %d", got)
	}
	if nilExt.Snapshot() != nil || nilExt.Len() != 0 {
		t.Fatal("nil Snapshot/Len not empty")
	}
	nilExt.Clear()

	ext := newExtensions()
	if got := ext.GetOrInitTyped(func() extValue708 { return extValue708{N: 7} }); got.N != 7 {
		t.Fatalf("GetOrInitTyped = %+v", got)
	}
	if got, ok := ext.GetTyped[extValue708](); !ok || got.N != 7 {
		t.Fatalf("GetTyped extValue = %+v ok=%v", got, ok)
	}
	if _, ok := ext.GetTyped[extOther708](); ok {
		t.Fatal("GetTyped type mismatch returned ok")
	}
	if _, ok := ext.GetTyped[string](); ok {
		t.Fatal("GetTyped missing returned ok")
	}
	ext.SetTyped(extOther708("other"))
	if got, ok := ext.GetTyped[extOther708](); !ok || got != "other" {
		t.Fatalf("GetTyped extOther = %q ok=%v", got, ok)
	}

	// 同一类型键并发 GetOrInit 只初始化一次。
	type once708 struct {
		ID int
	}
	ext.Clear()
	var inits atomic.Int32
	var wg sync.WaitGroup
	ids := make(chan int, 64)
	for range 32 {
		wg.Go(func() {
			v := ext.GetOrInitTyped(func() once708 {
				return once708{ID: int(inits.Add(1))}
			})
			ids <- v.ID
		})
	}
	wg.Wait()
	close(ids)
	if inits.Load() != 1 {
		t.Fatalf("GetOrInitTyped init count = %d, want 1", inits.Load())
	}
	for id := range ids {
		if id != 1 {
			t.Fatalf("concurrent GetOrInitTyped value = %d, want 1", id)
		}
	}

	// Snapshot 浅拷贝 map，修改快照不影响容器；Clear/Delete 生效。
	snap := ext.Snapshot()
	if len(snap) != 1 {
		t.Fatalf("snapshot len = %d, want 1", len(snap))
	}
	delete(snap, reflect.TypeFor[once708]())
	if ext.Len() != 1 {
		t.Fatalf("snapshot mutation changed store len = %d", ext.Len())
	}
	ext.Set(reflect.TypeFor[string](), 123)
	if _, ok := ext.GetTyped[string](); ok {
		t.Fatal("raw type mismatch GetTyped returned ok")
	}
	ext.DeleteTyped[once708]()
	if _, ok := ext.GetTyped[once708](); ok {
		t.Fatal("DeleteTyped did not delete")
	}
	ext.Clear()
	if ext.Len() != 0 || len(ext.Snapshot()) != 0 {
		t.Fatal("Clear did not empty store")
	}
}

func TestContextStringHelpers708(t *testing.T) {
	var nilCtx *Context
	if nilCtx.All() != nil {
		t.Fatal("nil All != nil")
	}
	nilCtx.Delete("k")
	if s, ok := nilCtx.GetString("k"); s != "" || ok {
		t.Fatal("nil GetString returned value")
	}
	if nilCtx.MustGetString("k") != "" {
		t.Fatal("nil MustGetString returned value")
	}
	if _, ok := nilCtx.GetInt("k"); ok {
		t.Fatal("nil GetInt returned ok")
	}
	if _, ok := nilCtx.GetInt64("k"); ok {
		t.Fatal("nil GetInt64 returned ok")
	}
	if _, ok := nilCtx.GetBool("k"); ok {
		t.Fatal("nil GetBool returned ok")
	}
	if _, ok := nilCtx.GetFloat64("k"); ok {
		t.Fatal("nil GetFloat64 returned ok")
	}
	if nilCtx.Ext() != nil {
		t.Fatal("nil Ext != nil")
	}

	c := NewContext(context.Background(), testEvent(event.KindGroupMessage, "/ping"), nil)
	c.Set("s", "text")
	c.Set("i", 42)
	c.Set("i64", int64(99))
	c.Set("b", true)
	c.Set("f", 1.5)
	c.Set("wrong", "not-int")
	if s, ok := c.GetString("s"); !ok || s != "text" {
		t.Fatalf("GetString = %q %v", s, ok)
	}
	if c.MustGetString("s") != "text" || c.MustGetString("missing") != "" {
		t.Fatal("MustGetString mismatch")
	}
	if n, ok := c.GetInt("i"); !ok || n != 42 {
		t.Fatalf("GetInt = %d %v", n, ok)
	}
	if n, ok := c.GetInt("wrong"); ok || n != 0 {
		t.Fatalf("GetInt mismatch = %d %v", n, ok)
	}
	if n, ok := c.GetInt64("i64"); !ok || n != 99 {
		t.Fatalf("GetInt64 = %d %v", n, ok)
	}
	if b, ok := c.GetBool("b"); !ok || !b {
		t.Fatalf("GetBool = %v %v", b, ok)
	}
	if f, ok := c.GetFloat64("f"); !ok || f != 1.5 {
		t.Fatalf("GetFloat64 = %v %v", f, ok)
	}

	// 字符串键与类型键完全隔离：同值类型 string 也不冲突。
	c.Ext().SetTyped("typed-string")
	if got, ok := c.GetString("s"); !ok || got != "text" {
		t.Fatalf("string map changed by typed store: %q %v", got, ok)
	}
	if got, ok := c.Ext().GetTyped[string](); !ok || got != "typed-string" {
		t.Fatalf("typed store = %q %v", got, ok)
	}
	all := c.All()
	if _, leaked := all[ordinalMapKey]; leaked {
		t.Fatal("All leaked private ordinal key")
	}
	delete(all, "s")
	if _, ok := c.Get("s"); !ok {
		t.Fatal("All did not return copy")
	}
	c.Delete("s")
	if _, ok := c.Get("s"); ok {
		t.Fatal("Delete did not remove string key")
	}
	c.Delete("missing")
}

type contextEmitter708 struct {
	mu      sync.Mutex
	ctxs    []context.Context
	effects []effect.Effect
}

func (e *contextEmitter708) Emit(ctx context.Context, eff effect.Effect) error {
	e.mu.Lock()
	e.ctxs = append(e.ctxs, ctx)
	e.effects = append(e.effects, eff)
	e.mu.Unlock()
	return nil
}

type ctxKey708 string

func TestContextCloneIsolation708(t *testing.T) {
	emitter := &contextEmitter708{}
	deadline := time.Now().Add(time.Hour)
	parent, parentCancel := context.WithDeadline(context.WithValue(context.Background(), ctxKey708("root"), "root-value"), deadline)
	defer parentCancel()

	eng := New()
	var retained *Context
	var originalCtx context.Context
	var clone *Context
	eng.OnDefinition(event.KindGroupMessage, command.Definition{Name: "ping"}).ID("plugin/clone").Handle(func(c *Context) error {
		retained = c
		originalCtx = c.Context()
		c.Set("k", "orig")
		ptr := &box708{N: 1}
		c.Ext().SetTyped(ptr)
		c.Ext().SetTyped(extOther708("orig-typed"))
		clone = c.Clone()
		if clone == nil {
			t.Fatal("Clone returned nil")
		}
		// 副本保留 deadline、值、matcher 身份，但使用独立标准 context。
		if clone.Context() == originalCtx {
			t.Fatal("Clone shares original std context")
		}
		clDeadline, ok := clone.Context().Deadline()
		if !ok || !clDeadline.Equal(deadline) {
			t.Fatalf("clone deadline = %v ok=%v, want %v", clDeadline, ok, deadline)
		}
		if got := clone.Context().Value(ctxKey708("root")); got != "root-value" {
			t.Fatalf("clone lost std value: %v", got)
		}
		if clone.Event().ID != c.Event().ID || clone.HandlerID() != "plugin/clone" || clone.Command() != "ping" {
			t.Fatalf("clone identity changed: id=%s handler=%s cmd=%s",
				clone.Event().ID, clone.HandlerID(), clone.Command())
		}
		// 字符串键与类型键容器分别复制，互不影响；可变值引用按文档共享。
		clone.Set("k", "clone")
		clone.Ext().SetTyped(extOther708("clone-typed"))
		clone.Ext().SetTyped(extValue708{N: 2})
		if got, _ := c.GetString("k"); got != "orig" {
			t.Fatalf("original string key changed: %q", got)
		}
		if got, _ := c.Ext().GetTyped[extOther708](); got != "orig-typed" {
			t.Fatalf("original typed value changed: %q", got)
		}
		if _, ok := c.Ext().GetTyped[extValue708](); ok {
			t.Fatal("clone typed value leaked to original")
		}
		if got, _ := clone.Ext().GetTyped[*box708](); got != ptr {
			t.Fatalf("clone typed pointer = %p, want shared %p", got, ptr)
		}
		if err := originalCtx.Err(); err != nil {
			t.Fatalf("original canceled unexpectedly: %v", err)
		}
		return nil
	})
	ev := testEvent(event.KindGroupMessage, "/ping")
	ev.ID = "event-clone-708"
	if err := eng.Process(WithEmitter(parent, emitter), ev); err != nil {
		t.Fatalf("Process: %v", err)
	}
	if retained == nil || clone == nil {
		t.Fatal("handler did not retain contexts")
	}
	parentCancel()
	if !errors.Is(originalCtx.Err(), context.Canceled) {
		t.Fatalf("original not canceled by parent: %v", originalCtx.Err())
	}
	if clone.Context().Err() != nil {
		t.Fatalf("clone canceled by parent: %v", clone.Context().Err())
	}

	// 原事件结束后副本仍可读取并 emit；emitter 收到副本的 std context。
	clone.Set("after", "ok")
	if got, _ := clone.GetString("after"); got != "ok" {
		t.Fatalf("clone after event read = %q", got)
	}
	if err := clone.Emit(effect.ActionSend, effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: "async"}}}); err != nil {
		t.Fatalf("clone Emit: %v", err)
	}
	if len(emitter.effects) != 1 {
		t.Fatalf("emitted effects = %d, want 1", len(emitter.effects))
	}
	if emitter.ctxs[0] == nil || emitter.ctxs[0].Value(ctxKey708("root")) != "root-value" {
		t.Fatalf("emitter ctx lost values: %v", emitter.ctxs[0])
	}
	if emitter.effects[0].DedupKey == "" || emitter.effects[0].ID != "event-clone-708/plugin/clone/0" {
		t.Fatalf("clone effect = %+v", emitter.effects[0])
	}
	// Clone 的 Cancel 幂等且只取消副本，不影响原 Context 或其它副本。
	other := retained.Clone()
	clone.Cancel()
	clone.Cancel()
	if !errors.Is(clone.Context().Err(), context.Canceled) {
		t.Fatalf("clone after Cancel err = %v", clone.Context().Err())
	}
	if other.Context().Err() != nil {
		t.Fatalf("sibling clone canceled: %v", other.Context().Err())
	}
	other.Cancel()
}

func TestContextCloneDeadlineAndNil708(t *testing.T) {
	var nilCtx *Context
	if nilCtx.Clone() != nil {
		t.Fatal("nil Clone != nil")
	}
	nilCtx.Cancel()
	nilCtx.SetStdContext(context.Background())

	expired := NewContext(context.Background(), testEvent(event.KindGroupMessage, ""), nil)
	past, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	expired.SetStdContext(past)
	clone := expired.Clone()
	if _, ok := clone.Context().Deadline(); !ok {
		t.Fatal("clone lost past deadline")
	}
	if !errors.Is(clone.Context().Err(), context.DeadlineExceeded) {
		t.Fatalf("clone past deadline err = %v", clone.Context().Err())
	}
	clone.Cancel()
	// SetStdContext(nil) 归一化为 Background；普通 Context Cancel 无效果。
	var nilStd context.Context
	expired.SetStdContext(nilStd)
	if expired.Context() == nil || expired.Context().Err() != nil {
		t.Fatalf("SetStdContext(nil) = %v", expired.Context())
	}
	expired.Cancel()
	if expired.Context().Err() != nil {
		t.Fatal("Cancel on non-clone context canceled it")
	}
}

func TestMiddlewareSetStdContextIsolation708(t *testing.T) {
	eng := New()
	var firstSaw, secondSaw string
	var firstDeadline bool
	var originalCtx context.Context
	eng.OnDefinition(event.KindGroupMessage, command.Definition{Name: "ping"}).ID("first").Priority(0).
		Use(func(next Handler) Handler {
			return func(c *Context) error {
				orig := c.Context()
				originalCtx = orig
				derived, cancel := context.WithTimeout(context.WithValue(orig, ctxKey708("trace"), "derived"), time.Minute)
				defer cancel()
				c.SetStdContext(derived)
				defer c.SetStdContext(orig)
				if _, ok := c.Context().Deadline(); !ok {
					t.Error("handler context missing derived deadline")
				}
				return next(c)
			}
		}).
		Handle(func(c *Context) error {
			firstSaw, _ = c.Context().Value(ctxKey708("trace")).(string)
			_, firstDeadline = c.Context().Deadline()
			return nil
		})
	eng.OnDefinition(event.KindGroupMessage, command.Definition{Name: "ping"}).ID("second").Priority(1).
		Handle(func(c *Context) error {
			secondSaw, _ = c.Context().Value(ctxKey708("trace")).(string)
			if c.Context() != originalCtx {
				t.Error("second matcher saw leaked derived context")
			}
			return nil
		})
	if err := eng.Process(context.Background(), testEvent(event.KindGroupMessage, "/ping")); err != nil {
		t.Fatalf("Process: %v", err)
	}
	if firstSaw != "derived" || !firstDeadline {
		t.Fatalf("first handler saw trace=%q deadline=%v", firstSaw, firstDeadline)
	}
	if secondSaw != "" {
		t.Fatalf("second handler saw leaked trace=%q", secondSaw)
	}
}
