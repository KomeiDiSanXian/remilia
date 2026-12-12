// Command remilia-import 将 v1 的权限/ACL 数据导入 v2 的 file state。
//
// 只处理 v1 permission 插件写入 SQLite 的结构化表：
//
//	user_roles(user_id, role_name)
//	user_permissions(user_id, resource, action)
//	acl_config_models(mode) / acl_entry_models(user_id)
//
// 角色名直接作为 v2 权限（owner/admin/trusted 等）；直接权限写成
// "resource:action" 与 "resource.*"。v1 ACL 白名单模式无法映射到 v2 的
// 会话白名单，会给出警告并跳过。
package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	_ "github.com/glebarez/go-sqlite"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/state/filestore"
	"github.com/KomeiDiSanXian/remilia/v2/state/sqlitestore"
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
	denyUsers, aclMode, err := loadACL(db)
	if err != nil {
		return err
	}
	fmt.Printf("account=%s users=%d acl_mode=%d acl_users=%d\n", ref.Key(), len(perms), aclMode, len(denyUsers))
	if *dryRun {
		printPermissions(perms)
		return nil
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
	users, aclUsers, err := writeState(context.Background(), state.Scoped(store, ref.Key()), perms, denyUsers)
	if err != nil {
		return err
	}
	fmt.Printf("imported permissions=%d acl_users=%d state=%s\n", users, aclUsers, dir)
	return nil
}

func writeState(ctx context.Context, scoped state.Store, perms map[string]map[string]bool, denyUsers map[string]bool) (int, int, error) {
	for user, set := range perms {
		raw, err := json.Marshal(sortedKeys(set))
		if err != nil {
			return 0, 0, err
		}
		if err := scoped.Put(ctx, "permission", "user:"+user, raw); err != nil {
			return 0, 0, err
		}
	}
	for user := range denyUsers {
		if err := scoped.Put(ctx, "acl", "user:"+user, []byte("1")); err != nil {
			return 0, 0, err
		}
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
			add(user, resource+":"+action)
			if action != "*" {
				add(user, resource+":*")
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

func loadACL(db *sql.DB) (map[string]bool, int, error) {
	users := make(map[string]bool)
	mode := 0
	if ok, err := tableExists(db, "acl_config_models"); err != nil {
		return nil, 0, err
	} else if ok {
		_ = db.QueryRow("SELECT mode FROM acl_config_models ORDER BY id LIMIT 1").Scan(&mode)
	}
	if ok, err := tableExists(db, "acl_entry_models"); err != nil {
		return nil, mode, err
	} else if ok {
		rows, err := db.Query("SELECT user_id FROM acl_entry_models")
		if err != nil {
			return nil, mode, fmt.Errorf("query acl entries: %w", err)
		}
		for rows.Next() {
			var user string
			if err := rows.Scan(&user); err != nil {
				_ = rows.Close()
				return nil, mode, err
			}
			users[user] = true
		}
		_ = rows.Close()
	}
	// mode: 0 disabled, 1 blacklist, 2 whitelist. v2 ACL can only represent blacklist.
	switch mode {
	case 0:
		// 关闭状态下名单不生效，不能导入成永久 deny。
		users = map[string]bool{}
	case 2:
		fmt.Fprintln(os.Stderr, "[warn] v1 ACL is whitelist mode; v2 only supports chat allowlists, ACL entries are skipped")
		users = map[string]bool{}
	}
	return users, mode, nil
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
