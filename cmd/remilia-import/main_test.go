package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/builtin/permission"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/state/filestore"
	"github.com/KomeiDiSanXian/remilia/v2/state/sqlitestore"
)

func testDB(t *testing.T) *sql.DB {
	t.Helper()
	return testDBAt(t, filepath.Join(t.TempDir(), "bot.db"))
}

// testDBAt 在指定路径创建 v1 测试库，便于需要重复打开同一数据库的端到端测试。
func testDBAt(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	stmts := []string{
		`CREATE TABLE user_roles (id INTEGER PRIMARY KEY, user_id TEXT, role_name TEXT)`,
		`CREATE TABLE user_permissions (id INTEGER PRIMARY KEY, user_id TEXT, resource TEXT, action TEXT)`,
		`CREATE TABLE acl_config_models (id INTEGER PRIMARY KEY, mode INTEGER)`,
		`CREATE TABLE acl_entry_models (id INTEGER PRIMARY KEY, user_id TEXT, note TEXT)`,
		`INSERT INTO user_roles (user_id, role_name) VALUES ('u1', 'admin')`,
		`INSERT INTO user_permissions (user_id, resource, action) VALUES ('u1', 'command:weather', 'run')`,
		`INSERT INTO acl_config_models (id, mode) VALUES (1, 1)`,
		`INSERT INTO acl_entry_models (user_id, note) VALUES ('u2', 'spam')`,
	}
	for _, stmt := range stmts {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("exec %q: %v", stmt, err)
		}
	}
	return db
}

// emptyDB 只建表，不写入任何 v1 数据，供精确授权测试使用。
func emptyDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "bot.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	stmts := []string{
		`CREATE TABLE user_roles (id INTEGER PRIMARY KEY, user_id TEXT, role_name TEXT)`,
		`CREATE TABLE user_permissions (id INTEGER PRIMARY KEY, user_id TEXT, resource TEXT, action TEXT)`,
		`CREATE TABLE acl_config_models (id INTEGER PRIMARY KEY, mode INTEGER)`,
		`CREATE TABLE acl_entry_models (id INTEGER PRIMARY KEY, user_id TEXT, note TEXT)`,
	}
	for _, stmt := range stmts {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("exec %q: %v", stmt, err)
		}
	}
	return db
}

func execSQL(t *testing.T, db *sql.DB, stmt string) {
	t.Helper()
	if _, err := db.Exec(stmt); err != nil {
		t.Fatalf("exec %q: %v", stmt, err)
	}
}

// setACLMode 修改测试库的 v1 ACL 模式。
func setACLMode(t *testing.T, db *sql.DB, mode int) {
	t.Helper()
	if _, err := db.Exec(`UPDATE acl_config_models SET mode = ?`, mode); err != nil {
		t.Fatalf("update mode: %v", err)
	}
}

func TestLoadAndWrite(t *testing.T) {
	db := testDB(t)
	perms, err := loadPermissions(db)
	if err != nil {
		t.Fatalf("loadPermissions: %v", err)
	}
	if !perms["u1"]["admin"] || !perms["u1"]["command:weather:run"] {
		t.Fatalf("perms = %+v", perms)
	}
	// #263：精确 action 不能扩张成 resource:*。
	if perms["u1"]["command:weather:*"] {
		t.Fatalf("exact v1 action expanded to wildcard: %+v", perms)
	}
	acl, err := loadACL(db)
	if err != nil {
		t.Fatalf("loadACL: %v", err)
	}
	if acl.RawMode != 1 || acl.Mode != "blacklist" || acl.Entries["u2"] != "spam" {
		t.Fatalf("acl = %+v", acl)
	}

	dir := filepath.Join(t.TempDir(), "state")
	store, err := filestore.Open(filestore.Config{Dir: dir})
	if err != nil {
		t.Fatalf("filestore: %v", err)
	}
	ref := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	scoped := state.Scoped(store, ref.Key())
	if _, _, err := writeState(context.Background(), scoped, perms, acl); err != nil {
		t.Fatalf("writeState: %v", err)
	}
	raw, err := scoped.Get(context.Background(), "permission", "user:u1")
	if err != nil || !strings.Contains(string(raw), `"admin"`) {
		t.Fatalf("permission state = %s %v", raw, err)
	}
	raw, err = scoped.Get(context.Background(), "acl", "mode")
	if err != nil || string(raw) != "blacklist" {
		t.Fatalf("acl mode state = %s %v", raw, err)
	}
	raw, err = scoped.Get(context.Background(), "acl", "user:u2")
	if err != nil {
		t.Fatalf("acl user state: %v", err)
	}
	var entry aclStateEntry
	if err := jsonx.Unmarshal(raw, &entry); err != nil || entry.Remark != "spam" {
		t.Fatalf("acl user entry = %s %v", raw, err)
	}
}

func TestExpandV1Role(t *testing.T) {
	super := expandV1Role("superadmin")
	found := false
	for _, p := range super {
		if p == "*" {
			found = true
		}
	}
	if !found {
		t.Fatalf("superadmin should expand to wildcard, got %v", super)
	}
	if got := expandV1Role("moderator"); len(got) < 2 || got[0] != "moderator" {
		t.Fatalf("moderator expansion = %v", got)
	}
	if got := expandV1Role("custom-role"); len(got) != 1 || got[0] != "custom-role" {
		t.Fatalf("unknown role should be preserved, got %v", got)
	}
}

// TestModeratorExpandsToChatAdmin 覆盖 #222：v1 moderator 必须获得
// v2 的 chat-admin，才能继续使用 /mute、/kick、/warn，同时保留细粒度授权。
func TestModeratorExpandsToChatAdmin(t *testing.T) {
	got := expandV1Role("moderator")
	set := make(map[string]bool, len(got))
	for _, p := range got {
		set[p] = true
	}
	if !set["chat-admin"] {
		t.Fatalf("moderator should expand to chat-admin, got %v", got)
	}
	if set["admin"] || set["owner"] || set["*"] {
		t.Fatalf("moderator must not become account-wide admin, got %v", got)
	}
	for _, want := range []string{"moderator", "message:delete", "message:pin", "user:mute", "user:kick", "command:use"} {
		if !set[want] {
			t.Fatalf("moderator lost granular grant %q: %v", want, got)
		}
	}
}

// TestLoadACLDisabledModeKeepsEntriesInactive 覆盖 #165：v1 关闭模式下仍然
// 导入名单与 mode=disabled，名单保留但不参与拦截（可用于日后恢复模式）。
func TestLoadACLDisabledModeKeepsEntriesInactive(t *testing.T) {
	db := testDB(t)
	setACLMode(t, db, 0)
	acl, err := loadACL(db)
	if err != nil {
		t.Fatalf("loadACL: %v", err)
	}
	if acl.RawMode != 0 || acl.Mode != "disabled" {
		t.Fatalf("disabled ACL mode=%q raw=%d", acl.Mode, acl.RawMode)
	}
	if len(acl.Entries) != 1 || acl.Entries["u2"] != "spam" || acl.Unmapped != 0 {
		t.Fatalf("disabled ACL entries = %+v unmapped=%d", acl.Entries, acl.Unmapped)
	}
}

// TestLoadACLWhitelistMapped 覆盖 #165：v1 白名单模式必须映射为
// mode=whitelist 并保留条目，不能跳过（否则会默认放开访问）。
func TestLoadACLWhitelistMapped(t *testing.T) {
	db := testDB(t)
	setACLMode(t, db, 2)
	acl, err := loadACL(db)
	if err != nil {
		t.Fatalf("loadACL: %v", err)
	}
	if acl.RawMode != 2 || acl.Mode != "whitelist" {
		t.Fatalf("whitelist ACL mode=%q raw=%d", acl.Mode, acl.RawMode)
	}
	if len(acl.Entries) != 1 || acl.Entries["u2"] != "spam" {
		t.Fatalf("whitelist ACL entries = %+v", acl.Entries)
	}
}

// TestLoadACLRejectsUnknownMode 覆盖 #165：未知模式必须显式报错，而不是
// 静默导入成默认开放。
func TestLoadACLRejectsUnknownMode(t *testing.T) {
	db := testDB(t)
	setACLMode(t, db, 3)
	if _, err := loadACL(db); err == nil || !strings.Contains(err.Error(), "not supported") {
		t.Fatalf("unknown mode error = %v", err)
	}
}

// TestLoadACLWithoutNoteColumn 验证旧库缺少 note 字段时仍可导入用户。
func TestLoadACLWithoutNoteColumn(t *testing.T) {
	db := testDB(t)
	for _, stmt := range []string{
		`DROP TABLE acl_entry_models`,
		`CREATE TABLE acl_entry_models (id INTEGER PRIMARY KEY, user_id TEXT)`,
		`INSERT INTO acl_entry_models (user_id) VALUES ('u9')`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("exec %q: %v", stmt, err)
		}
	}
	acl, err := loadACL(db)
	if err != nil {
		t.Fatalf("loadACL: %v", err)
	}
	if len(acl.Entries) != 1 {
		t.Fatalf("entries = %+v", acl.Entries)
	}
	if _, ok := acl.Entries["u9"]; !ok {
		t.Fatalf("u9 missing from entries: %+v", acl.Entries)
	}
}

// readACLState 返回 acl 命名空间下 key -> 原始值。
func readACLState(t *testing.T, store state.Store, ref identity.AccountRef) map[string]string {
	t.Helper()
	items, err := state.Scoped(store, ref.Key()).List(context.Background(), "acl", "", 0)
	if err != nil {
		t.Fatalf("list acl state: %v", err)
	}
	out := make(map[string]string, len(items))
	for _, item := range items {
		out[item.Key] = string(item.Value)
	}
	return out
}

// TestRunImportsWhitelistIdempotently 覆盖 #165 的端到端导入：白名单模式
// 写入 mode=whitelist，条目与备注写入 state，重复执行不改变结果。
func TestRunImportsWhitelistIdempotently(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "bot.db")
	db := testDBAt(t, dbPath)
	setACLMode(t, db, 2)
	if err := db.Close(); err != nil {
		t.Fatalf("close v1 db: %v", err)
	}
	stateDir := filepath.Join(t.TempDir(), "state")
	ref := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	args := []string{"-db", dbPath, "-account", ref.Key(), "-state-dir", stateDir}

	var first map[string]string
	for i := range 2 {
		var out, errOut bytes.Buffer
		if err := runWith(args, &out, &errOut); err != nil {
			t.Fatalf("run %d: %v (stderr=%s)", i, err, errOut.String())
		}
		if !strings.Contains(out.String(), "acl_mode=whitelist") {
			t.Fatalf("run %d output = %s", i, out.String())
		}
		store, err := filestore.Open(filestore.Config{Dir: stateDir})
		if err != nil {
			t.Fatalf("reopen state: %v", err)
		}
		got := readACLState(t, store, ref)
		if i == 0 {
			first = got
			continue
		}
		if len(got) != len(first) {
			t.Fatalf("acl state after rerun = %v, want %v", got, first)
		}
		for key, want := range first {
			if got[key] != want {
				t.Fatalf("acl state %q after rerun = %q, want %q", key, got[key], want)
			}
		}
	}

	if got := first["mode"]; got != "whitelist" {
		t.Fatalf("persisted mode = %q, want whitelist", got)
	}
	var entry aclStateEntry
	if err := jsonx.Unmarshal([]byte(first["user:u2"]), &entry); err != nil {
		t.Fatalf("decode acl entry: %v", err)
	}
	if entry.Remark != "spam" {
		t.Fatalf("acl remark = %q, want spam", entry.Remark)
	}
	if len(first) != 2 {
		t.Fatalf("acl state keys = %v, want mode + user:u2", first)
	}
}

// TestDryRunPrintsACLSummary 覆盖 #165：dry-run 必须报告模式、每类数量与
// mapped/unmapped 汇总，并且不写任何 state。
func TestDryRunPrintsACLSummary(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "bot.db")
	db := testDBAt(t, dbPath)
	setACLMode(t, db, 2)
	for _, stmt := range []string{
		`INSERT INTO acl_entry_models (user_id, note) VALUES ('u3', '')`,
		`INSERT INTO acl_entry_models (user_id, note) VALUES ('', 'broken')`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("exec %q: %v", stmt, err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close v1 db: %v", err)
	}
	stateDir := filepath.Join(t.TempDir(), "state")
	var out, errOut bytes.Buffer
	if err := runWith([]string{
		"-db", dbPath, "-account", "t/p/a", "-state-dir", stateDir, "-dry-run",
	}, &out, &errOut); err != nil {
		t.Fatalf("dry-run: %v (stderr=%s)", err, errOut.String())
	}
	report := out.String()
	for _, want := range []string{
		"users=1",
		"acl_mode=whitelist",
		"acl_users=2",
		"acl_unmapped=1",
		"acl: v1_mode=2 mode=whitelist entries=2 mapped=2 unmapped=1",
		"  u2: spam",
		"  u3",
		"u1: admin",
	} {
		if !strings.Contains(report, want) {
			t.Fatalf("dry-run report missing %q:\n%s", want, report)
		}
	}
	if entries, err := filepath.Glob(filepath.Join(stateDir, "*.json")); err != nil || len(entries) != 0 {
		t.Fatalf("dry-run wrote state files: %v %v", entries, err)
	}
}

// TestLoadACLWithoutModeConfig 覆盖 #165：v1 没有 ACL 模式记录时名单本来
// 不生效，导入器必须跳过条目且不写 mode，避免历史条目在 v2 默认黑名单下
// 变成拒绝项。
func TestLoadACLWithoutModeConfig(t *testing.T) {
	db := testDB(t)
	if _, err := db.Exec(`DROP TABLE acl_config_models`); err != nil {
		t.Fatalf("drop acl config: %v", err)
	}
	acl, err := loadACL(db)
	if err != nil {
		t.Fatalf("loadACL: %v", err)
	}
	if acl.HasMode || acl.Mode != "disabled" {
		t.Fatalf("mode without config = %q has=%v", acl.Mode, acl.HasMode)
	}
	if len(acl.Entries) != 0 || acl.Unmapped != 1 {
		t.Fatalf("entries without mode config = %+v unmapped=%d", acl.Entries, acl.Unmapped)
	}

	dir := filepath.Join(t.TempDir(), "state")
	store, err := filestore.Open(filestore.Config{Dir: dir})
	if err != nil {
		t.Fatalf("filestore: %v", err)
	}
	ref := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	scoped := state.Scoped(store, ref.Key())
	if _, _, err := writeState(context.Background(), scoped, nil, acl); err != nil {
		t.Fatalf("writeState: %v", err)
	}
	if _, err := scoped.Get(context.Background(), "acl", "mode"); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("mode should not be written without v1 config: %v", err)
	}
}

// TestImporterPreservesExactV1Permissions 覆盖 #263：
// v1 的 admin:manage 必须保持精确授予，不能变成 v2 的账号级 admin。
func TestImporterPreservesExactV1Permissions(t *testing.T) {
	db := emptyDB(t)
	execSQL(t, db, `INSERT INTO user_permissions (user_id, resource, action) VALUES ('u1', 'admin', 'manage')`)
	execSQL(t, db, `INSERT INTO user_permissions (user_id, resource, action) VALUES ('u1', 'command:weather', 'run')`)
	perms, err := loadPermissions(db)
	if err != nil {
		t.Fatalf("loadPermissions: %v", err)
	}
	if perms["u1"]["admin:manage"] != true || perms["u1"]["command:weather:run"] != true {
		t.Fatalf("exact grants missing: %+v", perms)
	}
	if perms["u1"]["admin"] || perms["u1"]["admin:*"] || perms["u1"]["command:weather:*"] {
		t.Fatalf("exact v1 action expanded to wildcard/account admin: %+v", perms)
	}
	store := state.NewMemory()
	if _, _, err := writeState(context.Background(), store, perms, aclSnapshot{}); err != nil {
		t.Fatalf("writeState: %v", err)
	}
	raw, err := store.Get(context.Background(), permissionNamespace, "user:u1")
	if err != nil {
		t.Fatalf("get state: %v", err)
	}
	for _, forbidden := range []string{`"admin"`, `"admin:*"`, `"command:weather:*"`} {
		if strings.Contains(string(raw), forbidden) {
			t.Fatalf("state contains synthesized grant %s: %s", forbidden, raw)
		}
	}
	p := newPermissionPlugin(t, store)
	ev := event.Event{Sender: event.User{ID: "u1"}}
	if p.Authorize(context.Background(), ev, "admin") {
		t.Fatal("v1 admin:manage must not authorize account admin")
	}
	if p.Authorize(context.Background(), ev, "admin:kick") {
		t.Fatal("v1 admin:manage must not authorize admin:kick")
	}
	if !p.Authorize(context.Background(), ev, "admin:manage") {
		t.Fatal("exact v1 grant should still authorize itself")
	}
	if !p.Authorize(context.Background(), ev, "command:weather:run") {
		t.Fatal("exact v1 command grant should still authorize")
	}
}

// TestImporterPreservesStarColonStar 覆盖 #263：v1 {*,*} 必须映射为 v2 的 "*"。
func TestImporterPreservesStarColonStar(t *testing.T) {
	db := emptyDB(t)
	execSQL(t, db, `INSERT INTO user_permissions (user_id, resource, action) VALUES ('star', '*', '*')`)
	perms, err := loadPermissions(db)
	if err != nil {
		t.Fatalf("loadPermissions: %v", err)
	}
	if !perms["star"]["*"] {
		t.Fatalf("v1 {*,*} should map to v2 *: %+v", perms)
	}
	if perms["star"]["*:*"] {
		t.Fatalf("v1 {*,*} must not stay inert as *:*: %+v", perms)
	}
	store := state.NewMemory()
	if _, _, err := writeState(context.Background(), store, perms, aclSnapshot{}); err != nil {
		t.Fatalf("writeState: %v", err)
	}
	p := newPermissionPlugin(t, store)
	ev := event.Event{Sender: event.User{ID: "star"}}
	for _, want := range []string{"admin", "owner", "chat-admin", "command:weather", "message:delete"} {
		if !p.Authorize(context.Background(), ev, want) {
			t.Fatalf("v1 superadmin-equivalent grant should authorize %q", want)
		}
	}
}

// TestImportRerunPreservesV2Grants 覆盖 #269：重跑不能删除 v2 新授权。
func TestImportRerunPreservesV2Grants(t *testing.T) {
	ctx := context.Background()
	perms := map[string]map[string]bool{"u1": {"admin": true}}
	store := state.NewMemory()
	if _, _, err := writeState(ctx, store, perms, aclSnapshot{}); err != nil {
		t.Fatalf("first import: %v", err)
	}
	addStoreGrant(t, store, "u1", "trusted")
	if _, _, err := writeState(ctx, store, perms, aclSnapshot{}); err != nil {
		t.Fatalf("rerun: %v", err)
	}
	set := readStoreSet(t, store, permissionNamespace, "user:u1")
	if !set["admin"] || !set["trusted"] {
		t.Fatalf("rerun lost v2 grant: %+v", set)
	}
}

// TestImportRerunDoesNotResurrectRevokedV1Grant 覆盖 #269：
// 在 v2 撤销过的 v1 授权不能在重跑后复活。
func TestImportRerunDoesNotResurrectRevokedV1Grant(t *testing.T) {
	ctx := context.Background()
	perms := map[string]map[string]bool{"u1": {"admin": true, "trusted": true}}
	store := state.NewMemory()
	if _, _, err := writeState(ctx, store, perms, aclSnapshot{}); err != nil {
		t.Fatalf("first import: %v", err)
	}
	removeStoreGrant(t, store, "u1", "admin")
	if _, _, err := writeState(ctx, store, perms, aclSnapshot{}); err != nil {
		t.Fatalf("rerun: %v", err)
	}
	set := readStoreSet(t, store, permissionNamespace, "user:u1")
	if set["admin"] {
		t.Fatalf("revoked v1 grant resurrected: %+v", set)
	}
	if !set["trusted"] {
		t.Fatalf("unrelated grant lost: %+v", set)
	}
}

// failAfterStore 允许前 remaining 次 Put 成功，之后返回错误。
type failAfterStore struct {
	state.Store
	remaining int
}

func (s *failAfterStore) Put(ctx context.Context, namespace, key string, value []byte, opts ...state.Opt) error {
	if s.remaining <= 0 {
		return errors.New("boom")
	}
	s.remaining--
	return s.Store.Put(ctx, namespace, key, value, opts...)
}

// TestWriteStateRollsBackOnFailure 保证写入失败时不会留下部分 state。
func TestWriteStateRollsBackOnFailure(t *testing.T) {
	ctx := context.Background()
	base := state.NewMemory()
	store := &failAfterStore{Store: base, remaining: 1}
	perms := map[string]map[string]bool{
		"u1": {"admin": true},
		"u2": {"trusted": true},
	}
	if _, _, err := writeState(ctx, store, perms, aclSnapshot{}); err == nil {
		t.Fatal("expected write failure")
	}
	items, err := base.List(ctx, permissionNamespace, "", 0)
	if err != nil {
		t.Fatalf("list permission: %v", err)
	}
	if len(items) != 0 {
		t.Fatalf("partial permission state after failed import: %+v", items)
	}
}

func newPermissionPlugin(t *testing.T, store state.Store) *permission.Plugin {
	t.Helper()
	reg := plugin.NewRegistry()
	if err := reg.Register(permission.New); err != nil {
		t.Fatalf("Register permission: %v", err)
	}
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	h, err := plugin.NewHost(plugin.HostConfig{
		Scope: plugin.ScopeAccount, Account: &account, Registry: reg, Engine: engine.New(), State: store,
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = h.Stop(context.Background()) })
	inst, ok := h.Get("permission")
	if !ok {
		t.Fatal("permission instance missing")
	}
	return inst.(*permission.Plugin)
}

func readStoreSet(t *testing.T, store state.Store, namespace, key string) map[string]bool {
	t.Helper()
	raw, err := store.Get(context.Background(), namespace, key)
	if err != nil {
		t.Fatalf("get %s/%s: %v", namespace, key, err)
	}
	var list []string
	if err := jsonx.Unmarshal(raw, &list); err != nil {
		t.Fatalf("decode %s/%s: %v", namespace, key, err)
	}
	set := make(map[string]bool, len(list))
	for _, item := range list {
		set[item] = true
	}
	return set
}

func putStoreSet(t *testing.T, store state.Store, namespace, key string, set map[string]bool) {
	t.Helper()
	raw, err := marshalStringSet(set)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if err := store.Put(context.Background(), namespace, key, raw); err != nil {
		t.Fatalf("put %s/%s: %v", namespace, key, err)
	}
}

func addStoreGrant(t *testing.T, store state.Store, user, perm string) {
	t.Helper()
	set := readStoreSet(t, store, permissionNamespace, "user:"+user)
	set[perm] = true
	putStoreSet(t, store, permissionNamespace, "user:"+user, set)
}

func removeStoreGrant(t *testing.T, store state.Store, user, perm string) {
	t.Helper()
	set := readStoreSet(t, store, permissionNamespace, "user:"+user)
	delete(set, perm)
	putStoreSet(t, store, permissionNamespace, "user:"+user, set)
}

// TestCustomRoleReportUnmapped 覆盖 #166：v1 自定义角色必须在 dry-run
// 报告中显式列为 unmapped，同时保留角色分配供后续定义接管。
func TestCustomRoleReportUnmapped(t *testing.T) {
	db := testDB(t)
	if _, err := db.Exec(`INSERT INTO user_roles (user_id, role_name) VALUES ('u3', 'VIP')`); err != nil {
		t.Fatalf("insert custom role: %v", err)
	}
	plan, err := loadImport(db)
	if err != nil {
		t.Fatalf("loadImport: %v", err)
	}
	if !plan.customRoles["vip"] {
		t.Fatalf("custom roles = %+v", plan.customRoles)
	}
	if !plan.userRoles["u3"]["vip"] {
		t.Fatalf("role assignments = %+v", plan.userRoles)
	}
	if plan.perms["u3"]["vip"] {
		t.Fatalf("custom role must not become a bare permission grant: %+v", plan.perms["u3"])
	}
	if plan.userRoles["u1"]["admin"] {
		t.Fatal("v1 built-in admin should expand instead of becoming a v2 role assignment")
	}

	lines, mapped, unmapped := roleReportLines(plan, nil)
	if mapped != 0 || unmapped != 1 {
		t.Fatalf("mapped=%d unmapped=%d lines=%v", mapped, unmapped, lines)
	}
	if len(lines) != 1 || !strings.Contains(lines[0], "unmapped (define it in plugins.permission.roles)") {
		t.Fatalf("role report = %v", lines)
	}
}

// TestReservedCustomRoleIsNotEscalated 覆盖 #166 的安全边界：
// v1 自定义角色名恰好是 v2 内置名或通配时，不能写成角色分配或裸授权，
// 否则 "owner"/"*" 会被静默提升为 owner/全局权限。
func TestReservedCustomRoleIsNotEscalated(t *testing.T) {
	db := testDB(t)
	if _, err := db.Exec(`INSERT INTO user_roles (user_id, role_name) VALUES ('u3', 'owner'), ('u4', '*')`); err != nil {
		t.Fatalf("insert reserved roles: %v", err)
	}
	plan, err := loadImport(db)
	if err != nil {
		t.Fatalf("loadImport: %v", err)
	}
	for _, name := range []string{"owner", "*"} {
		if !plan.customRoles[name] || !plan.reservedRoles[name] {
			t.Fatalf("reserved role %q not reported: custom=%+v reserved=%+v", name, plan.customRoles, plan.reservedRoles)
		}
	}
	if plan.userRoles["u3"]["owner"] || plan.userRoles["u4"]["*"] {
		t.Fatalf("reserved roles must not be written as assignments: %+v", plan.userRoles)
	}
	if plan.perms["u3"]["owner"] || plan.perms["u4"]["*"] {
		t.Fatalf("reserved roles must not become grants: %+v", plan.perms)
	}
	if !plan.reservedUsers["owner"]["u3"] || !plan.reservedUsers["*"]["u4"] {
		t.Fatalf("reserved users = %+v", plan.reservedUsers)
	}
	lines, mapped, unmapped := roleReportLines(plan, nil)
	if mapped != 0 || unmapped != 2 {
		t.Fatalf("mapped=%d unmapped=%d lines=%v", mapped, unmapped, lines)
	}
	for _, line := range lines {
		if !strings.Contains(line, "unmapped (define it in plugins.permission.roles)") ||
			!strings.Contains(line, "cannot be imported safely") ||
			!strings.Contains(line, "users: u") {
			t.Fatalf("reserved role report = %v", lines)
		}
	}
}

// TestBuiltinRolesKeepExpansions 确认内置角色不会被当成自定义角色上报。
func TestBuiltinRolesKeepExpansions(t *testing.T) {
	db := testDB(t)
	if _, err := db.Exec(`INSERT INTO user_roles (user_id, role_name) VALUES ('u4', 'superadmin'), ('u5', 'moderator')`); err != nil {
		t.Fatalf("insert builtin roles: %v", err)
	}
	plan, err := loadImport(db)
	if err != nil {
		t.Fatalf("loadImport: %v", err)
	}
	if !plan.perms["u4"]["*"] {
		t.Fatalf("superadmin expansion missing: %+v", plan.perms["u4"])
	}
	if !plan.perms["u5"]["chat-admin"] || !plan.perms["u5"]["message:delete"] {
		t.Fatalf("moderator expansion missing: %+v", plan.perms["u5"])
	}
	for _, name := range []string{"superadmin", "moderator"} {
		if plan.customRoles[name] {
			t.Fatalf("builtin %s must not be reported as custom", name)
		}
	}
}

// TestCustomRoleMappedAndWritten 覆盖 -roles 文件定义后的映射与 state 写入。
func TestCustomRoleMappedAndWritten(t *testing.T) {
	db := testDB(t)
	if _, err := db.Exec(`INSERT INTO user_roles (user_id, role_name) VALUES ('u3', 'vip')`); err != nil {
		t.Fatalf("insert custom role: %v", err)
	}
	plan, err := loadImport(db)
	if err != nil {
		t.Fatalf("loadImport: %v", err)
	}
	rolesPath := filepath.Join(t.TempDir(), "roles.yaml")
	content := []byte("vip:\n  level: 2\n  permissions: [command:*, message:delete]\n")
	if err := os.WriteFile(rolesPath, content, 0o600); err != nil {
		t.Fatalf("write roles: %v", err)
	}
	defs, err := loadRoleDefinitions(rolesPath, nil)
	if err != nil {
		t.Fatalf("loadRoleDefinitions: %v", err)
	}
	lines, mapped, unmapped := roleReportLines(plan, defs)
	if mapped != 1 || unmapped != 0 {
		t.Fatalf("mapped=%d unmapped=%d lines=%v", mapped, unmapped, lines)
	}
	if len(lines) != 1 || !strings.Contains(lines[0], "mapped to level 2") {
		t.Fatalf("role report = %v", lines)
	}

	store := state.NewMemory()
	ctx := context.Background()
	users, roleUsers, aclUsers, err := writeImport(ctx, store, plan, defs, aclSnapshot{
		Entries: map[string]string{"u2": "spam"},
	})
	if err != nil {
		t.Fatalf("writeImport: %v", err)
	}
	if users != len(plan.perms) || roleUsers != 1 || aclUsers != 1 {
		t.Fatalf("written users=%d roles=%d acl=%d", users, roleUsers, aclUsers)
	}
	raw, err := store.Get(ctx, "permission", "role:vip")
	if err != nil {
		t.Fatalf("role state: %v", err)
	}
	var role roleDefinition
	if err := jsonx.Unmarshal(raw, &role); err != nil {
		t.Fatalf("unmarshal role: %v", err)
	}
	if role.Level != 2 || !strings.Contains(strings.Join(role.Permissions, ","), "command:*") {
		t.Fatalf("role state = %+v raw=%s", role, raw)
	}
	raw, err = store.Get(ctx, "permission", "roles:u3")
	if err != nil || !strings.Contains(string(raw), `"vip"`) {
		t.Fatalf("role assignment state = %s %v", raw, err)
	}
}

func TestRoleLevelFlag(t *testing.T) {
	var levels roleLevelFlags
	if err := levels.Set("vip=2"); err != nil {
		t.Fatalf("Set: %v", err)
	}
	if err := levels.Set("oops"); err == nil {
		t.Fatal("bad flag should fail")
	}
	defs, err := loadRoleDefinitions("", levels)
	if err != nil {
		t.Fatalf("loadRoleDefinitions: %v", err)
	}
	if defs["vip"].Level != 2 {
		t.Fatalf("defs = %+v", defs)
	}
	if _, err := loadRoleDefinitions("", roleLevelFlags{"admin": 2}); err == nil {
		t.Fatal("redefining v2 built-in role should fail")
	}
}

func TestParseAccount(t *testing.T) {
	ref, err := parseAccount("t/p/a")
	if err != nil || ref.Key() != "t/p/a" {
		t.Fatalf("ref = %+v %v", ref, err)
	}
	if _, err := parseAccount("bad"); err == nil {
		t.Fatal("bad account should fail")
	}
}

// openTestStateStore 按后端打开 v2 state，返回的 close 函数必须显式调用。
func openTestStateStore(t *testing.T, backend, dir string) (state.Store, func()) {
	t.Helper()
	switch backend {
	case "file":
		store, err := filestore.Open(filestore.Config{Dir: dir})
		if err != nil {
			t.Fatalf("open file state: %v", err)
		}
		return store, func() {}
	case "sqlite":
		store, err := sqlitestore.Open(sqlitestore.Config{Path: filepath.Join(dir, "state.db")})
		if err != nil {
			t.Fatalf("open sqlite state: %v", err)
		}
		return store, func() { _ = store.Close() }
	default:
		t.Fatalf("unsupported test backend %q", backend)
		return nil, nil
	}
}

// snapshotStateDir 返回目录下所有文件的相对路径 -> 长度+sha256，用于确认
// dry-run 没有创建或修改任何文件。目录不存在时返回空 map。
func snapshotStateDir(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := make(map[string]string)
	if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
		return out
	} else if err != nil {
		t.Fatalf("stat %s: %v", dir, err)
	}
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(raw)
		out[rel] = fmt.Sprintf("%d:%x", len(raw), sum)
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", dir, err)
	}
	return out
}

func readTestStateContents(t *testing.T, backend, dir string) map[string]string {
	t.Helper()
	store, closeStore := openTestStateStore(t, backend, dir)
	defer closeStore()
	scoped := state.Scoped(store, "t/p/a")
	ctx := context.Background()
	out := make(map[string]string)
	for _, namespace := range []string{permissionNamespace, importNamespace, aclNamespace, typeWelcome, typeCustomCommands, typeAutoresponder} {
		items, err := scoped.List(ctx, namespace, "", 0)
		if err != nil {
			t.Fatalf("list %s/%s: %v", backend, namespace, err)
		}
		for _, item := range items {
			out[namespace+"/"+item.Key] = string(item.Value)
		}
	}
	return out
}

// TestDryRunReportsRerunAddRemoveSkipDecisions 覆盖 #269：重跑 dry-run 必须
// 相对现有 v2 state 报告 add/remove/skip 决策，保留 v2-only 授权、不复活 v2
// 已撤销的 v1 授权，并且不修改/创建任何 state 文件（file 与 sqlite 后端）。
func TestDryRunReportsRerunAddRemoveSkipDecisions(t *testing.T) {
	for _, backend := range []string{"file", "sqlite"} {
		t.Run(backend, func(t *testing.T) {
			f := newLegacyFixture(t)
			firstOut, firstErr, err := runImportCLI(t, f.args("-state-backend", backend)...)
			if err != nil {
				t.Fatalf("first import: %v (stderr=%s stdout=%s)", err, firstErr, firstOut)
			}

			ctx := context.Background()
			store, closeStore := openTestStateStore(t, backend, f.stateDir)
			scoped := state.Scoped(store, "t/p/a")
			// v2-only grant
			addStoreGrant(t, scoped, "u1", "trusted")
			// 在 v2 撤销曾导入的 v1 grant，以及撤销一个 ACL 条目
			removeStoreGrant(t, scoped, "u1", "admin")
			if err := scoped.Delete(ctx, aclNamespace, "user:u2"); err != nil {
				t.Fatalf("delete acl u2: %v", err)
			}
			// v2-only ACL 条目
			if err := scoped.Put(ctx, aclNamespace, "user:v2only", []byte(`{"remark":"v2"}`)); err != nil {
				t.Fatalf("seed v2 acl entry: %v", err)
			}
			// legacy 冲突记录与 v2-only 规则
			if err := scoped.Put(ctx, typeWelcome, "global:welcome", []byte("v2 手工欢迎")); err != nil {
				t.Fatalf("seed welcome conflict: %v", err)
			}
			if err := scoped.Put(ctx, typeAutoresponder, "rule:auto-user", []byte(`{"id":"auto-user"}`)); err != nil {
				t.Fatalf("seed v2-only rule: %v", err)
			}
			closeStore()

			// 首次导入后 v1 新增授权：重跑 dry-run 应报告 add。
			db, err := sql.Open("sqlite", f.dbPath)
			if err != nil {
				t.Fatalf("open v1 db: %v", err)
			}
			execSQL(t, db, `INSERT INTO user_permissions (user_id, resource, action) VALUES ('u1', 'new', 'grant')`)
			if err := db.Close(); err != nil {
				t.Fatalf("close v1 db: %v", err)
			}

			before := snapshotStateDir(t, f.stateDir)
			stdout, stderr, err := runImportCLI(t, f.args("-state-backend", backend, "-dry-run")...)
			if err != nil {
				t.Fatalf("dry-run: %v (stderr=%s stdout=%s)", err, stderr, stdout)
			}
			for _, want := range []string{
				"decisions:",
				"remove=0",
				"preserved=",
				"decision: add namespace=permission key=user:u1 item=new:grant reason=missing-in-v2",
				"decision: skip namespace=permission key=user:u1 item=command:weather:run reason=already-in-v2",
				"decision: skip namespace=permission key=user:u1 item=admin reason=revoked-in-v2-not-resurrected",
				"decision: skip namespace=permission key=user:u1 item=trusted reason=preserved-v2-only",
				"decision: skip namespace=acl key=user:u2 item=u2 reason=deleted-in-v2-not-resurrected",
				"decision: skip namespace=acl key=user:v2only item=v2only reason=preserved-v2-only",
				"decision: skip namespace=welcome key=global:welcome item=__global__ reason=conflict-keep-v2",
				"conflict: welcome/global:welcome",
				"decision: skip namespace=autoresponder key=rule:auto-user reason=preserved-v2-only",
			} {
				if !strings.Contains(stdout, want) {
					t.Fatalf("dry-run report missing %q:\n%s", want, stdout)
				}
			}
			if after := snapshotStateDir(t, f.stateDir); !maps.Equal(before, after) {
				t.Fatalf("dry-run modified state:\nbefore=%v\nafter=%v", before, after)
			}

			// -force dry-run 应报告 overwrite 决策且仍不写入任何 state。
			forceOut, forceErr, err := runImportCLI(t, f.args("-state-backend", backend, "-dry-run", "-force")...)
			if err != nil {
				t.Fatalf("dry-run -force: %v (stderr=%s)", err, forceErr)
			}
			for _, want := range []string{
				"decision: overwrite namespace=welcome key=global:welcome item=__global__ reason=overwrite-with-force",
				"remove=0",
			} {
				if !strings.Contains(forceOut, want) {
					t.Fatalf("dry-run -force report missing %q:\n%s", want, forceOut)
				}
			}
			if strings.Contains(forceOut, "decision: skip namespace=welcome key=global:welcome item=__global__ reason=conflict-keep-v2") {
				t.Fatalf("dry-run -force still reports keep-v2 skip:\n%s", forceOut)
			}
			if after := snapshotStateDir(t, f.stateDir); !maps.Equal(before, after) {
				t.Fatalf("dry-run -force modified state:\nbefore=%v\nafter=%v", before, after)
			}

			// 全新 state 目录的 dry-run 不得创建任何文件或目录。
			fresh := *f
			fresh.stateDir = filepath.Join(t.TempDir(), "fresh-state")
			freshOut, freshErr, err := runImportCLI(t, fresh.args("-state-backend", backend, "-dry-run")...)
			if err != nil {
				t.Fatalf("fresh dry-run: %v (stderr=%s)", err, freshErr)
			}
			if !strings.Contains(freshOut, "decision: add namespace=permission key=user:u1 item=new:grant reason=missing-in-v2") {
				t.Fatalf("fresh dry-run missing add decision:\n%s", freshOut)
			}
			if snap := snapshotStateDir(t, fresh.stateDir); len(snap) != 0 {
				t.Fatalf("fresh dry-run wrote files: %v", snap)
			}
			if entries, err := os.ReadDir(fresh.stateDir); err == nil && len(entries) != 0 {
				t.Fatalf("fresh dry-run created entries: %v", entries)
			} else if err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("read fresh state dir: %v", err)
			}

			// 实际重跑两次：第二次必须是 no-op，v2-only 保留、已撤销 v1 授权不复活。
			if out, errOut, err := runImportCLI(t, f.args("-state-backend", backend)...); err != nil {
				t.Fatalf("rerun 1: %v (stderr=%s stdout=%s)", err, errOut, out)
			}
			snap1 := readTestStateContents(t, backend, f.stateDir)
			if out, errOut, err := runImportCLI(t, f.args("-state-backend", backend)...); err != nil {
				t.Fatalf("rerun 2: %v (stderr=%s stdout=%s)", err, errOut, out)
			}
			snap2 := readTestStateContents(t, backend, f.stateDir)
			if !maps.Equal(snap1, snap2) {
				t.Fatalf("second rerun changed state:\nfirst=%v\nsecond=%v", snap1, snap2)
			}

			store, closeStore = openTestStateStore(t, backend, f.stateDir)
			defer closeStore()
			scoped = state.Scoped(store, "t/p/a")
			set := readStoreSet(t, scoped, permissionNamespace, "user:u1")
			if !set["trusted"] || !set["new:grant"] || !set["command:weather:run"] {
				t.Fatalf("expected grants missing after rerun: %+v", set)
			}
			if set["admin"] {
				t.Fatalf("revoked v1 grant resurrected after rerun: %+v", set)
			}
			gotWelcome, err := scoped.Get(ctx, typeWelcome, "global:welcome")
			if err != nil || string(gotWelcome) != "v2 手工欢迎" {
				t.Fatalf("legacy conflict overwritten: %q %v", gotWelcome, err)
			}
			gotMode, err := scoped.Get(ctx, aclNamespace, "mode")
			if err != nil || string(gotMode) != "blacklist" {
				t.Fatalf("acl mode = %q %v", gotMode, err)
			}
			if _, err := scoped.Get(ctx, aclNamespace, "user:u2"); !errors.Is(err, state.ErrNotFound) {
				t.Fatalf("deleted v1 acl entry resurrected: %v", err)
			}
			if _, err := scoped.Get(ctx, aclNamespace, "user:v2only"); err != nil {
				t.Fatalf("v2-only acl entry lost: %v", err)
			}
		})
	}
}

// TestImportACLModeMismatchDoesNotInvertEntries 覆盖 #347：当现有 v2 acl/mode
// 与 v1 模式不一致时拒绝合并，汇总打印实际生效的 v2 模式，且不写入任何
// 反向语义的 acl/user:* 条目（覆盖 blacklist↔whitelist/disabled）。
func TestImportACLModeMismatchDoesNotInvertEntries(t *testing.T) {
	cases := []struct {
		name    string
		v1Mode  int
		v2Mode  string
		v1Entry string
	}{
		{"whitelist-v1-on-blacklist-v2", 2, "blacklist", "allowed-user"},
		{"blacklist-v1-on-whitelist-v2", 1, "whitelist", "denied-user"},
		{"disabled-v1-on-blacklist-v2", 0, "blacklist", "disabled-user"},
		{"whitelist-v1-on-disabled-v2", 2, "disabled", "allowed-user"},
		{"blacklist-v1-on-disabled-v2", 1, "disabled", "denied-user"},
		{"disabled-v1-on-whitelist-v2", 0, "whitelist", "disabled-user"},
	}
	for _, backend := range []string{"file", "sqlite"} {
		for _, tc := range cases {
			t.Run(backend+"/"+tc.name, func(t *testing.T) {
				base := t.TempDir()
				dbPath := filepath.Join(base, "bot.db")
				db := testDBAt(t, dbPath)
				setACLMode(t, db, tc.v1Mode)
				execSQL(t, db, `DELETE FROM acl_entry_models`)
				execSQL(t, db, fmt.Sprintf(`INSERT INTO acl_entry_models (user_id, note) VALUES ('%s', 'v1')`, tc.v1Entry))
				if err := db.Close(); err != nil {
					t.Fatalf("close v1 db: %v", err)
				}
				stateDir := filepath.Join(base, "state")
				ctx := context.Background()
				store, closeStore := openTestStateStore(t, backend, stateDir)
				scoped := state.Scoped(store, "t/p/a")
				if err := scoped.Put(ctx, aclNamespace, "mode", []byte(tc.v2Mode)); err != nil {
					t.Fatalf("seed v2 acl mode: %v", err)
				}
				if err := scoped.Put(ctx, aclNamespace, "user:v2only", []byte(`{"remark":"v2"}`)); err != nil {
					t.Fatalf("seed v2 acl entry: %v", err)
				}
				closeStore()

				args := []string{
					"-db", dbPath,
					"-account", "t/p/a",
					"-state-dir", stateDir,
					"-state-backend", backend,
					"-types", "permission,acl",
				}
				before := snapshotStateDir(t, stateDir)

				dryOut, dryErr, err := runImportCLI(t, append(append([]string(nil), args...), "-dry-run")...)
				if err == nil || !strings.Contains(err.Error(), "acl mode mismatch") {
					t.Fatalf("dry-run mismatch error = %v (stdout=%s stderr=%s)", err, dryOut, dryErr)
				}
				if !strings.Contains(dryOut, "acl_mode="+tc.v2Mode) {
					t.Fatalf("dry-run summary must print effective mode %q:\n%s", tc.v2Mode, dryOut)
				}
				if strings.Contains(dryOut, "acl_mode="+modeNameForTest(tc.v1Mode)) {
					t.Fatalf("dry-run summary printed v1 mode instead of effective mode:\n%s", dryOut)
				}
				if after := snapshotStateDir(t, stateDir); !maps.Equal(before, after) {
					t.Fatalf("dry-run mismatch modified state:\nbefore=%v\nafter=%v", before, after)
				}

				stdout, stderr, err := runImportCLI(t, args...)
				if err == nil || !strings.Contains(err.Error(), "acl mode mismatch") {
					t.Fatalf("mismatch error = %v (stdout=%s stderr=%s)", err, stdout, stderr)
				}
				if !strings.Contains(stdout, "acl_mode="+tc.v2Mode) {
					t.Fatalf("summary must print effective mode %q:\n%s", tc.v2Mode, stdout)
				}
				if strings.Contains(stdout, "acl_mode="+modeNameForTest(tc.v1Mode)) {
					t.Fatalf("summary printed v1 mode instead of effective mode:\n%s", stdout)
				}
				if after := snapshotStateDir(t, stateDir); !maps.Equal(before, after) {
					t.Fatalf("mismatch import modified state:\nbefore=%v\nafter=%v", before, after)
				}

				store, closeStore = openTestStateStore(t, backend, stateDir)
				defer closeStore()
				scoped = state.Scoped(store, "t/p/a")
				rawMode, err := scoped.Get(ctx, aclNamespace, "mode")
				if err != nil || string(rawMode) != tc.v2Mode {
					t.Fatalf("persisted mode = %q %v, want %q", rawMode, err, tc.v2Mode)
				}
				if _, err := scoped.Get(ctx, aclNamespace, "user:"+tc.v1Entry); !errors.Is(err, state.ErrNotFound) {
					t.Fatalf("mismatched import created inverted acl entry %q: %v", tc.v1Entry, err)
				}
				if _, err := scoped.Get(ctx, aclNamespace, "user:v2only"); err != nil {
					t.Fatalf("v2-only acl entry lost: %v", err)
				}
			})
		}
	}
}

func modeNameForTest(mode int) string {
	switch mode {
	case 0:
		return "disabled"
	case 1:
		return "blacklist"
	case 2:
		return "whitelist"
	default:
		return "unknown"
	}
}

// TestImportRejectsMissingSQLiteDatabase 覆盖 #348：缺失/空/无请求表的 v1
// SQLite 必须以可操作错误失败，只读打开且绝不创建新数据库。
func TestImportRejectsMissingSQLiteDatabase(t *testing.T) {
	for _, dryRun := range []bool{false, true} {
		t.Run(fmt.Sprintf("dry-run=%t", dryRun), func(t *testing.T) {
			base := t.TempDir()
			stateDir := filepath.Join(base, "state")
			runArgs := func(dbPath string) []string {
				args := []string{
					"-db", dbPath,
					"-account", "t/p/a",
					"-state-dir", stateDir,
					"-types", "permission,acl",
				}
				if dryRun {
					args = append(args, "-dry-run")
				}
				return args
			}
			assertStateAbsent := func() {
				t.Helper()
				if snap := snapshotStateDir(t, stateDir); len(snap) != 0 {
					t.Fatalf("failed import wrote state: %v", snap)
				}
			}

			missing := filepath.Join(base, "missing.db")
			out, _, err := runImportCLI(t, runArgs(missing)...)
			if err == nil || !strings.Contains(err.Error(), "does not exist") {
				t.Fatalf("missing db error = %v (stdout=%s)", err, out)
			}
			if _, statErr := os.Stat(missing); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("missing db was created: %v", statErr)
			}
			assertStateAbsent()

			empty := filepath.Join(base, "empty.db")
			if err := os.WriteFile(empty, nil, 0o600); err != nil {
				t.Fatalf("write empty db: %v", err)
			}
			out, _, err = runImportCLI(t, runArgs(empty)...)
			if err == nil || !strings.Contains(err.Error(), "empty") {
				t.Fatalf("empty db error = %v (stdout=%s)", err, out)
			}
			if info, statErr := os.Stat(empty); statErr != nil || info.Size() != 0 {
				t.Fatalf("empty db was modified: info=%v err=%v", info, statErr)
			}
			assertStateAbsent()

			noTables := filepath.Join(base, "other.db")
			db, err := sql.Open("sqlite", noTables)
			if err != nil {
				t.Fatalf("open other db: %v", err)
			}
			if _, err := db.Exec(`CREATE TABLE unrelated (x INTEGER)`); err != nil {
				_ = db.Close()
				t.Fatalf("create unrelated table: %v", err)
			}
			if err := db.Close(); err != nil {
				t.Fatalf("close other db: %v", err)
			}
			before := snapshotStateDir(t, base)
			out, _, err = runImportCLI(t, runArgs(noTables)...)
			if err == nil || !strings.Contains(err.Error(), "none of the requested tables") {
				t.Fatalf("no requested tables error = %v (stdout=%s)", err, out)
			}
			if after := snapshotStateDir(t, base); !maps.Equal(before, after) {
				t.Fatalf("read-only open created/modified files:\nbefore=%v\nafter=%v", before, after)
			}
			assertStateAbsent()
		})
	}
}

// TestImportReservedRoleReturnsError 覆盖 #348：v1 保留名角色（如 owner）
// 在正常导入与 dry-run 中都必须导致非零错误。
func TestImportReservedRoleReturnsError(t *testing.T) {
	for _, dryRun := range []bool{false, true} {
		t.Run(fmt.Sprintf("dry-run=%t", dryRun), func(t *testing.T) {
			base := t.TempDir()
			dbPath := filepath.Join(base, "bot.db")
			db := testDBAt(t, dbPath)
			execSQL(t, db, `INSERT INTO user_roles (user_id, role_name) VALUES ('u9', 'owner')`)
			if err := db.Close(); err != nil {
				t.Fatalf("close v1 db: %v", err)
			}
			stateDir := filepath.Join(base, "state")
			args := []string{"-db", dbPath, "-account", "t/p/a", "-state-dir", stateDir, "-types", "permission"}
			if dryRun {
				args = append(args, "-dry-run")
			}
			stdout, stderr, err := runImportCLI(t, args...)
			if err == nil {
				t.Fatalf("reserved role must fail (stdout=%s stderr=%s)", stdout, stderr)
			}
			if !strings.Contains(err.Error(), "role report") || !strings.Contains(err.Error(), "owner") {
				t.Fatalf("reserved role error = %v", err)
			}
			if !strings.Contains(stdout, "role owner: unmapped") ||
				!strings.Contains(stdout, "role report: custom=1 mapped=0 unmapped=1") {
				t.Fatalf("reserved role report:\n%s", stdout)
			}
			if dryRun {
				if snap := snapshotStateDir(t, stateDir); len(snap) != 0 {
					t.Fatalf("failed dry-run wrote state: %v", snap)
				}
				return
			}
			store, closeStore := openTestStateStore(t, "file", stateDir)
			defer closeStore()
			if _, err := state.Scoped(store, "t/p/a").Get(context.Background(), permissionNamespace, "roles:u9"); !errors.Is(err, state.ErrNotFound) {
				t.Fatalf("reserved role assignment should not be written: %v", err)
			}
		})
	}
}

// TestImportUnmappedRoleReturnsError 覆盖 #348：未定义的自定义角色在正常
// 导入与 dry-run 中都必须导致非零错误，而不是静默退出 0。
func TestImportUnmappedRoleReturnsError(t *testing.T) {
	for _, dryRun := range []bool{false, true} {
		t.Run(fmt.Sprintf("dry-run=%t", dryRun), func(t *testing.T) {
			base := t.TempDir()
			dbPath := filepath.Join(base, "bot.db")
			db := testDBAt(t, dbPath)
			execSQL(t, db, `INSERT INTO user_roles (user_id, role_name) VALUES ('u9', 'vip')`)
			if err := db.Close(); err != nil {
				t.Fatalf("close v1 db: %v", err)
			}
			stateDir := filepath.Join(base, "state")
			args := []string{"-db", dbPath, "-account", "t/p/a", "-state-dir", stateDir, "-types", "permission"}
			if dryRun {
				args = append(args, "-dry-run")
			}
			stdout, stderr, err := runImportCLI(t, args...)
			if err == nil {
				t.Fatalf("unmapped role must fail (stdout=%s stderr=%s)", stdout, stderr)
			}
			if !strings.Contains(err.Error(), "role report") || !strings.Contains(err.Error(), "vip") {
				t.Fatalf("unmapped role error = %v", err)
			}
			if !strings.Contains(stdout, "role vip: unmapped (define it in plugins.permission.roles)") ||
				!strings.Contains(stdout, "role report: custom=1 mapped=0 unmapped=1") {
				t.Fatalf("unmapped role report:\n%s", stdout)
			}
			if dryRun {
				if snap := snapshotStateDir(t, stateDir); len(snap) != 0 {
					t.Fatalf("failed dry-run wrote state: %v", snap)
				}
				return
			}
			store, closeStore := openTestStateStore(t, "file", stateDir)
			defer closeStore()
			set := readStoreSet(t, state.Scoped(store, "t/p/a"), permissionNamespace, "roles:u9")
			if !set["vip"] {
				t.Fatalf("unmapped custom role assignment should remain for later role definition: %+v", set)
			}
		})
	}
}

// TestDryRunFailsOnCorruptStateStore 覆盖 #269 验证计划：已有损坏/不可读
// state 时 dry-run 必须报错且不写入任何内容。
func TestDryRunFailsOnCorruptStateStore(t *testing.T) {
	t.Run("file", func(t *testing.T) {
		base := t.TempDir()
		dbPath := filepath.Join(base, "bot.db")
		db := testDBAt(t, dbPath)
		if err := db.Close(); err != nil {
			t.Fatalf("close v1 db: %v", err)
		}
		stateDir := filepath.Join(base, "state")
		if err := os.MkdirAll(stateDir, 0o700); err != nil {
			t.Fatalf("mkdir state: %v", err)
		}
		sum := sha256.Sum256([]byte("t/p/a/" + permissionNamespace))
		corrupt := filepath.Join(stateDir, fmt.Sprintf("%x.json", sum[:16]))
		if err := os.WriteFile(corrupt, []byte("{not-json"), 0o600); err != nil {
			t.Fatalf("write corrupt state: %v", err)
		}
		before := snapshotStateDir(t, stateDir)
		_, _, err := runImportCLI(t,
			"-db", dbPath, "-account", "t/p/a", "-state-dir", stateDir,
			"-types", "permission", "-dry-run")
		if err == nil || !strings.Contains(err.Error(), "v2 state") {
			t.Fatalf("corrupt file state dry-run error = %v", err)
		}
		if after := snapshotStateDir(t, stateDir); !maps.Equal(before, after) {
			t.Fatalf("dry-run modified corrupt state:\nbefore=%v\nafter=%v", before, after)
		}
	})

	t.Run("sqlite", func(t *testing.T) {
		base := t.TempDir()
		dbPath := filepath.Join(base, "bot.db")
		db := testDBAt(t, dbPath)
		if err := db.Close(); err != nil {
			t.Fatalf("close v1 db: %v", err)
		}
		stateDir := filepath.Join(base, "state")
		if err := os.MkdirAll(stateDir, 0o700); err != nil {
			t.Fatalf("mkdir state: %v", err)
		}
		if err := os.WriteFile(filepath.Join(stateDir, "state.db"), []byte("not a database"), 0o600); err != nil {
			t.Fatalf("write corrupt state db: %v", err)
		}
		before := snapshotStateDir(t, stateDir)
		_, _, err := runImportCLI(t,
			"-db", dbPath, "-account", "t/p/a", "-state-dir", stateDir,
			"-state-backend", "sqlite", "-types", "permission", "-dry-run")
		if err == nil || !strings.Contains(err.Error(), "v2 sqlite state") {
			t.Fatalf("corrupt sqlite state dry-run error = %v", err)
		}
		if after := snapshotStateDir(t, stateDir); !maps.Equal(before, after) {
			t.Fatalf("dry-run modified corrupt sqlite state:\nbefore=%v\nafter=%v", before, after)
		}
	})
}
