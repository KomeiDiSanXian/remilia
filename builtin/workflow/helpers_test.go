package workflow

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/clock"
	"github.com/KomeiDiSanXian/remilia/v2/command"
	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/fsm"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/scheduler"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	coreworkflow "github.com/KomeiDiSanXian/remilia/v2/workflow"
)

type effectRecorder struct {
	mu      sync.Mutex
	effects []effect.Effect
	err     error
}

func (r *effectRecorder) Emit(_ context.Context, e effect.Effect) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.err != nil {
		return r.err
	}
	r.effects = append(r.effects, e)
	return nil
}

func (r *effectRecorder) snapshot() []effect.Effect {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]effect.Effect(nil), r.effects...)
}

func (r *effectRecorder) count() int { return len(r.snapshot()) }

type auditCapture struct {
	mu      sync.Mutex
	records []plugin.AuditRecord
}

func (a *auditCapture) Audit(rec plugin.AuditRecord) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.records = append(a.records, rec)
	return nil
}

func (a *auditCapture) snapshot() []plugin.AuditRecord {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]plugin.AuditRecord(nil), a.records...)
}

type stubAuthorizer struct {
	mu    sync.RWMutex
	allow map[string]bool
	all   bool
}

func (a *stubAuthorizer) Authorize(_ context.Context, _ event.Event, permissions ...string) bool {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if a.all {
		return true
	}
	for _, permission := range permissions {
		if a.allow[permission] {
			return true
		}
	}
	return false
}

type fakeAI struct {
	mu         sync.Mutex
	reqs       []coreworkflow.AIRequest
	scopes     []coreworkflow.Scope
	reply      string
	err        error
	blockCh    chan struct{}
	started    chan struct{}
	startOnce  sync.Once
	canceled   chan struct{}
	cancelOnce sync.Once
	active     atomic.Int32
	maxActive  atomic.Int32
}

func (f *fakeAI) Complete(ctx context.Context, req coreworkflow.AIRequest) (string, error) {
	f.mu.Lock()
	f.reqs = append(f.reqs, req)
	if scope, ok := coreworkflow.ScopeFromContext(ctx); ok {
		f.scopes = append(f.scopes, scope)
	}
	block := f.blockCh
	f.mu.Unlock()
	active := f.active.Add(1)
	for {
		max := f.maxActive.Load()
		if active <= max || f.maxActive.CompareAndSwap(max, active) {
			break
		}
	}
	defer f.active.Add(-1)
	if f.started != nil {
		f.startOnce.Do(func() { close(f.started) })
	}
	if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
			if f.canceled != nil {
				f.cancelOnce.Do(func() { close(f.canceled) })
			}
			return "", ctx.Err()
		}
	}
	if f.err != nil {
		return "", f.err
	}
	return f.reply, nil
}

func (f *fakeAI) requests() []coreworkflow.AIRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]coreworkflow.AIRequest(nil), f.reqs...)
}

type fakeEgress struct {
	mu     sync.Mutex
	events []event.Event
}

func (f *fakeEgress) PublishEvent(_ context.Context, ev event.Event) {
	f.mu.Lock()
	f.events = append(f.events, ev)
	f.mu.Unlock()
}

func (f *fakeEgress) PublishEffect(context.Context, identity.AccountRef, effect.Effect) {}

func (f *fakeEgress) snapshot() []event.Event {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]event.Event(nil), f.events...)
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

type fakeHTTP struct {
	mu      sync.Mutex
	reqs    []recordedHTTPRequest
	handler func(*http.Request) (*http.Response, error)
}

type recordedHTTPRequest struct {
	Method string
	URL    string
	Header http.Header
	Body   string
	Scope  coreworkflow.Scope
}

func (f *fakeHTTP) Client(_ string) *http.Client {
	return &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		body := ""
		if req.Body != nil {
			raw, _ := io.ReadAll(req.Body)
			body = string(raw)
		}
		scope, _ := coreworkflow.ScopeFromContext(req.Context())
		f.mu.Lock()
		f.reqs = append(f.reqs, recordedHTTPRequest{
			Method: req.Method, URL: req.URL.String(), Header: req.Header.Clone(), Body: body, Scope: scope,
		})
		handler := f.handler
		f.mu.Unlock()
		if handler != nil {
			return handler(req)
		}
		return &http.Response{
			StatusCode: 200,
			Body:       io.NopCloser(strings.NewReader("ok")),
			Header:     make(http.Header),
		}, nil
	})}
}

func (f *fakeHTTP) requests() []recordedHTTPRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]recordedHTTPRequest(nil), f.reqs...)
}

type testCommand struct {
	mu       sync.Mutex
	invoked  []string
	err      error
	reenter  func(c *engine.Context, ev event.Event) error
	handlers map[string]func(*engine.Context) error
}

func (c *testCommand) handle(ctx *engine.Context) error {
	name := ctx.Command()
	args := strings.Join(ctx.Args(), " ")
	c.mu.Lock()
	c.invoked = append(c.invoked, name+":"+args)
	handler := c.handlers[name]
	reenter := c.reenter
	err := c.err
	c.mu.Unlock()
	if handler != nil {
		if err := handler(ctx); err != nil {
			return err
		}
	}
	if reenter != nil && name == "loop" {
		return reenter(ctx, ctx.Event())
	}
	return err
}

func (c *testCommand) invocations() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.invoked...)
}

type testHarness struct {
	t          *testing.T
	host       *plugin.Host
	engine     *engine.Engine
	state      state.Store
	scheduler  *scheduler.Scheduler
	fsm        *fsm.Manager
	clock      *clock.Virtual
	emitter    *effectRecorder
	audit      *auditCapture
	authorizer *stubAuthorizer
	ai         *fakeAI
	egress     *fakeEgress
	http       *fakeHTTP
	commands   *testCommand
	account    identity.AccountRef
	primitives clock.Source
	registry   *plugin.Registry
	workflow   *Plugin
	config     map[string]any
	extensions *plugin.ExtensionRegistry
}

type harnessOptions struct {
	start            time.Time
	store            state.Store
	config           map[string]any
	clock            *clock.Virtual
	authorizer       *stubAuthorizer
	extraFactories   []plugin.Factory
	offline          bool
	omitHTTPClient   bool
	durableScheduler bool
}

func newHarness(t *testing.T, opts harnessOptions) *testHarness {
	t.Helper()
	start := opts.start
	if start.IsZero() {
		start = time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)
	}
	virtual := opts.clock
	if virtual == nil {
		virtual = clock.NewVirtual(start)
	}
	primitives := clock.Source{
		Clock:       virtual,
		Random:      clock.NewSeededRandom(440),
		IDGenerator: clock.NewSeededIDGenerator(440),
	}
	account := identity.AccountRef{Tenant: "default", Platform: "onebot", Account: "10001"}
	st := opts.store
	if st == nil {
		st = state.NewMemory()
	}
	eng := engine.New()
	eng.SetPrimitives(primitives)
	fsmMgr := fsm.New(st)
	fsmMgr.SetClock(primitives.Now)
	schedOpts := []scheduler.Option{scheduler.WithPrimitives(primitives)}
	if opts.durableScheduler {
		schedOpts = append(schedOpts, scheduler.WithState(st))
	}
	sched := scheduler.New(schedOpts...)
	emitter := &effectRecorder{}
	audit := &auditCapture{}
	authorizer := opts.authorizer
	if authorizer == nil {
		authorizer = &stubAuthorizer{allow: map[string]bool{"admin": true, "ai.use": true}}
	}
	eng.SetAuthorizer(authorizer)
	ai := &fakeAI{reply: "ai reply"}
	egress := &fakeEgress{}
	httpFake := &fakeHTTP{}
	commands := &testCommand{handlers: make(map[string]func(*engine.Context) error)}

	registry := plugin.NewRegistry()
	if err := registry.Register(New); err != nil {
		t.Fatalf("register workflow: %v", err)
	}
	for _, factory := range opts.extraFactories {
		if err := registry.Register(factory); err != nil {
			t.Fatalf("register extra factory: %v", err)
		}
	}
	if err := registry.Register(func() *plugin.Descriptor {
		return &plugin.Descriptor{
			Manifest: plugin.Manifest{
				APIVersion: "v2", Name: "auditlog", Version: "1.0.0", Scope: plugin.ScopeAccount,
				Source: plugin.SourceBuiltin, Isolation: plugin.IsolationInProc,
			},
			Setup: func(*plugin.Context) (any, error) { return audit, nil },
		}
	}); err != nil {
		t.Fatalf("register auditlog: %v", err)
	}
	if err := registry.Register(func() *plugin.Descriptor {
		return &plugin.Descriptor{
			Manifest: plugin.Manifest{
				APIVersion: "v2", Name: "testcmd", Version: "1.0.0", Scope: plugin.ScopeAccount,
				Source: plugin.SourceBuiltin, Isolation: plugin.IsolationInProc,
			},
			Setup: func(pctx *plugin.Context) (any, error) {
				if pctx.Engine == nil {
					return nil, errors.New("engine required")
				}
				defs := []command.Definition{
					{Name: "echo", Aliases: []string{"say"}, Usage: "/echo <text>", Category: "test"},
					{Name: "adminonly", Permissions: []string{"admin"}, Usage: "/adminonly", Category: "test"},
					{Name: "loop", Usage: "/loop", Category: "test"},
				}
				for _, def := range defs {
					for _, kind := range []event.Kind{event.KindGroupMessage, event.KindPrivateMessage} {
						d := def
						pctx.Engine.OnDefinition(kind, d).
							ID("testcmd/" + d.Name + "/" + string(kind)).
							Handle(func(c *engine.Context) error { return commands.handle(c) })
					}
				}
				return commands, nil
			},
		}
	}); err != nil {
		t.Fatalf("register testcmd: %v", err)
	}

	services := map[string]any{
		coreworkflow.ServiceAIService: ai,
		coreworkflow.ServiceEgress:    egress,
	}
	if !opts.omitHTTPClient {
		services[plugin.ServiceHTTPClient] = httpFake
	}
	if opts.offline {
		services[plugin.ServiceOffline] = true
	}
	configs := map[string]map[string]any{"auditlog": {}, "testcmd": {}}
	if opts.config != nil {
		configs["workflow"] = opts.config
	} else {
		configs["workflow"] = map[string]any{}
	}
	extensions := plugin.NewExtensionRegistry()
	host, err := plugin.NewHost(plugin.HostConfig{
		Scope:      plugin.ScopeAccount,
		Account:    &account,
		Registry:   registry,
		Emitter:    emitter,
		Engine:     eng,
		State:      st,
		FSM:        fsmMgr,
		Scheduler:  sched,
		Config:     configs,
		Services:   services,
		Logger:     discardLogger(),
		Primitives: primitives,
		Extensions: extensions,
	})
	if err != nil {
		t.Fatalf("new host: %v", err)
	}
	if err := host.Prepare(t.Context()); err != nil {
		t.Fatalf("prepare host: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := host.Stop(ctx); err != nil {
			t.Errorf("host stop: %v", err)
		}
	})
	h := &testHarness{
		t: t, host: host, engine: eng, state: st, scheduler: sched, fsm: fsmMgr,
		clock: virtual, emitter: emitter, audit: audit, authorizer: authorizer,
		ai: ai, egress: egress, http: httpFake, commands: commands,
		account: account, primitives: primitives, registry: registry, config: opts.config,
		extensions: extensions,
	}
	if inst, ok := host.Get("workflow"); ok {
		h.workflow, _ = inst.(*Plugin)
	}
	return h
}

func eventOf(kind event.Kind, content string) event.Event {
	now := time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)
	return event.Event{
		Schema:     event.SchemaVersion,
		ID:         "evt-1",
		DedupKey:   "dedup-1",
		NativeID:   "native-1",
		Tenant:     "default",
		Platform:   "onebot",
		Account:    "10001",
		Kind:       kind,
		OccurredAt: now,
		ReceivedAt: now,
		Seq:        1,
		Chat:       event.Chat{ID: "12345", Name: "chat", IsGroup: kind == event.KindGroupMessage},
		Sender:     event.User{ID: "42", DisplayName: "alice", GroupRole: event.GroupRoleMember},
		Segments:   []event.Segment{{Type: event.SegmentText, Text: content}},
		Caps:       event.Caps{},
	}
}

func eventWithDedup(ev event.Event, id, dedup string) event.Event {
	ev.ID = id
	ev.DedupKey = dedup
	return ev
}

func processEvent(h *testHarness, ev event.Event) error {
	ctx := engine.WithEmitter(h.t.Context(), h.emitter)
	return h.engine.Process(ctx, ev)
}

func discardLogger() *slog.Logger { return slog.New(slog.DiscardHandler) }
