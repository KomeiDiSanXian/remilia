package main

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/syndtr/goleveldb/leveldb"

	"github.com/KomeiDiSanXian/remilia/v2/builtin/autoresponder"
	"github.com/KomeiDiSanXian/remilia/v2/builtin/customcommands"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

// readStateForAccount 按后端打开状态并返回指定账号在 importer 写入命名空间下的快照。
func readStateForAccount(t *testing.T, backend, dir, accountKey string) map[string]string {
	t.Helper()
	store, closeStore := openTestStateStore(t, backend, dir)
	defer closeStore()
	scoped := state.Scoped(store, accountKey)
	ctx := context.Background()
	out := make(map[string]string)
	for _, namespace := range []string{
		permissionNamespace, importNamespace, aclNamespace,
		typeWelcome, typeCustomCommands, typeAutoresponder,
	} {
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

// TestRunImportsSQLiteStateAndReopens 覆盖 #394：-state-backend sqlite 必须把
// permission/ACL/legacy 数据写入 state.db，并且关闭后重新打开仍能读到完整结果。
func TestRunImportsSQLiteStateAndReopens(t *testing.T) {
	f := newLegacyFixture(t)
	f.stateDir = filepath.Join(t.TempDir(), "sqlite-state")
	stdout, stderr, err := runImportCLI(t, f.args("-state-backend", "sqlite")...)
	if err != nil {
		t.Fatalf("sqlite import: %v (stderr=%s stdout=%s)", err, stderr, stdout)
	}
	for _, want := range []string{
		"imported permissions=1 role_users=0 acl_users=1 acl_mode=blacklist welcome=2 customcommands=1 autoresponder=1",
	} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("sqlite import output missing %q:\n%s", want, stdout)
		}
	}
	dbPath := filepath.Join(f.stateDir, "state.db")
	info, err := os.Stat(dbPath)
	if err != nil || info.IsDir() || info.Size() == 0 {
		t.Fatalf("sqlite state.db missing/empty: info=%v err=%v", info, err)
	}
	if jsonFiles, err := filepath.Glob(filepath.Join(f.stateDir, "*.json")); err != nil || len(jsonFiles) != 0 {
		t.Fatalf("sqlite import wrote file-store JSON files: %v %v", jsonFiles, err)
	}

	first := readStateForAccount(t, "sqlite", f.stateDir, "t/p/a")
	if raw := first[permissionNamespace+"/user:u1"]; !strings.Contains(raw, `"admin"`) || !strings.Contains(raw, `"command:weather:run"`) {
		t.Fatalf("permission/user:u1 = %q", raw)
	}
	if got := first[aclNamespace+"/mode"]; got != "blacklist" {
		t.Fatalf("acl/mode = %q, want blacklist", got)
	}
	var entry aclStateEntry
	if err := jsonx.Unmarshal([]byte(first[aclNamespace+"/user:u2"]), &entry); err != nil || entry.Remark != "spam" {
		t.Fatalf("acl/user:u2 = %q decoded=%+v err=%v", first[aclNamespace+"/user:u2"], entry, err)
	}
	if got := first[typeWelcome+"/global:welcome"]; got != "全局欢迎 {user}" {
		t.Fatalf("welcome/global:welcome = %q", got)
	}
	var customRule customcommands.Rule
	foundCustom := false
	var autoRule autoresponder.Rule
	foundAuto := false
	for key, value := range first {
		if strings.HasPrefix(key, typeCustomCommands+"/rule:cc-legacy-") {
			if err := jsonx.Unmarshal([]byte(value), &customRule); err != nil {
				t.Fatalf("decode customcommands state: %v", err)
			}
			foundCustom = true
		}
		if strings.HasPrefix(key, typeAutoresponder+"/rule:auto-legacy-") {
			if err := jsonx.Unmarshal([]byte(value), &autoRule); err != nil {
				t.Fatalf("decode autoresponder state: %v", err)
			}
			foundAuto = true
		}
	}
	if !foundCustom || customRule.Name != "greet" || customRule.Response != "你好 {user}" {
		t.Fatalf("customcommands rule = %+v found=%v", customRule, foundCustom)
	}
	if !foundAuto || autoRule.Pattern != "ping" || autoRule.Mode != autoresponder.ModeContains {
		t.Fatalf("autoresponder rule = %+v found=%v", autoRule, foundAuto)
	}

	// 再次导入必须幂等，且重新打开 sqlite 后仍得到同一快照。
	if out, errOut, err := runImportCLI(t, f.args("-state-backend", "sqlite")...); err != nil {
		t.Fatalf("sqlite rerun: %v (stderr=%s stdout=%s)", err, errOut, out)
	}
	second := readStateForAccount(t, "sqlite", f.stateDir, "t/p/a")
	if !maps.Equal(first, second) {
		t.Fatalf("sqlite rerun changed state:\nfirst=%v\nsecond=%v", first, second)
	}
}

// TestImportFileAndSQLiteBackendsProduceSameState 覆盖后端切换/一致性：同一份
// v1 数据分别导入 file 与 sqlite 后，逻辑快照必须完全一致。
func TestImportFileAndSQLiteBackendsProduceSameState(t *testing.T) {
	f := newLegacyFixture(t)
	fileDir := filepath.Join(t.TempDir(), "file-state")
	sqliteDir := filepath.Join(t.TempDir(), "sqlite-state")
	f.stateDir = fileDir
	if out, errOut, err := runImportCLI(t, f.args("-state-backend", "file")...); err != nil {
		t.Fatalf("file import: %v (stderr=%s stdout=%s)", err, errOut, out)
	}
	f.stateDir = sqliteDir
	if out, errOut, err := runImportCLI(t, f.args("-state-backend", "sqlite")...); err != nil {
		t.Fatalf("sqlite import: %v (stderr=%s stdout=%s)", err, errOut, out)
	}
	fileSnap := readStateForAccount(t, "file", fileDir, "t/p/a")
	sqliteSnap := readStateForAccount(t, "sqlite", sqliteDir, "t/p/a")
	if len(fileSnap) == 0 || !maps.Equal(fileSnap, sqliteSnap) {
		t.Fatalf("file/sqlite snapshots differ:\nfile=%v\nsqlite=%v", fileSnap, sqliteSnap)
	}
}

// TestRunImportsTwoAccountsIsolated 覆盖 #394：同一 file/sqlite state 目录下导入
// 两个账号时，权限、ACL、legacy 与导入清单都必须按账号前缀隔离，互不泄漏/覆盖。
func TestRunImportsTwoAccountsIsolated(t *testing.T) {
	for _, backend := range []string{"file", "sqlite"} {
		t.Run(backend, func(t *testing.T) {
			stateDir := filepath.Join(t.TempDir(), "shared-state")
			fA := newLegacyFixture(t)
			fA.stateDir = stateDir

			if out, errOut, err := runImportCLI(t, fA.args("-state-backend", backend)...); err != nil {
				t.Fatalf("import account A: %v (stderr=%s stdout=%s)", err, errOut, out)
			}
			snapA := readStateForAccount(t, backend, stateDir, "t/p/a")

			baseB := t.TempDir()
			dbPathB := filepath.Join(baseB, "bot-b.db")
			dbB := testDBAt(t, dbPathB)
			for _, stmt := range []string{
				`DELETE FROM user_roles`,
				`DELETE FROM user_permissions`,
				`DELETE FROM acl_entry_models`,
				`DELETE FROM acl_config_models`,
				`INSERT INTO user_roles (user_id, role_name) VALUES ('b1', 'moderator')`,
				`INSERT INTO user_permissions (user_id, resource, action) VALUES ('b1', 'other', 'read')`,
				`INSERT INTO acl_config_models (id, mode) VALUES (1, 2)`,
				`INSERT INTO acl_entry_models (user_id, note) VALUES ('b2', 'allow-b')`,
			} {
				execSQL(t, dbB, stmt)
			}
			if err := dbB.Close(); err != nil {
				t.Fatalf("close v1 B db: %v", err)
			}
			rootB := filepath.Join(baseB, "v1")
			created := time.Date(2025, 2, 3, 4, 5, 6, 0, time.UTC)
			writeLegacyLevelDB(t, filepath.Join(rootB, typeWelcome), map[string]*legacyGroupConfig{
				legacyGlobalGroupID: {WelcomeMessage: "B 全局欢迎 {user}", WelcomeEnabled: true, WelcomeSet: true},
			})
			writeLegacyLevelDB(t, filepath.Join(rootB, typeCustomCommands), map[string]legacyCommand{
				"bpong": {Name: "bpong", Response: "B pong", AuthorID: "7", Created: created},
			})
			writeLegacyLevelDB(t, filepath.Join(rootB, typeAutoresponder), legacyAutoresponderState{
				Rules: []autoresponder.LegacyRule{
					{ID: "1", Keyword: "bkeyword", Response: "breply", Mode: 0, CreatedAt: created},
				},
			})
			argsB := []string{
				"-db", dbPathB,
				"-account", "t/p/b",
				"-state-dir", stateDir,
				"-state-backend", backend,
				"-v1-kv-root", rootB,
			}
			if out, errOut, err := runImportCLI(t, argsB...); err != nil {
				t.Fatalf("import account B: %v (stderr=%s stdout=%s)", err, errOut, out)
			}
			snapB := readStateForAccount(t, backend, stateDir, "t/p/b")
			snapAAfter := readStateForAccount(t, backend, stateDir, "t/p/a")
			if !maps.Equal(snapA, snapAAfter) {
				t.Fatalf("account B import modified account A state:\nbefore=%v\nafter=%v", snapA, snapAAfter)
			}

			if got := snapA[aclNamespace+"/mode"]; got != "blacklist" {
				t.Fatalf("account A acl/mode = %q, want blacklist", got)
			}
			var aEntry aclStateEntry
			if err := jsonx.Unmarshal([]byte(snapA[aclNamespace+"/user:u2"]), &aEntry); err != nil || aEntry.Remark != "spam" {
				t.Fatalf("account A acl entry = %q decoded=%+v err=%v", snapA[aclNamespace+"/user:u2"], aEntry, err)
			}
			if got := snapA[typeWelcome+"/global:welcome"]; got != "全局欢迎 {user}" {
				t.Fatalf("account A welcome = %q", got)
			}
			if _, ok := snapA[aclNamespace+"/user:b2"]; ok {
				t.Fatalf("account A snapshot leaked account B ACL entry: %v", snapA)
			}
			if _, ok := snapA[permissionNamespace+"/user:b1"]; ok {
				t.Fatalf("account A snapshot leaked account B permission set: %v", snapA)
			}

			if got := snapB[aclNamespace+"/mode"]; got != "whitelist" {
				t.Fatalf("account B acl/mode = %q, want whitelist", got)
			}
			var bEntry aclStateEntry
			if err := jsonx.Unmarshal([]byte(snapB[aclNamespace+"/user:b2"]), &bEntry); err != nil || bEntry.Remark != "allow-b" {
				t.Fatalf("account B acl entry = %q decoded=%+v err=%v", snapB[aclNamespace+"/user:b2"], bEntry, err)
			}
			bPerms := snapB[permissionNamespace+"/user:b1"]
			if !strings.Contains(bPerms, `"other:read"`) || !strings.Contains(bPerms, `"chat-admin"`) {
				t.Fatalf("account B permission/user:b1 = %q", bPerms)
			}
			if strings.Contains(bPerms, `"admin"`) || strings.Contains(bPerms, `"command:weather:run"`) {
				t.Fatalf("account B permission leaked account A grants: %q", bPerms)
			}
			if _, ok := snapB[aclNamespace+"/user:u2"]; ok {
				t.Fatalf("account B snapshot leaked account A ACL entry: %v", snapB)
			}
			if _, ok := snapB[permissionNamespace+"/user:u1"]; ok {
				t.Fatalf("account B snapshot leaked account A permission set: %v", snapB)
			}
			if got := snapB[typeWelcome+"/global:welcome"]; got != "B 全局欢迎 {user}" {
				t.Fatalf("account B welcome = %q", got)
			}
			var bCustom customcommands.Rule
			foundBCustom := false
			var bAuto autoresponder.Rule
			foundBAuto := false
			for key, value := range snapB {
				if strings.HasPrefix(key, typeCustomCommands+"/rule:") {
					if err := jsonx.Unmarshal([]byte(value), &bCustom); err != nil {
						t.Fatalf("decode B customcommands: %v", err)
					}
					foundBCustom = true
				}
				if strings.HasPrefix(key, typeAutoresponder+"/rule:") {
					if err := jsonx.Unmarshal([]byte(value), &bAuto); err != nil {
						t.Fatalf("decode B autoresponder: %v", err)
					}
					foundBAuto = true
				}
			}
			if !foundBCustom || bCustom.Name != "bpong" || bCustom.Response != "B pong" {
				t.Fatalf("account B customcommands = %+v found=%v", bCustom, foundBCustom)
			}
			if !foundBAuto || bAuto.Pattern != "bkeyword" || bAuto.Reply != "breply" {
				t.Fatalf("account B autoresponder = %+v found=%v", bAuto, foundBAuto)
			}
		})
	}
}

func TestRunRejectsUnsupportedStateBackend(t *testing.T) {
	f := newLegacyFixture(t)
	for _, dryRun := range []bool{false, true} {
		t.Run("dry-run="+map[bool]string{true: "true", false: "false"}[dryRun], func(t *testing.T) {
			stateDir := filepath.Join(t.TempDir(), "state")
			f.stateDir = stateDir
			args := f.args("-state-backend", "bogus")
			if dryRun {
				args = append(args, "-dry-run")
			}
			stdout, _, err := runImportCLI(t, args...)
			if err == nil || !strings.Contains(err.Error(), "unsupported state backend") || !strings.Contains(err.Error(), "bogus") {
				t.Fatalf("error = %v (stdout=%s)", err, stdout)
			}
			if snap := snapshotStateDir(t, stateDir); len(snap) != 0 {
				t.Fatalf("unsupported backend wrote state: %v", snap)
			}
		})
	}
}

// failOnPutStore 在命中指定 namespace/key 的第一次 Put 时返回错误，之后放行
// （包括回滚时的 Put），用于验证失败注入点的后续恢复行为。
type failOnPutStore struct {
	state.Store
	namespace string
	key       string
	failed    bool
}

func (s *failOnPutStore) Put(ctx context.Context, namespace, key string, value []byte, opts ...state.Opt) error {
	if !s.failed && namespace == s.namespace && key == s.key {
		s.failed = true
		return errors.New("injected write failure")
	}
	return s.Store.Put(ctx, namespace, key, value, opts...)
}

func snapshotStateNamespaces(t *testing.T, ctx context.Context, scoped state.Store, namespaces ...string) map[string]string {
	t.Helper()
	out := make(map[string]string)
	for _, namespace := range namespaces {
		items, err := scoped.List(ctx, namespace, "", 0)
		if err != nil {
			t.Fatalf("list %s: %v", namespace, err)
		}
		for _, item := range items {
			out[namespace+"/"+item.Key] = string(item.Value)
		}
	}
	return out
}

func rollbackPlanAndSeed(t *testing.T) (context.Context, state.Store, *importPlan, map[string]roleDefinition, aclSnapshot) {
	t.Helper()
	ctx := context.Background()
	base := state.NewMemory()
	ref := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	scoped := state.Scoped(base, ref.Key())
	putSet := func(namespace, key string, values ...string) {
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
	putRaw := func(namespace, key string, value []byte) {
		if err := scoped.Put(ctx, namespace, key, value); err != nil {
			t.Fatalf("seed %s/%s: %v", namespace, key, err)
		}
	}
	putSet(permissionNamespace, "user:u1", "admin", "existing")
	putSet(importNamespace, "user:u1", "admin")
	putSet(importNamespace, "roledef", "legacy")
	putSet(permissionNamespace, "roles:u1", "legacy")
	putSet(importNamespace, "roles:u1", "legacy")
	putRaw(aclNamespace, "mode", []byte("whitelist"))
	putRaw(importNamespace, "acl-mode", []byte("blacklist"))
	putSet(importNamespace, "acl", "old")
	putRaw(aclNamespace, "user:v2only", []byte(`{"remark":"v2"}`))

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
	return ctx, base, plan, roles, acl
}

// TestWriteImportRollsBackAcrossStages 覆盖 #394：在 permission 授权、角色/分配、
// ACL mode 清单、ACL 条目及最终清单等不同阶段注入失败，必须恢复导入前完整快照。
func TestWriteImportRollsBackAcrossStages(t *testing.T) {
	targets := []struct {
		name      string
		namespace string
		key       string
	}{
		{"permission manifest stage", importNamespace, "user:u2"},
		{"role definition manifest stage", importNamespace, "roledef"},
		{"role assignment manifest stage", importNamespace, "roles:u3"},
		{"acl mode manifest stage", importNamespace, "acl-mode"},
		{"acl entry stage", aclNamespace, "user:a2"},
		{"final acl manifest stage", importNamespace, "acl"},
	}
	for _, target := range targets {
		t.Run(target.name, func(t *testing.T) {
			ctx, base, plan, roles, acl := rollbackPlanAndSeed(t)
			ref := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
			scoped := state.Scoped(base, ref.Key())
			namespaces := []string{permissionNamespace, importNamespace, aclNamespace}
			before := snapshotStateNamespaces(t, ctx, scoped, namespaces...)
			if got := before[permissionNamespace+"/user:u1"]; got != `["admin","existing"]` {
				t.Fatalf("seed permission/user:u1 = %q", got)
			}
			if got := before[aclNamespace+"/mode"]; got != "whitelist" {
				t.Fatalf("seed acl/mode = %q", got)
			}

			fault := &failOnPutStore{Store: scoped, namespace: target.namespace, key: target.key}
			_, _, _, err := writeImport(ctx, fault, plan, roles, acl)
			if err == nil || !strings.Contains(err.Error(), "injected write failure") {
				t.Fatalf("writeImport error = %v, want injected write failure", err)
			}
			if !fault.failed {
				t.Fatalf("failure target %s/%s was never written", target.namespace, target.key)
			}
			after := snapshotStateNamespaces(t, ctx, scoped, namespaces...)
			if !maps.Equal(before, after) {
				t.Fatalf("rollback did not restore snapshot:\nbefore=%v\nafter=%v", before, after)
			}
		})
	}
}

// TestWriteImportRollbackRestoresOverwrittenValues 覆盖 #394：最终阶段失败时，
// 不仅删除本次新增 key，还必须把被覆盖的旧授权、角色分配、清单与 ACL 清单恢复原值。
func TestWriteImportRollbackRestoresOverwrittenValues(t *testing.T) {
	ctx, base, plan, roles, acl := rollbackPlanAndSeed(t)
	ref := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	scoped := state.Scoped(base, ref.Key())
	fault := &failOnPutStore{Store: scoped, namespace: importNamespace, key: "acl"}
	if _, _, _, err := writeImport(ctx, fault, plan, roles, acl); err == nil || !strings.Contains(err.Error(), "injected write failure") {
		t.Fatalf("writeImport error = %v", err)
	}
	if !fault.failed {
		t.Fatal("final acl manifest write was not reached")
	}

	wantOld := map[string]string{
		permissionNamespace + "/user:u1":  `["admin","existing"]`,
		importNamespace + "/user:u1":      `["admin"]`,
		importNamespace + "/roledef":      `["legacy"]`,
		permissionNamespace + "/roles:u1": `["legacy"]`,
		importNamespace + "/roles:u1":     `["legacy"]`,
		aclNamespace + "/mode":            "whitelist",
		importNamespace + "/acl-mode":     "blacklist",
		importNamespace + "/acl":          `["old"]`,
		aclNamespace + "/user:v2only":     `{"remark":"v2"}`,
	}
	for key, want := range wantOld {
		namespace, name, _ := strings.Cut(key, "/")
		raw, err := scoped.Get(ctx, namespace, name)
		if err != nil || string(raw) != want {
			t.Fatalf("%s = %q (err=%v), want %q restored", key, raw, err, want)
		}
	}
	for _, key := range []string{
		permissionNamespace + "/user:u2",
		importNamespace + "/user:u2",
		permissionNamespace + "/role:vip",
		permissionNamespace + "/roles:u3",
		importNamespace + "/roles:u3",
		aclNamespace + "/user:a1",
		aclNamespace + "/user:a2",
	} {
		namespace, name, _ := strings.Cut(key, "/")
		if _, err := scoped.Get(ctx, namespace, name); !errors.Is(err, state.ErrNotFound) {
			t.Fatalf("new key %s survived rollback: %v", key, err)
		}
	}
}

func TestLoadRoleDefinitionsMalformedShapes(t *testing.T) {
	cases := []struct {
		name    string
		content string
		missing bool
		wantErr string
	}{
		{name: "missing file", missing: true, wantErr: "read roles file"},
		{name: "invalid yaml", content: "vip: [unterminated\n", wantErr: "roles file"},
		{name: "scalar root", content: "vip\n", wantErr: "want a role list or map"},
		{name: "missing level", content: "vip:\n  permissions: [a]\n", wantErr: "level is required"},
		{name: "non integer level", content: "vip:\n  level: high\n", wantErr: "level must be an integer"},
		{name: "negative level", content: "vip:\n  level: -1\n", wantErr: "level must be >= 0"},
		{name: "invalid role name", content: "\"bad name\":\n  level: 1\n", wantErr: "invalid role name"},
		{name: "wildcard role name", content: "\"*\":\n  level: 1\n", wantErr: "invalid role name"},
		{name: "builtin role", content: "admin:\n  level: 2\n", wantErr: "built in v2"},
		{name: "permissions wrong type", content: "vip:\n  level: 1\n  permissions: 123\n", wantErr: "permissions must be a list or string"},
		{name: "permissions non string item", content: "vip:\n  level: 1\n  permissions: [ok, 2]\n", wantErr: "permissions[1] must be a string"},
		{name: "duplicate normalized role", content: "- name: VIP\n  level: 1\n- name: vip\n  level: 2\n", wantErr: "duplicate role"},
		{name: "list entry missing name", content: "- level: 1\n", wantErr: "name is required"},
		{name: "unsupported definition type", content: "vip: [1, 2]\n", wantErr: "unsupported definition"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "roles.yaml")
			if tc.missing {
				path = filepath.Join(t.TempDir(), "missing-roles.yaml")
			} else if err := os.WriteFile(path, []byte(tc.content), 0o600); err != nil {
				t.Fatalf("WriteFile roles: %v", err)
			}
			if _, err := loadRoleDefinitions(path, nil); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %v, want contains %q", err, tc.wantErr)
			}
		})
	}
}

func TestLoadRoleDefinitionsShapesAndOverrides(t *testing.T) {
	listPath := filepath.Join(t.TempDir(), "roles.yaml")
	if err := os.WriteFile(listPath, []byte(`
- name: VIP
  level: "2"
  permissions: "message:delete, command:* command:*"
- name: helper
  level: 1
  permissions: [helper:use, alpha, helper:use]
`), 0o600); err != nil {
		t.Fatalf("WriteFile list roles: %v", err)
	}
	defs, err := loadRoleDefinitions(listPath, roleLevelFlags{"vip": 5})
	if err != nil {
		t.Fatalf("loadRoleDefinitions list: %v", err)
	}
	vip := defs["vip"]
	if vip.Name != "vip" || vip.Level != 5 {
		t.Fatalf("vip override = %+v", vip)
	}
	if got := strings.Join(vip.Permissions, ","); got != "command:*,message:delete" {
		t.Fatalf("vip permissions = %q", got)
	}
	helper := defs["helper"]
	if helper.Level != 1 || strings.Join(helper.Permissions, ",") != "alpha,helper:use" {
		t.Fatalf("helper = %+v", helper)
	}

	nestedPath := filepath.Join(t.TempDir(), "nested-roles.yaml")
	if err := os.WriteFile(nestedPath, []byte(`
roles:
  vip:
    level: 2
    permissions: [command:*, message:delete]
`), 0o600); err != nil {
		t.Fatalf("WriteFile nested roles: %v", err)
	}
	nested, err := loadRoleDefinitions(nestedPath, nil)
	if err != nil {
		t.Fatalf("loadRoleDefinitions nested: %v", err)
	}
	if nested["vip"].Level != 2 || strings.Join(nested["vip"].Permissions, ",") != "command:*,message:delete" {
		t.Fatalf("nested vip = %+v", nested["vip"])
	}
}

func TestRoleLevelFlagEdges(t *testing.T) {
	bad := []string{"vip", "=1", "vip=", "vip=abc", "vip=-1"}
	for _, raw := range bad {
		t.Run(raw, func(t *testing.T) {
			var levels roleLevelFlags
			if err := levels.Set(raw); err == nil {
				t.Fatalf("Set(%q) succeeded, want error", raw)
			}
		})
	}
	var levels roleLevelFlags
	if err := levels.Set(" VIP = 1 "); err != nil {
		t.Fatalf("Set trimmed VIP: %v", err)
	}
	if err := levels.Set("vip=3"); err != nil {
		t.Fatalf("Set override vip: %v", err)
	}
	if levels["vip"] != 3 || levels.String() != "vip=3" {
		t.Fatalf("levels = %v string=%q", levels, levels.String())
	}
}

func writeEmptyLegacyLevelDB(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	db, err := leveldb.OpenFile(dir, nil)
	if err != nil {
		t.Fatalf("open empty legacy leveldb: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close empty legacy leveldb: %v", err)
	}
}

// TestPlanLegacyMalformedSnapshotShapes 覆盖 #394：除截断 JSON 外的错误根类型、
// 错误字段类型、null 条目、非法群 ID/空命令以及“未写 state 键”的空快照边界。
func TestPlanLegacyMalformedSnapshotShapes(t *testing.T) {
	cases := []struct {
		name     string
		typeName string
		raw      string
		wantLine string
		plan     func(legacySource) (*legacyReport, error)
	}{
		{
			name:     "welcome wrong root",
			typeName: typeWelcome,
			raw:      `[]`,
			wantLine: "快照无法解析",
			plan:     planWelcome,
		},
		{
			name:     "welcome wrong field type",
			typeName: typeWelcome,
			raw:      `{"g1":{"welcome_enabled":"yes"}}`,
			wantLine: "快照无法解析",
			plan:     planWelcome,
		},
		{
			name:     "welcome null group",
			typeName: typeWelcome,
			raw:      `{"g1":null}`,
			wantLine: "配置为空",
			plan:     planWelcome,
		},
		{
			name:     "welcome unsafe chat id",
			typeName: typeWelcome,
			raw:      `{"":{"welcome_set":true,"welcome_message":"x","welcome_enabled":true}}`,
			wantLine: "不安全",
			plan:     planWelcome,
		},
		{
			name:     "customcommands wrong root",
			typeName: typeCustomCommands,
			raw:      `[]`,
			wantLine: "快照无法解析",
			plan:     planCustomCommands,
		},
		{
			name:     "customcommands empty command",
			typeName: typeCustomCommands,
			raw:      `{"":{"name":"","response":"hi"}}`,
			wantLine: "unmapped:",
			plan:     planCustomCommands,
		},
		{
			name:     "autoresponder wrong field type",
			typeName: typeAutoresponder,
			raw:      `{"rules":"oops"}`,
			wantLine: "快照无法解析",
			plan:     planAutoresponder,
		},
		{
			name:     "autoresponder incomplete rule",
			typeName: typeAutoresponder,
			raw:      `{"rules":[{"keyword":"","response":""}]}`,
			wantLine: "unmapped:",
			plan:     planAutoresponder,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), tc.typeName)
			writeLegacyLevelDBRaw(t, dir, []byte(tc.raw))
			report, err := tc.plan(legacySource{path: dir, explicit: true})
			if err != nil {
				t.Fatalf("plan %s returned fatal error: %v", tc.typeName, err)
			}
			if report.Total != 1 || report.Mapped != 0 || report.Unmapped != 1 {
				t.Fatalf("report = %+v, want total=1 mapped=0 unmapped=1", report)
			}
			if !containsLine(report.Lines, tc.wantLine) {
				t.Fatalf("lines = %v, want substring %q", report.Lines, tc.wantLine)
			}
			err = legacyUnmappedError([]*legacyReport{report})
			if err == nil || !strings.Contains(err.Error(), tc.typeName+"=1") {
				t.Fatalf("unmapped error = %v, want %s=1", err, tc.typeName)
			}
		})
	}

	emptyCases := []struct {
		name string
		plan func(legacySource) (*legacyReport, error)
	}{
		{typeWelcome, planWelcome},
		{typeCustomCommands, planCustomCommands},
		{typeAutoresponder, planAutoresponder},
	}
	for _, tc := range emptyCases {
		t.Run("no state key/"+tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), tc.name)
			writeEmptyLegacyLevelDB(t, dir)
			report, err := tc.plan(legacySource{path: dir, explicit: true})
			if err != nil {
				t.Fatalf("plan empty %s: %v", tc.name, err)
			}
			if report.Total != 0 || report.Mapped != 0 || report.Unmapped != 0 {
				t.Fatalf("empty report = %+v", report)
			}
			if !containsLine(report.Lines, "未写入 kv 键") {
				t.Fatalf("empty snapshot lines = %v", report.Lines)
			}
			if err := legacyUnmappedError([]*legacyReport{report}); err != nil {
				t.Fatalf("empty snapshot must not fail import: %v", err)
			}
		})
	}
}

func TestLoadACLEdgeCases(t *testing.T) {
	t.Run("table present but no mode row", func(t *testing.T) {
		db := testDBAt(t, filepath.Join(t.TempDir(), "bot.db"))
		execSQL(t, db, `DELETE FROM acl_config_models`)
		acl, err := loadACL(db)
		if err != nil {
			t.Fatalf("loadACL: %v", err)
		}
		if acl.HasMode || acl.RawMode != 0 || acl.Mode != "disabled" {
			t.Fatalf("acl mode = %+v", acl)
		}
		if len(acl.Entries) != 0 || acl.Unmapped != 1 {
			t.Fatalf("acl entries = %+v unmapped=%d", acl.Entries, acl.Unmapped)
		}
	})

	t.Run("null mode row", func(t *testing.T) {
		db := testDBAt(t, filepath.Join(t.TempDir(), "bot.db"))
		execSQL(t, db, `DELETE FROM acl_config_models`)
		execSQL(t, db, `INSERT INTO acl_config_models (id, mode) VALUES (1, NULL)`)
		acl, err := loadACL(db)
		if err != nil {
			t.Fatalf("loadACL: %v", err)
		}
		if acl.HasMode || acl.Mode != "disabled" || len(acl.Entries) != 0 || acl.Unmapped != 1 {
			t.Fatalf("acl with null mode = %+v", acl)
		}
	})

	t.Run("trims user id and skips blank user", func(t *testing.T) {
		db := testDBAt(t, filepath.Join(t.TempDir(), "bot.db"))
		execSQL(t, db, `DELETE FROM acl_entry_models`)
		execSQL(t, db, `INSERT INTO acl_entry_models (user_id, note) VALUES (' u2 ', ' padded ')`)
		execSQL(t, db, `INSERT INTO acl_entry_models (user_id, note) VALUES ('   ', 'blank')`)
		acl, err := loadACL(db)
		if err != nil {
			t.Fatalf("loadACL: %v", err)
		}
		if len(acl.Entries) != 1 || acl.Entries["u2"] != " padded " || acl.Unmapped != 1 {
			t.Fatalf("acl entries = %+v unmapped=%d", acl.Entries, acl.Unmapped)
		}
	})
}

func TestLoadImportMalformedRoleAndPermissionRows(t *testing.T) {
	db := emptyDB(t)
	for _, stmt := range []string{
		`INSERT INTO user_roles (user_id, role_name) VALUES ('u-empty', '   ')`,
		`INSERT INTO user_roles (user_id, role_name) VALUES ('u-bad', 'bad/name')`,
		`INSERT INTO user_roles (user_id, role_name) VALUES ('u-ws', '  VIP  ')`,
		`INSERT INTO user_permissions (user_id, resource, action) VALUES ('u-p', '', 'run')`,
		`INSERT INTO user_permissions (user_id, resource, action) VALUES ('u-p', 'res', '')`,
		`INSERT INTO user_permissions (user_id, resource, action) VALUES ('u-p', '   ', '   ')`,
		`INSERT INTO user_permissions (user_id, resource, action) VALUES ('u-p', ' res ', ' act ')`,
		`INSERT INTO user_permissions (user_id, resource, action) VALUES ('u-p', '*', '*')`,
		`INSERT INTO user_permissions (user_id, resource, action) VALUES ('u-other', 'admin', 'manage')`,
	} {
		execSQL(t, db, stmt)
	}
	plan, err := loadImport(db)
	if err != nil {
		t.Fatalf("loadImport: %v", err)
	}
	if !plan.perms["u-p"]["res:act"] || !plan.perms["u-p"]["*"] || len(plan.perms["u-p"]) != 2 {
		t.Fatalf("u-p perms = %+v", plan.perms["u-p"])
	}
	if !plan.perms["u-other"]["admin:manage"] || len(plan.perms["u-other"]) != 1 {
		t.Fatalf("u-other perms = %+v", plan.perms["u-other"])
	}
	if plan.customRoles[""] {
		t.Fatalf("blank role must be skipped: %+v", plan.customRoles)
	}
	if !plan.customRoles["bad/name"] || !plan.reservedRoles["bad/name"] {
		t.Fatalf("bad/name should be reserved: custom=%+v reserved=%+v", plan.customRoles, plan.reservedRoles)
	}
	if plan.userRoles["u-bad"]["bad/name"] {
		t.Fatalf("reserved role must not be assigned: %+v", plan.userRoles)
	}
	if !plan.customRoles["vip"] || !plan.userRoles["u-ws"]["vip"] {
		t.Fatalf("normalized vip role = custom %+v assignments %+v", plan.customRoles, plan.userRoles)
	}
	lines, mapped, unmapped := roleReportLines(plan, nil)
	if mapped != 0 || unmapped != 2 {
		t.Fatalf("mapped=%d unmapped=%d lines=%v", mapped, unmapped, lines)
	}
	if !containsLine(lines, "role bad/name: unmapped") || !containsLine(lines, "role vip: unmapped") {
		t.Fatalf("role report lines = %v", lines)
	}
}
