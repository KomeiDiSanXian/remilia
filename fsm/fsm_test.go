package fsm

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/state/filestore"
)

type emitter struct{ texts []string }

func (e *emitter) Emit(_ context.Context, eff effect.Effect) error {
	for _, seg := range eff.Message.Segments {
		e.texts = append(e.texts, seg.Text)
	}
	return nil
}

func ev(text string) event.Event {
	return event.Event{
		ID: "e", DedupKey: "d", Kind: event.KindGroupMessage, Seq: 1,
		Tenant: "t", Platform: "p", Account: "a",
		Chat: event.Chat{ID: "g1", IsGroup: true}, Sender: event.User{ID: "u1"},
		Segments: []event.Segment{{Type: event.SegmentText, Text: text}},
	}
}

func setup(t *testing.T, store state.Store) (*Manager, *engine.Engine, *emitter) {
	t.Helper()
	m := New(store)
	var sessions int
	if err := m.Register(Definition{
		Name: "echo", Initial: "waiting", TTL: time.Minute,
		Handler: func(c *engine.Context, s *Session) error {
			sessions++
			s.Set("last", event.Content(c.Event()))
			if sessions >= 2 {
				if err := m.End(c.Context(), s); err != nil {
					return err
				}
				return c.Reply(event.Segment{Type: event.SegmentText, Text: "done"})
			}
			return c.Reply(event.Segment{Type: event.SegmentText, Text: "got:" + event.Content(c.Event())})
		},
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	eng := engine.New()
	if err := m.Attach(eng); err != nil {
		t.Fatalf("Attach: %v", err)
	}
	// /start 命令创建会话。
	eng.OnCommand(event.KindGroupMessage, "start").
		ID("start").
		Handle(func(c *engine.Context) error {
			if _, err := m.Begin(c.Context(), c, "echo"); err != nil {
				return err
			}
			return c.Reply(event.Segment{Type: event.SegmentText, Text: "started"})
		})
	return m, eng, &emitter{}
}

func TestFSMRoutesInputAndExit(t *testing.T) {
	m, eng, em := setup(t, state.NewMemory())
	ctx := engine.WithEmitter(context.Background(), em)
	if err := eng.Process(ctx, ev("/start")); err != nil {
		t.Fatalf("start: %v", err)
	}
	if err := eng.Process(ctx, ev("hello")); err != nil {
		t.Fatalf("input: %v", err)
	}
	if err := eng.Process(ctx, ev("world")); err != nil {
		t.Fatalf("input2: %v", err)
	}
	if _, err := m.Get(context.Background(), engine.NewContext(context.Background(), ev("x"), nil), "echo"); err == nil {
		t.Fatal("session should have ended")
	}
	joined := strings.Join(em.texts, "|")
	if !strings.Contains(joined, "started") || !strings.Contains(joined, "got:hello") || !strings.Contains(joined, "done") {
		t.Fatalf("texts = %s", joined)
	}
}

// 修复 #364：步骤 Handler 调用 Begin 重启会话后，route 不能再用旧句柄 save
// 返回 stale-generation 错误，也不能覆盖新代数的会话。
func TestFSMRouteAfterBeginInHandler(t *testing.T) {
	withSessionStores(t, func(t *testing.T, st state.Store) {
		ctx := context.Background()
		m := New(st)
		restarts := 0
		if err := m.Register(Definition{
			Name: "flow", Initial: "step1", TTL: time.Minute,
			Handler: func(c *engine.Context, s *Session) error {
				s.Set("stale", "must-not-persist")
				restarts++
				_, err := m.Begin(c.Context(), c, "flow")
				return err
			},
		}); err != nil {
			t.Fatalf("Register: %v", err)
		}
		eng := engine.New()
		if err := m.Attach(eng); err != nil {
			t.Fatalf("Attach: %v", err)
		}
		first, err := m.Begin(ctx, engine.NewContext(ctx, ev("init"), nil), "flow")
		if err != nil {
			t.Fatalf("Begin: %v", err)
		}
		if err := eng.Process(ctx, ev("restart")); err != nil {
			t.Fatalf("Process after handler restart: %v", err)
		}
		if restarts != 1 {
			t.Fatalf("handler calls = %d, want 1", restarts)
		}
		got, err := m.Get(ctx, engine.NewContext(ctx, ev("read"), nil), "flow")
		if err != nil {
			t.Fatalf("Get after restart: %v", err)
		}
		if got.Generation != first.Generation+1 {
			t.Fatalf("generation = %d, want %d", got.Generation, first.Generation+1)
		}
		if got.State != "step1" {
			t.Fatalf("state = %q, want initial step1", got.State)
		}
		if _, ok := got.Get("stale"); ok {
			t.Fatalf("old handle overwrote restarted session: %#v", got.Data)
		}
	})
}

func TestFSMCancelCommand(t *testing.T) {
	m, eng, em := setup(t, state.NewMemory())
	ctx := engine.WithEmitter(context.Background(), em)
	if err := eng.Process(ctx, ev("/start")); err != nil {
		t.Fatalf("start: %v", err)
	}
	if err := eng.Process(ctx, ev("/cancel")); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if err := eng.Process(ctx, ev("ignored")); err != nil {
		t.Fatalf("post-cancel: %v", err)
	}
	if len(em.texts) != 2 || !strings.Contains(em.texts[1], "已退出") {
		t.Fatalf("texts = %+v", em.texts)
	}
	if sessions, _ := m.Sessions(context.Background(), "echo"); len(sessions) != 0 {
		t.Fatalf("sessions = %+v", sessions)
	}
}

func TestFSMPersistsAcrossManager(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	st, err := filestore.Open(filestore.Config{Dir: dir})
	if err != nil {
		t.Fatalf("filestore: %v", err)
	}
	_, eng1, em1 := setup(t, st)
	ctx := engine.WithEmitter(context.Background(), em1)
	if err := eng1.Process(ctx, ev("/start")); err != nil {
		t.Fatalf("start: %v", err)
	}
	if err := eng1.Process(ctx, ev("first")); err != nil {
		t.Fatalf("input: %v", err)
	}

	st2, err := filestore.Open(filestore.Config{Dir: dir})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	m2 := New(st2)
	if err := m2.Register(Definition{
		Name: "echo", Initial: "waiting", TTL: time.Minute,
		Handler: func(*engine.Context, *Session) error { return nil },
	}); err != nil {
		t.Fatalf("Register2: %v", err)
	}
	s, err := m2.Get(context.Background(), engine.NewContext(context.Background(), ev("x"), nil), "echo")
	if err != nil {
		t.Fatalf("Get persisted: %v", err)
	}
	if v, _ := s.Get("last"); v != "first" {
		t.Fatalf("data = %+v", s.Data)
	}
}

func TestFSMRejectsDuplicateMachine(t *testing.T) {
	m := New(state.NewMemory())
	def := Definition{Name: "x", Handler: func(*engine.Context, *Session) error { return nil }}
	if err := m.Register(def); err != nil {
		t.Fatalf("Register: %v", err)
	}
	if err := m.Register(def); err == nil {
		t.Fatal("duplicate machine should fail")
	}
	if err := m.Register(Definition{Name: "y"}); err == nil {
		t.Fatal("missing handler should fail")
	}
}

func TestSessionCacheCloneIsolation(t *testing.T) {
	ctx := context.Background()
	m := New(state.NewMemory())
	if err := m.Register(Definition{
		Name:    "cache",
		Initial: "start",
		Handler: func(*engine.Context, *Session) error { return nil },
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	ev := event.Event{
		Kind:   event.KindGroupMessage,
		Chat:   event.Chat{ID: "chat"},
		Sender: event.User{ID: "user"},
	}
	c := engine.NewContext(ctx, ev, nil)
	started, err := m.Begin(ctx, c, "cache")
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	loaded, err := m.Get(ctx, c, "cache")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	loaded.Set("dirty", true)
	again, err := m.Get(ctx, c, "cache")
	if err != nil {
		t.Fatalf("Get again: %v", err)
	}
	if _, ok := again.Get("dirty"); ok {
		t.Fatal("unsaved mutation leaked through session cache")
	}
	started.Set("saved", true)
	if err := m.Save(ctx, started); err != nil {
		t.Fatalf("Save: %v", err)
	}
	afterSave, err := m.Get(ctx, c, "cache")
	if err != nil {
		t.Fatalf("Get after save: %v", err)
	}
	if _, ok := afterSave.Get("saved"); !ok {
		t.Fatal("saved value missing from cache")
	}
}
