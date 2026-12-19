package wasm

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

func TestProactiveEffectsIdentityAndEnginePath(t *testing.T) {
	response := `{"schema":1,"effects":[{"action":"send","proactive":true,"chat":{"id":"other","is_group":true},` +
		`"message":{"segments":[{"type":"text","text":"cross"}]}}]}`
	ev := testEvent()
	path := writeFixture(t, fixtureOptions{response: response})
	p, err := New(context.Background(), path, testManifest("proactive"), Options{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	effects, err := p.Handle(context.Background(), ev)
	if err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if len(effects) != 1 {
		t.Fatalf("effects = %+v", effects)
	}
	got := effects[0]
	if got.Chat.ID != "other" || !got.Chat.IsGroup {
		t.Fatalf("proactive chat = %+v", got.Chat)
	}
	wantShard := effect.MakeShardKey(ev.AccountRef(), "other")
	wantDedup := effect.MakeDedupKey(ev.DedupKey, "wasm:proactive", 0)
	if got.ShardKey != wantShard || got.DedupKey != wantDedup || got.ID != wantDedup || got.Ordinal != 0 || got.ReplyTo != ev.DedupKey {
		t.Fatalf("identity = %+v, want shard=%s dedup=%s", got, wantShard, wantDedup)
	}
	if err := p.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// 通过 engine 桥接提交时也必须保留目标会话并进入正常 emitter 路径。
	eng := engine.New()
	startBridgeHost(t, path, Options{}, eng)
	em := &bridgeEmitter{}
	if err := eng.Process(engine.WithEmitter(context.Background(), em), ev); err != nil {
		t.Fatalf("Process: %v", err)
	}
	emitted := em.snapshot()
	if len(emitted) != 1 {
		t.Fatalf("engine emitted = %+v", emitted)
	}
	if emitted[0].Chat.ID != "other" || emitted[0].ShardKey != wantShard || emitted[0].DedupKey == "" || emitted[0].ID == "" {
		t.Fatalf("engine proactive effect = %+v", emitted[0])
	}
	if len(emitted[0].Message.Segments) != 1 || emitted[0].Message.Segments[0].Text != "cross" {
		t.Fatalf("engine proactive message = %+v", emitted[0].Message)
	}
}

func TestHandleProactiveRequiresDestinationChat(t *testing.T) {
	withChat := `{"schema":1,"effects":[{"action":"send","chat":{"id":"dest"},` +
		`"message":{"segments":[{"type":"text","text":"hello"}]}}]}`
	path := writeFixture(t, fixtureOptions{response: withChat})
	p, err := New(context.Background(), path, testManifest("proactive-op"), Options{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = p.Close() }()
	effects, err := p.HandleProactive(context.Background(), testEvent())
	if err != nil {
		t.Fatalf("HandleProactive: %v", err)
	}
	if len(effects) != 1 || effects[0].Chat.ID != "dest" {
		t.Fatalf("proactive effects = %+v", effects)
	}

	noChat := `{"schema":1,"effects":[{"action":"send","message":{"segments":[{"type":"text","text":"hello"}]}}]}`
	badPath := writeFixture(t, fixtureOptions{response: noChat})
	bad, err := New(context.Background(), badPath, testManifest("proactive-empty"), Options{})
	if err != nil {
		t.Fatalf("New bad: %v", err)
	}
	defer func() { _ = bad.Close() }()
	effects, err = bad.HandleProactive(context.Background(), testEvent())
	if !errors.Is(err, ErrProtocol) || len(effects) != 0 {
		t.Fatalf("HandleProactive missing chat = (%+v, %v), want ErrProtocol and no effects", effects, err)
	}
}

func TestMalformedOrConflictingEffectsRejected(t *testing.T) {
	two := func(first, second string) string {
		return `{"schema":1,"effects":[` + first + `,` + second + `]}`
	}
	send := `"action":"send","message":{"segments":[{"type":"text","text":"ok"}]}`
	cases := []struct {
		name     string
		response string
	}{
		{"conflicting dedup key", `{"schema":1,"effects":[{` + send + `,"dedup_key":"forged"}]}`},
		{"conflicting shard key", `{"schema":1,"effects":[{` + send + `,"shard_key":"forged"}]}`},
		{"duplicate ordinal", two(`{`+send+`,"ordinal":1}`, `{`+send+`,"ordinal":1}`)},
		{"negative ordinal", `{"schema":1,"effects":[{` + send + `,"ordinal":-1}]}`},
		{"duplicate id", two(`{`+send+`,"id":"same"}`, `{`+send+`,"id":"same"}`)},
		{"proactive missing chat", `{"schema":1,"effects":[{"proactive":true,` + send + `}]}`},
		{"invalid media hash", `{"schema":1,"effects":[{"action":"send","message":{"media_hash":"not-a-hash","segments":[{"type":"text","text":"ok"}]}}]}`},
		{"empty action", `{"schema":1,"effects":[{"action":"","message":{"segments":[{"type":"text","text":"ok"}]}}]}`},
		{"empty chat id", `{"schema":1,"effects":[{"action":"send","proactive":true,"chat":{"id":""},"message":{"segments":[{"type":"text","text":"ok"}]}}]}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := writeFixture(t, fixtureOptions{response: tc.response})
			p, err := New(context.Background(), path, testManifest("malformed"), Options{})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			defer func() { _ = p.Close() }()
			effects, err := p.Handle(context.Background(), testEvent())
			if !errors.Is(err, ErrProtocol) {
				t.Fatalf("Handle error = %v, want ErrProtocol", err)
			}
			if len(effects) != 0 {
				t.Fatalf("Handle returned partial effects: %+v", effects)
			}
		})
	}
}

func TestValidMediaHashReferenceAccepted(t *testing.T) {
	hash := strings.Repeat("a", 64)
	response := `{"schema":1,"effects":[{"action":"send","message":{"media_hash":"sha256:` + hash + `",` +
		`"segments":[{"type":"text","text":"ok"},{"type":"image","media_hash":"` + hash + `"}]}}]}`
	path := writeFixture(t, fixtureOptions{response: response})
	p, err := New(context.Background(), path, testManifest("media-ref"), Options{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = p.Close() }()
	effects, err := p.Handle(context.Background(), testEvent())
	if err != nil || len(effects) != 1 || len(effects[0].Message.Segments) != 2 {
		t.Fatalf("Handle = (%+v, %v)", effects, err)
	}
}

func decodeLoggedRequest(t *testing.T, logs string) map[string]any {
	t.Helper()
	for line := range strings.SplitSeq(strings.TrimSpace(logs), "\n") {
		if line == "" {
			continue
		}
		var entry map[string]any
		if err := jsonx.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatalf("decode log line %q: %v", line, err)
		}
		msg, _ := entry["msg"].(string)
		if !strings.HasPrefix(msg, "{") {
			continue
		}
		var req map[string]any
		if err := jsonx.Unmarshal([]byte(msg), &req); err != nil {
			t.Fatalf("decode request log %q: %v", msg, err)
		}
		return req
	}
	t.Fatalf("no request log found in %s", logs)
	return nil
}

func TestCommandOperationRequestMetadata(t *testing.T) {
	var logs bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	path := writeFixture(t, fixtureOptions{logRequest: true})
	factory, err := Factory(path, testManifest("command-op"), Options{Logger: logger})
	if err != nil {
		t.Fatalf("Factory: %v", err)
	}
	registry := plugin.NewRegistry()
	if err := registry.Register(factory); err != nil {
		t.Fatalf("Register: %v", err)
	}
	eng := engine.New()
	host, err := plugin.NewHost(plugin.HostConfig{
		Scope:    plugin.ScopeNode,
		Registry: registry,
		Engine:   eng,
		Logger:   logger,
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := host.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = host.Stop(context.Background()) })

	ev := testEvent()
	ev.Segments = []event.Segment{{Type: event.SegmentText, Text: "/ping alice --loud=1"}}
	em := &bridgeEmitter{}
	if err := eng.Process(engine.WithEmitter(context.Background(), em), ev); err != nil {
		t.Fatalf("Process: %v", err)
	}
	req := decodeLoggedRequest(t, logs.String())
	if req["op"] != "command" {
		t.Fatalf("request op = %v, want command (req=%+v)", req["op"], req)
	}
	command, _ := req["command"].(map[string]any)
	if command["name"] != "ping" {
		t.Fatalf("command = %+v", command)
	}
	args, _ := command["args"].([]any)
	if len(args) != 1 || args[0] != "alice" {
		t.Fatalf("command args = %+v", args)
	}
	flags, _ := command["flags"].(map[string]any)
	if flags["loud"] != "1" {
		t.Fatalf("command flags = %+v", flags)
	}
	if len(em.snapshot()) != 1 {
		t.Fatalf("effects = %+v", em.snapshot())
	}
}
