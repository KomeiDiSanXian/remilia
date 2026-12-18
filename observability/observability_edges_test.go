package observability

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/baggage"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

// TestSetupInstallsW3CPropagatorAndRestoresGlobals 覆盖 #394：启用 Setup 后
// 全局传播器支持 W3C traceparent 与 baggage 注入/提取，并在测试清理中恢复
// 全局 tracer provider 与 propagator。
func TestSetupInstallsW3CPropagatorAndRestoresGlobals(t *testing.T) {
	prevProvider := otel.GetTracerProvider()
	prevPropagator := otel.GetTextMapPropagator()
	t.Cleanup(func() {
		otel.SetTracerProvider(prevProvider)
		otel.SetTextMapPropagator(prevPropagator)
	})

	var (
		shutdownOnce sync.Once
		shutdownErr  error
	)
	shutdown, err := Setup(context.Background(), Config{
		Enabled:     true,
		Endpoint:    " 127.0.0.1:4318 ",
		ServiceName: "propagator-test",
		SampleRatio: 1,
		Insecure:    true,
	})
	if err != nil {
		t.Fatalf("Setup(enabled): %v", err)
	}
	shutdownNow := func() error {
		shutdownOnce.Do(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			shutdownErr = shutdown(ctx)
		})
		return shutdownErr
	}
	t.Cleanup(func() { _ = shutdownNow() })

	traceID, err := trace.TraceIDFromHex("4bf92f3577b34da6a3ce929d0e0e4736")
	if err != nil {
		t.Fatalf("TraceIDFromHex: %v", err)
	}
	spanID, err := trace.SpanIDFromHex("00f067aa0ba902b7")
	if err != nil {
		t.Fatalf("SpanIDFromHex: %v", err)
	}
	member, err := baggage.NewMember("tenant", "default")
	if err != nil {
		t.Fatalf("baggage.NewMember: %v", err)
	}
	bag, err := baggage.New(member)
	if err != nil {
		t.Fatalf("baggage.New: %v", err)
	}
	spanCtx := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID: traceID, SpanID: spanID, TraceFlags: trace.FlagsSampled, Remote: true,
	})
	ctx := trace.ContextWithSpanContext(context.Background(), spanCtx)
	ctx = baggage.ContextWithBaggage(ctx, bag)

	carrier := propagation.MapCarrier{}
	otel.GetTextMapPropagator().Inject(ctx, carrier)
	if got, want := carrier["traceparent"], "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"; got != want {
		t.Fatalf("traceparent = %q, want %q", got, want)
	}
	if got := carrier["baggage"]; got != "tenant=default" {
		t.Fatalf("baggage = %q, want tenant=default", got)
	}

	extracted := otel.GetTextMapPropagator().Extract(context.Background(), carrier)
	gotSpan := trace.SpanContextFromContext(extracted)
	if !gotSpan.IsValid() || gotSpan.TraceID() != traceID || gotSpan.SpanID() != spanID || !gotSpan.IsSampled() {
		t.Fatalf("extracted span context = %+v", gotSpan)
	}
	if got := baggage.FromContext(extracted).Member("tenant").Value(); got != "default" {
		t.Fatalf("extracted baggage tenant = %q, want default", got)
	}
	if err := shutdownNow(); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
}

// TestSetupErrorDoesNotMutateGlobals 覆盖启用配置错误时返回错误且不改写全局
// provider/propagator。
func TestSetupErrorDoesNotMutateGlobals(t *testing.T) {
	prevProvider := otel.GetTracerProvider()
	prevPropagator := otel.GetTextMapPropagator()
	if _, err := Setup(context.Background(), Config{Enabled: true}); err == nil {
		t.Fatal("Setup(enabled, no endpoint) must fail")
	}
	if !reflect.DeepEqual(otel.GetTracerProvider(), prevProvider) {
		t.Fatal("failed Setup mutated global tracer provider")
	}
	if !reflect.DeepEqual(otel.GetTextMapPropagator(), prevPropagator) {
		t.Fatal("failed Setup mutated global propagator")
	}
}

// TestNormalizeEndpoint 覆盖补全 scheme 与已有 scheme/空白处理。
func TestNormalizeEndpoint(t *testing.T) {
	cases := []struct {
		name     string
		endpoint string
		insecure bool
		want     string
	}{
		{"insecure adds http", "127.0.0.1:4318", true, "http://127.0.0.1:4318"},
		{"secure adds https", "127.0.0.1:4318", false, "https://127.0.0.1:4318"},
		{"existing http preserved", " http://collector:4318/otlp ", true, "http://collector:4318/otlp"},
		{"existing https preserved", "https://collector.example.com/otlp", false, "https://collector.example.com/otlp"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := normalizeEndpoint(tc.endpoint, tc.insecure); got != tc.want {
				t.Fatalf("normalizeEndpoint(%q,%t) = %q, want %q", tc.endpoint, tc.insecure, got, tc.want)
			}
		})
	}
}

// TestNewTracerProviderClampsSampleRatio 覆盖负采样率钳制到 0、大于 1 钳制到 1
// 以及边界采样行为，并确保 provider 关闭无泄漏。
func TestNewTracerProviderClampsSampleRatio(t *testing.T) {
	cases := []struct {
		name    string
		ratio   float64
		sampled bool
	}{
		{"negative clamps to zero", -0.5, false},
		{"zero drops", 0, false},
		{"one records", 1, true},
		{"above one clamps to one", 2.5, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			exporter := tracetest.NewInMemoryExporter()
			tp, err := newTracerProvider(Config{SampleRatio: tc.ratio}, exporter)
			if err != nil {
				t.Fatalf("newTracerProvider: %v", err)
			}
			t.Cleanup(func() {
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
				_ = tp.Shutdown(ctx)
			})
			_, span := tp.Tracer("sample-test").Start(context.Background(), "ratio-span")
			span.End()
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			if err := tp.ForceFlush(ctx); err != nil {
				t.Fatalf("ForceFlush: %v", err)
			}
			spans := exporter.GetSpans()
			if tc.sampled {
				if len(spans) != 1 || spans[0].Name != "ratio-span" {
					t.Fatalf("recorded spans = %v, want 1 ratio-span", spanNames(spans))
				}
			} else if len(spans) != 0 {
				t.Fatalf("unexpected spans for ratio %v: %v", tc.ratio, spanNames(spans))
			}
		})
	}
}

// TestDumpRejectsInvalidConfigAndDirectory 覆盖 Dump/DumpOnSignal 对空配置与
// 被文件占用目录的明确错误，且不修改既有文件。
func TestDumpRejectsInvalidConfigAndDirectory(t *testing.T) {
	if _, err := Dump(""); err == nil || !strings.Contains(err.Error(), "coredump dir is required") {
		t.Fatalf("Dump(empty) error = %v", err)
	}
	blocker := filepath.Join(t.TempDir(), "blocked")
	if err := os.WriteFile(blocker, []byte("keep"), 0o600); err != nil {
		t.Fatalf("WriteFile blocker: %v", err)
	}
	if _, err := Dump(blocker); err == nil || !strings.Contains(err.Error(), "create coredump dir") {
		t.Fatalf("Dump(file dir) error = %v", err)
	}
	stop, err := DumpOnSignal(context.Background(), DumpConfig{Dir: blocker}, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "create coredump dir") {
		t.Fatalf("DumpOnSignal(file dir) error = %v", err)
	}
	if stop != nil {
		t.Fatal("failed DumpOnSignal returned non-nil stop")
	}
	if raw, err := os.ReadFile(blocker); err != nil || string(raw) != "keep" {
		t.Fatalf("blocker changed: %q, %v", raw, err)
	}
}

// TestDumpOnSignalStopIsIdempotentAndCreatesDir 覆盖 stop 重复调用、nil context、
// context 取消以及未收到信号时不写 dump 文件。
func TestDumpOnSignalStopIsIdempotentAndCreatesDir(t *testing.T) {
	t.Run("stop twice", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "nested", "dump")
		stop, err := DumpOnSignal(context.Background(), DumpConfig{Dir: dir}, nil, nil)
		if err != nil {
			t.Fatalf("DumpOnSignal: %v", err)
		}
		info, err := os.Stat(dir)
		if err != nil || !info.IsDir() {
			t.Fatalf("dump dir not created: %v", err)
		}
		stop()
		stop()
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("ReadDir: %v", err)
		}
		if len(entries) != 0 {
			t.Fatalf("unexpected dump files without signal: %v", entries)
		}
	})

	t.Run("nil context", func(t *testing.T) {
		dir := t.TempDir()
		var nilCtx context.Context
		stop, err := DumpOnSignal(nilCtx, DumpConfig{Dir: dir}, func([]string) {
			t.Error("onDump must not run without signal")
		}, func(error) {
			t.Error("onError must not run without signal")
		})
		if err != nil {
			t.Fatalf("DumpOnSignal(nil ctx): %v", err)
		}
		stop()
		stop()
	})

	t.Run("canceled context then stop", func(t *testing.T) {
		dir := t.TempDir()
		ctx, cancel := context.WithCancel(context.Background())
		stop, err := DumpOnSignal(ctx, DumpConfig{Dir: dir}, nil, nil)
		if err != nil {
			t.Fatalf("DumpOnSignal: %v", err)
		}
		cancel()
		stop()
		stop()
	})
}

// TestRunDumpLoopWritesOnSignalAndStopsDeterministically 覆盖信号处理循环在
// 可控 channel 下写文件、错误回调、stop 退出与 context 取消退出，无遗留 goroutine。
func TestRunDumpLoopWritesOnSignalAndStopsDeterministically(t *testing.T) {
	t.Run("signal writes profiles then stop exits", func(t *testing.T) {
		dir := t.TempDir()
		signals := make(chan os.Signal, 1)
		stop := make(chan struct{})
		dumps := make(chan []string, 1)
		errs := make(chan error, 1)
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			runDumpLoop(context.Background(), dir, signals, stop,
				func(paths []string) { dumps <- paths },
				func(err error) { errs <- err },
			)
		}()
		signals <- syscall.SIGQUIT
		select {
		case paths := <-dumps:
			if len(paths) != 2 {
				t.Fatalf("dump paths = %v, want 2", paths)
			}
			stack, err := os.ReadFile(paths[0])
			if err != nil {
				t.Fatalf("read goroutine dump: %v", err)
			}
			if !strings.Contains(string(stack), "goroutine ") {
				t.Fatalf("goroutine dump content = %q", string(stack[:min(len(stack), 64)]))
			}
			info, err := os.Stat(paths[1])
			if err != nil || info.Size() == 0 {
				t.Fatalf("heap dump stat = %+v, %v", info, err)
			}
		case err := <-errs:
			t.Fatalf("unexpected dump error: %v", err)
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for dump callback")
		}
		close(stop)
		wg.Wait()
	})

	t.Run("error callback on invalid dir", func(t *testing.T) {
		signals := make(chan os.Signal, 1)
		stop := make(chan struct{})
		errs := make(chan error, 1)
		var dumpCalled atomic.Bool
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			runDumpLoop(context.Background(), "", signals, stop,
				func([]string) { dumpCalled.Store(true) },
				func(err error) { errs <- err },
			)
		}()
		signals <- syscall.SIGABRT
		select {
		case err := <-errs:
			if !strings.Contains(err.Error(), "coredump dir is required") {
				t.Fatalf("dump error = %v, want empty dir error", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for dump error callback")
		}
		close(stop)
		wg.Wait()
		if dumpCalled.Load() {
			t.Fatal("onDump must not be called when Dump fails")
		}
	})

	t.Run("context cancellation exits loop", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		stop := make(chan struct{})
		signals := make(chan os.Signal, 1)
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			runDumpLoop(ctx, t.TempDir(), signals, stop, nil, nil)
		}()
		cancel()
		wg.Wait()
		close(stop)
	})
}
