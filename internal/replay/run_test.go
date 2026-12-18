package replay

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/builtin/auditlog"
	"github.com/KomeiDiSanXian/remilia/v2/builtin/messagelog"
	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/app"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

type testCodec struct{}

func (testCodec) Decode(d transport.Delivery) (event.Event, error) {
	return event.Event{
		Kind:     event.KindGroupMessage,
		Chat:     event.Chat{ID: "chat"},
		Sender:   event.User{ID: "user"},
		Segments: []event.Segment{{Type: event.SegmentText, Text: string(d.Raw.Payload)}},
	}, nil
}

func (testCodec) Encode(e effect.Effect) (transport.RawCommand, error) {
	return transport.RawCommand{ChatID: e.Chat.ID}, nil
}

type testHistorian []transport.Delivery

func (h testHistorian) History(ctx context.Context, from, to time.Time) ([]transport.Delivery, error) {
	var out []transport.Delivery
	for _, d := range h {
		if !from.IsZero() && d.ReceivedAt.Before(from) {
			continue
		}
		if !to.IsZero() && d.ReceivedAt.After(to) {
			continue
		}
		out = append(out, d)
	}
	return out, nil
}

func testRegistry(t *testing.T) *plugin.Registry {
	t.Helper()
	reg := plugin.NewRegistry()
	err := reg.Register(func() *plugin.Descriptor {
		return &plugin.Descriptor{
			Manifest: plugin.Manifest{
				APIVersion: "v2",
				Name:       "testping",
				Version:    "1.0.0",
				Scope:      plugin.ScopeAccount,
				Source:     plugin.SourceBuiltin,
				Isolation:  plugin.IsolationInProc,
			},
			Setup: func(pctx *plugin.Context) (any, error) {
				pctx.Engine.OnCommand(event.KindGroupMessage, "ping").ID("test/ping").Handle(func(c *engine.Context) error {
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

func testOptions(t *testing.T) Options {
	t.Helper()
	cfg := &app.Config{
		Version: 1,
		HA: app.HAConfig{
			Mode:    "process",
			Profile: "standard",
			Lease:   app.LeaseConfig{Backend: "memory"},
			Spool:   app.SpoolConfig{Backend: "wal"},
			Outbox:  app.OutboxConfig{Backend: "file"},
		},
		State: app.StateConfig{Backend: "memory"},
		Accounts: []app.AccountConfig{{
			Tenant:   "default",
			Platform: "terminal",
			Account:  "local",
		}},
	}
	return Options{
		Config:  cfg,
		Account: cfg.Accounts[0],
		Deps:    app.Deps{Registry: testRegistry(t), Logger: slog.Default()},
		Codec:   testCodec{},
	}
}

// #231：同一份录制事件回放两次，ID/去重键/消息摘要必须完全一致。
func TestRunDeterministicReport(t *testing.T) {
	at := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	opts := testOptions(t)
	opts.From = at
	opts.To = at.Add(time.Hour)
	opts.Now = func() time.Time { return at.Add(2 * time.Hour) }
	opts.Historian = testHistorian{
		{Receipt: "r-1", Seq: 1, Raw: transport.RawEvent{Payload: []byte("/ping")}, ReceivedAt: at},
		{Receipt: "r-2", Seq: 2, Raw: transport.RawEvent{Payload: []byte("hello")}, ReceivedAt: at.Add(time.Minute)},
	}

	first, err := Run(context.Background(), opts)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	second, err := Run(context.Background(), opts)
	if err != nil {
		t.Fatalf("Run again: %v", err)
	}
	if first.Summary.Events != 2 || first.Summary.Matched != 1 || first.Summary.Handled != 2 || first.Summary.Effects != 1 {
		t.Fatalf("summary = %+v", first.Summary)
	}
	if len(first.Events) != 2 {
		t.Fatalf("events = %d", len(first.Events))
	}
	matched := first.Events[0]
	if len(matched.Handlers) != 1 || matched.Handlers[0] != "test/ping" {
		t.Fatalf("handlers = %v", matched.Handlers)
	}
	if len(matched.Effects) != 1 || matched.Effects[0].Action != "send" {
		t.Fatalf("effects = %+v", matched.Effects)
	}
	if first.Events[1].Error != "" || len(first.Events[1].Handlers) != 0 || len(first.Events[1].Effects) != 0 {
		t.Fatalf("unmatched event = %+v", first.Events[1])
	}
	for i := range first.Events {
		a, b := first.Events[i], second.Events[i]
		if a.EventID != b.EventID || a.DedupKey != b.DedupKey || a.Seq != b.Seq {
			t.Fatalf("event %d not deterministic: %+v != %+v", i, a, b)
		}
		if len(a.Effects) != len(b.Effects) {
			t.Fatalf("event %d effects differ: %d != %d", i, len(a.Effects), len(b.Effects))
		}
		for j := range a.Effects {
			if a.Effects[j] != b.Effects[j] {
				t.Fatalf("event %d effect %d not deterministic: %+v != %+v", i, j, a.Effects[j], b.Effects[j])
			}
		}
	}
	if got := first.Events[0].EventID; got != "r-1" {
		t.Fatalf("event id = %q, want stable receipt fallback", got)
	}
}

func TestRunLimit(t *testing.T) {
	at := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	opts := testOptions(t)
	opts.Limit = 1
	opts.Historian = testHistorian{
		{Receipt: "r-1", Seq: 1, Raw: transport.RawEvent{Payload: []byte("/ping")}, ReceivedAt: at},
		{Receipt: "r-2", Seq: 2, Raw: transport.RawEvent{Payload: []byte("/ping")}, ReceivedAt: at.Add(time.Minute)},
	}
	report, err := Run(context.Background(), opts)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if report.Summary.Events != 1 || report.Events[0].Receipt != "r-1" {
		t.Fatalf("limit report = %+v", report.Events)
	}
}

func TestRunDecodeErrorIsReported(t *testing.T) {
	opts := testOptions(t)
	opts.Codec = errorCodec{}
	opts.Historian = testHistorian{{Receipt: "r-1", Seq: 1, Raw: transport.RawEvent{Payload: []byte("x")}}}
	report, err := Run(context.Background(), opts)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if report.Summary.Errors != 1 || report.Events[0].Error == "" {
		t.Fatalf("decode error not reported: %+v", report.Events[0])
	}
}

type errorCodec struct{}

func (errorCodec) Decode(transport.Delivery) (event.Event, error) {
	return event.Event{}, fmt.Errorf("bad payload")
}

func (errorCodec) Encode(effect.Effect) (transport.RawCommand, error) {
	return transport.RawCommand{}, nil
}

// snapshotTree 记录目录下所有相对路径、类型与内容，用于证明回放前后完全一致。
func snapshotTree(t *testing.T, root string) map[string]string {
	t.Helper()
	out := make(map[string]string)
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == root {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		if entry.IsDir() {
			out[rel+"/"] = "<dir>"
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		out[rel] = string(data)
		return nil
	})
	if err != nil {
		t.Fatalf("snapshot %s: %v", root, err)
	}
	return out
}

// #345：回放使用真实 messagelog/auditlog 插件与生产风格数据目录时，不得在
// Prepare 阶段执行保留清理，也不得把回放事件追加为新的墙钟记录或改动旧文件。
func TestReplayDoesNotWriteOrPrunePluginData(t *testing.T) {
	base := filepath.Join(t.TempDir(), "data", "default", "terminal", "local")
	msgDir := filepath.Join(base, "messages")
	auditDir := base
	if err := os.MkdirAll(msgDir, 0o700); err != nil {
		t.Fatalf("MkdirAll msg: %v", err)
	}
	if err := os.MkdirAll(auditDir, 0o700); err != nil {
		t.Fatalf("MkdirAll audit: %v", err)
	}
	oldMsgPath := filepath.Join(msgDir, "2000-01-01.jsonl")
	oldMsg := []byte("{}\n")
	if err := os.WriteFile(oldMsgPath, oldMsg, 0o600); err != nil {
		t.Fatalf("write old messagelog: %v", err)
	}
	oldAuditPath := filepath.Join(auditDir, "audit.jsonl")
	oldAudit := []byte(`{"time":"2000-01-01T00:00:00Z","user_id":"old","chat_id":"old","action":"command","content":"/old"}` + "\n")
	if err := os.WriteFile(oldAuditPath, oldAudit, 0o600); err != nil {
		t.Fatalf("write old auditlog: %v", err)
	}
	before := snapshotTree(t, base)

	opts := testOptions(t)
	reg := plugin.NewRegistry()
	for _, factory := range []plugin.Factory{messagelog.New, auditlog.New} {
		if err := reg.Register(factory); err != nil {
			t.Fatalf("Register: %v", err)
		}
	}
	opts.Deps = app.Deps{Registry: reg, Logger: slog.Default()}
	opts.Config.Plugins = map[string]map[string]any{
		"messagelog": {"dir": msgDir},
		"auditlog":   {"dir": auditDir, "backend": "jsonl"},
	}
	at := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	opts.From = at
	opts.To = at.Add(time.Hour)
	opts.Now = func() time.Time { return at.Add(2 * time.Hour) }
	opts.Historian = testHistorian{
		{Receipt: "r-1", Seq: 1, Raw: transport.RawEvent{Payload: []byte("/ping")}, ReceivedAt: at},
		{Receipt: "r-2", Seq: 2, Raw: transport.RawEvent{Payload: []byte("hello")}, ReceivedAt: at.Add(time.Minute)},
	}

	report, err := Run(context.Background(), opts)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	// 插件必须真的在离线 Host 中注册并处理事件，否则“无写入”可能只是插件被跳过。
	handlers := report.Events[0].Handlers
	if !slices.Contains(handlers, "messagelog/group_message") || !slices.Contains(handlers, "auditlog/group_message") {
		t.Fatalf("plugin handlers missing: %v", handlers)
	}
	after := snapshotTree(t, base)
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("replay mutated plugin data:\nbefore=%v\nafter=%v", before, after)
	}
	if got, err := os.ReadFile(oldMsgPath); err != nil || string(got) != string(oldMsg) {
		t.Fatalf("old messagelog archive changed: data=%q err=%v", got, err)
	}
	if got, err := os.ReadFile(oldAuditPath); err != nil || string(got) != string(oldAudit) {
		t.Fatalf("old auditlog archive changed: data=%q err=%v", got, err)
	}
}

var _ spool.Historian = testHistorian(nil)
