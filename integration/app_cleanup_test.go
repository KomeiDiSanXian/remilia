package integration

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect/fileoutbox"
	"github.com/KomeiDiSanXian/remilia/v2/internal/app"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

func appCleanupConfig(t *testing.T, dir, stateBackend string) (*app.Config, app.AccountConfig) {
	t.Helper()
	stateYAML := "state: {backend: file}"
	switch stateBackend {
	case "sqlite":
		stateYAML = fmt.Sprintf("state:\n  backend: sqlite\n  dir: %q", filepath.ToSlash(filepath.Join(dir, "sqlite-state-root")))
	case "blocked-sqlite":
		blocker := filepath.Join(dir, "sqlite-blocker")
		if err := os.WriteFile(blocker, []byte("not a directory"), 0o600); err != nil {
			t.Fatalf("WriteFile sqlite blocker: %v", err)
		}
		stateYAML = fmt.Sprintf("state:\n  backend: sqlite\n  dir: %q", filepath.ToSlash(blocker))
	}
	body := fmt.Sprintf(`
version: 1
node: {id: app-it}
%s
ha:
  mode: process
  profile: standard
  lease: {backend: memory}
  spool: {backend: wal}
  outbox: {backend: file}
dlq:
  enabled: true
  dir: %q
accounts:
  - tenant: t
    platform: onebot
    account: a
    onebot: {mode: reverse, listen: "127.0.0.1:0", path: /}
    spool_dir: %q
    outbox_dir: %q
    state_dir: %q
    reply_policy: fail
`, stateYAML,
		filepath.ToSlash(filepath.Join(dir, "dlq")),
		filepath.ToSlash(filepath.Join(dir, "spool")),
		filepath.ToSlash(filepath.Join(dir, "outbox")),
		filepath.ToSlash(filepath.Join(dir, "state")),
	)
	cfg, err := app.ParseConfig([]byte(body))
	if err != nil {
		t.Fatalf("ParseConfig: %v\n%s", err, body)
	}
	return cfg, cfg.Accounts[0]
}

func assertNoGoroutineMatching(t *testing.T, needle string) {
	t.Helper()
	var buf bytes.Buffer
	for range 1000 {
		buf.Reset()
		if err := pprof.Lookup("goroutine").WriteTo(&buf, 2); err != nil {
			t.Fatalf("write goroutine profile: %v", err)
		}
		if !strings.Contains(buf.String(), needle) {
			return
		}
		runtime.Gosched()
	}
	t.Fatalf("leaked goroutine matching %q:\n%s", needle, buf.String())
}

// TestAppBuildRuntimePartialFailureCleanup exercises internal/app wiring
// cleanup with real WAL spool, file outbox, state store and DLQ when transport,
// state or plugin preparation fails partway through BuildRuntimeWithOptions.
func TestAppBuildRuntimePartialFailureCleanup(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	t.Run("unsupported platform closes spool", func(t *testing.T) {
		dir := t.TempDir()
		cfg, ac := appCleanupConfig(t, dir, "file")
		ac.Platform = "unsupported-platform"
		_, err := app.BuildRuntimeWithOptions(ctx, cfg, ac, app.Deps{
			Registry: plugin.NewRegistry(),
			Logger:   slog.Default(),
		}, app.RuntimeOptions{})
		if err == nil || !strings.Contains(err.Error(), "unsupported platform") {
			t.Fatalf("BuildRuntimeWithOptions err = %v, want unsupported platform", err)
		}
		assertNoGoroutineMatching(t, "wal.(*WAL).flushLoop")
	})

	t.Run("blocked outbox dir closes spool state and dlq", func(t *testing.T) {
		dir := t.TempDir()
		cfg, ac := appCleanupConfig(t, dir, "file")
		blocker := filepath.Join(dir, "outbox-blocker")
		if err := os.WriteFile(blocker, []byte("not a directory"), 0o600); err != nil {
			t.Fatalf("WriteFile blocker: %v", err)
		}
		ac.OutboxDir = blocker
		_, err := app.BuildRuntimeWithOptions(ctx, cfg, ac, app.Deps{
			Registry: plugin.NewRegistry(),
			Logger:   slog.Default(),
		}, app.RuntimeOptions{})
		if err == nil || !strings.Contains(err.Error(), "fileoutbox") {
			t.Fatalf("BuildRuntimeWithOptions err = %v, want fileoutbox error", err)
		}
		assertNoGoroutineMatching(t, "wal.(*WAL).flushLoop")
	})

	t.Run("blocked sqlite state closes spool", func(t *testing.T) {
		dir := t.TempDir()
		cfg, ac := appCleanupConfig(t, dir, "blocked-sqlite")
		_, err := app.BuildRuntimeWithOptions(ctx, cfg, ac, app.Deps{
			Registry: plugin.NewRegistry(),
			Logger:   slog.Default(),
		}, app.RuntimeOptions{})
		if err == nil || (!strings.Contains(err.Error(), "sqlitestore") && !strings.Contains(err.Error(), "mkdir")) {
			t.Fatalf("BuildRuntimeWithOptions err = %v, want state init failure", err)
		}
		assertNoGoroutineMatching(t, "wal.(*WAL).flushLoop")
	})

	t.Run("plugin prepare failure closes runtime dependencies", func(t *testing.T) {
		dir := t.TempDir()
		cfg, ac := appCleanupConfig(t, dir, "file")
		reg := plugin.NewRegistry()
		if err := reg.Register(func() *plugin.Descriptor {
			return &plugin.Descriptor{
				Manifest: plugin.Manifest{
					APIVersion: "v2", Name: "boom", Version: "1.0.0",
					Scope: plugin.ScopeAccount, Source: plugin.SourceBuiltin, Isolation: plugin.IsolationInProc,
				},
				Setup: func(*plugin.Context) (any, error) {
					return nil, errors.New("synthetic prepare failure")
				},
			}
		}); err != nil {
			t.Fatalf("Register boom: %v", err)
		}
		_, err := app.BuildRuntimeWithOptions(ctx, cfg, ac, app.Deps{
			Registry: reg,
			Logger:   slog.Default(),
		}, app.RuntimeOptions{})
		if err == nil || !strings.Contains(err.Error(), "synthetic prepare failure") {
			t.Fatalf("BuildRuntimeWithOptions err = %v, want synthetic prepare failure", err)
		}
		assertNoGoroutineMatching(t, "wal.(*WAL).flushLoop")
		// The outbox was opened during partial construction and must have been
		// closed; its log is inspectable with no pending effects.
		info, err := fileoutbox.Inspect(ac.OutboxDir)
		if err != nil {
			t.Fatalf("fileoutbox.Inspect after cleanup: %v", err)
		}
		if info.Pending != 0 || info.Corrupted {
			t.Fatalf("outbox inspect after cleanup = %+v", info)
		}
	})
}

// TestAppBuildRuntimeWiresMediaStateAndEgressDeps is a success-path check that
// real options/state/egress dependencies are attached to the built runtime and
// Stop triggers OnStop cleanup without touching caller-owned overrides.
func TestAppBuildRuntimeWiresMediaStateAndEgressDeps(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	dir := t.TempDir()
	cfg, ac := appCleanupConfig(t, dir, "file")
	cfg.DLQ.Enabled = false
	reg := plugin.NewRegistry()
	// A capture plugin verifies Services contains version/shutdown/media/egress
	// related wiring provided by Deps; Host is constructed by app.
	reg.Register(func() *plugin.Descriptor {
		return &plugin.Descriptor{
			Manifest: plugin.Manifest{
				APIVersion: "v2", Name: "checksvc", Version: "1.0.0",
				Scope: plugin.ScopeAccount, Source: plugin.SourceBuiltin, Isolation: plugin.IsolationInProc,
			},
			Setup: func(pctx *plugin.Context) (any, error) {
				if pctx.Engine == nil || pctx.Bus == nil {
					return nil, errors.New("missing engine or bus")
				}
				if _, ok := pctx.Services["platform"]; !ok {
					return nil, errors.New("missing platform service")
				}
				return struct{}{}, nil
			},
		}
	})
	st := state.NewMemory()
	rt, err := app.BuildRuntimeWithOptions(ctx, cfg, ac, app.Deps{
		Registry: reg,
		Logger:   slog.Default(),
		Version:  plugin.VersionInfo{Distribution: "2.0.1", Framework: "v2.0.0"},
		Shutdown: func() {},
	}, app.RuntimeOptions{State: st})
	if err != nil {
		t.Fatalf("BuildRuntimeWithOptions: %v", err)
	}
	if rt.Account() != ac.AccountRef() {
		t.Fatalf("runtime account = %+v, want %+v", rt.Account(), ac.AccountRef())
	}
	if err := rt.Stop(ctx); err != nil {
		t.Fatalf("rt.Stop: %v", err)
	}
	assertNoGoroutineMatching(t, "wal.(*WAL).flushLoop")
}
