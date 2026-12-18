package main

import (
	"context"
	"errors"
	"maps"
	"path/filepath"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/state/sqlitestore"
)

// failOnPutOnce399 fails the first Put matching namespace/key, allowing
// rollback Puts/Deletes afterwards.
type failOnPutOnce399 struct {
	state.Store
	namespace string
	key       string
	failed    bool
}

func (s *failOnPutOnce399) Put(ctx context.Context, namespace, key string, value []byte, opts ...state.Opt) error {
	if !s.failed && namespace == s.namespace && key == s.key {
		s.failed = true
		return errors.New("injected sqlite write failure")
	}
	return s.Store.Put(ctx, namespace, key, value, opts...)
}

func snapshotImportNamespaces399(t *testing.T, ctx context.Context, scoped state.Store, namespaces ...string) map[string]string {
	t.Helper()
	out := make(map[string]string)
	for _, ns := range namespaces {
		items, err := scoped.List(ctx, ns, "", 0)
		if err != nil {
			t.Fatalf("list %s: %v", ns, err)
		}
		for _, item := range items {
			out[ns+"/"+item.Key] = string(item.Value)
		}
	}
	return out
}

func seedState399(t *testing.T, ctx context.Context, scoped state.Store, namespace, key, value string) {
	t.Helper()
	if err := scoped.Put(ctx, namespace, key, []byte(value)); err != nil {
		t.Fatalf("seed %s/%s: %v", namespace, key, err)
	}
}

func crossStagePlan399() (*importPlan, map[string]roleDefinition, aclSnapshot, []*legacyReport) {
	plan := &importPlan{
		perms: map[string]map[string]bool{
			"u1": {"admin": true, "fresh": true},
			"u2": {"new": true},
		},
		userRoles: map[string]map[string]bool{
			"u1": {"vip": true},
			"u3": {"vip": true},
		},
	}
	roles := map[string]roleDefinition{
		"vip": {Name: "vip", Level: 2, Permissions: []string{"command:*"}},
	}
	acl := aclSnapshot{
		HasMode: true,
		Mode:    "whitelist",
		RawMode: 2,
		Entries: map[string]string{"a1": "first", "a2": "second"},
	}
	reports := []*legacyReport{
		{
			Type: typeWelcome,
			Writes: []legacyWrite{
				{Namespace: typeWelcome, Key: "global:welcome", Value: []byte("v1 new welcome"), Record: legacyGlobalGroupID},
				{Namespace: typeWelcome, Key: "chat:g1:welcome", Value: []byte("g1 welcome"), Record: "g1"},
			},
		},
		{
			Type: typeCustomCommands,
			Writes: []legacyWrite{
				{Namespace: typeCustomCommands, Key: "rule:cc-old", Value: []byte(`{"id":"cc-old","name":"old","response":"updated"}`), Record: "old"},
				{Namespace: typeCustomCommands, Key: "rule:cc-new", Value: []byte(`{"id":"cc-new","name":"greet","response":"hi"}`), Record: "greet"},
			},
		},
	}
	return plan, roles, acl, reports
}

// TestImportSQLiteLegacyPartialFailureRollsBackAllStages covers the multi-stage
// SQLite import path: permission/ACL and legacy writes share a single atomic
// operation list; failure on a later customcommands write must restore every
// overwritten or newly-added key across permission, ACL and legacy namespaces,
// and the restored state must survive reopening the SQLite store.
func TestImportSQLiteLegacyPartialFailureRollsBackAllStages(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "state.db")
	store, err := sqlitestore.Open(sqlitestore.Config{Path: dbPath})
	if err != nil {
		t.Fatalf("sqlitestore.Open: %v", err)
	}
	ref := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	scoped := state.Scoped(store, ref.Key())
	namespaces := []string{permissionNamespace, importNamespace, aclNamespace, typeWelcome, typeCustomCommands}

	seedState399(t, ctx, scoped, permissionNamespace, "user:u1", `["admin","existing"]`)
	seedState399(t, ctx, scoped, importNamespace, "user:u1", `["admin"]`)
	seedState399(t, ctx, scoped, aclNamespace, "mode", "whitelist")
	seedState399(t, ctx, scoped, importNamespace, "acl-mode", "blacklist")
	seedState399(t, ctx, scoped, importNamespace, "acl", `["old"]`)
	seedState399(t, ctx, scoped, aclNamespace, "user:v2only", `{"remark":"v2"}`)
	seedState399(t, ctx, scoped, typeWelcome, "global:welcome", "v2 old welcome")
	seedState399(t, ctx, scoped, typeCustomCommands, "rule:cc-old", `{"id":"cc-old","name":"old","response":"old"}`)
	before := snapshotImportNamespaces399(t, ctx, scoped, namespaces...)

	plan, roles, acl, reports := crossStagePlan399()
	fault := &failOnPutOnce399{Store: scoped, namespace: typeCustomCommands, key: "rule:cc-new"}
	_, _, _, _, err = writeImportAndLegacy(ctx, fault, plan, roles, acl, reports, true)
	if err == nil || !fault.failed {
		t.Fatalf("writeImportAndLegacy error = %v, failed-%s=%v; want injected failure at customcommands/rule:cc-new", err, typeCustomCommands, fault.failed)
	}
	after := snapshotImportNamespaces399(t, ctx, scoped, namespaces...)
	if !maps.Equal(before, after) {
		t.Fatalf("rollback did not restore pre-import SQLite snapshot:\nbefore=%v\nafter=%v", before, after)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("state.Close: %v", err)
	}

	reopened, err := sqlitestore.Open(sqlitestore.Config{Path: dbPath})
	if err != nil {
		t.Fatalf("sqlitestore reopen: %v", err)
	}
	defer reopened.Close()
	reopenedScoped := state.Scoped(reopened, ref.Key())
	reopenedSnap := snapshotImportNamespaces399(t, ctx, reopenedScoped, namespaces...)
	if !maps.Equal(before, reopenedSnap) {
		t.Fatalf("reopened SQLite state not rolled back:\nbefore=%v\nafter=%v", before, reopenedSnap)
	}

	// Success path on the same real SQLite store applies every stage; this also
	// proves the failure above was injected at the final customcommands write.
	users, roleUsers, aclUsers, written, err := writeImportAndLegacy(ctx, reopenedScoped, plan, roles, acl, reports, true)
	if err != nil {
		t.Fatalf("writeImportAndLegacy success: %v", err)
	}
	if users != 2 || roleUsers != 2 || aclUsers != 2 {
		t.Fatalf("counts users=%d roleUsers=%d aclUsers=%d, want 2/2/2", users, roleUsers, aclUsers)
	}
	if written[typeWelcome] != 2 || written[typeCustomCommands] != 2 {
		t.Fatalf("legacy written = %v, want welcome=2 customcommands=2", written)
	}
	final := snapshotImportNamespaces399(t, ctx, reopenedScoped, namespaces...)
	if final[permissionNamespace+"/user:u1"] != `["admin","existing","fresh"]` {
		t.Fatalf("permission/user:u1 = %q", final[permissionNamespace+"/user:u1"])
	}
	if final[permissionNamespace+"/role:vip"] == "" || final[permissionNamespace+"/roles:u3"] != `["vip"]` {
		t.Fatalf("role definitions/assignments not applied: %v", final)
	}
	if final[aclNamespace+"/mode"] != "whitelist" || final[aclNamespace+"/user:a1"] == "" || final[aclNamespace+"/user:a2"] == "" {
		t.Fatalf("ACL state not applied: mode=%q a1=%q a2=%q", final[aclNamespace+"/mode"], final[aclNamespace+"/user:a1"], final[aclNamespace+"/user:a2"])
	}
	if final[typeWelcome+"/global:welcome"] != "v1 new welcome" || final[typeWelcome+"/chat:g1:welcome"] != "g1 welcome" {
		t.Fatalf("welcome legacy state not applied: %q / %q", final[typeWelcome+"/global:welcome"], final[typeWelcome+"/chat:g1:welcome"])
	}
	if final[typeCustomCommands+"/rule:cc-old"] != `{"id":"cc-old","name":"old","response":"updated"}` ||
		final[typeCustomCommands+"/rule:cc-new"] != `{"id":"cc-new","name":"greet","response":"hi"}` {
		t.Fatalf("customcommands legacy state not applied: %q / %q", final[typeCustomCommands+"/rule:cc-old"], final[typeCustomCommands+"/rule:cc-new"])
	}
}
