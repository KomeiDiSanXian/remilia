package main

import (
	"context"
	"database/sql"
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
	db := openDB(t)
	stmts := []string{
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

func openDB(t *testing.T) *sql.DB {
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

func TestLoadAndWrite(t *testing.T) {
	db := testDB(t)
	perms, err := loadPermissions(db)
	if err != nil {
		t.Fatalf("loadPermissions: %v", err)
	}
	if !perms["u1"]["admin"] || !perms["u1"]["command:weather:run"] {
		t.Fatalf("perms = %+v", perms)
	}
	if perms["u1"]["command:weather:*"] {
		t.Fatalf("exact v1 action must not become wildcard: %+v", perms)
	}
	users, mode, err := loadACL(db)
	if err != nil {
		t.Fatalf("loadACL: %v", err)
	}
	if mode != 1 || !users["u2"] {
		t.Fatalf("acl = %+v mode=%d", users, mode)
	}

	dir := filepath.Join(t.TempDir(), "state")
	store, err := filestore.Open(filestore.Config{Dir: dir})
	if err != nil {
		t.Fatalf("filestore: %v", err)
	}
	ref := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	scoped := state.Scoped(store, ref.Key())
	if _, _, err := writeState(context.Background(), scoped, perms, users); err != nil {
		t.Fatalf("writeState: %v", err)
	}
	raw, err := scoped.Get(context.Background(), "permission", "user:u1")
	if err != nil || !strings.Contains(string(raw), `"admin"`) {
		t.Fatalf("permission state = %s %v", raw, err)
	}
	if strings.Contains(string(raw), `"command:weather:*"`) {
		t.Fatalf("wildcard written for exact action: %s", raw)
	}
	raw, err = scoped.Get(context.Background(), "acl", "user:u2")
	if err != nil || string(raw) != "1" {
		t.Fatalf("acl state = %s %v", raw, err)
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

func TestLoadACLDisabledModeSkipsEntries(t *testing.T) {
	db := testDB(t)
	if _, err := db.Exec(`UPDATE acl_config_models SET mode = 0`); err != nil {
		t.Fatalf("update mode: %v", err)
	}
	users, mode, err := loadACL(db)
	if err != nil {
		t.Fatalf("loadACL: %v", err)
	}
	if mode != 0 || len(users) != 0 {
		t.Fatalf("disabled ACL imported users=%v mode=%d", users, mode)
	}
}

// TestImporterPreservesExactV1Permissions 覆盖 #263：
// v1 的 admin:manage 必须保持精确授予，不能变成 v2 的账号级 admin。
func TestImporterPreservesExactV1Permissions(t *testing.T) {
	db := openDB(t)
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
	if _, _, err := writeState(context.Background(), store, perms, nil); err != nil {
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
	db := openDB(t)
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
	if _, _, err := writeState(context.Background(), store, perms, nil); err != nil {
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

// TestImportAbortsOnV1ACLWhitelist 覆盖 #264：mode=2 必须整体中止，
// 不得写入任何 v2 state（包括同一批权限）。
func TestImportAbortsOnV1ACLWhitelist(t *testing.T) {
	db := openDB(t)
	execSQL(t, db, `INSERT INTO acl_config_models (id, mode) VALUES (1, 2)`)
	execSQL(t, db, `INSERT INTO acl_entry_models (user_id, note) VALUES ('u2', 'allow')`)
	execSQL(t, db, `INSERT INTO user_permissions (user_id, resource, action) VALUES ('u1', 'admin', 'manage')`)
	acl, err := loadACLData(db)
	if err != nil {
		t.Fatalf("loadACLData: %v", err)
	}
	if acl.Mode != 2 || !acl.Entries["u2"] {
		t.Fatalf("acl = %+v", acl)
	}
	if err := acl.validate(); err == nil || !strings.Contains(err.Error(), "whitelist") {
		t.Fatalf("mode 2 validate = %v, want whitelist abort", err)
	}
	if _, mode, err := loadACL(db); mode != 2 || err == nil {
		t.Fatalf("loadACL mode 2 = %d, %v; want explicit error", mode, err)
	}
	perms, err := loadPermissions(db)
	if err != nil {
		t.Fatalf("loadPermissions: %v", err)
	}
	store := state.NewMemory()
	var out strings.Builder
	printACLReport(&out, acl)
	if _, err := applyImport(context.Background(), store, perms, acl, false, &out); err == nil {
		t.Fatal("mode 2 import must abort")
	}
	for _, ns := range []string{permissionNamespace, aclNamespace, importNamespace} {
		items, err := store.List(context.Background(), ns, "", 0)
		if err != nil {
			t.Fatalf("list %s: %v", ns, err)
		}
		if len(items) != 0 {
			t.Fatalf("partial state in %s after abort: %+v", ns, items)
		}
	}
	if !strings.Contains(out.String(), "UNMAPPED") {
		t.Fatalf("dry-run report missing unmapped ACL entries: %q", out.String())
	}
}

// TestImportACLModes 覆盖 #264 对 mode 0/1/2 的处理。
func TestImportACLModes(t *testing.T) {
	perms := map[string]map[string]bool{"u1": {"admin": true}}
	cases := []struct {
		name       string
		acl        aclData
		wantErr    bool
		wantDenied bool
	}{
		{"disabled", aclData{Mode: 0, Entries: map[string]bool{"u2": true}}, false, false},
		{"blacklist", aclData{Mode: 1, Entries: map[string]bool{"u2": true}}, false, true},
		{"whitelist", aclData{Mode: 2, Entries: map[string]bool{"u2": true}}, true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := state.NewMemory()
			_, err := applyImport(context.Background(), store, perms, tc.acl, false, &strings.Builder{})
			if tc.wantErr {
				if err == nil {
					t.Fatal("expected import error")
				}
				items, _ := store.List(context.Background(), permissionNamespace, "", 0)
				if len(items) != 0 {
					t.Fatalf("whitelist abort wrote permission state: %+v", items)
				}
				return
			}
			if err != nil {
				t.Fatalf("applyImport: %v", err)
			}
			exists, err := keyExists(context.Background(), store, aclNamespace, "user:u2")
			if err != nil {
				t.Fatalf("keyExists: %v", err)
			}
			if exists != tc.wantDenied {
				t.Fatalf("acl user:u2 exists = %v, want %v", exists, tc.wantDenied)
			}
		})
	}
}

// TestImportRerunPreservesV2Grants 覆盖 #269：重跑不能删除 v2 新授权。
func TestImportRerunPreservesV2Grants(t *testing.T) {
	ctx := context.Background()
	perms := map[string]map[string]bool{"u1": {"admin": true}}
	store := state.NewMemory()
	if _, err := applyImport(ctx, store, perms, aclData{Mode: 0}, false, &strings.Builder{}); err != nil {
		t.Fatalf("first import: %v", err)
	}
	addStoreGrant(t, store, "u1", "trusted")
	if _, err := applyImport(ctx, store, perms, aclData{Mode: 0}, false, &strings.Builder{}); err != nil {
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
	if _, err := applyImport(ctx, store, perms, aclData{Mode: 0}, false, &strings.Builder{}); err != nil {
		t.Fatalf("first import: %v", err)
	}
	removeStoreGrant(t, store, "u1", "admin")
	if _, err := applyImport(ctx, store, perms, aclData{Mode: 0}, false, &strings.Builder{}); err != nil {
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

// TestImportDryRunDoesNotWrite 覆盖 #269 的 dry-run 决策报告。
func TestImportDryRunDoesNotWrite(t *testing.T) {
	ctx := context.Background()
	perms := map[string]map[string]bool{"u1": {"admin": true}}
	store := state.NewMemory()
	var out strings.Builder
	report, err := applyImport(ctx, store, perms, aclData{Mode: 1, Entries: map[string]bool{"u2": true}}, true, &out)
	if err != nil {
		t.Fatalf("applyImport: %v", err)
	}
	if report.PermissionAdded != 1 || report.ACLAdded != 1 {
		t.Fatalf("report = %+v", report)
	}
	for _, ns := range []string{permissionNamespace, aclNamespace, importNamespace} {
		items, _ := store.List(ctx, ns, "", 0)
		if len(items) != 0 {
			t.Fatalf("dry-run wrote %s: %+v", ns, items)
		}
	}
	for _, want := range []string{"add [admin]", "acl: add [u2]"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("dry-run output %q missing %q", out.String(), want)
		}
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

func TestParseAccount(t *testing.T) {
	ref, err := parseAccount("t/p/a")
	if err != nil || ref.Key() != "t/p/a" {
		t.Fatalf("ref = %+v %v", ref, err)
	}
	if _, err := parseAccount("bad"); err == nil {
		t.Fatal("bad account should fail")
	}
}
