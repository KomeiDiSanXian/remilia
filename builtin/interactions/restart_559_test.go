package interactions

// 回归/增强 #559：真实 Host + builtin/interactions + FSM 重启/重载后，
// 持久化 AwaitChoice token 由新 Router 通过描述符重建并推进会话一次。

import (
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/clock"
	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/fsm"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/interaction"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/state/filestore"
	"github.com/KomeiDiSanXian/remilia/v2/state/sqlitestore"
)

type hostRestartEmitter559 struct {
	mu      sync.Mutex
	effects []effect.Effect
}

func (e *hostRestartEmitter559) Emit(_ context.Context, eff effect.Effect) error {
	e.mu.Lock()
	e.effects = append(e.effects, eff)
	e.mu.Unlock()
	return nil
}

func (e *hostRestartEmitter559) snapshot() []effect.Effect {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]effect.Effect(nil), e.effects...)
}

func (e *hostRestartEmitter559) lastText() string {
	effects := e.snapshot()
	for _, effect := range slices.Backward(effects) {
		for _, seg := range effect.Message.Segments {
			if seg.Text != "" {
				return seg.Text
			}
		}
	}
	return ""
}

func testAccount559() identity.AccountRef {
	return identity.AccountRef{Tenant: "t", Platform: "test", Account: "a"}
}

func newHostForRestart559(
	t *testing.T,
	st state.Store,
	nowFn func() time.Time,
) (*engine.Engine, *plugin.Host, *fsm.Manager, *hostRestartEmitter559) {
	t.Helper()
	reg := plugin.NewRegistry()
	if err := reg.Register(New); err != nil {
		t.Fatalf("register interactions: %v", err)
	}
	if err := reg.Register(func() *plugin.Descriptor {
		return &plugin.Descriptor{
			Manifest: plugin.Manifest{
				APIVersion: "v2", Name: "zasker", Version: "1.0.0",
				Scope: plugin.ScopeAccount, Source: plugin.SourceBuiltin, Isolation: plugin.IsolationInProc,
				OptionalDeps: []string{"interactions"},
			},
			Setup: func(pctx *plugin.Context) (any, error) {
				router, ok := pctx.Services[plugin.ServiceInteractions].(*interaction.Router)
				if !ok || router == nil {
					return nil, errors.New("asker: interactions router missing")
				}
				mgr := pctx.FSM
				if mgr == nil {
					return nil, errors.New("asker: fsm manager missing")
				}
				pctx.Engine.OnCommand(event.KindGroupMessage, "ask").
					ID("zasker/ask").
					Handle(func(c *engine.Context) error {
						_, err := router.AwaitChoice(c, mgr, "confirm", interaction.AwaitChoiceOptions{
							Prompt: "请选择",
							Options: []interaction.Choice{
								{Value: "a", Label: "A"},
								{Value: "b", Label: "B"},
							},
							TTL:     time.Hour,
							Buttons: true,
						})
						return err
					})
				return "zasker", nil
			},
		}
	}); err != nil {
		t.Fatalf("register asker: %v", err)
	}
	eng := engine.New()
	mgr := fsm.New(st).SetClock(nowFn)
	if err := mgr.Register(fsm.Definition{
		Name: "confirm", Initial: "idle", TTL: 2 * time.Hour,
		Handler: func(*engine.Context, *fsm.Session) error { return nil },
	}); err != nil {
		t.Fatalf("fsm Register: %v", err)
	}
	em := &hostRestartEmitter559{}
	account := testAccount559()
	host, err := plugin.NewHost(plugin.HostConfig{
		Scope:      plugin.ScopeAccount,
		Account:    &account,
		Registry:   reg,
		Engine:     eng,
		State:      st,
		FSM:        mgr,
		Emitter:    em,
		Logger:     slog.New(slog.DiscardHandler),
		Primitives: clock.Source{Clock: clock.Func(nowFn)},
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := host.Start(context.Background()); err != nil {
		t.Fatalf("Host.Start: %v", err)
	}
	return eng, host, mgr, em
}

func askToken559(t *testing.T, eng *engine.Engine, em *hostRestartEmitter559) string {
	t.Helper()
	ev := newMessage("ask")
	if err := eng.Process(engine.WithEmitter(context.Background(), em), ev); err != nil {
		t.Fatalf("Process ask: %v", err)
	}
	effects := em.snapshot()
	for _, effect := range slices.Backward(effects) {
		for _, button := range effect.Message.Buttons {
			if button.Label == "B" {
				return button.ID
			}
		}
	}
	t.Fatalf("ask did not emit choice button B: %+v", effects)
	return ""
}

func clickChoice559(t *testing.T, eng *engine.Engine, em *hostRestartEmitter559, token, dedup string) {
	t.Helper()
	now := time.Date(2099, 1, 1, 12, 0, 0, 0, time.UTC)
	ev := event.Event{
		Schema: event.SchemaVersion, ID: "e-" + dedup, DedupKey: dedup, NativeID: "i-" + dedup,
		Tenant: "t", Platform: "test", Account: "a", Kind: event.KindInteraction,
		OccurredAt: now, ReceivedAt: now,
		Chat: event.Chat{ID: "c1", IsGroup: true}, Sender: event.User{ID: "u1"},
		Segments: []event.Segment{{Type: event.SegmentText, Text: token}},
	}
	if err := eng.Process(engine.WithEmitter(context.Background(), em), ev); err != nil {
		t.Fatalf("Process click: %v", err)
	}
}

func sessionState559(t *testing.T, mgr *fsm.Manager, em *hostRestartEmitter559) (string, bool) {
	t.Helper()
	c := engine.NewContext(context.Background(), newMessage("session"), em)
	sess, err := mgr.Get(context.Background(), c, "confirm")
	if err != nil {
		t.Fatalf("fsm Get: %v", err)
	}
	_, pending := interaction.PendingChoices(sess)
	return sess.State, pending
}

func TestAwaitChoiceResumableHostRestartAndInteractionsReload559(t *testing.T) {
	t.Run("host restart memory/file/sqlite", func(t *testing.T) {
		backends := []struct {
			name string
			open func(t *testing.T) (state.Store, func() state.Store)
		}{
			{
				name: "memory",
				open: func(t *testing.T) (state.Store, func() state.Store) {
					st := state.NewMemory()
					return st, func() state.Store { return st }
				},
			},
			{
				name: "file",
				open: func(t *testing.T) (state.Store, func() state.Store) {
					dir := t.TempDir()
					st, err := filestore.Open(filestore.Config{Dir: dir})
					if err != nil {
						t.Fatalf("filestore.Open: %v", err)
					}
					return st, func() state.Store {
						st2, err := filestore.Open(filestore.Config{Dir: dir})
						if err != nil {
							t.Fatalf("filestore.Open reopen: %v", err)
						}
						return st2
					}
				},
			},
			{
				name: "sqlite",
				open: func(t *testing.T) (state.Store, func() state.Store) {
					path := filepath.Join(t.TempDir(), "host-559.db")
					st, err := sqlitestore.Open(sqlitestore.Config{Path: path})
					if err != nil {
						t.Fatalf("sqlitestore.Open: %v", err)
					}
					return st, func() state.Store {
						if err := st.Close(); err != nil {
							t.Fatalf("sqlitestore.Close: %v", err)
						}
						st2, err := sqlitestore.Open(sqlitestore.Config{Path: path})
						if err != nil {
							t.Fatalf("sqlitestore.Open reopen: %v", err)
						}
						t.Cleanup(func() { _ = st2.Close() })
						return st2
					}
				},
			},
		}
		for _, backend := range backends {
			t.Run(backend.name, func(t *testing.T) {
				base := time.Date(2099, 1, 1, 12, 0, 0, 0, time.UTC)
				nowFn := func() time.Time { return base }
				store1, reopen := backend.open(t)
				eng1, host1, mgr1, em1 := newHostForRestart559(t, store1, nowFn)
				token := askToken559(t, eng1, em1)
				stateBefore, pending := sessionState559(t, mgr1, em1)
				if stateBefore != "idle" || !pending {
					t.Fatalf("before restart state=%q pending=%v", stateBefore, pending)
				}
				// 优雅 Stop 不得取消/删除持久化选择记录。
				if err := host1.Stop(context.Background()); err != nil {
					t.Fatalf("Host.Stop: %v", err)
				}
				store2 := reopen()
				eng2, host2, mgr2, em2 := newHostForRestart559(t, store2, nowFn)
				t.Cleanup(func() { _ = host2.Stop(context.Background()) })
				clickChoice559(t, eng2, em2, token, "restart-click")
				stateAfter, pendingAfter := sessionState559(t, mgr2, em2)
				if stateAfter != "b" || pendingAfter {
					t.Fatalf("after restart state=%q pending=%v, want b/false", stateAfter, pendingAfter)
				}
				if reply := em2.lastText(); !strings.Contains(reply, "已选择：B") {
					t.Fatalf("after restart reply = %q", reply)
				}
				// 同一 token 再点击：单次消费拒绝、不产生新回复/状态改变。
				replyCount := len(em2.snapshot())
				clickChoice559(t, eng2, em2, token, "restart-replay")
				if len(em2.snapshot()) != replyCount {
					t.Fatalf("replay after restart produced effects: %d -> %d", replyCount, len(em2.snapshot()))
				}
				stateAfter, _ = sessionState559(t, mgr2, em2)
				if stateAfter != "b" {
					t.Fatalf("replay changed state to %q", stateAfter)
				}
			})
		}
	})

	t.Run("interactions plugin reload rehydrates persisted pending choice", func(t *testing.T) {
		base := time.Date(2099, 1, 1, 12, 0, 0, 0, time.UTC)
		nowFn := func() time.Time { return base }
		store := state.NewMemory()
		eng, host, mgr, em := newHostForRestart559(t, store, nowFn)
		t.Cleanup(func() { _ = host.Stop(context.Background()) })
		token := askToken559(t, eng, em)
		if err := host.ReloadPlugin(context.Background(), "interactions"); err != nil {
			t.Fatalf("ReloadPlugin interactions: %v", err)
		}
		if eng.InteractionService() == nil {
			t.Fatal("interaction service missing after reload")
		}
		em2 := &hostRestartEmitter559{}
		clickChoice559(t, eng, em2, token, "reload-click")
		state, pending := sessionState559(t, mgr, em2)
		if state != "b" || pending {
			t.Fatalf("after interactions reload state=%q pending=%v, want b/false", state, pending)
		}
		if reply := em2.lastText(); !strings.Contains(reply, "已选择：B") {
			t.Fatalf("after reload reply = %q", reply)
		}
	})
}
