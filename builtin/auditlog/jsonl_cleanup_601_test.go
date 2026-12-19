package auditlog

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/builtin/permission"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

func openJSONLStore601(t *testing.T, path string) *jsonlStore {
	t.Helper()
	store, err := newJSONLStore(path)
	if err != nil {
		t.Fatalf("newJSONLStore: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func readAuditFile601(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", path, err)
	}
	return string(raw)
}

// TestJSONLCleanupTmpPathCollisionPreservesFutureAppends601 复现 #601 原始失败：
// audit.jsonl.tmp 被目录占用导致 Cleanup 失败后，旧实现留下 nil 句柄，Append
// 返回 nil 但丢弃记录；修复后 Append 必须成功落盘且移除阻塞后重试清理成功。
func TestJSONLCleanupTmpPathCollisionPreservesFutureAppends601(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "audit.jsonl")
	store := openJSONLStore601(t, path)
	ctx := context.Background()
	now := fixedAuditTestNow.UTC()
	for _, rec := range []Record{
		{Time: now.AddDate(0, 0, -2), UserID: "u", Action: "command", Content: "/old"},
		{Time: now.Add(-time.Hour), UserID: "u", Action: "command", Content: "/keep"},
	} {
		if err := store.Append(ctx, rec); err != nil {
			t.Fatalf("Append seed: %v", err)
		}
	}
	blocker := path + ".tmp"
	if err := os.Mkdir(blocker, 0o700); err != nil {
		t.Fatalf("Mkdir blocker: %v", err)
	}
	removed, err := store.Cleanup(ctx, now.AddDate(0, 0, -1))
	if err == nil {
		t.Fatalf("Cleanup with blocked tmp succeeded (removed=%d)", removed)
	}
	second := Record{Time: now, UserID: "u", Action: "command", Content: "/second-secret"}
	if err := store.Append(ctx, second); err != nil {
		t.Fatalf("Append after failed cleanup: %v", err)
	}
	raw := readAuditFile601(t, path)
	if !strings.Contains(raw, "/second-secret") {
		t.Fatalf("append after failed cleanup silently dropped: %q", raw)
	}
	if !strings.Contains(raw, "/old") || !strings.Contains(raw, "/keep") {
		t.Fatalf("failed cleanup lost existing records: %q", raw)
	}
	if err := os.Remove(blocker); err != nil {
		t.Fatalf("Remove blocker: %v", err)
	}
	removed, err = store.Cleanup(ctx, now.AddDate(0, 0, -1))
	if err != nil {
		t.Fatalf("Cleanup retry: %v", err)
	}
	if removed != 1 {
		t.Fatalf("Cleanup retry removed = %d, want 1", removed)
	}
	if _, err := os.Stat(blocker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("temp file left behind after retry: %v", err)
	}
	third := Record{Time: now.Add(time.Second), UserID: "u", Action: "command", Content: "/third"}
	if err := store.Append(ctx, third); err != nil {
		t.Fatalf("Append after retry cleanup: %v", err)
	}
	raw = readAuditFile601(t, path)
	if strings.Contains(raw, "/old") || !strings.Contains(raw, "/keep") || !strings.Contains(raw, "/second-secret") || !strings.Contains(raw, "/third") {
		t.Fatalf("records after retry cleanup wrong: %q", raw)
	}
	recs, err := store.Recent(ctx, 10)
	if err != nil || len(recs) != 3 {
		t.Fatalf("Recent after retry = (%+v, %v), want 3 records", recs, err)
	}
}

// TestJSONLCleanupFailurePathsKeepStoreWritable601 对输入打开、tmp 打开、写入、
// rename 失败逐项注入错误，验证旧句柄保留且清理临时文件、后续 Append 不丢记录。
func TestJSONLCleanupFailurePathsKeepStoreWritable601(t *testing.T) {
	now := fixedAuditTestNow.UTC()
	cases := []struct {
		name  string
		setup func(t *testing.T, store *jsonlStore, path string)
		clear func(t *testing.T, store *jsonlStore, path string)
	}{
		{
			name: "input-open",
			setup: func(t *testing.T, store *jsonlStore, path string) {
				store.openFile = func(name string, flag int, perm os.FileMode) (*os.File, error) {
					if flag == os.O_RDONLY {
						return nil, errors.New("input open denied")
					}
					return os.OpenFile(name, flag, perm)
				}
			},
			clear: func(t *testing.T, store *jsonlStore, _ string) { store.openFile = nil },
		},
		{
			name: "tmp-open",
			setup: func(t *testing.T, store *jsonlStore, path string) {
				store.openFile = func(name string, flag int, perm os.FileMode) (*os.File, error) {
					if name == path+".tmp" {
						return nil, errors.New("tmp open denied")
					}
					return os.OpenFile(name, flag, perm)
				}
			},
			clear: func(t *testing.T, store *jsonlStore, _ string) { store.openFile = nil },
		},
		{
			name: "write",
			setup: func(t *testing.T, store *jsonlStore, path string) {
				tmp := path + ".tmp"
				if err := os.WriteFile(tmp, nil, 0o600); err != nil {
					t.Fatalf("seed tmp file: %v", err)
				}
				store.openFile = func(name string, flag int, perm os.FileMode) (*os.File, error) {
					if name == tmp && flag&os.O_WRONLY != 0 {
						// 返回只读句柄，令写入阶段失败。
						return os.Open(name)
					}
					return os.OpenFile(name, flag, perm)
				}
			},
			clear: func(t *testing.T, store *jsonlStore, _ string) { store.openFile = nil },
		},
		{
			name: "rename",
			setup: func(t *testing.T, store *jsonlStore, path string) {
				store.rename = func(_, _ string) error { return errors.New("rename denied") }
			},
			clear: func(t *testing.T, store *jsonlStore, _ string) { store.rename = nil },
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "audit.jsonl")
			store := openJSONLStore601(t, path)
			ctx := context.Background()
			if err := store.Append(ctx, Record{Time: now.Add(-time.Hour), UserID: "u", Action: "command", Content: "/keep"}); err != nil {
				t.Fatalf("Append keep: %v", err)
			}
			if err := store.Append(ctx, Record{Time: now.AddDate(0, 0, -2), UserID: "u", Action: "command", Content: "/old"}); err != nil {
				t.Fatalf("Append old: %v", err)
			}
			tc.setup(t, store, path)
			if _, err := store.Cleanup(ctx, now.AddDate(0, 0, -1)); err == nil {
				t.Fatalf("Cleanup should fail for injected %s failure", tc.name)
			}
			// 失败后立即写入必须成功落盘（旧实现此时 Append 返回 nil 但丢记录）。
			if err := store.Append(ctx, Record{Time: now, UserID: "u", Action: "command", Content: "/after-" + tc.name}); err != nil {
				t.Fatalf("Append after failed %s cleanup: %v", tc.name, err)
			}
			raw := readAuditFile601(t, path)
			if !strings.Contains(raw, "/after-"+tc.name) {
				t.Fatalf("append after failed %s cleanup dropped: %q", tc.name, raw)
			}
			if !strings.Contains(raw, "/keep") || !strings.Contains(raw, "/old") {
				t.Fatalf("failed %s cleanup modified original file: %q", tc.name, raw)
			}
			if _, err := os.Stat(path + ".tmp"); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("%s cleanup left temp file: %v", tc.name, err)
			}
			tc.clear(t, store, path)
			removed, err := store.Cleanup(ctx, now.AddDate(0, 0, -1))
			if err != nil {
				t.Fatalf("Cleanup retry after %s: %v", tc.name, err)
			}
			if removed != 1 {
				t.Fatalf("Cleanup retry removed = %d, want 1", removed)
			}
			raw = readAuditFile601(t, path)
			if strings.Contains(raw, "/old") || !strings.Contains(raw, "/keep") || !strings.Contains(raw, "/after-"+tc.name) {
				t.Fatalf("records after %s retry wrong: %q", tc.name, raw)
			}
		})
	}
}

// TestJSONLAppendNeverSilentlySucceedsWithNilOrClosedHandle601 验证 reopen 失败
// 后 Append 返回明确错误（不是 nil 静默丢弃），恢复后将句柄重新打开并写入；
// Close 后的 Append/Cleanup 同样显式报错。
func TestJSONLAppendNeverSilentlySucceedsWithNilOrClosedHandle601(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "audit.jsonl")
	store := openJSONLStore601(t, path)
	ctx := context.Background()
	now := fixedAuditTestNow.UTC()
	if err := store.Append(ctx, Record{Time: now.Add(-time.Hour), UserID: "u", Action: "command", Content: "/keep"}); err != nil {
		t.Fatalf("Append keep: %v", err)
	}
	store.openFile = func(name string, flag int, perm os.FileMode) (*os.File, error) {
		if flag&os.O_APPEND != 0 {
			return nil, errors.New("append reopen denied")
		}
		return os.OpenFile(name, flag, perm)
	}
	if _, err := store.Cleanup(ctx, now.AddDate(0, 0, -1)); err == nil {
		t.Fatal("Cleanup should report reopen failure")
	}
	// rename 已成功但重开失败：此时 file 为 nil，Append 必须显式报错而不是返回 nil。
	if err := store.Append(ctx, Record{Time: now, UserID: "u", Action: "command", Content: "/while-nil"}); err == nil {
		t.Fatal("Append with unreopenable nil handle returned nil")
	}
	raw := readAuditFile601(t, path)
	if strings.Contains(raw, "/while-nil") {
		t.Fatalf("failed nil-handle append somehow wrote content: %q", raw)
	}
	store.openFile = nil
	if err := store.Append(ctx, Record{Time: now.Add(time.Second), UserID: "u", Action: "command", Content: "/recovered"}); err != nil {
		t.Fatalf("Append after reopening: %v", err)
	}
	raw = readAuditFile601(t, path)
	if !strings.Contains(raw, "/keep") || !strings.Contains(raw, "/recovered") {
		t.Fatalf("records after reopen recovery wrong: %q", raw)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := store.Append(ctx, Record{Time: now, UserID: "u", Action: "command", Content: "/after-close"}); !errors.Is(err, errJSONLStoreClosed) {
		t.Fatalf("Append after Close = %v, want errJSONLStoreClosed", err)
	}
	if _, err := store.Cleanup(ctx, now); !errors.Is(err, errJSONLStoreClosed) {
		t.Fatalf("Cleanup after Close = %v, want errJSONLStoreClosed", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}

// TestAuditPluginRetentionFailureLogsAndRecovers601 验证插件 Setup/周期清理失败
// 只记录告警，不阻断后续审计写入，且阻塞移除后清理与查询恢复正常。
func TestAuditPluginRetentionFailureLogsAndRecovers601(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "audit.jsonl")
	blocker := path + ".tmp"
	if err := os.Mkdir(blocker, 0o700); err != nil {
		t.Fatalf("Mkdir blocker: %v", err)
	}
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn}))
	reg := plugin.NewRegistry()
	if err := reg.Register(permission.New); err != nil {
		t.Fatalf("Register permission: %v", err)
	}
	if err := reg.Register(New); err != nil {
		t.Fatalf("Register auditlog: %v", err)
	}
	eng := engine.New()
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	h, err := plugin.NewHost(plugin.HostConfig{
		Scope: plugin.ScopeAccount, Account: &account, Registry: reg, Engine: eng,
		State: state.NewMemory(), Logger: logger,
		Config: map[string]map[string]any{
			"auditlog": {"backend": "jsonl", "path": path, "retention_days": 30, "retention_interval": "1h"},
		},
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = h.Stop(context.Background()) })
	inst, ok := h.Get("auditlog")
	if !ok {
		t.Fatal("auditlog instance missing")
	}
	p := inst.(*Plugin)
	p.now = func() time.Time { return fixedAuditTestNow }
	if !strings.Contains(logBuf.String(), "retention cleanup failed") {
		t.Fatalf("Setup cleanup failure not logged: %q", logBuf.String())
	}
	em := &emitter{}
	if err := eng.Process(engine.WithEmitter(context.Background(), em), ev("/ping", event.GroupRoleMember)); err != nil {
		t.Fatalf("Process /ping: %v", err)
	}
	raw := readAuditFile601(t, path)
	if !strings.Contains(raw, "/ping") {
		t.Fatalf("audit record after failed Setup cleanup silently dropped: %q", raw)
	}
	if err := os.Remove(blocker); err != nil {
		t.Fatalf("Remove blocker: %v", err)
	}
	beforeWarn := strings.Count(logBuf.String(), "retention cleanup failed")
	p.runRetention(context.Background())
	if afterWarn := strings.Count(logBuf.String(), "retention cleanup failed"); afterWarn != beforeWarn {
		t.Fatalf("retention retry after removing blocker still failed: %q", logBuf.String())
	}
	if err := eng.Process(engine.WithEmitter(context.Background(), em), ev("/pong", event.GroupRoleMember)); err != nil {
		t.Fatalf("Process /pong: %v", err)
	}
	recs, err := p.Recent(context.Background(), 10)
	if err != nil {
		t.Fatalf("Recent: %v", err)
	}
	if len(recs) != 2 || recs[0].Content != "/ping" || recs[1].Content != "/pong" {
		t.Fatalf("records after recovery = %+v", recs)
	}
}
