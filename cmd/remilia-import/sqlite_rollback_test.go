package main

import (
	"context"
	"errors"
	"maps"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

func seedSQLiteRollbackState(t *testing.T, scoped state.Store) (context.Context, *importPlan, map[string]roleDefinition, aclSnapshot) {
	t.Helper()
	ctx := context.Background()
	putSet := func(namespace, key string, values ...string) {
		t.Helper()
		set := make(map[string]bool, len(values))
		for _, value := range values {
			set[value] = true
		}
		raw, err := marshalStringSet(set)
		if err != nil {
			t.Fatalf("marshal %s/%s: %v", namespace, key, err)
		}
		if err := scoped.Put(ctx, namespace, key, raw); err != nil {
			t.Fatalf("seed %s/%s: %v", namespace, key, err)
		}
	}
	putSet(permissionNamespace, "user:u1", "admin", "existing")
	putSet(importNamespace, "user:u1", "admin")
	putSet(importNamespace, "roledef", "legacy")
	putSet(permissionNamespace, "roles:u1", "legacy")
	putSet(importNamespace, "roles:u1", "legacy")
	if err := scoped.Put(ctx, aclNamespace, "mode", []byte("whitelist")); err != nil {
		t.Fatalf("seed acl mode: %v", err)
	}
	if err := scoped.Put(ctx, importNamespace, "acl-mode", []byte("blacklist")); err != nil {
		t.Fatalf("seed import acl mode: %v", err)
	}
	putSet(importNamespace, "acl", "old")
	if err := scoped.Put(ctx, aclNamespace, "user:v2only", []byte(`{"remark":"v2"}`)); err != nil {
		t.Fatalf("seed v2only: %v", err)
	}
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
	return ctx, plan, roles, acl
}

// TestWriteImportSQLiteRollbackPersistsAcrossReopen 覆盖 #401：真实 SQLite
// 后端在最终阶段写入失败时必须完整回滚，且重新打开数据库后仍保持导入前快照。
func TestWriteImportSQLiteRollbackPersistsAcrossReopen(t *testing.T) {
	dir := t.TempDir()
	store, closeStore := openTestStateStore(t, "sqlite", dir)
	ref := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	scoped := state.Scoped(store, ref.Key())
	ctx, plan, roles, acl := seedSQLiteRollbackState(t, scoped)
	namespaces := []string{permissionNamespace, importNamespace, aclNamespace}
	before := snapshotStateNamespaces(t, ctx, scoped, namespaces...)
	if len(before) == 0 {
		t.Fatal("sqlite seed snapshot is empty")
	}

	fault := &failOnPutStore{Store: scoped, namespace: importNamespace, key: "acl"}
	if _, _, _, err := writeImport(ctx, fault, plan, roles, acl); err == nil ||
		!strings.Contains(err.Error(), "injected write failure") {
		t.Fatalf("writeImport error = %v, want injected failure", err)
	}
	if !fault.failed {
		t.Fatal("fault injection point was not reached")
	}
	after := snapshotStateNamespaces(t, ctx, scoped, namespaces...)
	if !maps.Equal(before, after) {
		t.Fatalf("sqlite rollback did not restore snapshot:\nbefore=%v\nafter=%v", before, after)
	}
	closeStore()

	reopened, closeReopened := openTestStateStore(t, "sqlite", dir)
	defer closeReopened()
	reopenedScoped := state.Scoped(reopened, ref.Key())
	persisted := snapshotStateNamespaces(t, ctx, reopenedScoped, namespaces...)
	if !maps.Equal(before, persisted) {
		t.Fatalf("sqlite persisted partial state after failed import:\nbefore=%v\npersisted=%v", before, persisted)
	}
}

// TestWriteImportSQLiteCancellationRollsBack 覆盖 #401：SQLite 后端写入阶段
// 遇到取消上下文时同样不得留下部分提交。
func TestWriteImportSQLiteCancellationRollsBack(t *testing.T) {
	dir := t.TempDir()
	store, closeStore := openTestStateStore(t, "sqlite", dir)
	defer closeStore()
	ref := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	scoped := state.Scoped(store, ref.Key())
	ctx, plan, roles, acl := seedSQLiteRollbackState(t, scoped)
	namespaces := []string{permissionNamespace, importNamespace, aclNamespace}
	before := snapshotStateNamespaces(t, ctx, scoped, namespaces...)

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	_, _, _, err := writeImport(canceled, &failOnPutStore{Store: scoped, namespace: "\x00never", key: "never"}, plan, roles, acl)
	if err == nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("writeImport canceled = %v, want context.Canceled", err)
	}
	after := snapshotStateNamespaces(t, context.Background(), scoped, namespaces...)
	if !maps.Equal(before, after) {
		t.Fatalf("canceled sqlite import changed state:\nbefore=%v\nafter=%v", before, after)
	}
}
