package runtime

import (
	"context"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
	"github.com/KomeiDiSanXian/remilia/v2/transport/mock"
)

// TestRuntimeTracePropagation 验证一条事件从 spool 到 outbox 的 span 链：
// spool.append -> event.ingest -> engine.process -> effect.emit，且发送回调
// 拿到同一个 trace context。
//
// #333：engine.process 在 engine.Process 返回时才由 defer span.End 结束；
// 用 wrapper 在 Process 返回后显式关闭 processed，避免 outbox Send 先完成时
// ForceFlush 与 span 结束竞争导致导出集合缺少 engine.process。
func TestRuntimeTracePropagation(t *testing.T) {
	exp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithSyncer(exp),
		sdktrace.WithSampler(sdktrace.AlwaysSample()),
	)
	prev := otel.GetTracerProvider()
	prevPropagator := otel.GetTextMapPropagator()
	otel.SetTracerProvider(tp)
	t.Cleanup(func() {
		_ = tp.Shutdown(context.Background())
		otel.SetTracerProvider(prev)
		otel.SetTextMapPropagator(prevPropagator)
	})

	ctx := context.Background()
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	src := mock.NewSource(account)
	eng := engine.New()
	eng.OnCommand(event.KindGroupMessage, "ping").ID("test/ping").Handle(func(c *engine.Context) error {
		return c.Reply(event.Segment{Type: event.SegmentText, Text: "pong"})
	})
	// #333：handler 同步执行 engine.Process；返回后 processed 才关闭，确保
	// engine.process span 已经 End，再执行 ForceFlush。
	processed := make(chan struct{})
	handler := HandlerFunc(func(ctx context.Context, e event.Event) error {
		err := eng.Process(ctx, e)
		close(processed)
		return err
	})
	sent := make(chan trace.SpanContext, 1)
	outbox, err := effect.NewMemoryOutbox(ctx, effect.OutboxConfig{
		Workers: 1,
		Send: func(sendCtx context.Context, _ effect.Effect) error {
			sent <- trace.SpanFromContext(sendCtx).SpanContext()
			return nil
		},
	})
	if err != nil {
		t.Fatalf("NewMemoryOutbox: %v", err)
	}
	defer outbox.Close(context.Background())

	rt, err := New(Config{
		Account: account,
		Sources: []transport.Source{src},
		Codec:   commandCodec{},
		Spool:   spool.NewMemory(),
		Outbox:  outbox,
		Handler: handler,
		Epoch:   1,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := rt.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer rt.Stop(ctx)
	if !src.Push(transport.Delivery{Receipt: "r1", Raw: transport.RawEvent{Payload: []byte("ping")}}) {
		t.Fatal("Push failed")
	}

	var sendCtx trace.SpanContext
	select {
	case sendCtx = <-sent:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for outbox send")
	}
	if !sendCtx.IsValid() {
		t.Fatal("outbox send context lost the trace span")
	}
	select {
	case <-processed:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for engine.Process to complete")
	}
	// 等待 dispatch/chat 等 goroutine 收尾，保证 event.ingest 等其余 span 也都已 End。
	// Stop 可重复调用，defer 中仍保留兜底清理。
	if err := rt.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}

	flushCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := tp.ForceFlush(flushCtx); err != nil {
		t.Fatalf("ForceFlush: %v", err)
	}
	spans := exp.GetSpans()
	want := []string{"spool.append", "event.ingest", "engine.process", "effect.emit"}
	if len(spans) != len(want) {
		t.Fatalf("spans = %v, want %v", traceSpanNames(spans), want)
	}
	byName := make(map[string]tracetest.SpanStub, len(spans))
	for _, s := range spans {
		byName[s.Name] = s
	}
	for _, name := range want {
		if _, ok := byName[name]; !ok {
			t.Fatalf("missing span %q in %v", name, traceSpanNames(spans))
		}
	}
	spoolSpan := byName["spool.append"]
	ingestSpan := byName["event.ingest"]
	engineSpan := byName["engine.process"]
	emitSpan := byName["effect.emit"]
	for _, s := range []tracetest.SpanStub{ingestSpan, engineSpan, emitSpan} {
		if s.SpanContext.TraceID() != spoolSpan.SpanContext.TraceID() {
			t.Fatalf("%s trace id = %s, want %s", s.Name, s.SpanContext.TraceID(), spoolSpan.SpanContext.TraceID())
		}
	}
	if ingestSpan.Parent.SpanID() != spoolSpan.SpanContext.SpanID() {
		t.Fatalf("event.ingest parent = %s, want spool %s", ingestSpan.Parent.SpanID(), spoolSpan.SpanContext.SpanID())
	}
	if engineSpan.Parent.SpanID() != ingestSpan.SpanContext.SpanID() {
		t.Fatalf("engine.process parent = %s, want ingest %s", engineSpan.Parent.SpanID(), ingestSpan.SpanContext.SpanID())
	}
	if emitSpan.Parent.SpanID() != engineSpan.SpanContext.SpanID() {
		t.Fatalf("effect.emit parent = %s, want engine %s", emitSpan.Parent.SpanID(), engineSpan.SpanContext.SpanID())
	}
	if sendCtx.SpanID() != emitSpan.SpanContext.SpanID() {
		t.Fatalf("outbox send span = %s, want effect.emit %s", sendCtx.SpanID(), emitSpan.SpanContext.SpanID())
	}

	// 事件属性：dedup_key 来自 codec，id 来自 codec。
	if got := spanAttr(ingestSpan, "event.id"); got != "e1" {
		t.Fatalf("event.id = %q, want e1", got)
	}
	if got := spanAttr(ingestSpan, "event.dedup_key"); got != "r1" {
		t.Fatalf("event.dedup_key = %q, want r1", got)
	}
	if got := spanAttr(emitSpan, "event.dedup_key"); got != "r1" {
		t.Fatalf("effect.emit event.dedup_key = %q, want r1", got)
	}
}

func traceSpanNames(spans tracetest.SpanStubs) []string {
	out := make([]string, 0, len(spans))
	for _, s := range spans {
		out = append(out, s.Name)
	}
	return out
}

func spanAttr(s tracetest.SpanStub, key string) string {
	for _, kv := range s.Attributes {
		if string(kv.Key) == key {
			return kv.Value.String()
		}
	}
	return ""
}
