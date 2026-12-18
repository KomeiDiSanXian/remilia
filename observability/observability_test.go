package observability

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
)

func testEvent() event.Event {
	return event.Event{
		ID:       "evt-1",
		DedupKey: "sha256:deadbeef",
		Tenant:   "default",
		Platform: "onebot",
		Account:  "10001",
		Kind:     event.KindGroupMessage,
		Chat:     event.Chat{ID: "chat-1"},
	}
}

func testEffect() effect.Effect {
	return effect.Effect{
		ID:       "evt-1/plugin/0",
		DedupKey: "effect:abc",
		ReplyTo:  "sha256:deadbeef",
		ShardKey: "default/onebot/10001/chat/chat-1",
		Action:   effect.ActionSend,
	}
}

func attrValue(attrs []attribute.KeyValue, key string) (string, bool) {
	for _, kv := range attrs {
		if string(kv.Key) == key {
			return kv.Value.String(), true
		}
	}
	return "", false
}

func spanByName(t *testing.T, spans tracetest.SpanStubs, name string) tracetest.SpanStub {
	t.Helper()
	for _, s := range spans {
		if s.Name == name {
			return s
		}
	}
	t.Fatalf("span %q not found in %v", name, spanNames(spans))
	return tracetest.SpanStub{}
}

func spanNames(spans tracetest.SpanStubs) []string {
	out := make([]string, 0, len(spans))
	for _, s := range spans {
		out = append(out, s.Name)
	}
	return out
}

// installTestProvider 把 SDK provider 设为全局并登记清理；只用于本包测试。
func installTestProvider(t *testing.T) (*sdktrace.TracerProvider, *tracetest.InMemoryExporter) {
	t.Helper()
	exp := tracetest.NewInMemoryExporter()
	tp, err := newTracerProvider(Config{Enabled: true, ServiceName: "remilia-test", SampleRatio: 1}, exp)
	if err != nil {
		t.Fatalf("newTracerProvider: %v", err)
	}
	prev := otel.GetTracerProvider()
	prevPropagator := otel.GetTextMapPropagator()
	otel.SetTracerProvider(tp)
	t.Cleanup(func() {
		_ = tp.Shutdown(context.Background())
		otel.SetTracerProvider(prev)
		otel.SetTextMapPropagator(prevPropagator)
	})
	return tp, exp
}

func TestSetupDisabledIsNoop(t *testing.T) {
	shutdown, err := Setup(context.Background(), Config{})
	if err != nil {
		t.Fatalf("Setup(disabled): %v", err)
	}
	if err := shutdown(context.Background()); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
	// 关闭函数必须可安全重复调用。
	if err := shutdown(context.Background()); err != nil {
		t.Fatalf("shutdown twice: %v", err)
	}

	ctx, span := StartEventSpan(context.Background(), testEvent())
	defer span.End()
	if span.IsRecording() {
		t.Fatal("disabled tracing must not record spans")
	}
	if got := TraceID(ctx); got != "" {
		t.Fatalf("TraceID with no-op provider = %q, want empty", got)
	}
	if SpanContextValid(ctx) {
		t.Fatal("SpanContextValid must be false without a provider")
	}
}

func TestSetupEnabledRequiresEndpoint(t *testing.T) {
	if _, err := Setup(context.Background(), Config{Enabled: true}); err == nil {
		t.Fatal("Setup(enabled, no endpoint) must fail")
	}
}

func TestSetupEnabledInstallsProvider(t *testing.T) {
	prev := otel.GetTracerProvider()
	prevPropagator := otel.GetTextMapPropagator()
	t.Cleanup(func() {
		otel.SetTracerProvider(prev)
		otel.SetTextMapPropagator(prevPropagator)
	})

	shutdown, err := Setup(context.Background(), Config{
		Enabled:     true,
		Endpoint:    "127.0.0.1:4318",
		ServiceName: "remilia-test",
		SampleRatio: 1,
		Insecure:    true,
	})
	if err != nil {
		t.Fatalf("Setup(enabled): %v", err)
	}
	if _, ok := otel.GetTracerProvider().(*sdktrace.TracerProvider); !ok {
		t.Fatalf("global provider = %T, want *sdktrace.TracerProvider", otel.GetTracerProvider())
	}
	// 没有产生 span 时 shutdown 不会访问 collector。
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := shutdown(ctx); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
}

func TestSpanPropagationAndAttributes(t *testing.T) {
	tp, exp := installTestProvider(t)

	ev := testEvent()
	eff := testEffect()
	root, ingest := StartEventSpan(context.Background(), ev)
	root, engineSpan := StartEventOp(root, "engine.process", ev)
	root, emitSpan := StartEffectOp(root, "effect.emit", eff)
	_, sendSpan := StartEffectOp(root, "outbox.send", eff,
		attribute.String("account.key", "default/onebot/10001"))
	sendSpan.End()
	emitSpan.End()
	engineSpan.End()
	ingest.End()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := tp.ForceFlush(ctx); err != nil {
		t.Fatalf("ForceFlush: %v", err)
	}
	spans := exp.GetSpans()
	if len(spans) != 4 {
		t.Fatalf("spans = %v, want 4", spanNames(spans))
	}

	ingestStub := spanByName(t, spans, "event.ingest")
	engineStub := spanByName(t, spans, "engine.process")
	emitStub := spanByName(t, spans, "effect.emit")
	sendStub := spanByName(t, spans, "outbox.send")

	traceID := ingestStub.SpanContext.TraceID()
	if !traceID.IsValid() {
		t.Fatal("ingest span has invalid trace id")
	}
	for _, stub := range []tracetest.SpanStub{engineStub, emitStub, sendStub} {
		if got := stub.SpanContext.TraceID(); got != traceID {
			t.Fatalf("%s trace id = %s, want %s", stub.Name, got, traceID)
		}
	}
	if got := engineStub.Parent.SpanID(); got != ingestStub.SpanContext.SpanID() {
		t.Fatalf("engine.process parent = %s, want ingest %s", got, ingestStub.SpanContext.SpanID())
	}
	if got := emitStub.Parent.SpanID(); got != engineStub.SpanContext.SpanID() {
		t.Fatalf("effect.emit parent = %s, want engine %s", got, engineStub.SpanContext.SpanID())
	}
	if got := sendStub.Parent.SpanID(); got != emitStub.SpanContext.SpanID() {
		t.Fatalf("outbox.send parent = %s, want emit %s", got, emitStub.SpanContext.SpanID())
	}

	for _, stub := range []tracetest.SpanStub{ingestStub, engineStub} {
		if got, _ := attrValue(stub.Attributes, "event.id"); got != ev.ID {
			t.Fatalf("%s event.id = %q, want %q", stub.Name, got, ev.ID)
		}
		if got, _ := attrValue(stub.Attributes, "event.dedup_key"); got != ev.DedupKey {
			t.Fatalf("%s event.dedup_key = %q, want %q", stub.Name, got, ev.DedupKey)
		}
		if got, _ := attrValue(stub.Attributes, "account.account"); got != ev.Account {
			t.Fatalf("%s account.account = %q, want %q", stub.Name, got, ev.Account)
		}
	}
	for _, stub := range []tracetest.SpanStub{emitStub, sendStub} {
		if got, _ := attrValue(stub.Attributes, "effect.dedup_key"); got != eff.DedupKey {
			t.Fatalf("%s effect.dedup_key = %q, want %q", stub.Name, got, eff.DedupKey)
		}
		if got, _ := attrValue(stub.Attributes, "event.dedup_key"); got != eff.ReplyTo {
			t.Fatalf("%s event.dedup_key = %q, want %q", stub.Name, got, eff.ReplyTo)
		}
	}
	if got, _ := attrValue(sendStub.Attributes, "account.key"); got != "default/onebot/10001" {
		t.Fatalf("outbox.send account.key = %q", got)
	}
}

func TestEventAttrsIncludeTraceID(t *testing.T) {
	ev := testEvent()
	ev.TraceID = "4bf92f3577b34da6a3ce929d0e0e4736"
	attrs := EventAttrs(ev)
	if got, _ := attrValue(attrs, "event.trace_id"); got != ev.TraceID {
		t.Fatalf("event.trace_id = %q, want %q", got, ev.TraceID)
	}
}

func TestDumpWritesProfiles(t *testing.T) {
	dir := t.TempDir()
	paths, err := Dump(dir)
	if err != nil {
		t.Fatalf("Dump: %v", err)
	}
	if len(paths) != 2 {
		t.Fatalf("paths = %v, want goroutine+heap", paths)
	}
	stack, err := os.ReadFile(paths[0])
	if err != nil {
		t.Fatalf("read goroutine dump: %v", err)
	}
	if !strings.Contains(string(stack), "goroutine ") {
		t.Fatalf("goroutine dump does not look like runtime.Stack output: %q", string(stack[:min(len(stack), 64)]))
	}
	info, err := os.Stat(paths[1])
	if err != nil {
		t.Fatalf("stat heap dump: %v", err)
	}
	if info.Size() == 0 {
		t.Fatal("heap dump is empty")
	}
}

func TestDumpOnSignalRejectsEmptyDir(t *testing.T) {
	stop, err := DumpOnSignal(context.Background(), DumpConfig{}, nil, nil)
	if err == nil {
		stop()
		t.Fatal("DumpOnSignal without dir must fail")
	}
}
