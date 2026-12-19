package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/state/filestore"
)

func sqliteSourceDigest(t *testing.T, path string) map[string]string {
	t.Helper()
	out := make(map[string]string)
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		raw, err := os.ReadFile(path + suffix)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			t.Fatalf("read source %s: %v", path+suffix, err)
		}
		sum := sha256.Sum256(raw)
		out[suffix] = fmt.Sprintf("%x", sum[:])
	}
	return out
}

// createWALSQLiteFixture 创建 WAL 模式 v1 SQLite 夹具并保持写连接打开，使未
// checkpoint 的 schema/行留在 -wal 中；可选在建表后 checkpoint，仅让插入行留在 WAL。
func createWALSQLiteFixture(t *testing.T, schema, rows []string, checkpointSchema bool) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "v1.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open fixture db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	var mode string
	if err := db.QueryRow("PRAGMA journal_mode=WAL").Scan(&mode); err != nil {
		t.Fatalf("enable WAL: %v", err)
	}
	if !strings.EqualFold(mode, "wal") {
		t.Fatalf("journal_mode = %q, want wal", mode)
	}
	if _, err := db.Exec("PRAGMA wal_autocheckpoint=0"); err != nil {
		t.Fatalf("disable autocheckpoint: %v", err)
	}
	for _, stmt := range schema {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("exec schema %q: %v", stmt, err)
		}
	}
	if checkpointSchema {
		var busy, logFrames, checkpointed int
		if err := db.QueryRow("PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &logFrames, &checkpointed); err != nil {
			t.Fatalf("checkpoint schema: %v", err)
		}
		if busy != 0 {
			t.Fatalf("checkpoint busy=%d, want 0", busy)
		}
	}
	for _, stmt := range rows {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("exec row %q: %v", stmt, err)
		}
	}
	info, err := os.Stat(path + "-wal")
	if err != nil {
		t.Fatalf("stat WAL after fixture writes: %v", err)
	}
	if info.Size() == 0 {
		t.Fatal("fixture WAL is empty, want uncheckpointed WAL content")
	}
	return path
}

// TestSQLiteWALSnapshotImportsCommittedRows566 覆盖 #566：v1 主库与 WAL/SHM 旁路
// 文件中的已提交 schema/行必须被导入器看到，源文件保持字节不变且临时快照清理。
func TestSQLiteWALSnapshotImportsCommittedRows566(t *testing.T) {
	v1Schema := []string{
		`CREATE TABLE user_roles (id INTEGER PRIMARY KEY, user_id TEXT, role_name TEXT)`,
		`CREATE TABLE user_permissions (id INTEGER PRIMARY KEY, user_id TEXT, resource TEXT, action TEXT)`,
		`CREATE TABLE acl_config_models (id INTEGER PRIMARY KEY, mode INTEGER)`,
		`CREATE TABLE acl_entry_models (id INTEGER PRIMARY KEY, user_id TEXT, note TEXT)`,
	}
	v1Rows := []string{
		`INSERT INTO user_roles (user_id, role_name) VALUES ('u_wal', 'admin')`,
		`INSERT INTO user_permissions (user_id, resource, action) VALUES ('u_wal', 'command:weather', 'run')`,
		`INSERT INTO acl_config_models (id, mode) VALUES (1, 2)`,
		`INSERT INTO acl_entry_models (user_id, note) VALUES ('u_acl', 'wal-note')`,
	}
	types, err := parseImportTypes("permission,acl")
	if err != nil {
		t.Fatalf("parseImportTypes: %v", err)
	}

	for _, tc := range []struct {
		name             string
		checkpointSchema bool
	}{
		{name: "schema-and-rows-only-in-wal", checkpointSchema: false},
		{name: "rows-only-in-wal", checkpointSchema: true},
	} {
		t.Run("legacy/"+tc.name, func(t *testing.T) {
			path := createWALSQLiteFixture(t, v1Schema, v1Rows, tc.checkpointSchema)
			before := sqliteSourceDigest(t, path)
			snap, err := openV1Database(path, types)
			if err != nil {
				t.Fatalf("openV1Database on WAL fixture: %v", err)
			}
			plan, err := loadImport(snap.DB())
			if err != nil {
				_ = snap.Close()
				t.Fatalf("loadImport: %v", err)
			}
			if !plan.perms["u_wal"]["admin"] || !plan.perms["u_wal"]["command:weather:run"] {
				_ = snap.Close()
				t.Fatalf("WAL-only permissions = %+v", plan.perms)
			}
			acl, err := loadACL(snap.DB())
			if err != nil {
				_ = snap.Close()
				t.Fatalf("loadACL: %v", err)
			}
			if acl.Mode != "whitelist" || acl.Entries["u_acl"] != "wal-note" {
				_ = snap.Close()
				t.Fatalf("WAL-only ACL = %+v", acl)
			}
			if got := sqliteSourceDigest(t, path); !maps.Equal(before, got) {
				_ = snap.Close()
				t.Fatalf("source files changed during read:\nbefore=%v\nafter=%v", before, got)
			}
			tmpDir := snap.tempDir
			if err := snap.Close(); err != nil {
				t.Fatalf("snap.Close: %v", err)
			}
			if _, err := os.Stat(tmpDir); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("snapshot temp dir still exists after Close: %v", err)
			}
			if got := sqliteSourceDigest(t, path); !maps.Equal(before, got) {
				t.Fatalf("source files changed after snapshot cleanup:\nbefore=%v\nafter=%v", before, got)
			}
		})
	}

	t.Run("legacy/missing-shm-rebuilds-from-wal", func(t *testing.T) {
		source := createWALSQLiteFixture(t, v1Schema, v1Rows, false)
		// 复制主库与 WAL 但不复制 -shm，验证缺失 -shm 时仍能从 WAL 读取提交。
		path := filepath.Join(t.TempDir(), "no-shm.db")
		for _, suffix := range []string{"", "-wal"} {
			raw, err := os.ReadFile(source + suffix)
			if err != nil {
				t.Fatalf("read source%s: %v", suffix, err)
			}
			if err := os.WriteFile(path+suffix, raw, 0o600); err != nil {
				t.Fatalf("write fixture%s: %v", suffix, err)
			}
		}
		before := sqliteSourceDigest(t, path)
		snap, err := openV1Database(path, types)
		if err != nil {
			t.Fatalf("openV1Database without -shm: %v", err)
		}
		defer func() { _ = snap.Close() }()
		plan, err := loadImport(snap.DB())
		if err != nil {
			t.Fatalf("loadImport without -shm: %v", err)
		}
		if !plan.perms["u_wal"]["admin"] || !plan.perms["u_wal"]["command:weather:run"] {
			t.Fatalf("WAL-only permissions without -shm = %+v", plan.perms)
		}
		if got := sqliteSourceDigest(t, path); !maps.Equal(before, got) {
			t.Fatalf("no-shm fixture changed during read:\nbefore=%v\nafter=%v", before, got)
		}
	})

	t.Run("sqliteFileHasTable/detects-WAL-only-schema", func(t *testing.T) {
		path := createWALSQLiteFixture(t, v1Schema, v1Rows, false)
		before := sqliteSourceDigest(t, path)
		if !sqliteFileHasTable(path, "user_permissions") {
			t.Fatal("sqliteFileHasTable missed table present only in WAL")
		}
		if sqliteFileHasTable(path, "missing_table") {
			t.Fatal("sqliteFileHasTable reported missing table present")
		}
		if got := sqliteSourceDigest(t, path); !maps.Equal(before, got) {
			t.Fatalf("sqliteFileHasTable modified source:\nbefore=%v\nafter=%v", before, got)
		}
	})

	t.Run("messagelog/WAL-only-and-import", func(t *testing.T) {
		msgSchema := []string{
			`CREATE TABLE message_records (id INTEGER PRIMARY KEY, timestamp INTEGER, event_id TEXT, chat_id TEXT, user_id TEXT, content TEXT)`,
		}
		msgRows := []string{
			`INSERT INTO message_records (id, timestamp, event_id, chat_id, user_id, content) VALUES (1, 1796119200000000000, 'ev-wal-566', 'chat', 'user', 'from wal')`,
		}
		path := createWALSQLiteFixture(t, msgSchema, msgRows, false)
		before := sqliteSourceDigest(t, path)

		src, err := openV1MessagelogSource(path, false)
		if err != nil {
			t.Fatalf("openV1MessagelogSource on WAL fixture: %v", err)
		}
		rows, err := src.db.Query(src.messageQuery)
		if err != nil {
			_ = src.Close()
			t.Fatalf("query WAL messagelog source: %v", err)
		}
		if !rows.Next() {
			_ = rows.Close()
			_ = src.Close()
			t.Fatal("WAL-only messagelog source returned no rows")
		}
		row, err := src.scanMessage(rows)
		_ = rows.Close()
		if err != nil {
			_ = src.Close()
			t.Fatalf("scan WAL messagelog row: %v", err)
		}
		if row.EventID != "ev-wal-566" || row.Content != "from wal" {
			_ = src.Close()
			t.Fatalf("WAL messagelog row = %+v", row)
		}
		tmpDir := src.snapshot.tempDir
		if err := src.Close(); err != nil {
			t.Fatalf("source.Close: %v", err)
		}
		if _, err := os.Stat(tmpDir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("messagelog snapshot temp dir still exists after Close: %v", err)
		}
		if got := sqliteSourceDigest(t, path); !maps.Equal(before, got) {
			t.Fatalf("messagelog source changed during read:\nbefore=%v\nafter=%v", before, got)
		}

		report, imported, err := importV1Messagelog(context.Background(), msglogImportOptions{
			sourcePath:    path,
			targetDir:     t.TempDir(),
			targetBackend: "jsonl",
		})
		if err != nil {
			t.Fatalf("importV1Messagelog: %v", err)
		}
		if imported != 1 || report == nil || report.Mapped != 1 {
			t.Fatalf("WAL messagelog import = report %+v imported %d, want mapped=1 imported=1", report, imported)
		}
		if got := sqliteSourceDigest(t, path); !maps.Equal(before, got) {
			t.Fatalf("messagelog source changed during import:\nbefore=%v\nafter=%v", before, got)
		}
	})

	t.Run("cli/WAL-permission-and-acl-import", func(t *testing.T) {
		path := createWALSQLiteFixture(t, v1Schema, v1Rows, false)
		before := sqliteSourceDigest(t, path)
		stateDir := filepath.Join(t.TempDir(), "state")
		var stdout, stderr bytes.Buffer
		err := runWithContext(context.Background(), []string{
			"-account=t/p/a", "-db=" + path, "-state-dir=" + stateDir, "-types=permission,acl",
		}, &stdout, &stderr)
		if err != nil {
			t.Fatalf("runWithContext WAL import error = %v\nstdout=%s\nstderr=%s", err, stdout.String(), stderr.String())
		}
		store, err := filestore.Open(filestore.Config{Dir: stateDir})
		if err != nil {
			t.Fatalf("open imported state: %v", err)
		}
		scoped := state.Scoped(store, identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}.Key())
		raw, err := scoped.Get(context.Background(), permissionNamespace, "user:u_wal")
		if err != nil || !strings.Contains(string(raw), `"admin"`) || !strings.Contains(string(raw), `"command:weather:run"`) {
			t.Fatalf("imported WAL permission = (%q, %v)", raw, err)
		}
		mode, err := scoped.Get(context.Background(), aclNamespace, "mode")
		if err != nil || string(mode) != "whitelist" {
			t.Fatalf("imported WAL ACL mode = (%q, %v), want whitelist", mode, err)
		}
		if _, err := scoped.Get(context.Background(), aclNamespace, "user:u_acl"); err != nil {
			t.Fatalf("imported WAL ACL entry missing: %v", err)
		}
		if got := sqliteSourceDigest(t, path); !maps.Equal(before, got) {
			t.Fatalf("CLI import changed WAL source:\nbefore=%v\nafter=%v", before, got)
		}
	})
}

type cancelAfterFirstPutStore struct {
	state.Store
	cancel               context.CancelFunc
	cancelAfterPuts      int
	puts                 int
	rollbackHook         func(op, namespace, key string) error
	rollbackCtxCanceled  bool
	rollbackCtxDeadline  bool
	rollbackCtxChecked   bool
	rollbackMutatedCalls int
}

func (s *cancelAfterFirstPutStore) recordRollbackContext(ctx context.Context) {
	if s.rollbackCtxChecked {
		return
	}
	s.rollbackCtxChecked = true
	s.rollbackCtxCanceled = ctx.Err() != nil
	_, s.rollbackCtxDeadline = ctx.Deadline()
}

func (s *cancelAfterFirstPutStore) Put(ctx context.Context, namespace, key string, value []byte, opts ...state.Opt) error {
	if s.puts >= s.cancelAfterPuts {
		s.recordRollbackContext(ctx)
		s.rollbackMutatedCalls++
		if s.rollbackHook != nil {
			if err := s.rollbackHook("put", namespace, key); err != nil {
				return err
			}
		}
	}
	if err := s.Store.Put(ctx, namespace, key, value, opts...); err != nil {
		return err
	}
	s.puts++
	if s.puts == s.cancelAfterPuts && s.cancel != nil {
		s.cancel()
	}
	return nil
}

func (s *cancelAfterFirstPutStore) Delete(ctx context.Context, namespace, key string) error {
	s.recordRollbackContext(ctx)
	s.rollbackMutatedCalls++
	if s.rollbackHook != nil {
		if err := s.rollbackHook("delete", namespace, key); err != nil {
			return err
		}
	}
	return s.Store.Delete(ctx, namespace, key)
}

// TestApplyOpsCanceledContextRollsBack566 覆盖 #566：首个 Put 成功后父 context
// 取消（模拟 SIGINT/超时）时，回滚必须使用脱离取消信号且有截止时间的独立上下文，
// 恢复旧值/删除新 key；回滚自身失败时错误明确报告部分状态与 key。
func TestApplyOpsCanceledContextRollsBack566(t *testing.T) {
	ops := []writeOp{
		{namespace: permissionNamespace, key: "user:a", value: []byte("v1")},
		{namespace: permissionNamespace, key: "user:b", value: []byte("v2")},
	}

	t.Run("delete-newly-written-key", func(t *testing.T) {
		base := state.NewMemory()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		store := &cancelAfterFirstPutStore{Store: base, cancel: cancel, cancelAfterPuts: 1}
		err := applyOps(ctx, store, ops)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("applyOps canceled error = %v, want context.Canceled", err)
		}
		if !store.rollbackCtxChecked || store.rollbackCtxCanceled || !store.rollbackCtxDeadline {
			t.Fatalf("rollback ctx checked=%v canceled=%v deadline=%v; want fresh bounded context",
				store.rollbackCtxChecked, store.rollbackCtxCanceled, store.rollbackCtxDeadline)
		}
		for _, key := range []string{"user:a", "user:b"} {
			got, err := base.Get(context.Background(), permissionNamespace, key)
			if !errors.Is(err, state.ErrNotFound) {
				t.Fatalf("key %s after canceled rollback = (%q, %v), want ErrNotFound", key, got, err)
			}
		}
	})

	t.Run("restore-overwritten-key", func(t *testing.T) {
		base := state.NewMemory()
		if err := base.Put(context.Background(), permissionNamespace, "user:a", []byte("old")); err != nil {
			t.Fatalf("seed old value: %v", err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		store := &cancelAfterFirstPutStore{Store: base, cancel: cancel, cancelAfterPuts: 1}
		err := applyOps(ctx, store, ops)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("applyOps canceled error = %v, want context.Canceled", err)
		}
		if store.rollbackCtxCanceled || !store.rollbackCtxDeadline {
			t.Fatalf("rollback ctx canceled=%v deadline=%v; want fresh bounded context", store.rollbackCtxCanceled, store.rollbackCtxDeadline)
		}
		got, err := base.Get(context.Background(), permissionNamespace, "user:a")
		if err != nil || string(got) != "old" {
			t.Fatalf("overwritten key after rollback = (%q, %v), want old", got, err)
		}
		if got, err := base.Get(context.Background(), permissionNamespace, "user:b"); !errors.Is(err, state.ErrNotFound) {
			t.Fatalf("second key after canceled op = (%q, %v), want ErrNotFound", got, err)
		}
	})

	t.Run("rollback-failure-reports-partial-state", func(t *testing.T) {
		base := state.NewMemory()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		rollbackFailure := errors.New("injected rollback failure")
		store := &cancelAfterFirstPutStore{
			Store: base, cancel: cancel, cancelAfterPuts: 1,
			rollbackHook: func(op, namespace, key string) error {
				if op == "delete" {
					return rollbackFailure
				}
				return nil
			},
		}
		err := applyOps(ctx, store, ops)
		if !errors.Is(err, context.Canceled) || !errors.Is(err, rollbackFailure) {
			t.Fatalf("applyOps rollback failure error = %v, want context.Canceled + rollback failure", err)
		}
		for _, want := range []string{"rollback", "partial import state", permissionNamespace + "/user:a"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("applyOps rollback failure error = %v, want contains %q", err, want)
			}
		}
		got, getErr := base.Get(context.Background(), permissionNamespace, "user:a")
		if getErr != nil || string(got) != "v1" {
			t.Fatalf("partial state key after rollback failure = (%q, %v), want remaining v1", got, getErr)
		}
	})
}
