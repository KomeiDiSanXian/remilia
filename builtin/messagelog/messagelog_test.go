package messagelog

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/builtin/permission"
	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/scheduler"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

type emitter struct{ texts []string }

func (e *emitter) Emit(_ context.Context, eff effect.Effect) error {
	for _, seg := range eff.Message.Segments {
		e.texts = append(e.texts, seg.Text)
	}
	return nil
}

func ev(text string, role event.GroupRole) event.Event {
	return event.Event{
		ID: "e", DedupKey: "d", Kind: event.KindGroupMessage, Seq: 1,
		Tenant: "t", Platform: "p", Account: "a",
		Chat: event.Chat{ID: "g", IsGroup: true}, Sender: event.User{ID: "u", GroupRole: role},
		Segments: []event.Segment{{Type: event.SegmentText, Text: text}},
	}
}

func TestMessageLogWritesAndTails(t *testing.T) {
	dir := t.TempDir()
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
		Scope: plugin.ScopeAccount, Account: &account, Registry: reg, Engine: eng, State: state.NewMemory(),
		Config: map[string]map[string]any{"messagelog": {"dir": dir}, "permission": {"admins": []any{"u"}}},
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer h.Stop(context.Background())

	em := &emitter{}
	ctx := engine.WithEmitter(context.Background(), em)
	if err := eng.Process(ctx, ev("hello", event.GroupRoleMember)); err != nil {
		t.Fatalf("Process: %v", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) == 0 {
		t.Fatalf("dir = %v %v", entries, err)
	}
	// 本地时间与 UTC 跨日时日志可能落在两个日期文件，遍历分片查找内容。
	found := false
	for _, entry := range entries {
		raw, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			t.Fatalf("read %s: %v", entry.Name(), err)
		}
		if strings.Contains(string(raw), `"text":"hello"`) {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("log does not contain hello: %v", entries)
	}
	em.texts = nil
	if err := eng.Process(ctx, ev("/msglog tail 5", event.GroupRoleMember)); err != nil {
		t.Fatalf("Process tail: %v", err)
	}
	if len(em.texts) == 0 || !strings.Contains(em.texts[0], "hello") {
		t.Fatalf("tail = %+v", em.texts)
	}
}

// TestMsglogTailHonorsCount 覆盖 #285：/msglog tail N 必须使用 N，而不是固定 20。
func TestMsglogTailHonorsCount(t *testing.T) {
	dir := t.TempDir()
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
		Scope: plugin.ScopeAccount, Account: &account, Registry: reg, Engine: eng, State: state.NewMemory(),
		Config: map[string]map[string]any{"messagelog": {"dir": dir}, "permission": {"admins": []any{"u"}}},
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer h.Stop(context.Background())

	em := &emitter{}
	ctx := engine.WithEmitter(context.Background(), em)
	for i := 0; i < 25; i++ {
		if err := eng.Process(ctx, ev(fmt.Sprintf("m%d", i), event.GroupRoleMember)); err != nil {
			t.Fatalf("Process m%d: %v", i, err)
		}
	}
	em.texts = nil
	if err := eng.Process(ctx, ev("/msglog tail 2", event.GroupRoleMember)); err != nil {
		t.Fatalf("Process tail: %v", err)
	}
	if len(em.texts) == 0 {
		t.Fatal("tail produced no reply")
	}
	lines := strings.Split(strings.TrimSpace(em.texts[0]), "\n")
	if len(lines) != 2 {
		t.Fatalf("tail 2 returned %d lines: %q", len(lines), em.texts[0])
	}
}

// TestMessageLogRetentionRunsPeriodically 覆盖 #285：retention 必须由周期任务执行，
// 不能只在 setup 时清理一次。
func TestMessageLogRetentionRunsPeriodically(t *testing.T) {
	dir := t.TempDir()
	oldPath := filepath.Join(dir, time.Now().AddDate(0, 0, -10).Format("2006-01-02")+".jsonl")
	keepPath := filepath.Join(dir, time.Now().Format("2006-01-02")+".jsonl")
	for _, path := range []string{oldPath, keepPath} {
		if err := os.WriteFile(path, []byte("{}\n"), 0o600); err != nil {
			t.Fatalf("WriteFile %s: %v", path, err)
		}
	}

	p := &Plugin{dir: dir, retention: 7}
	sched := scheduler.New()
	if err := p.scheduleCleanup(sched, 20*time.Millisecond); err != nil {
		t.Fatalf("scheduleCleanup: %v", err)
	}
	if err := sched.Start(); err != nil {
		t.Fatalf("scheduler Start: %v", err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = sched.Stop(ctx)
	}()

	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, err := os.Stat(oldPath); os.IsNotExist(err) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("periodic retention did not remove the expired archive")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := os.Stat(keepPath); err != nil {
		t.Fatalf("retention removed the current archive: %v", err)
	}
}
