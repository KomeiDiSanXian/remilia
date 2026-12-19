package wasm

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/i18n"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/media"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

func TestCapabilityDefaultDenyAllWithAuditAndMetrics(t *testing.T) {
	path, layouts := writeHostCallFixture(t, fixtureOptions{}, []hostCallSpec{
		{Function: HostState, Request: `{"op":"get","namespace":"n","key":"k"}`},
		{Function: HostConfig, Request: `{}`},
		{Function: HostScheduler, Request: `{"op":"list"}`},
		{Function: HostAudit, Request: `{"action":"probe"}`},
		{Function: HostHTTP, Request: `{"url":"https://example.com"}`},
		{Function: HostMedia, Request: `{"op":"normalize","hash":"` + strings.Repeat("0", 64) + `"}`},
		{Function: HostI18N, Request: `{"key":"hello"}`},
	}...)
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	var audits []plugin.AuditRecord
	p, err := New(context.Background(), path, manifestWithCapabilities("deny-all", plugin.ScopeAccount), Options{
		Logger: logger,
		Audit:  func(rec plugin.AuditRecord) { audits = append(audits, rec) },
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = p.Close() }()
	if caps := p.Capabilities(); len(caps) != 0 {
		t.Fatalf("capabilities = %v, want none", caps)
	}
	if _, err := p.Handle(context.Background(), testEvent()); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	wantFunctions := []string{HostState, HostConfig, HostScheduler, HostAudit, HostHTTP, HostMedia, HostI18N}
	for i, layout := range layouts {
		out := readHostCallOutcome(t, p, layout)
		herr := requireOutcomeError(t, out, HostStatusDenied, HostErrCapabilityDenied)
		if herr.Capability == "" {
			t.Fatalf("call %s denied error missing capability: %+v", wantFunctions[i], herr)
		}
		if strings.Contains(herr.Message, "not granted") == false {
			t.Fatalf("call %s denied message = %q", wantFunctions[i], herr.Message)
		}
	}
	if len(audits) != len(wantFunctions) {
		t.Fatalf("audit records = %d, want %d: %+v", len(audits), len(wantFunctions), audits)
	}
	for _, rec := range audits {
		if rec.Action != "wasm.capability.denied" {
			t.Fatalf("audit action = %q, want wasm.capability.denied", rec.Action)
		}
		if rec.Meta["plugin"] != "deny-all" || rec.Meta["capability"] == "" {
			t.Fatalf("audit meta = %+v", rec.Meta)
		}
	}
	stats := p.Stats()
	if stats.HostCalls != uint64(len(wantFunctions)) || stats.CapabilityDenied != uint64(len(wantFunctions)) {
		t.Fatalf("stats = %+v", stats)
	}
	if len(stats.DeniedByCapability) != len(wantFunctions) {
		t.Fatalf("denied by capability = %+v", stats.DeniedByCapability)
	}
	if !strings.Contains(logs.String(), "wasm capability denied") {
		t.Fatalf("denial log missing: %s", logs.String())
	}
}

func TestCapabilityGrantOnlyDeclared(t *testing.T) {
	path, layouts := writeHostCallFixture(t, fixtureOptions{}, []hostCallSpec{
		{Function: HostState, Request: `{"op":"put","namespace":"n","key":"k","value":"v"}`},
		{Function: HostConfig, Request: `{}`},
	}...)
	var audits []plugin.AuditRecord
	store := state.NewMemory()
	p, err := New(context.Background(), path, manifestWithCapabilities("partial", plugin.ScopeAccount, plugin.CapabilityState), Options{
		State: store,
		Audit: func(rec plugin.AuditRecord) { audits = append(audits, rec) },
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = p.Close() }()
	if _, err := p.Handle(context.Background(), testEvent()); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if out := readHostCallOutcome(t, p, layouts[0]); out.Status != HostStatusOK || !out.OK {
		t.Fatalf("granted state call = %+v, want OK", out)
	}
	requireOutcomeError(t, readHostCallOutcome(t, p, layouts[1]), HostStatusDenied, HostErrCapabilityDenied)
	if len(audits) != 1 || audits[0].Meta["capability"] != string(plugin.CapabilityConfig) {
		t.Fatalf("audits = %+v, want only config denial", audits)
	}
}

type failingGetStore struct {
	state.Store
	mu      sync.Mutex
	failOne bool
}

func (s *failingGetStore) Get(ctx context.Context, namespace, key string) ([]byte, error) {
	s.mu.Lock()
	if s.failOne {
		s.failOne = false
		s.mu.Unlock()
		return nil, errors.New("injected store failure")
	}
	s.mu.Unlock()
	return s.Store.Get(ctx, namespace, key)
}

func TestStateHostStoreErrorIsTypedAndInstanceSurvives(t *testing.T) {
	base := state.NewMemory()
	store := &failingGetStore{Store: base, failOne: true}
	path, layouts := writeHostCallFixture(t, fixtureOptions{}, []hostCallSpec{
		{Function: HostState, Request: `{"op":"put","namespace":"n","key":"k","value":"v"}`},
		{Function: HostState, Request: `{"op":"get","namespace":"n","key":"k"}`},
		{Function: HostState, Request: `{"op":"get","namespace":"n","key":"k"}`},
	}...)
	p, err := New(context.Background(), path, manifestWithCapabilities("store-error", plugin.ScopeNode, plugin.CapabilityState), Options{State: store})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = p.Close() }()
	if _, err := p.Handle(context.Background(), testEvent()); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	requireOutcomeOK(t, readHostCallOutcome(t, p, layouts[0]))
	failed := readHostCallOutcome(t, p, layouts[1])
	herr := requireOutcomeError(t, failed, HostStatusInternal, HostErrState)
	if !strings.Contains(herr.Message, "injected store failure") {
		t.Fatalf("state error message = %q", herr.Message)
	}
	if got := requireOutcomeOK(t, readHostCallOutcome(t, p, layouts[2]))["value"]; got != "v" {
		t.Fatalf("post-error get = %v, want v", got)
	}
}

func TestWasmMetricsRegisteredInHostExtensions(t *testing.T) {
	path, _ := writeHostCallFixture(t, fixtureOptions{}, hostCallSpec{
		Function: HostConfig,
		Request:  `{}`,
	})
	factory, err := Factory(path, manifestWithCapabilities("metric-probe", plugin.ScopeNode), Options{})
	if err != nil {
		t.Fatalf("Factory: %v", err)
	}
	registry := plugin.NewRegistry()
	if err := registry.Register(factory); err != nil {
		t.Fatalf("Register: %v", err)
	}
	ext := plugin.NewExtensionRegistry()
	host, err := plugin.NewHost(plugin.HostConfig{Scope: plugin.ScopeNode, Registry: registry, Extensions: ext})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := host.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = host.Stop(context.Background()) })
	inst, _ := host.Get("metric-probe")
	if _, err := inst.(*Plugin).Handle(context.Background(), testEvent()); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	families := ext.PluginMetrics()
	var family *plugin.PluginMetricFamily
	for i := range families {
		if strings.Contains(families[i].Name, "wasm_events") {
			family = &families[i]
			break
		}
	}
	if family == nil {
		t.Fatalf("wasm_events metric not registered: %+v", families)
	}
	samples, err := family.Collect(context.Background())
	if err != nil {
		t.Fatalf("metric collect: %v", err)
	}
	found := false
	for _, sample := range samples {
		if sample.Labels["category"] == "capability_denied" && sample.Labels["capability"] == string(plugin.CapabilityConfig) && sample.Value >= 1 {
			found = true
		}
	}
	if !found {
		t.Fatalf("capability_denied metric sample missing: %+v", samples)
	}
}

func TestStateHostScopedOperations(t *testing.T) {
	path, layouts := writeHostCallFixture(t, fixtureOptions{}, []hostCallSpec{
		{Function: HostState, Request: `{"op":"put","namespace":"demo","key":"k","value":"v1"}`},
		{Function: HostState, Request: `{"op":"get","namespace":"demo","key":"k"}`},
		{Function: HostState, Request: `{"op":"cas","namespace":"demo","key":"k","old":"v1","new":"v2"}`},
		{Function: HostState, Request: `{"op":"cas","namespace":"demo","key":"k","old":"v1","new":"v3"}`},
		{Function: HostState, Request: `{"op":"list","namespace":"demo","prefix":"k","limit":10}`},
		{Function: HostState, Request: `{"op":"get","namespace":"demo","key":"k"}`},
		{Function: HostState, Request: `{"op":"delete","namespace":"demo","key":"k"}`},
		{Function: HostState, Request: `{"op":"get","namespace":"demo","key":"k"}`},
		{Function: HostState, Request: `{"op":"get","namespace":"other","key":"k"}`},
	}...)
	store := state.NewMemory()
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "1"}
	p, err := New(context.Background(), path, manifestWithCapabilities("state-plugin", plugin.ScopeAccount, plugin.CapabilityState), Options{
		State:   store,
		Account: &account,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = p.Close() }()
	if _, err := p.Handle(context.Background(), testEvent()); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	requireOutcomeOK(t, readHostCallOutcome(t, p, layouts[0]))
	if got := requireOutcomeOK(t, readHostCallOutcome(t, p, layouts[1]))["value"]; got != "v1" {
		t.Fatalf("get value = %v", got)
	}
	if got := requireOutcomeOK(t, readHostCallOutcome(t, p, layouts[2]))["applied"]; got != true {
		t.Fatalf("cas applied = %v, want true", got)
	}
	if got := requireOutcomeOK(t, readHostCallOutcome(t, p, layouts[3]))["applied"]; got != false {
		t.Fatalf("cas mismatch applied = %v, want false", got)
	}
	list := requireOutcomeOK(t, readHostCallOutcome(t, p, layouts[4]))
	items := list["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("list items = %+v", items)
	}
	item := items[0].(map[string]any)
	if item["key"] != "k" || item["value"] != "v2" {
		t.Fatalf("list item = %+v", item)
	}
	if got := requireOutcomeOK(t, readHostCallOutcome(t, p, layouts[5]))["value"]; got != "v2" {
		t.Fatalf("get after cas = %v, want v2", got)
	}
	requireOutcomeOK(t, readHostCallOutcome(t, p, layouts[6]))
	requireOutcomeError(t, readHostCallOutcome(t, p, layouts[7]), HostStatusNotFound, HostErrNotFound)
	// 另一 guest namespace 不可见；底层 namespace 被宿主加上了账号+插件前缀。
	requireOutcomeError(t, readHostCallOutcome(t, p, layouts[8]), HostStatusNotFound, HostErrNotFound)
	ctx := context.Background()
	if _, err := store.Get(ctx, "demo", "k"); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("unscoped namespace lookup = %v, want ErrNotFound", err)
	}
	raw, err := store.Get(ctx, "wasm/t/p/1/state-plugin/demo", "k")
	if !errors.Is(err, state.ErrNotFound) || len(raw) != 0 {
		t.Fatalf("post-delete raw state = %q, %v", raw, err)
	}
	entries, err := store.List(ctx, "wasm/t/p/1/state-plugin/demo", "", 10)
	if err != nil || len(entries) != 0 {
		t.Fatalf("post-delete list = %v, %v", entries, err)
	}
}

func TestStateHostCrossAccountAndPluginIsolation(t *testing.T) {
	ctx := context.Background()
	store := state.NewMemory()
	accountA := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	accountB := identity.AccountRef{Tenant: "t", Platform: "p", Account: "b"}

	putPath, putLayouts := writeHostCallFixture(t, fixtureOptions{}, []hostCallSpec{
		{Function: HostState, Request: `{"op":"put","namespace":"demo","key":"k","value":"from-a"}`},
		{Function: HostState, Request: `{"op":"get","namespace":"demo","key":"k"}`},
	}...)
	pa, err := New(ctx, putPath, manifestWithCapabilities("state-plugin", plugin.ScopeAccount, plugin.CapabilityState), Options{State: store, Account: &accountA})
	if err != nil {
		t.Fatalf("New A: %v", err)
	}
	defer func() { _ = pa.Close() }()
	if _, err := pa.Handle(ctx, testEvent()); err != nil {
		t.Fatalf("Handle A: %v", err)
	}
	requireOutcomeOK(t, readHostCallOutcome(t, pa, putLayouts[0]))

	getPath, getLayouts := writeHostCallFixture(t, fixtureOptions{}, []hostCallSpec{
		{Function: HostState, Request: `{"op":"get","namespace":"demo","key":"k"}`},
		{Function: HostState, Request: `{"op":"put","namespace":"demo","key":"k","value":"from-b"}`},
	}...)
	pb, err := New(ctx, getPath, manifestWithCapabilities("state-plugin", plugin.ScopeAccount, plugin.CapabilityState), Options{State: store, Account: &accountB})
	if err != nil {
		t.Fatalf("New B: %v", err)
	}
	defer func() { _ = pb.Close() }()
	if _, err := pb.Handle(ctx, testEvent()); err != nil {
		t.Fatalf("Handle B: %v", err)
	}
	requireOutcomeError(t, readHostCallOutcome(t, pb, getLayouts[0]), HostStatusNotFound, HostErrNotFound)
	requireOutcomeOK(t, readHostCallOutcome(t, pb, getLayouts[1]))

	// 同账号不同插件名也互相隔离。
	pc, err := New(ctx, getPath, manifestWithCapabilities("other-plugin", plugin.ScopeAccount, plugin.CapabilityState), Options{State: store, Account: &accountA})
	if err != nil {
		t.Fatalf("New C: %v", err)
	}
	defer func() { _ = pc.Close() }()
	if _, err := pc.Handle(ctx, testEvent()); err != nil {
		t.Fatalf("Handle C: %v", err)
	}
	requireOutcomeError(t, readHostCallOutcome(t, pc, getLayouts[0]), HostStatusNotFound, HostErrNotFound)

	// 账号 A 的值未被 B 覆盖。
	raw, err := store.Get(ctx, "wasm/t/p/a/state-plugin/demo", "k")
	if err != nil || string(raw) != "from-a" {
		t.Fatalf("account A state = %q, %v; want from-a", raw, err)
	}
	raw, err = store.Get(ctx, "wasm/t/p/b/state-plugin/demo", "k")
	if err != nil || string(raw) != "from-b" {
		t.Fatalf("account B state = %q, %v; want from-b", raw, err)
	}
}

type blockingPutStore struct {
	state.Store
	mu       sync.Mutex
	used     bool
	started  chan struct{}
	release  chan struct{}
	deadline bool
}

func (s *blockingPutStore) Put(ctx context.Context, namespace, key string, value []byte, opts ...state.Opt) error {
	s.mu.Lock()
	first := !s.used
	s.used = true
	if first {
		_, hasDeadline := ctx.Deadline()
		s.deadline = hasDeadline
		close(s.started)
	}
	s.mu.Unlock()
	if first {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-s.release:
		}
	}
	return s.Store.Put(ctx, namespace, key, value, opts...)
}

func TestStateHostCancellationStopsOperationWithoutCommit(t *testing.T) {
	base := state.NewMemory()
	blocking := &blockingPutStore{Store: base, started: make(chan struct{}), release: make(chan struct{})}
	path, _ := writeHostCallFixture(t, fixtureOptions{}, hostCallSpec{
		Function: HostState,
		Request:  `{"op":"put","namespace":"n","key":"k","value":"should-not-commit"}`,
	})
	p, err := New(context.Background(), path, manifestWithCapabilities("cancel-state", plugin.ScopeAccount, plugin.CapabilityState), Options{
		State:       blocking,
		CallTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = p.Close() }()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := p.Handle(ctx, testEvent())
		done <- err
	}()
	select {
	case <-blocking.started:
	case <-time.After(5 * time.Second):
		t.Fatal("state put did not start (deadlock guard)")
	}
	if !blocking.deadline {
		t.Fatal("host state call context has no deadline from CallTimeout")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, ErrCallTimeout) {
			t.Fatalf("Handle error = %v, want ErrCallTimeout", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Handle did not return after cancellation (deadlock guard)")
	}
	if _, err := base.Get(context.Background(), "n", "k"); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("canceled put committed state: err=%v", err)
	}
	if _, err := p.Handle(context.Background(), testEvent()); !errors.Is(err, ErrClosed) {
		t.Fatalf("Handle after timeout/cancel = %v, want ErrClosed", err)
	}
}

type fakeAuditSink struct {
	mu      sync.Mutex
	records []plugin.AuditRecord
}

func (s *fakeAuditSink) Audit(rec plugin.AuditRecord) error {
	s.mu.Lock()
	s.records = append(s.records, rec)
	s.mu.Unlock()
	return nil
}

func (s *fakeAuditSink) snapshot() []plugin.AuditRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]plugin.AuditRecord(nil), s.records...)
}

func registerFakeAuditlog(t *testing.T, registry *plugin.Registry) *fakeAuditSink {
	t.Helper()
	sink := &fakeAuditSink{}
	err := registry.Register(func() *plugin.Descriptor {
		return &plugin.Descriptor{
			Manifest: plugin.Manifest{
				APIVersion: "v2",
				Name:       "auditlog",
				Version:    "1.0.0",
				Scope:      plugin.ScopeAccount,
				Source:     plugin.SourceBuiltin,
				Isolation:  plugin.IsolationInProc,
			},
			Setup: func(*plugin.Context) (any, error) { return sink, nil },
		}
	})
	if err != nil {
		t.Fatalf("register fake auditlog: %v", err)
	}
	return sink
}

func TestConfigAuditI18nMediaCapabilitiesThroughHost(t *testing.T) {
	ctx := context.Background()
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "acct"}
	hash := media.HashBytes([]byte("hello"))
	mediaStore, err := media.Open(media.Config{Dir: t.TempDir(), Now: func() time.Time { return time.Unix(1700000000, 0).UTC() }})
	if err != nil {
		t.Fatalf("media.Open: %v", err)
	}
	t.Cleanup(func() { _ = mediaStore.Close() })
	ref, err := mediaStore.Put(ctx, []byte("hello"), media.Meta{MIME: "text/plain", Name: "hello.txt"})
	if err != nil || ref.Hash != hash {
		t.Fatalf("media put = %+v, %v", ref, err)
	}
	path, layouts := writeHostCallFixture(t, fixtureOptions{}, []hostCallSpec{
		{Function: HostConfig, Request: `{}`},
		{Function: HostAudit, Request: `{"action":"plugin.probe","content":"did thing","user_id":"u1","chat_id":"c1","meta":{"count":2}}`},
		{Function: HostI18N, Request: `{"op":"t","locale":"en","key":"simple","args":["world"]}`},
		{Function: HostI18N, Request: `{"op":"tdata","locale":"en","key":"hello","data":{"name":"Alice"}}`},
		{Function: HostMedia, Request: fmt.Sprintf(`{"op":"normalize","hash":%q}`, hash)},
		{Function: HostMedia, Request: fmt.Sprintf(`{"op":"stat","hash":%q}`, hash)},
		{Function: HostMedia, Request: `{"op":"stat","hash":"not-a-hash"}`},
		{Function: HostMedia, Request: `{"op":"stat","hash":"` + strings.Repeat("0", 64) + `"}`},
	}...)
	factory, err := Factory(path, manifestWithCapabilities("cap-probe", plugin.ScopeAccount,
		plugin.CapabilityConfig, plugin.CapabilityAudit, plugin.CapabilityI18N, plugin.CapabilityMedia), Options{
		ConfigSchema: []plugin.ConfigField{
			{Key: "greeting", Type: plugin.ConfigTypeString, Required: true},
			{Key: "limit", Type: plugin.ConfigTypeInt, Default: 3},
		},
	})
	if err != nil {
		t.Fatalf("Factory: %v", err)
	}
	registry := plugin.NewRegistry()
	if err := registry.Register(factory); err != nil {
		t.Fatalf("Register: %v", err)
	}
	sink := registerFakeAuditlog(t, registry)
	bundle := i18n.New("en")
	bundle.Set("en", map[string]string{
		"simple": "Simple %s",
		"hello":  "Hello {{.name}}",
	})
	host, err := plugin.NewHost(plugin.HostConfig{
		Scope:    plugin.ScopeAccount,
		Account:  &account,
		Registry: registry,
		Config: map[string]map[string]any{
			"cap-probe": {"greeting": "hello"},
		},
		I18n:     bundle,
		Services: map[string]any{plugin.ServiceMedia: mediaStore},
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := host.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = host.Stop(context.Background()) })
	inst, ok := host.Get("cap-probe")
	if !ok {
		t.Fatal("plugin instance missing")
	}
	p := inst.(*Plugin)
	if _, err := p.Handle(ctx, testEvent()); err != nil {
		t.Fatalf("Handle: %v", err)
	}

	cfg := requireOutcomeOK(t, readHostCallOutcome(t, p, layouts[0]))
	if cfg["greeting"] != "hello" || cfg["limit"] != float64(3) {
		t.Fatalf("validated config = %+v", cfg)
	}
	if got := requireOutcomeOK(t, readHostCallOutcome(t, p, layouts[1]))["written"]; got != true {
		t.Fatalf("audit written = %v", got)
	}
	if got := requireOutcomeOK(t, readHostCallOutcome(t, p, layouts[2]))["text"]; got != "Simple world" {
		t.Fatalf("i18n T = %v", got)
	}
	if got := requireOutcomeOK(t, readHostCallOutcome(t, p, layouts[3]))["text"]; got != "Hello Alice" {
		t.Fatalf("i18n TData = %v", got)
	}
	if got := requireOutcomeOK(t, readHostCallOutcome(t, p, layouts[4]))["hash"]; got != hash {
		t.Fatalf("media normalize = %v, want %s", got, hash)
	}
	stat := requireOutcomeOK(t, readHostCallOutcome(t, p, layouts[5]))
	if stat["exists"] != true || stat["size"] != float64(5) || stat["mime"] != "text/plain" || stat["name"] != "hello.txt" {
		t.Fatalf("media stat = %+v", stat)
	}
	requireOutcomeError(t, readHostCallOutcome(t, p, layouts[6]), HostStatusInvalid, HostErrInvalidArgument)
	requireOutcomeError(t, readHostCallOutcome(t, p, layouts[7]), HostStatusNotFound, HostErrNotFound)

	records := sink.snapshot()
	if len(records) != 1 {
		t.Fatalf("audit records = %+v, want 1", records)
	}
	if records[0].Action != "plugin.probe" || records[0].Content != "did thing" || records[0].UserID != "u1" || records[0].ChatID != "c1" {
		t.Fatalf("audit record = %+v", records[0])
	}
	if records[0].Account != account.Key() || records[0].Time.IsZero() {
		t.Fatalf("audit record account/time = %+v", records[0])
	}
}

func TestConfigSchemaValidationRunsBeforeWASMInvocation(t *testing.T) {
	ctx := context.Background()
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "acct"}
	path := writeFixture(t, fixtureOptions{})
	factory, err := Factory(path, manifestWithCapabilities("cfg-check", plugin.ScopeAccount, plugin.CapabilityConfig), Options{
		ConfigSchema: []plugin.ConfigField{
			{Key: "greeting", Type: plugin.ConfigTypeString, Required: true},
		},
	})
	if err != nil {
		t.Fatalf("Factory: %v", err)
	}
	for name, bad := range map[string]map[string]any{
		"unknown key": {"greeting": "ok", "typo": 1},
		"wrong type":  {"greeting": 42},
		"missing":     {},
	} {
		t.Run(name, func(t *testing.T) {
			registry := plugin.NewRegistry()
			if err := registry.Register(factory); err != nil {
				t.Fatalf("Register: %v", err)
			}
			host, err := plugin.NewHost(plugin.HostConfig{
				Scope:    plugin.ScopeAccount,
				Account:  &account,
				Registry: registry,
				Config:   map[string]map[string]any{"cfg-check": bad},
			})
			if err != nil {
				t.Fatalf("NewHost: %v", err)
			}
			defer func() { _ = host.Stop(context.Background()) }()
			if err := host.Start(ctx); err == nil {
				t.Fatal("Start accepted invalid plugin config")
			}
		})
	}
}
