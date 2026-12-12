package main

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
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
	for i := 0; i < 2; i++ {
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
