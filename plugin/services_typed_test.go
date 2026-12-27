package plugin

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/scheduler"
)

type typedServiceFake struct {
	id string
}

func (f *typedServiceFake) ID() string { return f.id }

type typedServiceManager interface {
	ID() string
}

func TestRequireAndOptionalService794(t *testing.T) {
	serviceCfg := scheduler.ServiceConfig{}
	identity := &typedServiceFake{id: "identity-1"}
	ctx := &Context{
		PluginName: "demo",
		Services: map[string]any{
			ServiceScheduler: serviceCfg,
			"identity":       identity,
			"wrong":          42,
			"nil":            nil,
			"typednil":       (*typedServiceFake)(nil),
		},
	}

	gotCfg, err := RequireService[scheduler.ServiceConfig](ctx, ServiceScheduler)
	if err != nil {
		t.Fatalf("RequireService(scheduler): %v", err)
	}
	if !reflectServiceConfigEqual(gotCfg, serviceCfg) {
		t.Fatalf("RequireService(scheduler) = %+v, want %+v", gotCfg, serviceCfg)
	}
	gotIdentity, err := RequireService[*typedServiceFake](ctx, "identity")
	if err != nil || gotIdentity != identity {
		t.Fatalf("RequireService(identity) = %v/%v, want %p", gotIdentity, err, identity)
	}
	gotInterface, err := RequireService[typedServiceManager](ctx, "identity")
	if err != nil || gotInterface.ID() != "identity-1" {
		t.Fatalf("RequireService(interface) = %v/%v, want identity-1", gotInterface, err)
	}

	if _, err := RequireService[*typedServiceFake](ctx, "missing"); err == nil ||
		!strings.Contains(err.Error(), `plugin "demo"`) ||
		!strings.Contains(err.Error(), `"missing"`) ||
		!strings.Contains(err.Error(), "is not available") ||
		!strings.Contains(err.Error(), "want *plugin.typedServiceFake") ||
		!strings.Contains(err.Error(), "available: identity, nil, scheduler, typednil, wrong") {
		t.Fatalf("missing service err = %v", err)
	}
	if _, err := RequireService[string](ctx, "identity"); err == nil ||
		!strings.Contains(err.Error(), "want string") ||
		!strings.Contains(err.Error(), "got *plugin.typedServiceFake") {
		t.Fatalf("wrong type err = %v", err)
	}
	if _, err := RequireService[*typedServiceFake](ctx, "nil"); err == nil ||
		!strings.Contains(err.Error(), "is nil") ||
		!strings.Contains(err.Error(), "want *plugin.typedServiceFake") {
		t.Fatalf("untyped nil err = %v", err)
	}
	if _, err := RequireService[*typedServiceFake](ctx, "typednil"); err == nil ||
		!strings.Contains(err.Error(), "is nil") {
		t.Fatalf("typed nil err = %v", err)
	}
	if _, err := RequireService[any](ctx, "typednil"); err == nil ||
		!strings.Contains(err.Error(), "is nil") {
		t.Fatalf("typed nil stored as any err = %v", err)
	}
	if _, err := RequireService[*typedServiceFake](nil, "identity"); err == nil ||
		!strings.Contains(err.Error(), "context is nil") {
		t.Fatalf("nil context err = %v", err)
	}
	emptyCtx := &Context{PluginName: "empty"}
	if _, err := RequireService[string](emptyCtx, "x"); err == nil ||
		!strings.Contains(err.Error(), "available: none") {
		t.Fatalf("empty services err = %v", err)
	}

	if value, ok := OptionalService[scheduler.ServiceConfig](ctx, ServiceScheduler); !ok || !reflectServiceConfigEqual(value, serviceCfg) {
		t.Fatalf("OptionalService(scheduler) = %+v/%v", value, ok)
	}
	if value, ok := OptionalService[*typedServiceFake](ctx, "identity"); !ok || value != identity {
		t.Fatalf("OptionalService(identity) = %v/%v", value, ok)
	}
	for _, name := range []string{"missing", "wrong", "nil", "typednil", "", "unknown"} {
		if value, ok := OptionalService[*typedServiceFake](ctx, name); ok || value != nil {
			t.Fatalf("OptionalService(%q) = %v/%v, want zero/false", name, value, ok)
		}
	}
	if value, ok := OptionalService[*typedServiceFake](nil, "identity"); ok || value != nil {
		t.Fatalf("OptionalService(nil ctx) = %v/%v, want zero/false", value, ok)
	}
}

func reflectServiceConfigEqual(a, b scheduler.ServiceConfig) bool {
	return reflect.DeepEqual(a, b)
}

func TestWatchDependencyValidation794(t *testing.T) {
	ctx := &Context{
		PluginName:   "demo",
		declaredDeps: map[string]bool{"base": true, "optbase": true},
	}
	handle, err := WatchDependency[*typedServiceFake](ctx, "base")
	if err != nil {
		t.Fatalf("WatchDependency declared: %v", err)
	}
	if handle.Name() != "base" {
		t.Fatalf("handle.Name() = %q, want base", handle.Name())
	}
	if _, ok := handle.Current(); ok {
		t.Fatal("Current on unresolved dependency must return false")
	}
	if _, err := handle.MustCurrent(); err == nil ||
		!strings.Contains(err.Error(), `plugin "demo"`) ||
		!strings.Contains(err.Error(), `dependency "base" is not available`) {
		t.Fatalf("MustCurrent unresolved err = %v", err)
	}
	stale, known := handle.Stale()
	ctxStale, ctxKnown := ctx.DepStale("base")
	if stale != ctxStale || known != ctxKnown {
		t.Fatalf("Stale() = %v/%v, Context.DepStale = %v/%v", stale, known, ctxStale, ctxKnown)
	}

	if _, err := WatchDependency[*typedServiceFake](ctx, "other"); err == nil ||
		!strings.Contains(err.Error(), `"other"`) ||
		!strings.Contains(err.Error(), "not declared") ||
		!strings.Contains(err.Error(), "declared: base, optbase") {
		t.Fatalf("undeclared dependency err = %v", err)
	}
	if _, err := WatchDependency[*typedServiceFake](&Context{PluginName: "demo"}, "base"); err == nil ||
		!strings.Contains(err.Error(), "declared: none") {
		t.Fatalf("no declared dependencies err = %v", err)
	}
	if _, err := WatchDependency[*typedServiceFake](nil, "base"); err == nil ||
		!strings.Contains(err.Error(), "context is nil") {
		t.Fatalf("nil context err = %v", err)
	}
	if _, err := WatchDependency[*typedServiceFake](ctx, ""); err == nil ||
		!strings.Contains(err.Error(), "dependency name is required") {
		t.Fatalf("empty dependency name err = %v", err)
	}

	var nilHandle *DependencyHandle[*typedServiceFake]
	if nilHandle.Name() != "" {
		t.Fatal("nil handle Name must be empty")
	}
	if value, ok := nilHandle.Current(); ok || value != nil {
		t.Fatal("nil handle Current must return zero/false")
	}
	if _, err := nilHandle.MustCurrent(); err == nil || !strings.Contains(err.Error(), "dependency handle is nil") {
		t.Fatalf("nil handle MustCurrent err = %v", err)
	}
	if stale, known := nilHandle.Stale(); stale || known {
		t.Fatalf("nil handle Stale = %v/%v", stale, known)
	}
}

type typedDepInstance struct {
	id int
}

type typedFeatureInstance struct {
	ctx *Context
}

func TestTypedDependencyLifecycleContract794(t *testing.T) {
	ctx := context.Background()
	bus := NewBus()
	var mu sync.Mutex
	var changes []DependencyChangedEvent
	bus.Subscribe(TopicPluginDependencyChanged, func(_ context.Context, payload any) error {
		if event, ok := payload.(DependencyChangedEvent); ok {
			mu.Lock()
			changes = append(changes, event)
			mu.Unlock()
		}
		return nil
	})

	var depSeq atomic.Int64
	newDep := func() any { return &typedDepInstance{id: int(depSeq.Add(1))} }

	reg := NewRegistry()
	mustRegister := func(f Factory) {
		t.Helper()
		if err := reg.Register(f); err != nil {
			t.Fatalf("Register: %v", err)
		}
	}
	mustRegister(func() *Descriptor {
		return &Descriptor{
			Manifest: testManifest("reqbase", ScopeAccount),
			Setup:    func(*Context) (any, error) { return newDep(), nil },
		}
	})
	mustRegister(func() *Descriptor {
		return &Descriptor{
			Manifest: testManifest("optbase", ScopeAccount),
			Setup:    func(*Context) (any, error) { return newDep(), nil },
		}
	})

	var (
		capturedCtx *Context
		reqSnap     *typedDepInstance
		optSnap     *typedDepInstance
		reqWatch    *DependencyHandle[*typedDepInstance]
		optWatch    *DependencyHandle[*typedDepInstance]
		wrongWatch  *DependencyHandle[string]
	)
	mustRegister(func() *Descriptor {
		m := testManifest("feature", ScopeAccount, "reqbase")
		m.OptionalDeps = []string{"optbase"}
		return &Descriptor{
			Manifest: m,
			Setup: func(pctx *Context) (any, error) {
				capturedCtx = pctx
				if pctx.PluginName != "feature" {
					t.Errorf("Setup PluginName = %q, want feature", pctx.PluginName)
				}
				var err error
				reqSnap, err = RequireService[*typedDepInstance](pctx, "reqbase")
				if err != nil {
					return nil, err
				}
				var ok bool
				optSnap, ok = OptionalService[*typedDepInstance](pctx, "optbase")
				if !ok {
					return nil, fmt.Errorf("optional dependency optbase missing at Setup")
				}
				reqWatch, err = WatchDependency[*typedDepInstance](pctx, "reqbase")
				if err != nil {
					return nil, err
				}
				optWatch, err = WatchDependency[*typedDepInstance](pctx, "optbase")
				if err != nil {
					return nil, err
				}
				wrongWatch, err = WatchDependency[string](pctx, "reqbase")
				if err != nil {
					return nil, err
				}
				if _, err := WatchDependency[*typedDepInstance](pctx, "undeclared"); err == nil ||
					!strings.Contains(err.Error(), "declared: optbase, reqbase") {
					return nil, fmt.Errorf("undeclared WatchDependency err = %v", err)
				}
				return &typedFeatureInstance{ctx: pctx}, nil
			},
		}
	})

	account := identityForTest()
	h, err := NewHost(HostConfig{Scope: ScopeAccount, Account: &account, Registry: reg, Bus: bus})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = h.Stop(context.Background()) })

	if reqSnap == nil || optSnap == nil || reqSnap == optSnap {
		t.Fatalf("setup snapshots = req=%p opt=%p", reqSnap, optSnap)
	}
	if got, ok := reqWatch.Current(); !ok || got != reqSnap {
		t.Fatalf("reqWatch.Current() = %v/%v, want %p", got, ok, reqSnap)
	}
	if got, ok := optWatch.Current(); !ok || got != optSnap {
		t.Fatalf("optWatch.Current() = %v/%v, want %p", got, ok, optSnap)
	}
	if stale, known := reqWatch.Stale(); stale || !known {
		t.Fatalf("reqWatch.Stale before changes = %v/%v, want false/true", stale, known)
	}
	if stale, known := optWatch.Stale(); stale || !known {
		t.Fatalf("optWatch.Stale before changes = %v/%v, want false/true", stale, known)
	}
	if got, ok := wrongWatch.Current(); ok || got != "" {
		t.Fatalf("wrongWatch.Current() = %q/%v, want zero/false", got, ok)
	}
	if _, err := wrongWatch.MustCurrent(); err == nil ||
		!strings.Contains(err.Error(), "want string") ||
		!strings.Contains(err.Error(), "got *plugin.typedDepInstance") {
		t.Fatalf("wrongWatch.MustCurrent() err = %v", err)
	}
	if stale, known := wrongWatch.Stale(); stale || !known {
		t.Fatalf("wrongWatch.Stale = %v/%v", stale, known)
	}

	// 必选依赖方仍加载时，依赖 reload 被拒绝；旧引用与快照必须保持可用。
	if err := h.ReloadPlugin(ctx, "reqbase"); err == nil ||
		!strings.Contains(err.Error(), "required by") {
		t.Fatalf("ReloadPlugin(reqbase) err = %v, want required-by refusal", err)
	}
	if got, ok := reqWatch.Current(); !ok || got != reqSnap {
		t.Fatalf("reqWatch.Current after refused reload = %v/%v, want %p", got, ok, reqSnap)
	}
	if stale, known := reqWatch.Stale(); stale || !known {
		t.Fatalf("reqWatch.Stale after refused reload = %v/%v, want false/true", stale, known)
	}

	// 可选依赖 disable：依赖方继续运行，Current 变 false，Stale 与快照语义不变。
	if err := h.DisablePlugin(ctx, "optbase"); err != nil {
		t.Fatalf("DisablePlugin(optbase): %v", err)
	}
	if got, ok := optWatch.Current(); ok || got != nil {
		t.Fatalf("optWatch.Current after disable = %v/%v, want nil/false", got, ok)
	}
	if _, err := optWatch.MustCurrent(); err == nil ||
		!strings.Contains(err.Error(), `dependency "optbase" is not available`) {
		t.Fatalf("optWatch.MustCurrent after disable err = %v", err)
	}
	if stale, known := optWatch.Stale(); !stale || !known {
		t.Fatalf("optWatch.Stale after disable = %v/%v, want true/true", stale, known)
	}
	if stale, known := optWatch.Stale(); stale != func() bool { s, _ := capturedCtx.DepStale("optbase"); return s }() || !known {
		t.Fatal("optWatch.Stale must match Context.DepStale after disable")
	}
	if got, ok := OptionalService[*typedDepInstance](capturedCtx, "optbase"); !ok || got != optSnap {
		t.Fatalf("OptionalService snapshot changed after disable: %v/%v", got, ok)
	}

	// 可选依赖 enable：实时句柄看到新实例，快照保持旧值且标记 stale。
	if err := h.EnablePlugin(ctx, "optbase"); err != nil {
		t.Fatalf("EnablePlugin(optbase): %v", err)
	}
	enabledAny, ok := h.Get("optbase")
	if !ok {
		t.Fatal("optbase missing after EnablePlugin")
	}
	enabledDep := enabledAny.(*typedDepInstance)
	if enabledDep == optSnap {
		t.Fatal("EnablePlugin reused old optbase instance")
	}
	if got, ok := optWatch.Current(); !ok || got != enabledDep {
		t.Fatalf("optWatch.Current after enable = %v/%v, want %p", got, ok, enabledDep)
	}
	if stale, known := optWatch.Stale(); !stale || !known {
		t.Fatalf("optWatch.Stale after enable = %v/%v, want true/true", stale, known)
	}
	if _, err := optWatch.MustCurrent(); err != nil {
		t.Fatalf("optWatch.MustCurrent after enable: %v", err)
	}

	// 可选依赖 reload：允许进行，句柄解析到新实例。
	if err := h.ReloadPlugin(ctx, "optbase"); err != nil {
		t.Fatalf("ReloadPlugin(optbase): %v", err)
	}
	reloadedAny, ok := h.Get("optbase")
	if !ok {
		t.Fatal("optbase missing after ReloadPlugin")
	}
	reloadedDep := reloadedAny.(*typedDepInstance)
	if reloadedDep == enabledDep {
		t.Fatal("ReloadPlugin reused old optbase instance")
	}
	if got, ok := optWatch.Current(); !ok || got != reloadedDep {
		t.Fatalf("optWatch.Current after reload = %v/%v, want %p", got, ok, reloadedDep)
	}
	watchStale, watchKnown := optWatch.Stale()
	ctxWatchStale, ctxWatchKnown := capturedCtx.DepStale("optbase")
	if watchStale != ctxWatchStale || watchKnown != ctxWatchKnown || !watchStale || !watchKnown {
		t.Fatalf("optWatch.Stale after reload = %v/%v, Context.DepStale = %v/%v", watchStale, watchKnown, ctxWatchStale, ctxWatchKnown)
	}

	// 快照引用永远不随依赖变化自动更新。
	if got, err := RequireService[*typedDepInstance](capturedCtx, "reqbase"); err != nil || got != reqSnap {
		t.Fatalf("RequireService snapshot = %v/%v, want %p", got, err, reqSnap)
	}
	if got, ok := OptionalService[*typedDepInstance](capturedCtx, "optbase"); !ok || got != optSnap {
		t.Fatalf("OptionalService snapshot = %v/%v, want %p", got, ok, optSnap)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(changes) != 3 {
		t.Fatalf("dependency changed events = %+v, want 3 (disable/enable/reload)", changes)
	}
	for _, change := range changes {
		if change.Plugin != "feature" || change.Name != "optbase" {
			t.Fatalf("dependency changed event = %+v, want feature/optbase", change)
		}
	}
	if changes[0].Reason != "disabled" || changes[0].Present ||
		changes[1].Reason != "enabled" || !changes[1].Present ||
		changes[2].Reason != "reloaded" || !changes[2].Present {
		t.Fatalf("dependency changed event sequence = %+v", changes)
	}
}

func TestContextPluginNameAcrossLifecycle794(t *testing.T) {
	ctx := context.Background()
	reg := NewRegistry()
	var mu sync.Mutex
	names := map[string][]string{}
	record := func(stage string, pctx *Context) {
		mu.Lock()
		names[stage] = append(names[stage], pctx.PluginName)
		mu.Unlock()
	}
	if err := reg.Register(func() *Descriptor {
		return &Descriptor{
			Manifest: testManifest("named", ScopeAccount),
			Setup: func(pctx *Context) (any, error) {
				record("setup", pctx)
				return "instance", nil
			},
			Activate: func(pctx *Context) error {
				record("activate", pctx)
				return nil
			},
			Reload: func(prev any, pctx *Context) (any, error) {
				record("reload", pctx)
				return prev, nil
			},
			Deactivate: func(pctx *Context) error {
				record("deactivate", pctx)
				return nil
			},
			Teardown: func(pctx *Context) error {
				record("teardown", pctx)
				return nil
			},
		}
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	account := identityForTest()
	h, err := NewHost(HostConfig{Scope: ScopeAccount, Account: &account, Registry: reg})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := h.ReloadPlugin(ctx, "named"); err != nil {
		t.Fatalf("ReloadPlugin: %v", err)
	}
	if err := h.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	for _, stage := range []string{"setup", "activate", "reload", "deactivate", "teardown"} {
		got := names[stage]
		if len(got) != 1 || got[0] != "named" {
			t.Fatalf("PluginName in %s = %v, want [named]", stage, got)
		}
	}
}
