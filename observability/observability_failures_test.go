package observability

import (
	"context"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
)

// TestSetupTwiceReplacesProviderAndInstallsPropagator 覆盖 #401：重复 Setup
// 必须可关闭旧/新 provider，并重新安装 W3C 传播器；disabled Setup 不得覆盖
// 当前已启用的 provider。
func TestSetupTwiceReplacesProviderAndInstallsPropagator(t *testing.T) {
	prevProvider := otel.GetTracerProvider()
	prevPropagator := otel.GetTextMapPropagator()
	t.Cleanup(func() {
		otel.SetTracerProvider(prevProvider)
		otel.SetTextMapPropagator(prevPropagator)
	})

	shutdown1, err := Setup(context.Background(), Config{
		Enabled: true, Endpoint: "127.0.0.1:4318", Insecure: true,
		ServiceName: "first", SampleRatio: 1,
	})
	if err != nil {
		t.Fatalf("first Setup: %v", err)
	}
	firstProvider := otel.GetTracerProvider()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = shutdown1(ctx)
	})

	shutdown2, err := Setup(context.Background(), Config{
		Enabled: true, Endpoint: "127.0.0.1:4319", Insecure: true,
		ServiceName: "second", SampleRatio: 1,
	})
	if err != nil {
		t.Fatalf("second Setup: %v", err)
	}
	secondProvider := otel.GetTracerProvider()
	secondPropagator := otel.GetTextMapPropagator()
	if secondProvider == firstProvider {
		t.Fatal("second Setup did not replace global tracer provider")
	}
	if secondPropagator == nil {
		t.Fatal("second Setup left nil propagator")
	}
	carrier := propagation.MapCarrier{"traceparent": "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"}
	extracted := secondPropagator.Extract(context.Background(), carrier)
	if got := TraceID(extracted); got != "4bf92f3577b34da6a3ce929d0e0e4736" {
		t.Fatalf("W3C TraceContext not installed after second Setup: TraceID=%q", got)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := shutdown2(ctx); err != nil {
		t.Fatalf("shutdown second: %v", err)
	}
	// 关闭后再次重启 Setup 仍可工作。
	shutdown3, err := Setup(context.Background(), Config{
		Enabled: true, Endpoint: "127.0.0.1:4320", Insecure: true, SampleRatio: 1,
	})
	if err != nil {
		t.Fatalf("third Setup: %v", err)
	}
	ctx3, cancel3 := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel3()
	if err := shutdown3(ctx3); err != nil {
		t.Fatalf("shutdown third: %v", err)
	}
}

// TestSetupDisabledDoesNotOverrideEnabledGlobals 覆盖 #401：在 tracing 已启用
// 时调用 disabled Setup 不得替换 provider/propagator。
func TestSetupDisabledDoesNotOverrideEnabledGlobals(t *testing.T) {
	prevProvider := otel.GetTracerProvider()
	prevPropagator := otel.GetTextMapPropagator()
	t.Cleanup(func() {
		otel.SetTracerProvider(prevProvider)
		otel.SetTextMapPropagator(prevPropagator)
	})
	shutdown, err := Setup(context.Background(), Config{
		Enabled: true, Endpoint: "127.0.0.1:4318", Insecure: true, SampleRatio: 1,
	})
	if err != nil {
		t.Fatalf("Setup enabled: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = shutdown(ctx)
	})
	provider := otel.GetTracerProvider()
	propagator := otel.GetTextMapPropagator()
	disabledShutdown, err := Setup(context.Background(), Config{})
	if err != nil {
		t.Fatalf("Setup disabled: %v", err)
	}
	if err := disabledShutdown(context.Background()); err != nil {
		t.Fatalf("disabled shutdown: %v", err)
	}
	if otel.GetTracerProvider() != provider || !reflect.DeepEqual(otel.GetTextMapPropagator(), propagator) {
		t.Fatal("disabled Setup replaced enabled globals")
	}
}

// TestSetupEndpointErrorDoesNotLeakCredentials 覆盖 #401：失败 Setup 的错误
// 不得回显 endpoint 中的 userinfo 或 headers 凭据。
func TestSetupEndpointErrorDoesNotLeakCredentials(t *testing.T) {
	const secret = "OBS-ENDPOINT-SECRET-42"
	_, err := Setup(context.Background(), Config{
		Enabled:  true,
		Endpoint: "http://collector:" + secret + "@[::1",
		Insecure: true,
		Headers:  map[string]string{"Authorization": "Bearer " + secret},
	})
	if err == nil {
		t.Fatal("invalid endpoint Setup unexpectedly succeeded")
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("Setup error leaked credential: %v", err)
	}
}

// TestDumpCollisionSuffixesAndConcurrentCalls 覆盖 #401：相同时间戳重复 dump
// 必须生成独立文件且不覆盖已有内容；并发 Dump 路径全部唯一。
func TestDumpCollisionSuffixesAndConcurrentCalls(t *testing.T) {
	dir := t.TempDir()
	stamp := time.Date(2026, 12, 19, 2, 3, 4, 5, time.UTC)
	first, err := dumpAt(dir, stamp)
	if err != nil {
		t.Fatalf("dumpAt first: %v", err)
	}
	firstStack, err := os.ReadFile(first[0])
	if err != nil || len(firstStack) == 0 {
		t.Fatalf("read first stack: len=%d err=%v", len(firstStack), err)
	}
	second, err := dumpAt(dir, stamp)
	if err != nil {
		t.Fatalf("dumpAt second: %v", err)
	}
	if first[0] == second[0] || first[1] == second[1] {
		t.Fatalf("same-timestamp dumps collided: first=%v second=%v", first, second)
	}
	again, err := os.ReadFile(first[0])
	if err != nil || string(again) != string(firstStack) {
		t.Fatal("second same-timestamp dump overwrote first stack file")
	}
	for _, path := range append(first, second...) {
		info, err := os.Stat(path)
		if err != nil || info.Size() == 0 {
			t.Fatalf("dump file %s missing/empty: %v", path, err)
		}
	}

	concurrentDir := t.TempDir()
	const workers = 8
	start := make(chan struct{})
	var wg sync.WaitGroup
	pathsCh := make(chan []string, workers)
	errCh := make(chan error, workers)
	for range workers {
		wg.Go(func() {
			<-start
			paths, err := Dump(concurrentDir)
			if err != nil {
				errCh <- err
				return
			}
			pathsCh <- paths
		})
	}
	close(start)
	wg.Wait()
	close(pathsCh)
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent Dump: %v", err)
	}
	seen := make(map[string]bool)
	for paths := range pathsCh {
		if len(paths) != 2 {
			t.Fatalf("Dump paths = %v, want 2", paths)
		}
		for _, p := range paths {
			if seen[p] {
				t.Fatalf("duplicate concurrent Dump path %s", p)
			}
			seen[p] = true
		}
	}
	entries, err := os.ReadDir(concurrentDir)
	if err != nil || len(entries) != workers*2 {
		t.Fatalf("concurrent dump files = %d (%v), want %d", len(entries), err, workers*2)
	}
}
