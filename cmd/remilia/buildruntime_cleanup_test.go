package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

// assertNoGoroutineRunning 通过 goroutine pprof 快照确认指定函数没有残留
// goroutine。使用 runtime.Gosched 让刚关闭的 goroutine 完成退出，避免依赖睡眠。
func assertNoGoroutineRunning(t *testing.T, needle string) {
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

func cleanupRuntimeConfig(dir string) (*Config, AccountConfig) {
	cfg := &Config{
		Version: 1,
		HA: HAConfig{
			Mode:    "process",
			Profile: "standard",
			Lease:   LeaseConfig{Backend: "memory"},
			Spool:   SpoolConfig{Backend: "wal"},
			Outbox:  OutboxConfig{Backend: "file"},
		},
		State: StateConfig{Backend: "memory"},
	}
	ac := AccountConfig{
		Tenant:      "default",
		Platform:    "onebot",
		Account:     "cleanup",
		OneBot:      OneBotConfig{Mode: "reverse", Listen: "127.0.0.1:0", Path: "/"},
		SpoolDir:    filepath.Join(dir, "spool"),
		OutboxDir:   filepath.Join(dir, "outbox"),
		StateDir:    filepath.Join(dir, "state"),
		ReplyPolicy: "fail",
	}
	return cfg, ac
}

// TestBuildRuntimePartialFailureCleanup 覆盖 buildRuntime 在不同阶段失败时
// 必须关闭已创建的 spool/state/dlq/host 等部分资源：WAL 的 flushLoop 协程
// 不得残留；未清理会通过 goroutine 快照被确定性捕获。
func TestBuildRuntimePartialFailureCleanup(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(t *testing.T, dir string, cfg *Config, ac *AccountConfig) *plugin.Registry
		want   string
	}{
		{
			name: "transport failure closes spool",
			mutate: func(t *testing.T, _ string, _ *Config, ac *AccountConfig) *plugin.Registry {
				ac.Platform = "unsupported-platform"
				return nil
			},
			want: "unsupported platform",
		},
		{
			name: "blocked outbox dir closes spool and host",
			mutate: func(t *testing.T, dir string, _ *Config, ac *AccountConfig) *plugin.Registry {
				blocker := filepath.Join(dir, "outbox-blocker")
				if err := os.WriteFile(blocker, []byte("not a directory"), 0o600); err != nil {
					t.Fatalf("WriteFile outbox blocker: %v", err)
				}
				ac.OutboxDir = blocker
				return plugin.NewRegistry()
			},
			want: "fileoutbox",
		},
		{
			name: "plugin prepare failure closes runtime dependencies",
			mutate: func(t *testing.T, dir string, cfg *Config, _ *AccountConfig) *plugin.Registry {
				cfg.DLQ = DLQConfig{Enabled: true, Dir: filepath.Join(dir, "dlq")}
				registry := plugin.NewRegistry()
				if err := registry.Register(func() *plugin.Descriptor {
					return &plugin.Descriptor{
						Manifest: plugin.Manifest{
							APIVersion: "v2",
							Name:       "boom",
							Version:    "1.0.0",
							Scope:      plugin.ScopeAccount,
							Source:     plugin.SourceBuiltin,
							Isolation:  plugin.IsolationInProc,
						},
						Setup: func(*plugin.Context) (any, error) {
							return nil, errors.New("synthetic prepare failure")
						},
					}
				}); err != nil {
					t.Fatalf("Register boom: %v", err)
				}
				return registry
			},
			want: "synthetic prepare failure",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			cfg, ac := cleanupRuntimeConfig(dir)
			registry := tc.mutate(t, dir, cfg, &ac)
			var err error
			func() {
				defer func() {
					if r := recover(); r != nil {
						t.Fatalf("buildRuntime panicked: %v", r)
					}
				}()
				_, err = buildRuntime(context.Background(), cfg, ac, registry, nil, slog.Default(), nil, nil, nil, plugin.VersionInfo{}, nil, nil, nil, nil, nil, nil)
			}()
			if err == nil {
				t.Fatal("buildRuntime should fail")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want it to contain %q", err, tc.want)
			}
			assertNoGoroutineRunning(t, "wal.(*WAL).flushLoop")
		})
	}
}
