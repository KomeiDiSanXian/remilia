package integration

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/clock"
	"github.com/KomeiDiSanXian/remilia/v2/command"
	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/effect/fileoutbox"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/lease"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/runtime"
	"github.com/KomeiDiSanXian/remilia/v2/scheduler"
	"github.com/KomeiDiSanXian/remilia/v2/spool/wal"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/state/sqlitestore"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
	"github.com/KomeiDiSanXian/remilia/v2/transport/mock"
)

const (
	scopeAccountPlugin819  = "scope-account"
	scopeBasePlugin819     = "scope-base"
	scopeOptionalPlugin819 = "scope-optional"
	scopeNodePlugin819     = "scope-node"
	scopeClusterPlugin819  = "scope-cluster"
)

var (
	scopeAccounts819 = []identity.AccountRef{
		{Tenant: "t", Platform: "onebot", Account: "a"},
		{Tenant: "t", Platform: "onebot", Account: "b"},
	}
	scopeNow819 = time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
)

type scopeConfig819 struct {
	Greeting string `yaml:"greeting" json:"greeting" plugin:"required;description=account greeting"`
}

type baseService819 struct{ version string }

func (s *baseService819) Version() string {
	if s == nil {
		return ""
	}
	return s.version
}

type optionalService819 struct{ version string }

func (s *optionalService819) Version() string {
	if s == nil {
		return ""
	}
	return s.version
}

type scopeEventRecorder819 struct {
	scope string
	ch    chan scopeDispatch819
}

type scopeDispatch819 struct {
	Scope    string
	Service  string
	Account  string
	DedupKey string
}

func (r *scopeEventRecorder819) record(version string, ev event.Event, emitter effect.Emitter) error {
	if emitter == nil {
		return errors.New("scope integration: nil event emitter")
	}
	select {
	case r.ch <- scopeDispatch819{Scope: r.scope, Service: version, Account: ev.Account, DedupKey: ev.DedupKey}:
		return nil
	default:
		return errors.New("scope integration: dispatch recorder channel is full")
	}
}

type clusterService819 struct {
	version  string
	recorder *scopeEventRecorder819
}

func (s *clusterService819) Version() string {
	if s == nil {
		return ""
	}
	return s.version
}

func (s *clusterService819) HandlePluginEvent(_ context.Context, ev event.Event, emitter effect.Emitter) error {
	return s.recorder.record(s.version, ev, emitter)
}

type nodeService819 struct {
	version  string
	cluster  *clusterService819
	recorder *scopeEventRecorder819
}

func (s *nodeService819) Version() string {
	if s == nil {
		return ""
	}
	return s.version
}

func (s *nodeService819) HandlePluginEvent(_ context.Context, ev event.Event, emitter effect.Emitter) error {
	return s.recorder.record(s.version, ev, emitter)
}

type accountPlugin819 struct {
	cfg       scopeConfig819
	state     state.Store
	base      *plugin.DependencyHandle[*baseService819]
	optional  *plugin.DependencyHandle[*optionalService819]
	node      *plugin.DependencyHandle[*nodeService819]
	cluster   *plugin.DependencyHandle[*clusterService819]
	depEvents chan plugin.DependencyChangedEvent
	jobRuns   atomic.Int64
}

func (p *accountPlugin819) handleScope(c *engine.Context) error {
	ctx := c.Context()
	baseV, optV, nodeV, clusterV := "none", "none", "none", "none"
	if base, ok := p.base.Current(); ok && base != nil {
		baseV = base.Version()
	}
	if opt, ok := p.optional.Current(); ok && opt != nil {
		optV = opt.Version()
	}
	if node, ok := p.node.Current(); ok && node != nil {
		nodeV = node.Version()
	}
	if cluster, ok := p.cluster.Current(); ok && cluster != nil {
		clusterV = cluster.Version()
	}
	count := 0
	raw, err := p.state.Get(ctx, "counts", "n")
	switch {
	case err == nil:
		parsed, parseErr := strconv.Atoi(string(raw))
		if parseErr != nil {
			return fmt.Errorf("scope integration: parse count: %w", parseErr)
		}
		count = parsed
	case errors.Is(err, state.ErrNotFound):
	default:
		return fmt.Errorf("scope integration: read count: %w", err)
	}
	count++
	if err := p.state.Put(ctx, "counts", "n", []byte(strconv.Itoa(count))); err != nil {
		return fmt.Errorf("scope integration: write count: %w", err)
	}
	ev := c.Event()
	text := strings.Join([]string{
		ev.Account, p.cfg.Greeting, baseV, optV, nodeV, clusterV, strconv.Itoa(count), ev.DedupKey,
	}, "|")
	return c.Reply(event.Segment{Type: event.SegmentText, Text: text})
}

type scopeReply819 struct {
	Account, Greeting, Base, Optional, Node, Cluster, Dedup string
	Count                                                   int
}

func parseScopeReply819(t *testing.T, text string) scopeReply819 {
	t.Helper()
	parts := strings.Split(text, "|")
	if len(parts) != 8 {
		t.Fatalf("scope reply = %q, want 8 fields", text)
	}
	count, err := strconv.Atoi(parts[6])
	if err != nil {
		t.Fatalf("scope reply count %q: %v", parts[6], err)
	}
	return scopeReply819{
		Account: parts[0], Greeting: parts[1], Base: parts[2], Optional: parts[3],
		Node: parts[4], Cluster: parts[5], Count: count, Dedup: parts[7],
	}
}

type scopeEffect819 struct {
	account    string
	accountKey string
	text       string
	dedup      string
	epoch      uint64
}

type scopeAccountRuntime819 struct {
	account identity.AccountRef
	rt      *runtime.Runtime
	host    *plugin.Host
	sched   *scheduler.Scheduler
	clock   *clock.Virtual
	source  *mock.Source
	wal     *wal.WAL
}

type scopeLifecycle819 struct {
	host  *plugin.Host
	sched *scheduler.Scheduler
}

func (l *scopeLifecycle819) Prepare(ctx context.Context) error {
	return l.host.Prepare(ctx)
}

func (l *scopeLifecycle819) Activate(ctx context.Context) error {
	if err := l.host.Activate(ctx); err != nil {
		return err
	}
	if err := l.sched.Start(); err != nil {
		_ = l.host.Stop(ctx)
		return err
	}
	return nil
}

func (l *scopeLifecycle819) Stop(ctx context.Context) error {
	return errors.Join(l.sched.Stop(ctx), l.host.Stop(ctx))
}

func (l *scopeLifecycle819) ReloadPluginConfig(ctx context.Context, name string, raw map[string]any) error {
	return l.host.ReloadPluginConfig(ctx, name, raw)
}

type scopeLazyEmitter819 struct {
	mu     sync.RWMutex
	target effect.Emitter
}

func (l *scopeLazyEmitter819) Set(emitter effect.Emitter) {
	l.mu.Lock()
	l.target = emitter
	l.mu.Unlock()
}

func (l *scopeLazyEmitter819) Emit(ctx context.Context, eff effect.Effect) error {
	l.mu.RLock()
	target := l.target
	l.mu.RUnlock()
	if target == nil {
		return runtime.ErrNotActive
	}
	return target.Emit(ctx, eff)
}

type scopeWorld819 struct {
	t      *testing.T
	ctx    context.Context
	cancel context.CancelFunc
	root   string

	sharedState   *sqlitestore.Store
	accountStores map[string]state.Store
	registry      *plugin.Registry

	nodeHost, clusterHost *plugin.Host
	nodeRec, clusterRec   *scopeEventRecorder819
	dispatches            chan scopeDispatch819
	effects               chan scopeEffect819

	baseSeq, optionalSeq, nodeSeq, clusterSeq atomic.Int64
	runSeq                                    atomic.Int64

	mu         sync.Mutex
	mgr        *runtime.AccountManager
	runtimes   map[string]*scopeAccountRuntime819
	currentWAL []*wal.WAL
}

func newScopeWorld819(t *testing.T) *scopeWorld819 {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	root := t.TempDir()
	shared, err := sqlitestore.Open(sqlitestore.Config{Path: filepath.Join(root, "state.db")})
	if err != nil {
		cancel()
		t.Fatalf("sqlitestore.Open: %v", err)
	}
	w := &scopeWorld819{
		t:             t,
		ctx:           ctx,
		cancel:        cancel,
		root:          root,
		sharedState:   shared,
		accountStores: make(map[string]state.Store),
		registry:      plugin.NewRegistry(),
		dispatches:    make(chan scopeDispatch819, 1024),
		effects:       make(chan scopeEffect819, 1024),
		runtimes:      make(map[string]*scopeAccountRuntime819),
	}
	for _, account := range scopeAccounts819 {
		w.accountStores[account.Key()] = state.Scoped(shared, account.Key())
	}
	w.nodeRec = &scopeEventRecorder819{scope: string(plugin.ScopeNode), ch: w.dispatches}
	w.clusterRec = &scopeEventRecorder819{scope: string(plugin.ScopeCluster), ch: w.dispatches}
	if err := w.registerPlugins(); err != nil {
		_ = shared.Close()
		cancel()
		t.Fatalf("register scope plugins: %v", err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	clusterHost, err := plugin.NewHost(plugin.HostConfig{
		Scope:    plugin.ScopeCluster,
		Registry: w.registry,
		State:    state.Scoped(shared, "@cluster/integration"),
		Logger:   logger,
	})
	if err != nil {
		_ = shared.Close()
		cancel()
		t.Fatalf("NewHost cluster: %v", err)
	}
	if err := clusterHost.Start(ctx); err != nil {
		_ = shared.Close()
		cancel()
		t.Fatalf("clusterHost.Start: %v", err)
	}
	nodeHost, err := plugin.NewHost(plugin.HostConfig{
		Scope:    plugin.ScopeNode,
		Registry: w.registry,
		State:    state.Scoped(shared, "@node/integration"),
		Resolver: clusterHost,
		Logger:   logger,
	})
	if err != nil {
		_ = clusterHost.Stop(context.Background())
		_ = shared.Close()
		cancel()
		t.Fatalf("NewHost node: %v", err)
	}
	if err := nodeHost.Start(ctx); err != nil {
		_ = clusterHost.Stop(context.Background())
		_ = shared.Close()
		cancel()
		t.Fatalf("nodeHost.Start: %v", err)
	}
	w.clusterHost = clusterHost
	w.nodeHost = nodeHost
	t.Cleanup(func() {
		_ = w.stopManager()
		_ = nodeHost.Stop(context.Background())
		_ = clusterHost.Stop(context.Background())
		_ = shared.Close()
		cancel()
	})
	return w
}

func (w *scopeWorld819) registerPlugins() error {
	register := func(factory plugin.Factory) error {
		return w.registry.Register(factory)
	}
	if err := register(func() *plugin.Descriptor {
		return &plugin.Descriptor{
			Manifest: plugin.Manifest{
				APIVersion: "v2", Name: scopeClusterPlugin819, Version: "1.0.0",
				Scope: plugin.ScopeCluster, Source: plugin.SourceBuiltin, Isolation: plugin.IsolationInProc,
			},
			Setup: func(*plugin.Context) (any, error) {
				return &clusterService819{
					version:  fmt.Sprintf("cluster-v%d", w.clusterSeq.Add(1)),
					recorder: w.clusterRec,
				}, nil
			},
		}
	}); err != nil {
		return err
	}
	if err := register(func() *plugin.Descriptor {
		return &plugin.Descriptor{
			Manifest: plugin.Manifest{
				APIVersion: "v2", Name: scopeNodePlugin819, Version: "1.0.0",
				Scope: plugin.ScopeNode, Source: plugin.SourceBuiltin, Isolation: plugin.IsolationInProc,
				Deps: []string{scopeClusterPlugin819},
			},
			Setup: func(pctx *plugin.Context) (any, error) {
				cluster, err := pctx.RequireService[*clusterService819](scopeClusterPlugin819)
				if err != nil {
					return nil, err
				}
				return &nodeService819{
					version:  fmt.Sprintf("node-v%d", w.nodeSeq.Add(1)),
					cluster:  cluster,
					recorder: w.nodeRec,
				}, nil
			},
		}
	}); err != nil {
		return err
	}
	if err := register(func() *plugin.Descriptor {
		return &plugin.Descriptor{
			Manifest: plugin.Manifest{
				APIVersion: "v2", Name: scopeBasePlugin819, Version: "1.0.0",
				Scope: plugin.ScopeAccount, Source: plugin.SourceBuiltin, Isolation: plugin.IsolationInProc,
			},
			Setup: func(*plugin.Context) (any, error) {
				return &baseService819{version: fmt.Sprintf("base-v%d", w.baseSeq.Add(1))}, nil
			},
		}
	}); err != nil {
		return err
	}
	if err := register(func() *plugin.Descriptor {
		return &plugin.Descriptor{
			Manifest: plugin.Manifest{
				APIVersion: "v2", Name: scopeOptionalPlugin819, Version: "1.0.0",
				Scope: plugin.ScopeAccount, Source: plugin.SourceBuiltin, Isolation: plugin.IsolationInProc,
			},
			Setup: func(*plugin.Context) (any, error) {
				return &optionalService819{version: fmt.Sprintf("optional-v%d", w.optionalSeq.Add(1))}, nil
			},
		}
	}); err != nil {
		return err
	}
	return register(func() *plugin.Descriptor {
		return &plugin.Descriptor{
			Manifest: plugin.Manifest{
				APIVersion: "v2", Name: scopeAccountPlugin819, Version: "1.0.0",
				Scope: plugin.ScopeAccount, Source: plugin.SourceBuiltin, Isolation: plugin.IsolationInProc,
				Deps:         []string{scopeBasePlugin819, scopeNodePlugin819, scopeClusterPlugin819},
				OptionalDeps: []string{scopeOptionalPlugin819},
			},
			ConfigSchema: plugin.MustSchemaFor[scopeConfig819](),
			Setup: func(pctx *plugin.Context) (any, error) {
				cfg, err := pctx.DecodeConfig[scopeConfig819]()
				if err != nil {
					return nil, err
				}
				if _, err := pctx.RequireService[*baseService819](scopeBasePlugin819); err != nil {
					return nil, err
				}
				if _, err := pctx.RequireService[*nodeService819](scopeNodePlugin819); err != nil {
					return nil, err
				}
				if _, err := pctx.RequireService[*clusterService819](scopeClusterPlugin819); err != nil {
					return nil, err
				}
				baseHandle, err := pctx.WatchDependency[*baseService819](scopeBasePlugin819)
				if err != nil {
					return nil, err
				}
				optHandle, err := pctx.WatchDependency[*optionalService819](scopeOptionalPlugin819)
				if err != nil {
					return nil, err
				}
				nodeHandle, err := pctx.WatchDependency[*nodeService819](scopeNodePlugin819)
				if err != nil {
					return nil, err
				}
				clusterHandle, err := pctx.WatchDependency[*clusterService819](scopeClusterPlugin819)
				if err != nil {
					return nil, err
				}
				inst := &accountPlugin819{
					cfg: cfg, state: pctx.State,
					base: baseHandle, optional: optHandle, node: nodeHandle, cluster: clusterHandle,
					depEvents: make(chan plugin.DependencyChangedEvent, 32),
				}
				if pctx.Bus != nil {
					pctx.Bus.Subscribe(plugin.TopicPluginDependencyChanged, func(_ context.Context, payload any) error {
						ev, ok := payload.(plugin.DependencyChangedEvent)
						if !ok || ev.Plugin != scopeAccountPlugin819 {
							return nil
						}
						select {
						case inst.depEvents <- ev:
						default:
						}
						return nil
					})
				}
				if pctx.Scheduler == nil {
					return nil, errors.New("scope integration: scheduler missing")
				}
				if err := pctx.Scheduler.Every(scopeAccountPlugin819+"/job", time.Minute, func(context.Context) error {
					inst.jobRuns.Add(1)
					return nil
				}); err != nil {
					return nil, err
				}
				if err := plugin.RegisterCommand(pctx, command.Definition{
					Name: "scope", Usage: "/scope", Summary: "scope runtime integration", Category: "test",
				}, inst.handleScope, event.KindGroupMessage, event.KindPrivateMessage); err != nil {
					return nil, err
				}
				return inst, nil
			},
		}
	})
}

func (w *scopeWorld819) dispatchEvent(ctx context.Context, ev event.Event, emitter effect.Emitter) error {
	var errs []error
	if w.nodeHost != nil {
		if err := w.nodeHost.DispatchEvent(ctx, ev, emitter); err != nil {
			errs = append(errs, err)
		}
	}
	if w.clusterHost != nil {
		if err := w.clusterHost.DispatchEvent(ctx, ev, emitter); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (w *scopeWorld819) startManager(labels map[string]string) error {
	run := w.runSeq.Add(1)
	leases := lease.NewMemory()
	mgr, err := runtime.NewAccountManager(runtime.ManagerConfig{
		Leases:        leases,
		LeaseTTL:      time.Minute,
		RenewInterval: 30 * time.Second,
		NewRuntime: func(account identity.AccountRef) (*runtime.Runtime, error) {
			return w.newAccountRuntime(run, account, labels[account.Key()])
		},
	})
	if err != nil {
		return err
	}
	if err := mgr.Start(w.ctx, scopeAccounts819); err != nil {
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = mgr.Stop(stopCtx)
		cancel()
		_ = w.closeWALs()
		return err
	}
	w.mu.Lock()
	w.mgr = mgr
	w.mu.Unlock()
	return nil
}

func (w *scopeWorld819) newAccountRuntime(run int64, account identity.AccountRef, label string) (*runtime.Runtime, error) {
	if strings.TrimSpace(label) == "" {
		return nil, fmt.Errorf("scope integration: missing greeting label for %s", account.Key())
	}
	dir := filepath.Join(w.root, fmt.Sprintf("run-%d", run), strings.ReplaceAll(account.Key(), "/", "_"))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	st := w.accountStores[account.Key()]
	primitives := clock.Source{
		Clock:       clock.NewVirtual(scopeNow819),
		Random:      clock.NewSeededRandom(819),
		IDGenerator: clock.NewSeededIDGenerator(819),
	}
	virtual := primitives.Clock.(*clock.Virtual)
	eng := engine.New()
	eng.SetPrimitives(primitives)
	lazy := &scopeLazyEmitter819{}
	sched := scheduler.New(scheduler.WithPrimitives(primitives))
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	host, err := plugin.NewHost(plugin.HostConfig{
		Scope:      plugin.ScopeAccount,
		Account:    &account,
		Registry:   w.registry,
		Resolver:   plugin.Resolvers{w.nodeHost, w.clusterHost},
		Engine:     eng,
		State:      st,
		Scheduler:  sched,
		Emitter:    lazy,
		Config:     map[string]map[string]any{scopeAccountPlugin819: {"greeting": label}},
		Bus:        plugin.NewBus(),
		Logger:     logger,
		Primitives: primitives,
	})
	if err != nil {
		return nil, fmt.Errorf("plugin.NewHost %s: %w", account.Key(), err)
	}
	walDir := filepath.Join(dir, "wal")
	sp, err := wal.Open(walDir)
	if err != nil {
		return nil, fmt.Errorf("wal.Open %s: %w", account.Key(), err)
	}
	box, err := fileoutbox.Open(w.ctx, fileoutbox.Config{
		Dir:         filepath.Join(dir, "outbox"),
		Workers:     1,
		MaxAttempts: 2,
		RetryDelay:  time.Millisecond,
		Send: func(_ context.Context, eff effect.Effect) error {
			select {
			case w.effects <- scopeEffect819{
				account:    account.Account,
				accountKey: account.Key(),
				text:       scopeEffectText819(eff),
				dedup:      eff.DedupKey,
				epoch:      eff.Epoch,
			}:
				return nil
			default:
				return errors.New("scope integration: effect channel is full")
			}
		},
	})
	if err != nil {
		_ = sp.Close()
		return nil, fmt.Errorf("fileoutbox.Open %s: %w", account.Key(), err)
	}
	src := mock.NewSource(account)
	lifecycle := &scopeLifecycle819{host: host, sched: sched}
	rt, err := runtime.New(runtime.Config{
		Account:           account,
		Sources:           []transport.Source{src},
		Codec:             pipelineCodec{account: account},
		Spool:             sp,
		Outbox:            box,
		CloseOutbox:       true,
		Handler:           eng,
		Lifecycle:         lifecycle,
		EventDispatch:     w.dispatchEvent,
		ChatWorkers:       1,
		ChatQueueSize:     16,
		DispatchQueueSize: 64,
		Primitives:        primitives,
	})
	if err != nil {
		_ = box.Close(context.Background())
		_ = sp.Close()
		return nil, fmt.Errorf("runtime.New %s: %w", account.Key(), err)
	}
	lazy.Set(rt)
	w.mu.Lock()
	w.currentWAL = append(w.currentWAL, sp)
	w.runtimes[account.Key()] = &scopeAccountRuntime819{
		account: account, rt: rt, host: host, sched: sched, clock: virtual, source: src, wal: sp,
	}
	w.mu.Unlock()
	return rt, nil
}

func scopeEffectText819(eff effect.Effect) string {
	msg := eff.Message.WithTextFallback()
	var b strings.Builder
	for _, seg := range msg.Segments {
		if seg.Type == event.SegmentText {
			b.WriteString(seg.Text)
		}
	}
	return b.String()
}

func (w *scopeWorld819) closeWALs() error {
	w.mu.Lock()
	wals := w.currentWAL
	w.currentWAL = nil
	w.mu.Unlock()
	var errs []error
	for _, sp := range wals {
		if err := sp.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (w *scopeWorld819) stopManager() error {
	w.mu.Lock()
	mgr := w.mgr
	w.mgr = nil
	w.mu.Unlock()
	var errs []error
	if mgr != nil {
		stopCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		if err := mgr.Stop(stopCtx); err != nil {
			errs = append(errs, err)
		}
		cancel()
	}
	if err := w.closeWALs(); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func (w *scopeWorld819) runtimeFor(account identity.AccountRef) *scopeAccountRuntime819 {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.runtimes[account.Key()]
}

func (w *scopeWorld819) hostFor(account identity.AccountRef) *plugin.Host {
	rt := w.runtimeFor(account)
	if rt == nil {
		w.t.Fatalf("runtime for %s missing", account.Key())
	}
	return rt.host
}

func (w *scopeWorld819) accountPluginFor(account identity.AccountRef) *accountPlugin819 {
	host := w.hostFor(account)
	raw, ok := host.Get(scopeAccountPlugin819)
	if !ok {
		w.t.Fatalf("account plugin for %s missing", account.Key())
	}
	inst, ok := raw.(*accountPlugin819)
	if !ok {
		w.t.Fatalf("account plugin for %s type = %T", account.Key(), raw)
	}
	return inst
}

func (w *scopeWorld819) push(account identity.AccountRef, receipt, text string) error {
	rt := w.runtimeFor(account)
	if rt == nil || rt.source == nil {
		return fmt.Errorf("source for %s missing", account.Key())
	}
	if !rt.source.Push(deliveryJSON(receipt, "chat-"+account.Account, text)) {
		return fmt.Errorf("Push(%s) failed", receipt)
	}
	return nil
}

func (w *scopeWorld819) awaitEffect(account identity.AccountRef, receipt string) scopeEffect819 {
	w.t.Helper()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	for {
		select {
		case eff := <-w.effects:
			parts := strings.Split(eff.text, "|")
			if eff.accountKey == account.Key() && len(parts) == 8 && parts[7] == receipt {
				return eff
			}
		case <-deadline.C:
			w.t.Fatalf("timed out waiting for effect account=%s receipt=%s", account.Key(), receipt)
		}
	}
}

func (w *scopeWorld819) pushAndReply(t *testing.T, account identity.AccountRef, receipt string) scopeReply819 {
	t.Helper()
	if err := w.push(account, receipt, "/scope"); err != nil {
		t.Fatalf("push %s: %v", receipt, err)
	}
	eff := w.awaitEffect(account, receipt)
	if eff.accountKey != account.Key() {
		t.Fatalf("effect %s routed to account %s, want %s", receipt, eff.accountKey, account.Key())
	}
	reply := parseScopeReply819(t, eff.text)
	if reply.Dedup != receipt || reply.Account != account.Account {
		t.Fatalf("reply identity = %+v, want account=%s receipt=%s", reply, account.Account, receipt)
	}
	return reply
}

func (w *scopeWorld819) awaitDependencyEvent(t *testing.T, inst *accountPlugin819, present bool, reason string) plugin.DependencyChangedEvent {
	t.Helper()
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	for {
		select {
		case ev := <-inst.depEvents:
			if ev.Name == scopeOptionalPlugin819 && ev.Present == present && ev.Reason == reason {
				return ev
			}
		case <-timer.C:
			t.Fatalf("timed out waiting for dependency event %s/%s", scopeOptionalPlugin819, reason)
		}
	}
}

func (w *scopeWorld819) rawCount(t *testing.T, account identity.AccountRef) int {
	t.Helper()
	store := w.accountStores[account.Key()]
	raw, err := store.Get(w.ctx, "plugin/"+scopeAccountPlugin819+"/counts", "n")
	if err != nil {
		t.Fatalf("read raw count %s: %v", account.Key(), err)
	}
	count, err := strconv.Atoi(string(raw))
	if err != nil {
		t.Fatalf("parse raw count %s: %v", account.Key(), err)
	}
	return count
}

func (w *scopeWorld819) awaitDispatches(t *testing.T, expected map[string]string) map[string]map[string]scopeDispatch819 {
	t.Helper()
	seen := make(map[string]map[string]scopeDispatch819, len(expected))
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	got := 0
	for got < len(expected)*2 {
		select {
		case rec := <-w.dispatches:
			wantAccount, ok := expected[rec.DedupKey]
			if !ok || wantAccount != rec.Account {
				continue
			}
			if seen[rec.DedupKey] == nil {
				seen[rec.DedupKey] = make(map[string]scopeDispatch819)
			}
			if _, dup := seen[rec.DedupKey][rec.Scope]; dup {
				t.Fatalf("duplicate dispatch %s/%s: %+v", rec.DedupKey, rec.Scope, rec)
			}
			seen[rec.DedupKey][rec.Scope] = rec
			got++
		case <-timer.C:
			t.Fatalf("timed out waiting for dispatches: expected=%v seen=%v", expected, seen)
		}
	}
	return seen
}

// TestPluginScopeRuntimeMultiAccountIsolationAndDispatch819 covers the v2
// multi-account + multi-scope plugin runtime release gate using real
// Runtime/AccountManager/WAL/fileoutbox/SQLite state/Scheduler/Engine/Hosts.
func TestPluginScopeRuntimeMultiAccountIsolationAndDispatch819(t *testing.T) {
	world := newScopeWorld819(t)
	accountA, accountB := scopeAccounts819[0], scopeAccounts819[1]
	if err := world.startManager(map[string]string{accountA.Key(): "A", accountB.Key(): "B"}); err != nil {
		t.Fatalf("startManager: %v", err)
	}

	// 1) Per-account event processing, command matching, state isolation and
	// node/cluster event dispatch through the production-equivalent router.
	replyA1 := world.pushAndReply(t, accountA, "a1")
	if replyA1.Greeting != "A" || replyA1.Count != 1 || replyA1.Optional == "none" {
		t.Fatalf("replyA1 = %+v, want greeting A count 1 optional none", replyA1)
	}
	replyB1 := world.pushAndReply(t, accountB, "b1")
	if replyB1.Greeting != "B" || replyB1.Count != 1 {
		t.Fatalf("replyB1 = %+v, want greeting B count 1", replyB1)
	}
	replyA2 := world.pushAndReply(t, accountA, "a2")
	if replyA2.Greeting != "A" || replyA2.Count != 2 {
		t.Fatalf("replyA2 = %+v, want greeting A count 2", replyA2)
	}
	if !strings.HasPrefix(replyA1.Base, "base-v") || !strings.HasPrefix(replyA1.Optional, "optional-v") ||
		!strings.HasPrefix(replyA1.Node, "node-v") || !strings.HasPrefix(replyA1.Cluster, "cluster-v") {
		t.Fatalf("service values incomplete: %+v", replyA1)
	}
	if replyA1.Node != replyB1.Node || replyA1.Cluster != replyB1.Cluster {
		t.Fatalf("shared node/cluster service mismatch A=%+v B=%+v", replyA1, replyB1)
	}
	entries, err := state.SnapshotAll(world.ctx, world.sharedState)
	if err != nil {
		t.Fatalf("SnapshotAll: %v", err)
	}
	nsA := accountA.Key() + "/plugin/" + scopeAccountPlugin819 + "/counts"
	nsB := accountB.Key() + "/plugin/" + scopeAccountPlugin819 + "/counts"
	gotCounts := map[string]string{}
	for _, entry := range entries {
		if entry.Key == "n" && (entry.Namespace == nsA || entry.Namespace == nsB) {
			gotCounts[entry.Namespace] = string(entry.Value)
		}
	}
	if gotCounts[nsA] != "2" || gotCounts[nsB] != "1" {
		t.Fatalf("raw SQLite account state = %v, want A=2 B=1", gotCounts)
	}

	dispatched := world.awaitDispatches(t, map[string]string{
		"a1": accountA.Account, "b1": accountB.Account, "a2": accountA.Account,
	})
	for dedup, byScope := range dispatched {
		for _, scope := range []string{string(plugin.ScopeNode), string(plugin.ScopeCluster)} {
			rec, ok := byScope[scope]
			if !ok {
				t.Fatalf("dispatch %s missing scope %s: %v", dedup, scope, byScope)
			}
			if scope == string(plugin.ScopeNode) && !strings.HasPrefix(rec.Service, "node-v") {
				t.Fatalf("node dispatch service = %+v", rec)
			}
			if scope == string(plugin.ScopeCluster) && !strings.HasPrefix(rec.Service, "cluster-v") {
				t.Fatalf("cluster dispatch service = %+v", rec)
			}
		}
	}

	// 2) Cross-scope dependencies account -> node -> cluster resolve/refresh,
	// required dependency disable is refused, optional dependency changes are
	// notified and reflected by live typed handles.
	hostA := world.hostFor(accountA)
	deps := hostA.DependencyStatus()
	foundNodeDep, foundClusterDep := false, false
	for _, dep := range deps {
		if dep.Plugin == scopeAccountPlugin819 && dep.Name == scopeNodePlugin819 && dep.Scope == plugin.ScopeNode && dep.Present {
			foundNodeDep = true
		}
		if dep.Plugin == scopeAccountPlugin819 && dep.Name == scopeClusterPlugin819 && dep.Scope == plugin.ScopeCluster && dep.Present {
			foundClusterDep = true
		}
	}
	if !foundNodeDep || !foundClusterDep {
		t.Fatalf("cross-scope dependency status missing account->node/cluster: %+v", deps)
	}
	if err := world.nodeHost.ReloadPlugin(world.ctx, scopeNodePlugin819); err != nil {
		t.Fatalf("nodeHost.ReloadPlugin: %v", err)
	}
	replyNode := world.pushAndReply(t, accountA, "node-reload-a")
	if replyNode.Node == replyA1.Node {
		t.Fatalf("account node handle did not refresh after node reload: before=%q after=%q", replyA1.Node, replyNode.Node)
	}
	nodeDispatches := world.awaitDispatches(t, map[string]string{"node-reload-a": accountA.Account})
	if got := nodeDispatches["node-reload-a"][string(plugin.ScopeNode)].Service; got != replyNode.Node {
		t.Fatalf("node dispatch service = %q, want refreshed handle %q", got, replyNode.Node)
	}

	if err := hostA.DisablePlugin(world.ctx, scopeBasePlugin819); err == nil || !strings.Contains(err.Error(), "required by") {
		t.Fatalf("DisablePlugin(required base) err = %v, want required-by refusal", err)
	}
	if _, ok := hostA.Get(scopeBasePlugin819); !ok {
		t.Fatal("required base plugin disappeared after refused disable")
	}

	instA := world.accountPluginFor(accountA)
	if err := hostA.DisablePlugin(world.ctx, scopeOptionalPlugin819); err != nil {
		t.Fatalf("DisablePlugin(optional): %v", err)
	}
	world.awaitDependencyEvent(t, instA, false, "disabled")
	replyOptOff := world.pushAndReply(t, accountA, "opt-off-a")
	if replyOptOff.Optional != "none" {
		t.Fatalf("optional after disable = %+v, want none", replyOptOff)
	}
	if err := hostA.EnablePlugin(world.ctx, scopeOptionalPlugin819); err != nil {
		t.Fatalf("EnablePlugin(optional): %v", err)
	}
	world.awaitDependencyEvent(t, instA, true, "enabled")
	replyOptOn := world.pushAndReply(t, accountA, "opt-on-a")
	if replyOptOn.Optional == "none" || replyOptOn.Optional == replyA1.Optional {
		t.Fatalf("optional after enable = %+v, want refreshed version", replyOptOn)
	}

	// 3) Scheduler jobs are account-local and driven deterministically by the
	// runtime's virtual clock.
	rtA := world.runtimeFor(accountA)
	rtB := world.runtimeFor(accountB)
	instB := world.accountPluginFor(accountB)
	if err := rtA.clock.Advance(time.Minute); err != nil {
		t.Fatalf("advance A clock: %v", err)
	}
	if err := rtA.sched.RunDue(world.ctx); err != nil {
		t.Fatalf("RunDue A: %v", err)
	}
	if got := instA.jobRuns.Load(); got != 1 {
		t.Fatalf("A scheduler job runs = %d, want 1", got)
	}
	if got := instB.jobRuns.Load(); got != 0 {
		t.Fatalf("B scheduler job runs after A due = %d, want 0", got)
	}
	if err := rtB.clock.Advance(time.Minute); err != nil {
		t.Fatalf("advance B clock: %v", err)
	}
	if err := rtB.sched.RunDue(world.ctx); err != nil {
		t.Fatalf("RunDue B: %v", err)
	}
	if got := instB.jobRuns.Load(); got != 1 {
		t.Fatalf("B scheduler job runs = %d, want 1", got)
	}

	// 4) Multi-account config reload (valid + invalid rollback) preserves state.
	beforeCfgA := world.rawCount(t, accountA)
	if err := world.mgr.ReloadPluginConfig(world.ctx, scopeAccountPlugin819, map[string]any{"greeting": "updated"}); err != nil {
		t.Fatalf("ReloadPluginConfig valid: %v", err)
	}
	cfgA := world.pushAndReply(t, accountA, "cfg-a")
	cfgB := world.pushAndReply(t, accountB, "cfg-b")
	if cfgA.Greeting != "updated" || cfgB.Greeting != "updated" {
		t.Fatalf("config reload greetings = %+v/%+v, want updated/updated", cfgA, cfgB)
	}
	if cfgA.Count != beforeCfgA+1 {
		t.Fatalf("config reload state count = %d, want %d", cfgA.Count, beforeCfgA+1)
	}
	if err := world.mgr.ReloadPluginConfig(world.ctx, scopeAccountPlugin819, map[string]any{"greeting": 123}); err == nil {
		t.Fatal("invalid multi-account ReloadPluginConfig unexpectedly succeeded")
	}
	cfgBad := world.pushAndReply(t, accountA, "cfg-bad-a")
	if cfgBad.Greeting != "updated" || cfgBad.Count != cfgA.Count+1 {
		t.Fatalf("invalid config rollback reply = %+v, want greeting updated count %d", cfgBad, cfgA.Count+1)
	}

	// 5) Concurrent events on both accounts while reloading account A plugin
	// config and toggling its optional dependency. Everything executed must be
	// reflected exactly once in effects and state after settling.
	baselineA := world.rawCount(t, accountA)
	baselineB := world.rawCount(t, accountB)
	hostA = world.hostFor(accountA)
	start := make(chan struct{})
	var wg sync.WaitGroup
	errCh := make(chan error, 64)
	for worker := range 4 {
		wg.Go(func() {
			<-start
			for round := range 2 {
				receiptA := fmt.Sprintf("conc-a-%d-%d", worker, round)
				receiptB := fmt.Sprintf("conc-b-%d-%d", worker, round)
				if err := world.push(accountA, receiptA, "/scope"); err != nil {
					errCh <- err
					return
				}
				if err := world.push(accountB, receiptB, "/scope"); err != nil {
					errCh <- err
					return
				}
			}
		})
	}
	wg.Go(func() {
		<-start
		for range 3 {
			if err := hostA.ReloadPluginConfig(world.ctx, scopeAccountPlugin819, map[string]any{"greeting": "concurrent"}); err != nil {
				errCh <- fmt.Errorf("concurrent ReloadPluginConfig: %w", err)
				return
			}
		}
	})
	wg.Go(func() {
		<-start
		for range 2 {
			if err := hostA.DisablePlugin(world.ctx, scopeOptionalPlugin819); err != nil {
				errCh <- fmt.Errorf("concurrent DisablePlugin(optional): %w", err)
				return
			}
			if err := hostA.EnablePlugin(world.ctx, scopeOptionalPlugin819); err != nil {
				errCh <- fmt.Errorf("concurrent EnablePlugin(optional): %w", err)
				return
			}
		}
	})
	close(start)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		if err != nil {
			t.Fatalf("concurrent operation failed: %v", err)
		}
	}
	if err := world.push(accountA, "final-a", "/scope"); err != nil {
		t.Fatal(err)
	}
	if err := world.push(accountB, "final-b", "/scope"); err != nil {
		t.Fatal(err)
	}
	seenDedup := make(map[string]struct{})
	concurrentReplies := map[string]int{}
	finalReply := map[string]scopeReply819{}
	timer := time.NewTimer(10 * time.Second)
	defer timer.Stop()
	for len(finalReply) < 2 {
		select {
		case eff := <-world.effects:
			if eff.accountKey == "" {
				t.Fatalf("effect without account key: %+v", eff)
			}
			reply := parseScopeReply819(t, eff.text)
			wantAccount := ""
			if eff.accountKey == accountA.Key() {
				wantAccount = accountA.Account
			} else if eff.accountKey == accountB.Key() {
				wantAccount = accountB.Account
			} else {
				t.Fatalf("unexpected effect account %s", eff.accountKey)
			}
			if reply.Account != wantAccount {
				t.Fatalf("cross-account effect: routed=%s reply=%+v", eff.accountKey, reply)
			}
			if _, dup := seenDedup[eff.dedup]; dup {
				t.Fatalf("duplicate effect dedup key %s in concurrent phase", eff.dedup)
			}
			seenDedup[eff.dedup] = struct{}{}
			if reply.Dedup == "final-a" || reply.Dedup == "final-b" {
				finalReply[reply.Dedup] = reply
			} else {
				concurrentReplies[eff.accountKey]++
			}
		case <-timer.C:
			t.Fatalf("timed out waiting for final effects: got %v concurrent=%v", finalReply, concurrentReplies)
		}
	}
	if finalReply["final-a"].Count != baselineA+concurrentReplies[accountA.Key()]+1 ||
		finalReply["final-b"].Count != baselineB+concurrentReplies[accountB.Key()]+1 {
		t.Fatalf("state/effect mismatch after concurrency: baselineA=%d concurrentA=%d finalA=%+v baselineB=%d concurrentB=%d finalB=%+v",
			baselineA, concurrentReplies[accountA.Key()], finalReply["final-a"],
			baselineB, concurrentReplies[accountB.Key()], finalReply["final-b"])
	}
	if finalReply["final-a"].Greeting != "concurrent" || finalReply["final-b"].Greeting != "updated" {
		t.Fatalf("final greetings = A:%+v B:%+v", finalReply["final-a"], finalReply["final-b"])
	}
	finalCountA := finalReply["final-a"].Count
	finalCountB := finalReply["final-b"].Count

	// 6) Shutdown releases runtimes/WAL/outbox/scheduler/Host; restart with the
	// same SQLite account stores resumes state while node/cluster Hosts stay up.
	if err := world.stopManager(); err != nil {
		t.Fatalf("stopManager: %v", err)
	}
	if raw, ok := hostA.Get(scopeAccountPlugin819); ok {
		t.Fatalf("account plugin instance survived manager Stop: %v", raw)
	}
	assertNoGoroutineMatching(t, "wal.(*WAL).flushLoop")
	assertNoGoroutineMatching(t, "runtime.(*Runtime).dispatchLoop")
	if err := world.startManager(map[string]string{accountA.Key(): "restarted", accountB.Key(): "restarted"}); err != nil {
		t.Fatalf("restart manager: %v", err)
	}
	restartA := world.pushAndReply(t, accountA, "restart-a")
	restartB := world.pushAndReply(t, accountB, "restart-b")
	if restartA.Greeting != "restarted" || restartA.Count != finalCountA+1 {
		t.Fatalf("restart A reply = %+v, want restarted count %d", restartA, finalCountA+1)
	}
	if restartB.Greeting != "restarted" || restartB.Count != finalCountB+1 {
		t.Fatalf("restart B reply = %+v, want restarted count %d", restartB, finalCountB+1)
	}
	if err := world.stopManager(); err != nil {
		t.Fatalf("final stopManager: %v", err)
	}
	assertNoGoroutineMatching(t, "wal.(*WAL).flushLoop")
	assertNoGoroutineMatching(t, "runtime.(*Runtime).dispatchLoop")
}
