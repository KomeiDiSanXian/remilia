package wasm

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/plugin/trust"
)

func testManifest(name string) plugin.Manifest {
	return plugin.Manifest{
		APIVersion: "v2",
		Name:       name,
		Version:    "1.0.0",
		Scope:      plugin.ScopeNode,
		Source:     plugin.SourceWASM,
		Isolation:  plugin.IsolationSandbox,
	}
}

func testEvent() event.Event {
	at := time.Unix(1700000000, 0).UTC()
	return event.Event{
		Schema:     event.SchemaVersion,
		ID:         "01J00000000000000000000000",
		DedupKey:   event.MakeDedupKey("default", "onebot", "10001", "20002", "msg-1"),
		NativeID:   "msg-1",
		Tenant:     "default",
		Platform:   "onebot",
		Account:    "10001",
		Kind:       event.KindGroupMessage,
		OccurredAt: at,
		ReceivedAt: at,
		Chat:       event.Chat{ID: "20002", IsGroup: true},
		Sender:     event.User{ID: "30003", DisplayName: "alice"},
		Segments:   []event.Segment{{Type: event.SegmentText, Text: "ping"}},
	}
}

// TestConcurrentRuntimeCreationIsRaceFree 验证多个插件实例并发创建时不会触发
// wazero v1.12 全局 version 懒初始化的数据竞争（并行 fixture/dev harness 暴露，见 #425/#516）。
// 单独运行该测试即可在未串行化创建时触发 -race。
func TestConcurrentRuntimeCreationIsRaceFree(t *testing.T) {
	path := writeFixture(t, fixtureOptions{})
	const count = 8
	start := make(chan struct{})
	errs := make(chan error, count)
	var wg sync.WaitGroup
	for i := range count {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			<-start
			p, err := New(context.Background(), path, testManifest("concurrent-"+string(rune('a'+index))), Options{})
			if err != nil {
				errs <- err
				return
			}
			_, err = p.Handle(context.Background(), testEvent())
			if closeErr := p.Close(); err == nil {
				err = closeErr
			}
			errs <- err
		}(i)
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent New/Handle: %v", err)
		}
	}
}

func TestLoadAndHandle(t *testing.T) {
	path := writeFixture(t, fixtureOptions{})
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	p, err := New(context.Background(), path, testManifest("echo"), Options{Logger: logger})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = p.Close() }()

	effects, err := p.Handle(context.Background(), testEvent())
	if err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if len(effects) != 1 {
		t.Fatalf("effects = %d, want 1", len(effects))
	}
	got := effects[0]
	if got.Action != effect.ActionSend {
		t.Fatalf("action = %q", got.Action)
	}
	if got.Chat.ID != "20002" {
		t.Fatalf("chat = %q", got.Chat.ID)
	}
	if len(got.Message.Segments) != 1 || got.Message.Segments[0].Text != "pong" {
		t.Fatalf("segments = %+v", got.Message.Segments)
	}
	for name, value := range map[string]string{"id": got.ID, "dedup": got.DedupKey, "shard": got.ShardKey, "reply_to": got.ReplyTo} {
		if value == "" {
			t.Fatalf("%s is empty", name)
		}
	}
	if !strings.Contains(logs.String(), "hello from wasm") {
		t.Fatalf("host_log output missing: %q", logs.String())
	}
	if p.MemorySize() == 0 {
		t.Fatal("memory size is zero")
	}
}

func TestModuleWithoutHostImports(t *testing.T) {
	path := writeFixture(t, fixtureOptions{noHostImports: true})
	p, err := New(context.Background(), path, testManifest("plain"), Options{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = p.Close() }()
	effects, err := p.Handle(context.Background(), event.Event{
		DedupKey: "minimal",
		Chat:     event.Chat{ID: "c1"},
		Segments: []event.Segment{{Type: event.SegmentText, Text: "ping"}},
	})
	if err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if len(effects) != 1 || effects[0].Chat.ID != "c1" || effects[0].Message.Segments[0].Text != "pong" {
		t.Fatalf("effects = %+v", effects)
	}
}

func TestLoadAndInvokeThroughHost(t *testing.T) {
	path := writeFixture(t, fixtureOptions{})
	factory, err := Factory(path, testManifest("echo"), Options{})
	if err != nil {
		t.Fatalf("Factory: %v", err)
	}
	registry := plugin.NewRegistry()
	if err := registry.Register(factory); err != nil {
		t.Fatalf("Register: %v", err)
	}
	host, err := plugin.NewHost(plugin.HostConfig{Scope: plugin.ScopeNode, Registry: registry})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	ctx := context.Background()
	if err := host.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	inst, ok := host.Get("echo")
	if !ok {
		t.Fatal("plugin instance not found")
	}
	p, ok := inst.(*Plugin)
	if !ok {
		t.Fatalf("instance type = %T", inst)
	}
	effects, err := p.Handle(ctx, testEvent())
	if err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if len(effects) != 1 || effects[0].Chat.ID != "20002" {
		t.Fatalf("effects = %+v", effects)
	}
	if err := host.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if _, err := p.Handle(ctx, testEvent()); !errors.Is(err, ErrClosed) {
		t.Fatalf("Handle after Stop = %v, want ErrClosed", err)
	}
}

func TestRejectsMalformedManifest(t *testing.T) {
	valid := writeFixture(t, fixtureOptions{})
	cases := []struct {
		name     string
		mutate   func(*plugin.Manifest)
		wantErr  error
		wantText string
	}{
		{
			name: "process source",
			mutate: func(m *plugin.Manifest) {
				m.Source = plugin.SourceProcess
				m.Isolation = plugin.IsolationProcess
			},
			wantErr:  plugin.ErrProcessNotImplemented,
			wantText: "process runtime not implemented",
		},
		{
			name: "native source",
			mutate: func(m *plugin.Manifest) {
				m.Source = plugin.SourceNative
				m.Isolation = plugin.IsolationInProc
			},
			wantErr:  ErrUnsupportedSource,
			wantText: "unsupported plugin source",
		},
		{
			name: "wrong isolation",
			mutate: func(m *plugin.Manifest) {
				m.Isolation = plugin.IsolationInProc
			},
			wantErr:  ErrInvalidManifest,
			wantText: "must use sandbox isolation",
		},
		{
			name: "wrong api version",
			mutate: func(m *plugin.Manifest) {
				m.APIVersion = "v1"
			},
			wantErr:  ErrInvalidManifest,
			wantText: "api_version",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := testManifest("bad")
			tc.mutate(&m)
			if _, err := Factory(valid, m, Options{}); err == nil {
				t.Fatal("Factory accepted invalid manifest")
			} else {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("error = %v, want %v", err, tc.wantErr)
				}
				if !strings.Contains(err.Error(), tc.wantText) {
					t.Fatalf("error = %v, want text %q", err, tc.wantText)
				}
			}
		})
	}
}

func TestRejectsInvalidOptions(t *testing.T) {
	path := writeFixture(t, fixtureOptions{})
	_, err := Load(path, testManifest("big"), Options{MemoryLimitPages: maxMemoryPages + 1})
	if !errors.Is(err, ErrInvalidOptions) {
		t.Fatalf("error = %v, want ErrInvalidOptions", err)
	}
}

func TestRejectsMissingOrBadExports(t *testing.T) {
	cases := []struct {
		name string
		opts fixtureOptions
		want error
	}{
		{"missing handle", fixtureOptions{omitHandle: true}, ErrMissingExport},
		{"missing alloc", fixtureOptions{omitAlloc: true}, ErrMissingExport},
		{"missing memory", fixtureOptions{omitMemory: true}, ErrMissingExport},
		{"bad handle signature", fixtureOptions{badHandleSig: true}, ErrExportSignature},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := writeFixture(t, tc.opts)
			_, err := Load(path, testManifest("bad"), Options{})
			if !errors.Is(err, tc.want) {
				t.Fatalf("error = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestRejectsDeniedImport(t *testing.T) {
	path := writeFixture(t, fixtureOptions{importWASI: true})
	_, err := Load(path, testManifest("wasi"), Options{})
	if !errors.Is(err, ErrImportDenied) {
		t.Fatalf("error = %v, want ErrImportDenied", err)
	}
	if !strings.Contains(err.Error(), "wasi_snapshot_preview1") {
		t.Fatalf("error = %v, want denied module name", err)
	}
}

func TestMemoryLimitSurfaced(t *testing.T) {
	// 模块声明至少 2 页，运行时只允许 1 页：wazero 在编译阶段就会拒绝。
	path := writeFixture(t, fixtureOptions{pages: 2})
	_, err := Load(path, testManifest("hungry"), Options{MemoryLimitPages: 1})
	if !errors.Is(err, ErrCompile) {
		t.Fatalf("error = %v, want ErrCompile", err)
	}
	if !strings.Contains(err.Error(), "hungry") || !strings.Contains(strings.ToLower(err.Error()), "memory") {
		t.Fatalf("error = %v, want plugin name and memory details", err)
	}
}

func TestCallTimeoutAndClosedInstanceState(t *testing.T) {
	path := writeFixture(t, fixtureOptions{loop: true})
	p, err := New(context.Background(), path, testManifest("spin"), Options{CallTimeout: 100 * time.Millisecond})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = p.Close() }()

	handleDone := make(chan error, 1)
	go func() {
		_, err := p.Handle(context.Background(), testEvent())
		handleDone <- err
	}()
	select {
	case err = <-handleDone:
	case <-time.After(5 * time.Second):
		t.Fatal("Handle did not return after CallTimeout (deadlock guard)")
	}
	if !errors.Is(err, ErrCallTimeout) {
		t.Fatalf("error = %v, want ErrCallTimeout", err)
	}
	if _, err := p.Handle(context.Background(), testEvent()); !errors.Is(err, ErrClosed) {
		t.Fatalf("second Handle = %v, want ErrClosed", err)
	}
}

func TestTrapSurfaced(t *testing.T) {
	path := writeFixture(t, fixtureOptions{trap: true})
	p, err := New(context.Background(), path, testManifest("trap"), Options{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = p.Close() }()
	_, err = p.Handle(context.Background(), testEvent())
	if !errors.Is(err, ErrCallFailed) {
		t.Fatalf("error = %v, want ErrCallFailed", err)
	}
	if !strings.Contains(strings.ToLower(err.Error()), "unreachable") {
		t.Fatalf("error = %v, want trap details", err)
	}
}

func TestResponseLimitsAndProtocol(t *testing.T) {
	t.Run("response too large", func(t *testing.T) {
		path := writeFixture(t, fixtureOptions{})
		// 探针不调用 handle，所以加载会成功；实际调用才会超限。
		p, err := New(context.Background(), path, testManifest("loud"), Options{ResponseSizeMax: 8})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer func() { _ = p.Close() }()
		if _, err := p.Handle(context.Background(), testEvent()); !errors.Is(err, ErrResponseTooLarge) {
			t.Fatalf("error = %v, want ErrResponseTooLarge", err)
		}
	})
	t.Run("guest error", func(t *testing.T) {
		path := writeFixture(t, fixtureOptions{response: `{"schema":1,"error":"boom"}`})
		p, err := New(context.Background(), path, testManifest("sad"), Options{})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer func() { _ = p.Close() }()
		_, err = p.Handle(context.Background(), testEvent())
		if !errors.Is(err, ErrGuest) || !strings.Contains(err.Error(), "boom") {
			t.Fatalf("error = %v, want ErrGuest with guest text", err)
		}
	})
	t.Run("bad schema", func(t *testing.T) {
		path := writeFixture(t, fixtureOptions{response: `{"schema":2,"effects":[]}`})
		p, err := New(context.Background(), path, testManifest("future"), Options{})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer func() { _ = p.Close() }()
		if _, err := p.Handle(context.Background(), testEvent()); !errors.Is(err, ErrProtocol) {
			t.Fatalf("error = %v, want ErrProtocol", err)
		}
	})
	t.Run("out of range response", func(t *testing.T) {
		path := writeFixture(t, fixtureOptions{badRespPtr: true})
		p, err := New(context.Background(), path, testManifest("oob"), Options{})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer func() { _ = p.Close() }()
		if _, err := p.Handle(context.Background(), testEvent()); !errors.Is(err, ErrMemoryAccess) {
			t.Fatalf("error = %v, want ErrMemoryAccess", err)
		}
	})
}

func TestRejectsUntrustedPlugin(t *testing.T) {
	path := writeFixture(t, fixtureOptions{})
	registry := plugin.NewRegistry()
	key := make(ed25519.PublicKey, ed25519.PublicKeySize)
	registry.SetTrustPolicy(&trust.Policy{
		TrustedKeys: map[string]ed25519.PublicKey{"deploy": key},
		Lockfile:    trust.NewLockfile(), // 没有 success 条目
	})
	_, err := Load(path, testManifest("unsigned"), Options{Registry: registry})
	if !errors.Is(err, ErrUntrusted) {
		t.Fatalf("error = %v, want ErrUntrusted", err)
	}
	if !strings.Contains(err.Error(), "unsigned") || !strings.Contains(err.Error(), "lockfile") {
		t.Fatalf("error = %v, want plugin name and lockfile details", err)
	}
}

func TestFactoryInstancesAreIndependent(t *testing.T) {
	path := writeFixture(t, fixtureOptions{})
	factory, err := Factory(path, testManifest("echo"), Options{})
	if err != nil {
		t.Fatalf("Factory: %v", err)
	}
	first, err := factory().Setup(&plugin.Context{Ctx: context.Background()})
	if err != nil {
		t.Fatalf("first Setup: %v", err)
	}
	second, err := factory().Setup(&plugin.Context{Ctx: context.Background()})
	if err != nil {
		t.Fatalf("second Setup: %v", err)
	}
	p1, ok1 := first.(*Plugin)
	p2, ok2 := second.(*Plugin)
	if !ok1 || !ok2 {
		t.Fatalf("instances = %T, %T", first, second)
	}
	if p1 == p2 {
		t.Fatal("factory returned the same instance")
	}
	if err := p1.Close(); err != nil {
		t.Fatalf("close first: %v", err)
	}
	if _, err := p1.Handle(context.Background(), testEvent()); !errors.Is(err, ErrClosed) {
		t.Fatalf("first Handle = %v, want ErrClosed", err)
	}
	if _, err := p2.Handle(context.Background(), testEvent()); err != nil {
		t.Fatalf("second Handle after first close: %v", err)
	}
	if err := p2.Close(); err != nil {
		t.Fatalf("close second: %v", err)
	}
}
