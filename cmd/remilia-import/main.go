// Command remilia-import 将 v1 的权限/ACL 数据导入 v2 的 file state。
//
// 只处理 v1 permission 插件写入 SQLite 的结构化表：
//
//	user_roles(user_id, role_name)
//	user_permissions(user_id, resource, action)
//	acl_config_models(mode) / acl_entry_models(user_id, note)
//
// 角色名直接作为 v2 权限（owner/admin/trusted 等）；直接权限写成
// "resource:action" 与 "resource.*"。
//
// v1 ACL 是“单一用户名单 + 模式”：0 关闭、1 黑名单、2 白名单。v2 现在支持
// 相同的三种模式，因此三种模式都会映射：
//   - 0 → mode=disabled：名单保留但不参与拦截；
//   - 1 → mode=blacklist：名单内用户被拒绝；
//   - 2 → mode=whitelist：名单内用户被允许，未列出用户被拒绝，不会默认放开。
//
// 未知模式会报错终止，避免静默改变访问控制。v1 条目的 note 会写成 v2 备注。
// v1 从未记录 ACL 模式（没有 acl_config_models 行）时，名单在 v1 中本来就不
// 生效，导入器不会写 mode 也不会导入条目，避免历史条目在 v2 默认黑名单下
// 变成拒绝项。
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

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "remilia-import:", err)
		os.Exit(1)
	}
}

func run() error {
	return runWith(os.Args[1:], os.Stdout, os.Stderr)
}

// runWith 是 run 的可测试入口：参数与输出显式注入，便于验证 dry-run 报告。
func runWith(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("remilia-import", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dbPath := fs.String("db", "data/bot.db", "v1 SQLite database path")
	stateDir := fs.String("state-dir", "", "v2 state directory (default data/<tenant>/<platform>/<account>/state)")
	stateBackend := fs.String("state-backend", "file", "v2 state backend: file | sqlite")
	account := fs.String("account", "", "account ref: tenant/platform/account")
	dryRun := fs.Bool("dry-run", false, "print changes without writing")
	if err := fs.Parse(args); err != nil {
		return err
	}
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
	acl, err := loadACL(db)
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "account=%s users=%d acl_mode=%s acl_users=%d acl_unmapped=%d\n",
		ref.Key(), len(perms), acl.Mode, len(acl.Entries), acl.Unmapped)
	if *dryRun {
		printPermissions(stdout, perms)
		printACL(stdout, acl)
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
	users, aclUsers, err := writeState(context.Background(), state.Scoped(store, ref.Key()), perms, acl)
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "imported permissions=%d acl_users=%d acl_mode=%s state=%s\n",
		users, aclUsers, acl.Mode, dir)
	return nil
}

// aclSnapshot 是 v1 ACL 的导入快照。
type aclSnapshot struct {
	// RawMode 是 v1 的原始模式值：0 关闭、1 黑名单、2 白名单。
	RawMode int
	// HasMode 表示 v1 是否真的记录过 ACL 模式。
	HasMode bool
	// Mode 是写回 v2 acl/mode 的规范化模式名。
	Mode string
	// Entries 是用户 ID 到 v1 note（v2 备注）的映射。
	Entries map[string]string
	// Unmapped 是无法映射的条目数（例如空 user_id 或 v1 未启用 ACL），仅用于报告。
	Unmapped int
}

// aclStateEntry 是写入 state 的用户条目；与 builtin/acl 的 userEntry 兼容。
// 不写 added_at，保证重复导入产生完全相同的值。
type aclStateEntry struct {
	Remark string `json:"remark,omitempty"`
}

func writeState(ctx context.Context, scoped state.Store, perms map[string]map[string]bool, acl aclSnapshot) (int, int, error) {
	for user, set := range perms {
		raw, err := jsonx.Marshal(sortedKeys(set))
		if err != nil {
			return 0, 0, err
		}
		if err := scoped.Put(ctx, "permission", "user:"+user, raw); err != nil {
			return 0, 0, err
		}
	}
	// 显式持久化模式：即使 v1 为 disabled 也要写，避免 v2 默认模式改变原语义。
	if acl.HasMode {
		if err := scoped.Put(ctx, "acl", "mode", []byte(acl.Mode)); err != nil {
			return 0, 0, err
		}
	}
	for user, remark := range acl.Entries {
		raw := []byte("1")
		if remark != "" {
			var err error
			raw, err = jsonx.Marshal(aclStateEntry{Remark: remark})
			if err != nil {
				return 0, 0, err
			}
		}
		if err := scoped.Put(ctx, "acl", "user:"+user, raw); err != nil {
			return 0, 0, err
		}
	}
	return len(perms), len(acl.Entries), nil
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

// loadACL 读取 v1 ACL 模式与用户条目。
//
// 三种已知模式都会映射：disabled 保留名单但不生效，blacklist/whitelist
// 原样写入 v2。未知模式返回错误而不是继续导入，确保不会把白名单账号
// 静默变成默认开放。
func loadACL(db *sql.DB) (aclSnapshot, error) {
	snap := aclSnapshot{Mode: "disabled", Entries: make(map[string]string)}
	if ok, err := tableExists(db, "acl_config_models"); err != nil {
		return snap, err
	} else if ok {
		var mode sql.NullInt64
		err := db.QueryRow("SELECT mode FROM acl_config_models ORDER BY id LIMIT 1").Scan(&mode)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return snap, fmt.Errorf("query acl mode: %w", err)
		}
		if mode.Valid {
			snap.RawMode = int(mode.Int64)
			snap.HasMode = true
		}
	}
	switch snap.RawMode {
	case 0:
		snap.Mode = "disabled"
	case 1:
		snap.Mode = "blacklist"
	case 2:
		snap.Mode = "whitelist"
	default:
		return snap, fmt.Errorf("v1 ACL mode %d is not supported; refusing to import to avoid changing access control", snap.RawMode)
	}
	if ok, err := tableExists(db, "acl_entry_models"); err != nil {
		return snap, err
	} else if !ok {
		return snap, nil
	}

	hasNote, err := columnExists(db, "acl_entry_models", "note")
	if err != nil {
		return snap, err
	}
	query := "SELECT user_id FROM acl_entry_models"
	if hasNote {
		query = "SELECT user_id, note FROM acl_entry_models"
	}
	rows, err := db.Query(query)
	if err != nil {
		return snap, fmt.Errorf("query acl entries: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var user, note string
		if hasNote {
			if err := rows.Scan(&user, &note); err != nil {
				return snap, err
			}
		} else if err := rows.Scan(&user); err != nil {
			return snap, err
		}
		user = strings.TrimSpace(user)
		if user == "" {
			snap.Unmapped++
			continue
		}
		snap.Entries[user] = note
	}
	if err := rows.Err(); err != nil {
		return snap, err
	}
	if !snap.HasMode {
		// v1 没有记录 ACL 模式时名单本来就不生效；导入到 v2 默认黑名单会
		// 把历史条目变成拒绝项，因此按 unmapped 统计并跳过。
		snap.Unmapped += len(snap.Entries)
		snap.Entries = make(map[string]string)
	}
	return snap, nil
}

func tableExists(db *sql.DB, name string) (bool, error) {
	var count int
	if err := db.QueryRow("SELECT count(*) FROM sqlite_master WHERE type='table' AND name=?", name).Scan(&count); err != nil {
		return false, err
	}
	return count > 0, nil
}

// columnExists 检查表字段，用于兼容缺少 note 字段的旧 v1 数据库。
func columnExists(db *sql.DB, table, column string) (bool, error) {
	var count int
	if err := db.QueryRow("SELECT count(*) FROM pragma_table_info(?) WHERE name=?", table, column).Scan(&count); err != nil {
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

func printPermissions(w io.Writer, perms map[string]map[string]bool) {
	users := make([]string, 0, len(perms))
	for user := range perms {
		users = append(users, user)
	}
	sort.Strings(users)
	for _, user := range users {
		fmt.Fprintf(w, "%s: %s\n", user, strings.Join(sortedKeys(perms[user]), ", "))
	}
}

// printACL 输出 dry-run 的 ACL 报告：模式、条目数以及 mapped/unmapped 汇总。
func printACL(w io.Writer, acl aclSnapshot) {
	fmt.Fprintf(w, "acl: v1_mode=%d mode=%s entries=%d mapped=%d unmapped=%d\n",
		acl.RawMode, acl.Mode, len(acl.Entries), len(acl.Entries), acl.Unmapped)
	if !acl.HasMode {
		fmt.Fprintln(w, "  note: v1 未记录 ACL 模式，不覆盖 v2 现有 acl/mode，历史条目跳过")
	}
	users := make([]string, 0, len(acl.Entries))
	for user := range acl.Entries {
		users = append(users, user)
	}
	sort.Strings(users)
	for _, user := range users {
		if remark := acl.Entries[user]; remark != "" {
			fmt.Fprintf(w, "  %s: %s\n", user, remark)
			continue
		}
		fmt.Fprintf(w, "  %s\n", user)
	}
}
