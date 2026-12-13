package app

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/control"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/fsm"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/scheduler"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

func registerAccountPlugin(t *testing.T, registry *plugin.Registry, name string, deps ...string) {
	t.Helper()
	err := registry.Register(func() *plugin.Descriptor {
		return &plugin.Descriptor{
			Manifest: plugin.Manifest{
				APIVersion: "v2", Name: name, Version: "1.2.3",
				Scope: plugin.ScopeAccount, Source: plugin.SourceBuiltin,
				Isolation: plugin.IsolationInProc, Deps: deps,
			},
			Setup: func(*plugin.Context) (any, error) { return name, nil },
		}
	})
	if err != nil {
		t.Fatalf("register %s: %v", name, err)
	}
}

type adminFixture struct {
	admin   *Admin
	handle  *AccountAdmin
	host    *plugin.Host
	fsm     *fsm.Manager
	sched   *scheduler.Scheduler
	account identity.AccountRef
}

func newAdminFixture(t *testing.T) *adminFixture {
	t.Helper()
	ctx := context.Background()
	registry := plugin.NewRegistry()
	registerAccountPlugin(t, registry, "ping")
	registerAccountPlugin(t, registry, "base")
	registerAccountPlugin(t, registry, "parent", "base")
	// node-scope 插件不属于账号 Host，admin 写 API 不应接受它。
	if err := registry.Register(func() *plugin.Descriptor {
		return &plugin.Descriptor{
			Manifest: plugin.Manifest{
				APIVersion: "v2", Name: "nodeonly", Version: "1.0.0",
				Scope: plugin.ScopeNode, Source: plugin.SourceBuiltin, Isolation: plugin.IsolationInProc,
			},
			Setup: func(*plugin.Context) (any, error) { return "nodeonly", nil },
		}
	}); err != nil {
		t.Fatalf("register nodeonly: %v", err)
	}

	account := identity.AccountRef{Tenant: "default", Platform: "onebot", Account: "10001"}
	sched := scheduler.New()
	if err := sched.Every("plugin/job", time.Hour, func(context.Context) error { return nil }); err != nil {
		t.Fatalf("scheduler.Every: %v", err)
	}
	host, err := plugin.NewHost(plugin.HostConfig{
		Scope: plugin.ScopeAccount, Account: &account, Registry: registry,
		Scheduler: sched,
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := host.Start(ctx); err != nil {
		t.Fatalf("host.Start: %v", err)
	}
	t.Cleanup(func() {
		_ = host.Stop(context.Background())
		_ = sched.Stop(context.Background())
	})

	manager := fsm.New(state.NewMemory())
	if err := manager.Register(fsm.Definition{
		Name: "flip", TTL: time.Minute,
		Handler: func(*engine.Context, *fsm.Session) error { return nil },
	}); err != nil {
		t.Fatalf("fsm.Register: %v", err)
	}
	handle := NewAccountAdmin(account, registry, host, manager, sched)
	admin := NewAdmin()
	admin.Register(handle)
	return &adminFixture{admin: admin, handle: handle, host: host, fsm: manager, sched: sched, account: account}
}

func TestAdminPluginLifecycle(t *testing.T) {
	fixture := newAdminFixture(t)
	ctx := context.Background()

	state, err := fixture.admin.Plugins(ctx, fixture.account, control.PluginReload, "ping")
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if state.Name != "ping" || state.Version != "1.2.3" || state.Scope != "account" ||
		!state.Enabled || !state.Loaded || state.Generation == 0 {
		t.Fatalf("reload state = %+v", state)
	}

	state, err = fixture.admin.Plugins(ctx, fixture.account, control.PluginDisable, "ping")
	if err != nil {
		t.Fatalf("disable: %v", err)
	}
	if state.Enabled || state.Loaded {
		t.Fatalf("disable state = %+v", state)
	}
	if _, err := fixture.admin.Plugins(ctx, fixture.account, control.PluginReload, "ping"); !isOpError(err, control.OpConflict) {
		t.Fatalf("reload disabled plugin error = %v", err)
	}
	state, err = fixture.admin.Plugins(ctx, fixture.account, control.PluginEnable, "ping")
	if err != nil {
		t.Fatalf("enable: %v", err)
	}
	if !state.Enabled || !state.Loaded {
		t.Fatalf("enable state = %+v", state)
	}

	if _, err := fixture.admin.Plugins(ctx, fixture.account, control.PluginReload, "missing"); !isOpError(err, control.OpNotFound) {
		t.Fatalf("unknown plugin error = %v", err)
	}
	if _, err := fixture.admin.Plugins(ctx, fixture.account, control.PluginReload, "nodeonly"); !isOpError(err, control.OpNotFound) {
		t.Fatalf("node plugin error = %v", err)
	}
	other := identity.AccountRef{Tenant: "default", Platform: "onebot", Account: "99999"}
	if _, err := fixture.admin.Plugins(ctx, other, control.PluginReload, "ping"); !isOpError(err, control.OpNotFound) {
		t.Fatalf("unknown account error = %v", err)
	}
}

func TestAdminPluginDependencyConflict(t *testing.T) {
	fixture := newAdminFixture(t)
	ctx := context.Background()
	if _, err := fixture.admin.Plugins(ctx, fixture.account, control.PluginDisable, "base"); !isOpError(err, control.OpConflict) {
		t.Fatalf("disable required dependency error = %v", err)
	}
	if _, err := fixture.admin.Plugins(ctx, fixture.account, control.PluginDisable, "parent"); err != nil {
		t.Fatalf("disable parent: %v", err)
	}
	if _, err := fixture.admin.Plugins(ctx, fixture.account, control.PluginDisable, "base"); err != nil {
		t.Fatalf("disable base after parent: %v", err)
	}
}

func TestAdminFSMCancel(t *testing.T) {
	fixture := newAdminFixture(t)
	ctx := context.Background()
	evt := event.Event{
		ID: "e", DedupKey: "d", Kind: event.KindGroupMessage, Seq: 1,
		Chat: event.Chat{ID: "group-1"}, Sender: event.User{ID: "user-1"},
	}
	c := engine.NewContext(ctx, evt, nil)
	if _, err := fixture.fsm.Begin(ctx, c, "flip"); err != nil {
		t.Fatalf("fsm.Begin: %v", err)
	}
	ref := control.FSMRef{Account: fixture.account, Machine: "flip", Chat: "group-1", User: "user-1"}
	if err := fixture.admin.FSMCancel(ctx, ref); err != nil {
		t.Fatalf("FSMCancel: %v", err)
	}
	if err := fixture.admin.FSMCancel(ctx, ref); !isOpError(err, control.OpNotFound) {
		t.Fatalf("second cancel error = %v", err)
	}
	unknown := control.FSMRef{Account: fixture.account, Machine: "missing", Chat: "group-1", User: "user-1"}
	if err := fixture.admin.FSMCancel(ctx, unknown); !isOpError(err, control.OpNotFound) {
		t.Fatalf("unknown machine error = %v", err)
	}
	other := control.FSMRef{Account: identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}}
	if err := fixture.admin.FSMCancel(ctx, other); !isOpError(err, control.OpNotFound) {
		t.Fatalf("unknown account error = %v", err)
	}
}

func TestAdminJobAction(t *testing.T) {
	fixture := newAdminFixture(t)
	ctx := context.Background()
	ref := control.JobRef{Account: fixture.account, Job: "plugin/job"}

	state, err := fixture.admin.JobAction(ctx, ref, control.JobRun)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if state.Name != "plugin/job" || state.Runs != 1 {
		t.Fatalf("run state = %+v", state)
	}
	state, err = fixture.admin.JobAction(ctx, ref, control.JobCancel)
	if err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if !state.Removed || !state.Canceled {
		t.Fatalf("cancel state = %+v", state)
	}
	if _, err := fixture.admin.JobAction(ctx, ref, control.JobRun); !isOpError(err, control.OpNotFound) {
		t.Fatalf("run canceled job error = %v", err)
	}
	if _, err := fixture.admin.JobAction(ctx, control.JobRef{Account: fixture.account, Job: "missing"}, control.JobRun); !isOpError(err, control.OpNotFound) {
		t.Fatalf("unknown job error = %v", err)
	}
	if _, err := fixture.admin.JobAction(ctx, ref, control.JobAction("pause")); !isOpError(err, control.OpInvalid) {
		t.Fatalf("invalid action error = %v", err)
	}
}

func TestAdminRegistrationReplacement(t *testing.T) {
	fixture := newAdminFixture(t)
	replacement := NewAccountAdmin(fixture.account, nil, fixture.host, fixture.fsm, fixture.sched)
	fixture.admin.Register(replacement)
	if current, ok := fixture.admin.Handle(fixture.account); !ok || current != replacement {
		t.Fatalf("replacement not registered: %+v %t", current, ok)
	}
	// 旧 runtime 的 Stop 不能移除新句柄。
	fixture.admin.Unregister(fixture.account, fixture.handle)
	if current, ok := fixture.admin.Handle(fixture.account); !ok || current != replacement {
		t.Fatalf("old unregister removed new handle: %+v %t", current, ok)
	}
	fixture.admin.Unregister(fixture.account, replacement)
	if _, ok := fixture.admin.Handle(fixture.account); ok {
		t.Fatal("replacement still registered")
	}
	var nilAdmin *Admin
	if _, ok := nilAdmin.Handle(fixture.account); ok {
		t.Fatal("nil admin returned a handle")
	}
	nilAdmin.Register(replacement)
	nilAdmin.Unregister(fixture.account, replacement)
}

func isOpError(err error, kind control.OpErrorKind) bool {
	var op *control.OpError
	return errors.As(err, &op) && op.Kind == kind
}
