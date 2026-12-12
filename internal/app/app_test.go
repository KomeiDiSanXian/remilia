package app

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

type captureEmitter struct {
	effects []effect.Effect
}

func (c *captureEmitter) Emit(_ context.Context, e effect.Effect) error {
	c.effects = append(c.effects, e)
	return nil
}

type noopOutbox struct {
	closed bool
}

func (o *noopOutbox) Enqueue(context.Context, effect.Effect) error { return nil }
func (o *noopOutbox) Close(context.Context) error                  { o.closed = true; return nil }

func testRegistry(t *testing.T) *plugin.Registry {
	t.Helper()
	reg := plugin.NewRegistry()
	err := reg.Register(func() *plugin.Descriptor {
		return &plugin.Descriptor{
			Manifest: plugin.Manifest{
				APIVersion: "v2",
				Name:       "apptest",
				Version:    "1.0.0",
				Scope:      plugin.ScopeAccount,
				Source:     plugin.SourceBuiltin,
				Isolation:  plugin.IsolationInProc,
			},
			Setup: func(pctx *plugin.Context) (any, error) {
				// #180：账号 Host 必须注入专属事件总线；nil 会让依赖 Bus 的
				// 内置插件在 Setup 阶段失败。
				if pctx.Bus == nil {
					return nil, errors.New("apptest: Context.Bus is nil")
				}
				pctx.Engine.OnCommand(event.KindGroupMessage, "ping").ID("apptest/ping").Handle(func(c *engine.Context) error {
					return c.Reply(event.Segment{Type: event.SegmentText, Text: "pong"})
				})
				return nil, nil
			},
		}
	})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	return reg
}

func baseConfig(dir string) (*Config, AccountConfig) {
	cfg := &Config{
		Version: 1,
		HA: HAConfig{
			Mode:    "process",
			Profile: "standard",
			Lease:   LeaseConfig{Backend: "memory"},
			Spool:   SpoolConfig{Backend: "wal", HistoryRetention: "48h"},
			Outbox:  OutboxConfig{Backend: "file"},
		},
		State: StateConfig{Backend: "memory"},
	}
	ac := AccountConfig{
		Tenant:      "default",
		Platform:    "terminal",
		Account:     "local",
		SpoolDir:    filepath.Join(dir, "spool"),
		OutboxDir:   filepath.Join(dir, "outbox"),
		StateDir:    filepath.Join(dir, "state"),
		ReplyPolicy: "fail",
	}
	return cfg, ac
}

func TestLoadConfigHistoryRetention(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	body := `
version: 1
ha:
  spool: {backend: wal, history_retention: 48h}
accounts:
  - account: "10001"
    onebot: {listen: "127.0.0.1:8080"}
`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.HA.Spool.HistoryRetention != "48h" {
		t.Fatalf("history_retention = %q", cfg.HA.Spool.HistoryRetention)
	}
	if got := Duration(cfg.HA.Spool.HistoryRetention); got != 48*time.Hour {
		t.Fatalf("Duration = %v", got)
	}
	bad := filepath.Join(t.TempDir(), "bad.yaml")
	body = `
version: 1
ha:
  spool: {backend: wal, history_retention: nope}
accounts:
  - account: "10001"
    onebot: {listen: "127.0.0.1:8080"}
`
	if err := os.WriteFile(bad, []byte(body), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if _, err := LoadConfig(bad); err == nil {
		t.Fatal("invalid history_retention should fail")
	}
}

func TestBuildCodecAndOfflineAccount(t *testing.T) {
	cfg, ac := baseConfig(t.TempDir())
	codec, err := BuildCodec(ac)
	if err != nil {
		t.Fatalf("BuildCodec: %v", err)
	}
	ev, err := codec.Decode(transport.Delivery{
		Receipt: "r-1",
		Raw:     transport.RawEvent{Payload: []byte(`{"text":"/ping"}`)},
	})
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if ev.Chat.ID != "terminal" {
		t.Fatalf("chat = %+v", ev.Chat)
	}

	emitter := &captureEmitter{}
	acct, err := BuildOffline(context.Background(), cfg, ac, Deps{
		Registry: testRegistry(t),
		Logger:   slog.Default(),
	}, OfflineOptions{Emitter: emitter, Codec: codec})
	if err != nil {
		t.Fatalf("BuildOffline: %v", err)
	}
	defer func() { _ = acct.Close(context.Background()) }()

	ev.Kind = event.KindGroupMessage
	ev.DedupKey = "r-1"
	ev.ID = "r-1"
	ev.Segments = []event.Segment{{Type: event.SegmentText, Text: "/ping"}}
	ctx := engine.WithEmitter(context.Background(), emitter)
	if err := acct.Engine.Process(ctx, ev); err != nil {
		t.Fatalf("Process: %v", err)
	}
	if len(emitter.effects) != 1 || emitter.effects[0].DedupKey == "" {
		t.Fatalf("effects = %+v", emitter.effects)
	}
	if acct.Codec == nil {
		t.Fatal("offline account has no codec")
	}
	// #180：账号 Host 必须持有自己的事件总线，且不同账号不共享。
	if acct.Host.Bus() == nil {
		t.Fatal("offline account host has no event bus")
	}
	second, err := BuildOffline(context.Background(), cfg, ac, Deps{
		Registry: testRegistry(t),
		Logger:   slog.Default(),
	}, OfflineOptions{Emitter: &captureEmitter{}, Codec: codec})
	if err != nil {
		t.Fatalf("BuildOffline second: %v", err)
	}
	defer func() { _ = second.Close(context.Background()) }()
	if second.Host.Bus() == acct.Host.Bus() {
		t.Fatal("offline account hosts share one event bus")
	}
}

func TestBuildRuntimeOptionsDoNotTouchOutbox(t *testing.T) {
	dir := t.TempDir()
	cfg, ac := baseConfig(dir)
	outbox := &noopOutbox{}
	st := state.NewMemory()
	rt, err := BuildRuntimeWithOptions(context.Background(), cfg, ac, Deps{
		Registry: testRegistry(t),
		Logger:   slog.Default(),
	}, RuntimeOptions{Outbox: outbox, State: st})
	if err != nil {
		t.Fatalf("BuildRuntimeWithOptions: %v", err)
	}
	if rt.Account() != (identity.AccountRef{Tenant: "default", Platform: "terminal", Account: "local"}) {
		t.Fatalf("account = %+v", rt.Account())
	}
	if err := rt.Stop(context.Background()); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if outbox.closed {
		t.Fatal("runtime closed an overridden outbox")
	}
	if _, err := os.Stat(ac.OutboxDir); !os.IsNotExist(err) {
		t.Fatalf("overridden outbox still created %s: %v", ac.OutboxDir, err)
	}
	if _, err := os.Stat(ac.SpoolDir); err != nil {
		t.Fatalf("spool dir should exist: %v", err)
	}
	if _, err := os.Stat(filepath.Join(ac.SpoolDir, "history")); err != nil {
		t.Fatalf("wal history dir should exist: %v", err)
	}
}
