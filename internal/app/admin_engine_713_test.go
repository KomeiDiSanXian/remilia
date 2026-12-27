package app

import (
	"context"
	"errors"
	"log/slog"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/control"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

func TestAdminEngineControlDelegation713(t *testing.T) {
	fixture := newAdminFixture(t)
	eng := engine.New()
	eng.OnCommand(event.KindGroupMessage, "ping").ID("plugin-a/ping").Group("plugin-a").Handle(func(*engine.Context) error { return nil })
	eng.OnCommand(event.KindGroupMessage, "status").ID("plugin-b/status").Group("plugin-b").Block().Handle(func(*engine.Context) error { return nil })
	fixture.handle.Engine = eng

	ctx := context.Background()
	commands, err := fixture.admin.EngineCommands(ctx, fixture.account)
	if err != nil {
		t.Fatalf("EngineCommands: %v", err)
	}
	if len(commands) != 2 || commands[0].Name != "ping" || commands[0].Group != "plugin-a" {
		t.Fatalf("commands = %+v", commands)
	}
	stats, err := fixture.admin.EngineMatcherStats(ctx, fixture.account)
	if err != nil {
		t.Fatalf("EngineMatcherStats: %v", err)
	}
	if stats.Total != 2 || stats.Block != 1 {
		t.Fatalf("stats = %+v", stats)
	}
	groups, err := fixture.admin.EngineMatcherGroups(ctx, fixture.account)
	if err != nil {
		t.Fatalf("EngineMatcherGroups: %v", err)
	}
	if len(groups) != 2 || groups[0].Name != "plugin-a" || !groups[0].Enabled {
		t.Fatalf("groups = %+v", groups)
	}
	if err := fixture.admin.SetEngineGroupEnabled(ctx, fixture.account, "plugin-a", false); err != nil {
		t.Fatalf("disable group: %v", err)
	}
	if !eng.GroupDisabled("plugin-a") {
		t.Fatal("group not disabled on engine")
	}
	if err := fixture.admin.SetEngineGroupEnabled(ctx, fixture.account, "plugin-a", true); err != nil {
		t.Fatalf("enable group: %v", err)
	}
	if eng.GroupDisabled("plugin-a") {
		t.Fatal("group still disabled on engine")
	}
	if err := fixture.admin.SetEngineGlobalBlock(ctx, fixture.account, true); err != nil {
		t.Fatalf("enable global block: %v", err)
	}
	if !eng.GlobalBlock() {
		t.Fatal("global block not enabled on engine")
	}
	if err := fixture.admin.SetEngineGlobalBlock(ctx, fixture.account, false); err != nil {
		t.Fatalf("disable global block: %v", err)
	}
	if eng.GlobalBlock() {
		t.Fatal("global block still enabled on engine")
	}

	// 空分组名拒绝；未知账号 404；取消上下文立即返回取消错误。
	if err := fixture.admin.SetEngineGroupEnabled(ctx, fixture.account, "", false); !isOpError(err, control.OpInvalid) {
		t.Fatalf("empty group error = %v", err)
	}
	unknown := identity.AccountRef{Tenant: "default", Platform: "onebot", Account: "99999"}
	if _, err := fixture.admin.EngineCommands(ctx, unknown); !isOpError(err, control.OpNotFound) {
		t.Fatalf("unknown account error = %v", err)
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := fixture.admin.EngineMatcherStats(canceled, fixture.account); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled stats error = %v", err)
	}

	fixture.handle.Engine = nil
	if _, err := fixture.admin.EngineCommands(ctx, fixture.account); !isOpError(err, control.OpInternal) {
		t.Fatalf("nil engine error = %v", err)
	}
}

func TestBuildRuntimeWiresEngineToAdmin713(t *testing.T) {
	dir := t.TempDir()
	cfg, ac := baseConfig(dir)
	admin := NewAdmin()
	rt, err := BuildRuntimeWithOptions(context.Background(), cfg, ac, Deps{
		Registry: testRegistry(t),
		Logger:   slog.Default(),
		Admin:    admin,
	}, RuntimeOptions{Outbox: &noopOutbox{}, State: state.NewMemory()})
	if err != nil {
		t.Fatalf("BuildRuntimeWithOptions: %v", err)
	}
	t.Cleanup(func() { _ = rt.Stop(context.Background()) })

	account := rt.Account()
	commands, err := admin.EngineCommands(context.Background(), account)
	if err != nil {
		t.Fatalf("EngineCommands through built runtime: %v", err)
	}
	foundPing := false
	for _, cmd := range commands {
		if cmd.Name == "ping" {
			foundPing = true
		}
	}
	if !foundPing {
		t.Fatalf("built runtime engine commands = %+v, want ping", commands)
	}
	stats, err := admin.EngineMatcherStats(context.Background(), account)
	if err != nil || stats.Total == 0 {
		t.Fatalf("engine stats = %+v err=%v", stats, err)
	}
}
