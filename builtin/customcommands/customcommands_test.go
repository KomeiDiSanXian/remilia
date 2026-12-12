package customcommands

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state/filestore"

	"github.com/KomeiDiSanXian/remilia/v2/builtin/permission"
)

type emitter struct{ texts []string }

func (e *emitter) Emit(_ context.Context, eff effect.Effect) error {
	for _, seg := range eff.Message.Segments {
		e.texts = append(e.texts, seg.Text)
	}
	return nil
}

func eventFor(text string, role event.GroupRole) event.Event {
	return eventForUser("u", text, role)
}

func eventForUser(user, text string, role event.GroupRole) event.Event {
	return event.Event{
		ID: "e", DedupKey: "d", Kind: event.KindGroupMessage, Seq: 1,
		Tenant: "t", Platform: "p", Account: "a",
		Chat: event.Chat{ID: "g", IsGroup: true}, Sender: event.User{ID: user, GroupRole: role},
		Segments: []event.Segment{{Type: event.SegmentText, Text: text}},
	}
}

func newEngineHost(t *testing.T, st *filestore.Store, cfg map[string]any) (*engine.Engine, *plugin.Host) {
	t.Helper()
	reg := plugin.NewRegistry()
	if err := reg.Register(permission.New); err != nil {
		t.Fatalf("Register permission: %v", err)
	}
	if err := reg.Register(New); err != nil {
		t.Fatalf("Register: %v", err)
	}
	eng := engine.New()
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	h, err := plugin.NewHost(plugin.HostConfig{
		Scope: plugin.ScopeAccount, Account: &account, Registry: reg, Engine: eng, State: st,
		// #259：/cmd 写入账号级命令表，需要配置的账号级 admin。
		Config: map[string]map[string]any{"customcommands": cfg, "permission": {"admins": []any{"u"}}},
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = h.Stop(context.Background()) })
	return eng, h
}

func TestConfigCommandAndRuntimeAdd(t *testing.T) {
	st, err := filestore.Open(filestore.Config{Dir: filepath.Join(t.TempDir(), "s")})
	if err != nil {
		t.Fatalf("filestore: %v", err)
	}
	eng, h := newEngineHost(t, st, map[string]any{"commands": map[string]any{"hello": "world"}})
	em := &emitter{}
	ctx := engine.WithEmitter(context.Background(), em)
	if err := eng.Process(ctx, eventFor("/hello", event.GroupRoleMember)); err != nil {
		t.Fatalf("Process: %v", err)
	}
	if len(em.texts) != 1 || em.texts[0] != "world" {
		t.Fatalf("texts = %+v", em.texts)
	}

	em.texts = nil
	// #259：群管理员不能改账号级命令表（即使角色是 group admin）。
	if err := eng.Process(ctx, eventForUser("gadmin", "/cmd add bye see you", event.GroupRoleAdmin)); err != nil {
		t.Fatalf("Process add denied: %v", err)
	}
	if len(em.texts) != 1 || !strings.Contains(em.texts[0], "权限不足") {
		t.Fatalf("denied reply = %+v", em.texts)
	}

	em.texts = nil
	if err := eng.Process(ctx, eventFor("/cmd add bye see you", event.GroupRoleMember)); err != nil {
		t.Fatalf("Process add: %v", err)
	}
	if inst, _ := h.Get("customcommands"); inst == nil {
		t.Fatal("plugin missing")
	} else if reply, ok := inst.(*Plugin).Get("bye"); !ok || reply != "see you" {
		t.Fatal("command not added")
	}
	em.texts = nil
	if err := eng.Process(ctx, eventFor("/bye", event.GroupRoleMember)); err != nil {
		t.Fatalf("Process bye: %v", err)
	}
	if len(em.texts) != 1 || em.texts[0] != "see you" {
		t.Fatalf("bye texts = %+v", em.texts)
	}
}

// TestPluginOffRemovesRuntimeCustomCommands 覆盖 #280：
// /cmd add 注册的 matcher 必须挂在插件分组下，停用后不再回复。
func TestPluginOffRemovesRuntimeCustomCommands(t *testing.T) {
	st, err := filestore.Open(filestore.Config{Dir: filepath.Join(t.TempDir(), "s")})
	if err != nil {
		t.Fatalf("filestore: %v", err)
	}
	eng, h := newEngineHost(t, st, nil)
	em := &emitter{}
	ctx := engine.WithEmitter(context.Background(), em)
	if err := eng.Process(ctx, eventFor("/cmd add tmp hello", event.GroupRoleMember)); err != nil {
		t.Fatalf("add: %v", err)
	}
	em.texts = nil
	if err := eng.Process(ctx, eventFor("/tmp", event.GroupRoleMember)); err != nil {
		t.Fatalf("tmp: %v", err)
	}
	if len(em.texts) != 1 || em.texts[0] != "hello" {
		t.Fatalf("tmp reply = %+v", em.texts)
	}

	if err := h.DisablePlugin(context.Background(), "customcommands"); err != nil {
		t.Fatalf("disable: %v", err)
	}
	em.texts = nil
	if err := eng.Process(ctx, eventFor("/tmp", event.GroupRoleMember)); err != nil {
		t.Fatalf("tmp disabled: %v", err)
	}
	if len(em.texts) != 0 {
		t.Fatalf("disabled plugin still replied: %+v", em.texts)
	}

	if err := h.EnablePlugin(context.Background(), "customcommands"); err != nil {
		t.Fatalf("enable: %v", err)
	}
	em.texts = nil
	if err := eng.Process(ctx, eventFor("/tmp", event.GroupRoleMember)); err != nil {
		t.Fatalf("tmp enabled: %v", err)
	}
	if len(em.texts) != 1 || em.texts[0] != "hello" {
		t.Fatalf("enabled reply = %+v", em.texts)
	}
}

// TestReloadCustomCommandsDoesNotDuplicate 覆盖 #280：reload 后不能注册两份
// 同名 matcher，否则每条命令会回复两次。
func TestReloadCustomCommandsDoesNotDuplicate(t *testing.T) {
	st, err := filestore.Open(filestore.Config{Dir: filepath.Join(t.TempDir(), "s")})
	if err != nil {
		t.Fatalf("filestore: %v", err)
	}
	eng, h := newEngineHost(t, st, nil)
	em := &emitter{}
	ctx := engine.WithEmitter(context.Background(), em)
	if err := eng.Process(ctx, eventFor("/cmd add tmp hello", event.GroupRoleMember)); err != nil {
		t.Fatalf("add: %v", err)
	}
	if err := h.ReloadPlugin(context.Background(), "customcommands"); err != nil {
		t.Fatalf("reload: %v", err)
	}
	em.texts = nil
	if err := eng.Process(ctx, eventFor("/tmp", event.GroupRoleMember)); err != nil {
		t.Fatalf("tmp: %v", err)
	}
	if len(em.texts) != 1 || em.texts[0] != "hello" {
		t.Fatalf("reload duplicated reply: %+v", em.texts)
	}
}

// TestConcurrentCustomCommandSetIsRaceFree 覆盖 #280：并发 /cmd add 不能
// 读写 loaded 竞态，也不能丢命令（配合 -race 运行）。
func TestConcurrentCustomCommandSetIsRaceFree(t *testing.T) {
	st, err := filestore.Open(filestore.Config{Dir: filepath.Join(t.TempDir(), "s")})
	if err != nil {
		t.Fatalf("filestore: %v", err)
	}
	_, h := newEngineHost(t, st, nil)
	inst, _ := h.Get("customcommands")
	p := inst.(*Plugin)
	const n = 16
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if err := p.Set(context.Background(), fmt.Sprintf("c%d", i), "ok"); err != nil {
				errs <- err
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("Set: %v", err)
	}
	for i := 0; i < n; i++ {
		if _, ok := p.Get(fmt.Sprintf("c%d", i)); !ok {
			t.Fatalf("command c%d lost", i)
		}
	}
}

func TestCommandsPersist(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "s")
	st, _ := filestore.Open(filestore.Config{Dir: dir})
	_, h := newEngineHost(t, st, nil)
	inst, _ := h.Get("customcommands")
	p := inst.(*Plugin)
	if err := p.Set(context.Background(), "persist", "yes"); err != nil {
		t.Fatalf("Set: %v", err)
	}

	st2, _ := filestore.Open(filestore.Config{Dir: dir})
	reg := plugin.NewRegistry()
	_ = reg.Register(permission.New)
	_ = reg.Register(New)
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	h2, err := plugin.NewHost(plugin.HostConfig{Scope: plugin.ScopeAccount, Account: &account, Registry: reg, Engine: engine.New(), State: st2})
	if err != nil {
		t.Fatalf("NewHost2: %v", err)
	}
	if err := h2.Start(context.Background()); err != nil {
		t.Fatalf("Start2: %v", err)
	}
	defer h2.Stop(context.Background())
	inst2, _ := h2.Get("customcommands")
	if reply, ok := inst2.(*Plugin).Get("persist"); !ok || reply != "yes" {
		t.Fatalf("persisted = %q %v", reply, ok)
	}
}
