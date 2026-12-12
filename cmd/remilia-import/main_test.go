package main

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/state/filestore"
)

func testDB(t *testing.T) *sql.DB {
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

func TestLoadAndWrite(t *testing.T) {
	db := testDB(t)
	perms, err := loadPermissions(db)
	if err != nil {
		t.Fatalf("loadPermissions: %v", err)
	}
	if !perms["u1"]["admin"] || !perms["u1"]["command:weather:run"] || !perms["u1"]["command:weather:*"] {
		t.Fatalf("perms = %+v", perms)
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

func TestParseAccount(t *testing.T) {
	ref, err := parseAccount("t/p/a")
	if err != nil || ref.Key() != "t/p/a" {
		t.Fatalf("ref = %+v %v", ref, err)
	}
	if _, err := parseAccount("bad"); err == nil {
		t.Fatal("bad account should fail")
	}
}
