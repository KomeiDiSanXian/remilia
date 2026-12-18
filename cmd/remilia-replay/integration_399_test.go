package main

import (
	"bytes"
	"context"
	"fmt"
	"io/fs"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/KomeiDiSanXian/remilia/v2/builtin/all"
	"github.com/KomeiDiSanXian/remilia/v2/builtin/customcommands"
	"github.com/KomeiDiSanXian/remilia/v2/i18n"
	"github.com/KomeiDiSanXian/remilia/v2/internal/app"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/internal/replay"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/spool/redisstream"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/state/filestore"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func snapshotDirFiles399(t *testing.T, root string) map[string]string {
	t.Helper()
	out := make(map[string]string)
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		out[filepath.ToSlash(rel)] = string(raw)
		return nil
	})
	if err != nil {
		t.Fatalf("WalkDir %s: %v", root, err)
	}
	return out
}

// TestReplayCLIStateDirLoadsPersistedPluginState verifies -state-dir really
// opens the real filestore state (a persisted customcommand triggers and emits
// an effect) while keeping the files untouched, and that omitting -state-dir
// uses an isolated in-memory store with no matcher.
func TestReplayCLIStateDirLoadsPersistedPluginState(t *testing.T) {
	env := newTestEnv(t)
	at := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	delivery := transport.Delivery{
		Receipt:    "r-hi",
		Raw:        transport.RawEvent{Payload: []byte(`{"text":"/hi"}`)},
		ReceivedAt: at,
	}
	env.record(t, delivery)

	stateDir := filepath.Join(t.TempDir(), "state")
	store, err := filestore.Open(filestore.Config{Dir: stateDir})
	if err != nil {
		t.Fatalf("filestore.Open: %v", err)
	}
	rule := customcommands.Rule{ID: "cc-it", Name: "hi", Response: "hello from persisted state"}
	raw, err := jsonx.Marshal(rule)
	if err != nil {
		t.Fatalf("marshal rule: %v", err)
	}
	scoped := state.Scoped(store, "default/terminal/local")
	if err := scoped.Put(context.Background(), "customcommands", "rule:cc-it", raw); err != nil {
		t.Fatalf("seed customcommand state: %v", err)
	}
	before := snapshotDirFiles399(t, stateDir)

	out := filepath.Join(env.dir, "state-report.json")
	var stdout, stderr bytes.Buffer
	code := run([]string{
		"-config", env.configPath,
		"-account", "default/terminal/local",
		"-state-dir", stateDir,
		"-out", out,
	}, &stdout, &stderr)
	if code != exitOK {
		t.Fatalf("state-dir replay code = %d (stderr: %s)", code, stderr.String())
	}
	report := readReport(t, out)
	if report.Summary.Events != 1 || report.Summary.Matched != 1 || report.Summary.Effects != 1 {
		t.Fatalf("report summary = %+v, want 1 event, 1 matched, 1 effect", report.Summary)
	}
	foundCustom := false
	for _, handler := range report.Events[0].Handlers {
		if strings.Contains(handler, "customcommands/group_message/hi") {
			foundCustom = true
		}
	}
	if !foundCustom {
		t.Fatalf("handlers = %v, want customcommands/group_message/hi", report.Events[0].Handlers)
	}
	if report.Events[0].Effects[0].Action != "send" || report.Events[0].Effects[0].MessageDigest == "" {
		t.Fatalf("effect = %+v", report.Events[0].Effects[0])
	}
	after := snapshotDirFiles399(t, stateDir)
	for path, content := range before {
		if after[path] != content {
			t.Fatalf("replay modified existing state-dir file %s", path)
		}
	}

	// Without -state-dir, replay uses an in-memory state store: the persisted
	// custom command is absent and no effect is emitted.
	noStateOut := filepath.Join(env.dir, "nostate-report.json")
	stdout.Reset()
	stderr.Reset()
	code = run([]string{
		"-config", env.configPath,
		"-account", "default/terminal/local",
		"-out", noStateOut,
	}, &stdout, &stderr)
	if code != exitOK {
		t.Fatalf("no-state replay code = %d (stderr: %s)", code, stderr.String())
	}
	noState := readReport(t, noStateOut)
	if noState.Summary.Events != 1 || noState.Summary.Effects != 0 {
		t.Fatalf("no-state summary = %+v, want events=1 effects=0", noState.Summary)
	}
	for _, handler := range noState.Events[0].Handlers {
		if strings.Contains(handler, "customcommands/group_message/hi") {
			t.Fatalf("no-state replay unexpectedly loaded persisted customcommand: %v", noState.Events[0].Handlers)
		}
	}
}

// TestReplayRealRedisSpoolWhenConfigured exercises replay.Run against a real
// Redis Streams spool using the env-provided Redis service. It skips with an
// explicit reason when REDIS_URL is not set.
func TestReplayRealRedisSpoolWhenConfigured(t *testing.T) {
	rawURL := os.Getenv("REDIS_URL")
	if rawURL == "" {
		t.Skip("REDIS_URL not set; skipping real Redis spool replay integration test")
	}
	opt, err := redis.ParseURL(rawURL)
	if err != nil {
		t.Fatalf("redis.ParseURL: %v", err)
	}
	client := redis.NewClient(opt)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := client.Ping(ctx).Err(); err != nil {
		_ = client.Close()
		t.Skipf("REDIS_URL reachable check failed: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })

	parsed, err := url.Parse(rawURL)
	if err != nil {
		t.Fatalf("url.Parse REDIS_URL: %v", err)
	}
	account := app.AccountConfig{
		Tenant:   "default",
		Platform: "terminal",
		Account:  fmt.Sprintf("replay-%d", time.Now().UnixNano()),
		Terminal: app.TerminalConfig{ChatID: "terminal"},
	}
	ref := account.AccountRef()
	prefix := "{a:" + ref.Key() + "}:"
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanupCancel()
		keys, _ := client.Keys(cleanupCtx, escapeRedisPattern(prefix)+"*").Result()
		for len(keys) > 0 {
			if err := client.Del(cleanupCtx, keys...).Err(); err != nil {
				t.Logf("cleanup redis keys: %v", err)
				break
			}
			keys, _ = client.Keys(cleanupCtx, escapeRedisPattern(prefix)+"*").Result()
		}
	})

	sp, err := redisstream.Open(ctx, redisstream.Config{
		Account: ref,
		Client:  client,
	})
	if err != nil {
		t.Fatalf("redisstream.Open: %v", err)
	}
	at := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	for i, receipt := range []string{"redis-r1", "redis-r2"} {
		if _, err := sp.Append(ctx, transport.Delivery{
			Receipt:    transport.Receipt(receipt),
			Raw:        transport.RawEvent{Payload: []byte(`{"text":"/ping"}`)},
			ReceivedAt: at.Add(time.Duration(i) * time.Minute),
		}); err != nil {
			t.Fatalf("redis spool Append(%s): %v", receipt, err)
		}
	}

	cfg := &app.Config{
		Version: 1,
		HA: app.HAConfig{
			Spool: app.SpoolConfig{
				Backend:  "redis",
				Addr:     parsed.Host,
				Username: opt.Username,
				Password: opt.Password,
			},
		},
		State: app.StateConfig{Backend: "memory"},
	}
	registry := plugin.NewRegistry()
	for _, factory := range all.Factories() {
		if err := registry.Register(factory); err != nil {
			t.Fatalf("Register plugin: %v", err)
		}
	}
	report, err := replay.Run(ctx, replay.Options{
		Config:  cfg,
		Account: account,
		Deps: app.Deps{
			Registry: registry,
			Logger:   slog.New(slog.DiscardHandler),
			I18n:     i18n.New("zh-CN"),
		},
		DistributionVersion: "it",
		FrameworkVersion:    "v2",
	})
	if err != nil {
		t.Fatalf("replay.Run with Redis spool: %v", err)
	}
	if report.Summary.Events != 2 || report.Summary.Matched != 2 ||
		report.Summary.Handled != 2 || report.Summary.Effects != 2 || report.Summary.Errors != 0 {
		t.Fatalf("redis replay summary = %+v, want 2 events matched/handled/effects", report.Summary)
	}
	for i, rec := range report.Events {
		if rec.Receipt != transport.Receipt(fmt.Sprintf("redis-r%d", i+1)) {
			t.Fatalf("event[%d] receipt = %q", i, rec.Receipt)
		}
		if len(rec.Handlers) == 0 || len(rec.Effects) != 1 {
			t.Fatalf("event[%d] = %+v", i, rec)
		}
	}
}

func escapeRedisPattern(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch r {
		case '*', '?', '[', ']', '\\':
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	return b.String()
}
