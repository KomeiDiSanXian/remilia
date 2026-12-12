// Command remilia-import 将 v1 的权限/ACL 数据导入 v2 的 file state。
//
// 只处理 v1 permission 插件写入 SQLite 的结构化表：
//
//	user_roles(user_id, role_name)
//	user_permissions(user_id, resource, action)
//	acl_config_models(mode) / acl_entry_models(user_id)
//
// 角色名直接作为 v2 权限（owner/admin/trusted 等）；直接权限按 v1 的
// "resource:action" 原样导入，不再合成 "resource:*"（#263）。v1 的
// {*, *} 授权映射为 v2 的 "*"。v1 ACL 黑名单模式导入为 v2 的拒绝用户；
// v1 ACL 白名单（mode=2）没有 v2 用户级等价物，导入会整体中止且不写任何
// state（#264）。
//
// 重复执行是合并且非破坏性的：#269 只补充 v2 中不存在的 v1 授权，已经
// 在 v2 撤销过的 v1 授权不会被重新加回。导入清单保存在
// permission-import namespace，不参与权限加载。
package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	_ "github.com/glebarez/go-sqlite"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/state/filestore"
	"github.com/KomeiDiSanXian/remilia/v2/state/sqlitestore"
)

const (
	permissionNamespace = "permission"
	// importNamespace 保存 v1 导入清单，记录历史上由 importer 写入的授权。
	// 权限插件只加载 permission namespace 的 "user:" 前缀，不会读到它。
	importNamespace = "permission-import"
	aclNamespace    = "acl"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "remilia-import:", err)
		os.Exit(1)
	}
}

func run() error {
	var (
		dbPath       = flag.String("db", "data/bot.db", "v1 SQLite database path")
		stateDir     = flag.String("state-dir", "", "v2 state directory (default data/<tenant>/<platform>/<account>/state)")
		stateBackend = flag.String("state-backend", "file", "v2 state backend: file | sqlite")
		account      = flag.String("account", "", "account ref: tenant/platform/account")
		dryRun       = flag.Bool("dry-run", false, "print changes without writing")
	)
	flag.Parse()
	if *account == "" {
		return fmt.Errorf("-account is required (tenant/platform/account)")
	}
	ref, err := parseAccount(*account)
	if err != nil {
		return err
	}
	dir := *stateDir
	if dir == "" {
		dir = fmt.Sprintf("data/%s/%s/%s/state", ref.Tenant, ref.Platform, ref.Account)
	}
	db, err := sql.Open("sqlite", *dbPath)
	if err != nil {
		return fmt.Errorf("open v1 db: %w", err)
	}
	defer func() { _ = db.Close() }()
	if err := db.Ping(); err != nil {
		return fmt.Errorf("open v1 db: %w", err)
	}

	perms, err := loadPermissions(db)
	if err != nil {
		return err
	}
	acl, err := loadACLData(db)
	if err != nil {
		return err
	}
	fmt.Printf("account=%s users=%d acl_mode=%d acl_entries=%d\n", ref.Key(), len(perms), acl.Mode, len(acl.Entries))
	printACLReport(os.Stdout, acl)
	// #264：先校验再打开/写入 state。白名单模式整体中止，绝不能让 v2
	// 账号从 deny-by-default 退化为 allow-all。
	if err := acl.validate(); err != nil {
		if *dryRun {
			fmt.Println("[dry-run] import would abort; no state written")
			printPermissions(perms)
		}
		return err
	}
	if *dryRun {
		printPermissions(perms)
	}

	var store state.Store
	switch *stateBackend {
	case "file":
		s, err := filestore.Open(filestore.Config{Dir: dir})
		if err != nil {
			return err
		}
		store = s
	case "sqlite":
		s, err := sqlitestore.Open(sqlitestore.Config{Path: filepath.Join(dir, "state.db")})
		if err != nil {
			return err
		}
		defer func() { _ = s.Close() }()
		store = s
	default:
		return fmt.Errorf("unsupported state backend %q (want file or sqlite)", *stateBackend)
	}
	report, err := applyImport(context.Background(), state.Scoped(store, ref.Key()), perms, acl, *dryRun, os.Stdout)
	if err != nil {
		return err
	}
	if *dryRun {
		fmt.Printf("[dry-run] no state written: permission_add=%d permission_skip=%d permission_revoked=%d acl_add=%d acl_skip=%d acl_revoked=%d\n",
			report.PermissionAdded, report.PermissionPresent, report.PermissionRevoked,
			report.ACLAdded, report.ACLPresent, report.ACLRevoked)
		return nil
	}
	fmt.Printf("imported permissions=%d acl_users=%d state=%s\n", len(perms), len(acl.denyUsers()), dir)
	return nil
}

// aclData 是 v1 ACL 的完整快照；Entries 在所有模式下都保留，供 dry-run
// 报告和 mode=2 中止使用（#264）。
type aclData struct {
	Mode    int
	Entries map[string]bool
}

// validate 校验 v1 ACL 模式能否映射到 v2。
//
// v2 只有会话白名单，没有用户白名单；把 mode=2 的用户列表映射成
// allow-chat 会把语义反转，因此必须中止。
func (a aclData) validate() error {
	switch a.Mode {
	case 0, 1:
		return nil
	case 2:
		return fmt.Errorf("v1 ACL whitelist mode (mode=2, %d entries) has no v2 user allowlist equivalent; import aborted without writing state", len(a.Entries))
	default:
		return fmt.Errorf("unknown v1 ACL mode %d; import aborted without writing state", a.Mode)
	}
}

// denyUsers 返回可写入 v2 ACL 拒绝表的用户（仅黑名单模式）。
func (a aclData) denyUsers() map[string]bool {
	if a.Mode != 1 {
		return map[string]bool{}
	}
	return a.Entries
}

func printACLReport(out io.Writer, acl aclData) {
	entries := sortedKeys(acl.Entries)
	switch acl.Mode {
	case 0:
		fmt.Fprintf(out, "ACL mode=0 (disabled): %d entries skipped (not effective in v1)\n", len(entries))
	case 1:
		fmt.Fprintf(out, "ACL mode=1 (blacklist): %d entries -> v2 deny-users: %s\n", len(entries), joinOrDash(entries))
	case 2:
		fmt.Fprintf(out, "ACL mode=2 (whitelist): %d entries UNMAPPED (v2 has no user allowlist): %s\n", len(entries), joinOrDash(entries))
	default:
		fmt.Fprintf(out, "ACL mode=%d (unknown): %d entries UNMAPPED: %s\n", acl.Mode, len(entries), joinOrDash(entries))
	}
}

func joinOrDash(list []string) string {
	if len(list) == 0 {
		return "-"
	}
	return strings.Join(list, ", ")
}

// importReport 统计本次导入的决策。
type importReport struct {
	PermissionAdded   int
	PermissionPresent int
	PermissionRevoked int
	ACLAdded          int
	ACLPresent        int
	ACLRevoked        int
}

type writeOp struct {
	namespace string
	key       string
	value     []byte
}

// applyImport 计算并应用一次非破坏性导入。
//
// 先完成全部读取与规划，再执行写操作；写失败时按旧值回滚已经写入的 key，
// 保证失败后不留下部分 v2 state（#264/#269）。
func applyImport(ctx context.Context, scoped state.Store, perms map[string]map[string]bool, acl aclData, dryRun bool, out io.Writer) (importReport, error) {
	var report importReport
	if err := acl.validate(); err != nil {
		return report, err
	}
	var ops []writeOp

	users := make(map[string]bool, len(perms))
	for user := range perms {
		users[user] = true
	}
	manifestUsers, err := listManifestUsers(ctx, scoped)
	if err != nil {
		return report, err
	}
	for user := range manifestUsers {
		users[user] = true
	}
	for _, user := range sortedKeys(users) {
		current, _, err := readStringSet(ctx, scoped, permissionNamespace, "user:"+user)
		if err != nil {
			return report, err
		}
		manifest, _, err := readStringSet(ctx, scoped, importNamespace, "user:"+user)
		if err != nil {
			return report, err
		}
		v1 := perms[user]
		desired := cloneSet(current)
		newManifest := cloneSet(manifest)
		var added, present, revoked, kept []string
		for _, permission := range sortedKeys(v1) {
			switch {
			case current[permission]:
				present = append(present, permission)
				newManifest[permission] = true
			case manifest[permission]:
				// 曾在 v1 导入，但在 v2 被撤销：重跑不得复活（#269）。
				revoked = append(revoked, permission)
			default:
				desired[permission] = true
				newManifest[permission] = true
				added = append(added, permission)
			}
		}
		for permission := range current {
			if !v1[permission] && !manifest[permission] {
				kept = append(kept, permission)
			}
		}
		sort.Strings(kept)
		report.PermissionAdded += len(added)
		report.PermissionPresent += len(present)
		report.PermissionRevoked += len(revoked)
		fmt.Fprintf(out, "%s: add [%s] skip [%s] revoked-in-v2 [%s] keep-v2 [%s]\n",
			user, joinOrDash(added), joinOrDash(present), joinOrDash(revoked), joinOrDash(kept))
		if dryRun {
			continue
		}
		if !equalSet(desired, current) {
			raw, err := marshalStringSet(desired)
			if err != nil {
				return report, err
			}
			ops = append(ops, writeOp{namespace: permissionNamespace, key: "user:" + user, value: raw})
		}
		if !equalSet(newManifest, manifest) {
			raw, err := marshalStringSet(newManifest)
			if err != nil {
				return report, err
			}
			ops = append(ops, writeOp{namespace: importNamespace, key: "user:" + user, value: raw})
		}
	}

	aclManifest, _, err := readStringSet(ctx, scoped, importNamespace, "acl")
	if err != nil {
		return report, err
	}
	denyUsers := acl.denyUsers()
	newACLManifest := cloneSet(aclManifest)
	var aclAdded, aclPresent, aclRevoked []string
	for _, user := range sortedKeys(denyUsers) {
		existing, err := keyExists(ctx, scoped, aclNamespace, "user:"+user)
		if err != nil {
			return report, err
		}
		switch {
		case existing:
			aclPresent = append(aclPresent, user)
			newACLManifest[user] = true
		case aclManifest[user]:
			// 与权限相同：v2 已移除的 v1 拒绝条目不再复活。
			aclRevoked = append(aclRevoked, user)
		default:
			aclAdded = append(aclAdded, user)
			newACLManifest[user] = true
			if !dryRun {
				ops = append(ops, writeOp{namespace: aclNamespace, key: "user:" + user, value: []byte("1")})
			}
		}
	}
	report.ACLAdded += len(aclAdded)
	report.ACLPresent += len(aclPresent)
	report.ACLRevoked += len(aclRevoked)
	fmt.Fprintf(out, "acl: add [%s] skip [%s] revoked-in-v2 [%s]\n",
		joinOrDash(aclAdded), joinOrDash(aclPresent), joinOrDash(aclRevoked))
	if !dryRun && !equalSet(newACLManifest, aclManifest) {
		raw, err := marshalStringSet(newACLManifest)
		if err != nil {
			return report, err
		}
		ops = append(ops, writeOp{namespace: importNamespace, key: "acl", value: raw})
	}

	if dryRun {
		return report, nil
	}
	if err := applyOps(ctx, scoped, ops); err != nil {
		return report, err
	}
	return report, nil
}

// applyOps 顺序写入并记录旧值；任一写入失败时回滚已写入的 key。
func applyOps(ctx context.Context, scoped state.Store, ops []writeOp) error {
	type applied struct {
		op      writeOp
		old     []byte
		existed bool
	}
	done := make([]applied, 0, len(ops))
	rollback := func(cause error) error {
		var errs []error
		for i := len(done) - 1; i >= 0; i-- {
			item := done[i]
			var err error
			if item.existed {
				err = scoped.Put(ctx, item.op.namespace, item.op.key, item.old)
			} else {
				err = scoped.Delete(ctx, item.op.namespace, item.op.key)
			}
			if err != nil {
				errs = append(errs, err)
			}
		}
		if len(errs) > 0 {
			return errors.Join(append([]error{cause}, errs...)...)
		}
		return cause
	}
	for _, op := range ops {
		old, err := scoped.Get(ctx, op.namespace, op.key)
		existed := err == nil
		if err != nil && !errors.Is(err, state.ErrNotFound) {
			return rollback(err)
		}
		if err := scoped.Put(ctx, op.namespace, op.key, op.value); err != nil {
			return rollback(err)
		}
		done = append(done, applied{op: op, old: old, existed: existed})
	}
	return nil
}

func listManifestUsers(ctx context.Context, scoped state.Store) (map[string]bool, error) {
	items, err := scoped.List(ctx, importNamespace, "user:", 0)
	if err != nil {
		return nil, err
	}
	users := make(map[string]bool, len(items))
	for _, item := range items {
		user := strings.TrimPrefix(item.Key, "user:")
		if user != "" {
			users[user] = true
		}
	}
	return users, nil
}

func readStringSet(ctx context.Context, scoped state.Store, namespace, key string) (map[string]bool, bool, error) {
	set := make(map[string]bool)
	raw, err := scoped.Get(ctx, namespace, key)
	if errors.Is(err, state.ErrNotFound) {
		return set, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	var list []string
	if err := jsonx.Unmarshal(raw, &list); err != nil {
		return nil, true, fmt.Errorf("decode %s/%s: %w", namespace, key, err)
	}
	for _, item := range list {
		if item != "" {
			set[item] = true
		}
	}
	return set, true, nil
}

func keyExists(ctx context.Context, scoped state.Store, namespace, key string) (bool, error) {
	_, err := scoped.Get(ctx, namespace, key)
	if errors.Is(err, state.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func marshalStringSet(set map[string]bool) ([]byte, error) {
	return jsonx.Marshal(sortedKeys(set))
}

func cloneSet(src map[string]bool) map[string]bool {
	out := make(map[string]bool, len(src))
	for key := range src {
		out[key] = true
	}
	return out
}

func equalSet(a, b map[string]bool) bool {
	if len(a) != len(b) {
		return false
	}
	for key := range a {
		if !b[key] {
			return false
		}
	}
	return true
}

// writeState 保留给旧测试/脚本使用的入口：以 v1 黑名单语义执行一次非破坏
// 性合并导入。mode=2 的校验在 run 中完成（#264）。
func writeState(ctx context.Context, scoped state.Store, perms map[string]map[string]bool, denyUsers map[string]bool) (int, int, error) {
	acl := aclData{Mode: 1, Entries: denyUsers}
	if _, err := applyImport(ctx, scoped, perms, acl, false, io.Discard); err != nil {
		return 0, 0, err
	}
	return len(perms), len(denyUsers), nil
}

func parseAccount(raw string) (identity.AccountRef, error) {
	parts := strings.Split(raw, "/")
	if len(parts) != 3 {
		return identity.AccountRef{}, fmt.Errorf("account must be tenant/platform/account")
	}
	ref := identity.AccountRef{Tenant: parts[0], Platform: parts[1], Account: parts[2]}
	return ref, ref.Validate()
}

func loadPermissions(db *sql.DB) (map[string]map[string]bool, error) {
	perms := make(map[string]map[string]bool)
	add := func(user, perm string) {
		if user == "" || perm == "" {
			return
		}
		if perms[user] == nil {
			perms[user] = make(map[string]bool)
		}
		perms[user][perm] = true
	}
	if ok, err := tableExists(db, "user_roles"); err != nil {
		return nil, err
	} else if ok {
		rows, err := db.Query("SELECT user_id, role_name FROM user_roles")
		if err != nil {
			return nil, fmt.Errorf("query user_roles: %w", err)
		}
		for rows.Next() {
			var user, role string
			if err := rows.Scan(&user, &role); err != nil {
				_ = rows.Close()
				return nil, err
			}
			for _, permission := range expandV1Role(strings.ToLower(strings.TrimSpace(role))) {
				add(user, permission)
			}
		}
		_ = rows.Close()
	}
	if ok, err := tableExists(db, "user_permissions"); err != nil {
		return nil, err
	} else if ok {
		rows, err := db.Query("SELECT user_id, resource, action FROM user_permissions")
		if err != nil {
			return nil, fmt.Errorf("query user_permissions: %w", err)
		}
		for rows.Next() {
			var user, resource, action string
			if err := rows.Scan(&user, &resource, &action); err != nil {
				_ = rows.Close()
				return nil, err
			}
			resource = strings.TrimSpace(resource)
			action = strings.TrimSpace(action)
			// #263：精确保留 v1 的 (resource, action)，绝不合成 resource:*。
			// 旧实现会额外写 resource:*，导致 v1 的 admin:manage 在 v2 变成
			// 账号级 admin；{*,*} 则被写成 grantMatches 不识别的 "*:*"。
			switch {
			case resource == "*" && action == "*":
				add(user, "*")
			case resource == "" || action == "":
				continue
			default:
				add(user, resource+":"+action)
			}
		}
		_ = rows.Close()
	}
	return perms, nil
}

// expandV1Role 把 v1 内置角色展开为 v2 可识别的权限串。
//
// v2 没有 v1 的 Role 对象/等级，未知自定义角色只能保留角色名；
// 内置角色的权限按 v1 initExtraRoles 的定义展开，避免 superadmin 变成
// 一个 v2 永远匹配不到的普通字符串。
func expandV1Role(role string) []string {
	switch role {
	case "":
		return nil
	case "superadmin":
		return []string{"superadmin", "*"}
	case "admin":
		return []string{"admin"}
	case "user":
		return []string{"user"}
	case "moderator":
		// #222：v1 moderator 映射到 v2 的 chat-admin，保留细粒度授权；
		// chat-admin 只能执行禁言/踢人/警告等会话级管理，不会变成账号级 admin。
		return []string{"moderator", "chat-admin", "message:delete", "message:pin", "user:mute", "user:kick", "command:use"}
	case "guest":
		return []string{"guest"}
	default:
		return []string{role}
	}
}

// loadACL 保留旧签名：返回当前 v1 模式下实际生效的拒绝用户与模式。
//
// #264：mode=2 直接返回错误，任何调用方都不会拿到“空拒绝名单”后误以为
// 可以继续导入。
func loadACL(db *sql.DB) (map[string]bool, int, error) {
	acl, err := loadACLData(db)
	if err != nil {
		return nil, 0, err
	}
	return acl.denyUsers(), acl.Mode, acl.validate()
}

// loadACLData 读取完整 ACL 快照，供 run 校验 mode=2 并输出 dry-run 报告。
func loadACLData(db *sql.DB) (aclData, error) {
	acl := aclData{Entries: make(map[string]bool)}
	if ok, err := tableExists(db, "acl_config_models"); err != nil {
		return acl, err
	} else if ok {
		_ = db.QueryRow("SELECT mode FROM acl_config_models ORDER BY id LIMIT 1").Scan(&acl.Mode)
	}
	if ok, err := tableExists(db, "acl_entry_models"); err != nil {
		return acl, err
	} else if ok {
		rows, err := db.Query("SELECT user_id FROM acl_entry_models")
		if err != nil {
			return acl, fmt.Errorf("query acl entries: %w", err)
		}
		for rows.Next() {
			var user string
			if err := rows.Scan(&user); err != nil {
				_ = rows.Close()
				return acl, err
			}
			if user != "" {
				acl.Entries[user] = true
			}
		}
		_ = rows.Close()
	}
	return acl, nil
}

func tableExists(db *sql.DB, name string) (bool, error) {
	var count int
	if err := db.QueryRow("SELECT count(*) FROM sqlite_master WHERE type='table' AND name=?", name).Scan(&count); err != nil {
		return false, err
	}
	return count > 0, nil
}

func sortedKeys(set map[string]bool) []string {
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func printPermissions(perms map[string]map[string]bool) {
	users := make([]string, 0, len(perms))
	for user := range perms {
		users = append(users, user)
	}
	sort.Strings(users)
	for _, user := range users {
		fmt.Printf("%s: %s\n", user, strings.Join(sortedKeys(perms[user]), ", "))
	}
}
