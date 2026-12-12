// Command remilia-import 将 v1 的权限/ACL 与插件数据导入 v2 的 file/sqlite state。
//
// # SQLite（permission / acl）
//
// 只处理 v1 permission 插件写入 SQLite 的结构化表：
//
//	user_roles(user_id, role_name)
//	user_permissions(user_id, resource, action)
//	acl_config_models(mode) / acl_entry_models(user_id, note)
//
// v1 内置角色展开为 v2 权限串；自定义角色写入 roles:<user> 角色分配，
// 可通过 -roles/-role-level 提供 v2 角色定义，否则在报告中显式标记
// unmapped。直接权限按 v1 的 "resource:action" 原样导入，不再合成
// "resource:*"（#263）；{*,*} 映射为 v2 的 "*"。
//
// v1 ACL 是“单一用户名单 + 模式”：0 关闭、1 黑名单、2 白名单。v2 支持
// 相同的三种模式，因此三种模式都会映射：
//   - 0 → mode=disabled：名单保留但不参与拦截；
//   - 1 → mode=blacklist：名单内用户被拒绝；
//   - 2 → mode=whitelist：名单内用户被允许，未列出用户被拒绝，不会默认放开。
//
// 未知模式会报错终止，避免静默改变访问控制。v1 条目的 note 会写成 v2 备注。
// v1 从未记录 ACL 模式（没有 acl_config_models 行）时，名单在 v1 中本来就不
// 生效，导入器不会写 mode 也不会导入条目，避免历史条目在 v2 默认黑名单下
// 变成拒绝项。
//
// # LevelDB（welcome / customcommands / autoresponder）
//
// v1 每个插件用 infra/kv 打开自己的 LevelDB，并把 JSON 快照写在键 "state"：
//
//	welcome          map[groupID]*GroupConfig（含保留键 __global__）
//	customcommands   map[命令名]{name,response,author_id,created}
//	autoresponder    {rules:[{id,keyword,response,mode,created_at,author_id,cooldown}],next_id}
//
// welcome 映射到 v2 welcome 命名空间的 global:<field> / chat:<id>:<field>，
// 只写 v1 显式设置过的字段；customcommands/autoresponder 通过插件的
// MapLegacy 转成确定性 ID 的 rule:<id>，重复导入幂等。v1 的数字 ID 与
// next_id 不保留。
//
// 导入器以只读方式打开 v1 LevelDB，从不写入 v1 数据；仍建议先停止 v1 bot。
// 无法映射的记录（非法命令名、未知匹配模式、非法正则、空回复、损坏快照等）
// 会逐条打印 unmapped 说明，不会静默丢弃。v1 的定时任务/后台作业定义在配置
// 与插件代码里，不在数据文件中，导入器按 unmapped 报告并给出人工迁移指引。
//
// 默认 -types=all；可用 -types 只导入部分类型。写入是幂等的：重复执行相同
// 数据得到相同值。v2 已有不同值时默认保留 v2 并在报告中逐条提示，只有
// -force 才以 v1 为准覆盖（仅影响 welcome/customcommands/autoresponder）。
//
// permission/acl 的重复执行是合并且非破坏性的（#269）：只补充 v2 中不存在
// 的 v1 授权、角色分配/定义与 ACL 条目，已经在 v2 撤销的 v1 条目不会被重新
// 加回；v2 新增的数据保留。导入清单保存在 permission-import namespace，
// 不参与插件加载。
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
	// importNamespace 保存 v1 导入清单，记录历史上由 importer 写入的授权、
	// 角色与 ACL 条目。插件只加载各自 namespace，不会读到它。
	importNamespace = "permission-import"
	aclNamespace    = "acl"
)

func main() {
	if err := run(); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return
		}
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
	rolesPath := fs.String("roles", "", "custom v2 role definitions (JSON/YAML)")
	dryRun := fs.Bool("dry-run", false, "print changes without writing")
	kvRoot := fs.String("v1-kv-root", "", "v1 data root containing welcome/, customcommands/, autoresponder/ LevelDB directories")
	welcomeKV := fs.String("v1-welcome-kv", "", "explicit v1 welcome LevelDB directory (overrides -v1-kv-root)")
	customCommandsKV := fs.String("v1-customcommands-kv", "", "explicit v1 customcommands LevelDB directory (overrides -v1-kv-root)")
	autoresponderKV := fs.String("v1-autoresponder-kv", "", "explicit v1 autoresponder LevelDB directory (overrides -v1-kv-root)")
	typesRaw := fs.String("types", "all", "data types: all or comma list of permission,acl,welcome,customcommands,autoresponder")
	force := fs.Bool("force", false, "overwrite conflicting non-empty v2 values in welcome/customcommands/autoresponder")
	var roleLevels roleLevelFlags
	fs.Var(&roleLevels, "role-level", "custom role level name=level (repeatable)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	types, err := parseImportTypes(*typesRaw)
	if err != nil {
		return err
	}
	if *account == "" {
		return fmt.Errorf("-account is required (tenant/platform/account)")
	}
	ref, err := parseAccount(*account)
	if err != nil {
		return err
	}
	roleDefs, err := loadRoleDefinitions(*rolesPath, roleLevels)
	if err != nil {
		return err
	}
	dir := *stateDir
	if dir == "" {
		dir = fmt.Sprintf("data/%s/%s/%s/state", ref.Tenant, ref.Platform, ref.Account)
	}

	// SQLite 只在选中 permission/acl 时打开；只迁移 KV 数据时不需要 v1 数据库。
	var plan *importPlan
	acl := aclSnapshot{Entries: make(map[string]string)}
	var db *sql.DB
	if types.has(typePermission) || types.has(typeACL) {
		db, err = sql.Open("sqlite", *dbPath)
		if err != nil {
			return fmt.Errorf("open v1 db: %w", err)
		}
		defer func() { _ = db.Close() }()
		if err := db.Ping(); err != nil {
			return fmt.Errorf("open v1 db: %w", err)
		}
	}
	if types.has(typePermission) {
		plan, err = loadImport(db)
		if err != nil {
			return err
		}
	} else {
		plan = &importPlan{}
	}
	if types.has(typeACL) {
		acl, err = loadACL(db)
		if err != nil {
			return err
		}
	}
	aclMode := acl.Mode
	if !types.has(typeACL) {
		aclMode = "not-selected"
	}
	fmt.Fprintf(stdout, "account=%s types=%s users=%d acl_mode=%s acl_users=%d acl_unmapped=%d\n",
		ref.Key(), strings.Join(types.names(), ","), len(plan.perms), aclMode, len(acl.Entries), acl.Unmapped)
	if types.has(typePermission) {
		printRoleReport(stdout, plan, roleDefs)
	}

	sources := resolveLegacySources(*kvRoot, map[string]string{
		typeWelcome:        *welcomeKV,
		typeCustomCommands: *customCommandsKV,
		typeAutoresponder:  *autoresponderKV,
	})
	if *kvRoot != "" && (types.has(typeWelcome) || types.has(typeCustomCommands) || types.has(typeAutoresponder)) {
		// 根目录本身写错时直接失败；只有根目录存在、某个插件子目录缺失才视为该插件未使用。
		info, err := os.Stat(*kvRoot)
		if err != nil {
			return fmt.Errorf("v1 kv root %s: %w（应指向 v1 的 data/ 目录）", *kvRoot, err)
		}
		if !info.IsDir() {
			return fmt.Errorf("v1 kv root %s 不是目录（应指向 v1 的 data/ 目录）", *kvRoot)
		}
	}
	var reports []*legacyReport
	if types.has(typeWelcome) {
		report, err := planWelcome(sources[typeWelcome])
		if err != nil {
			return err
		}
		reports = append(reports, report)
	}
	if types.has(typeCustomCommands) {
		report, err := planCustomCommands(sources[typeCustomCommands])
		if err != nil {
			return err
		}
		reports = append(reports, report)
	}
	if types.has(typeAutoresponder) {
		report, err := planAutoresponder(sources[typeAutoresponder])
		if err != nil {
			return err
		}
		reports = append(reports, report)
	}
	if types.all {
		// v1 的 scheduler/job 不在数据文件里；完整迁移时显式报告无法导入。
		reports = append(reports, jobLegacyReport())
	}

	if *dryRun {
		if types.has(typePermission) {
			printPermissions(stdout, plan.perms)
		}
		if types.has(typeACL) {
			printACL(stdout, acl)
		}
		for _, report := range reports {
			printLegacyReport(stdout, report, true)
		}
		fmt.Fprintln(stdout, "dry-run: no state written")
		return legacyUnmappedError(reports)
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
	scoped := state.Scoped(store, ref.Key())
	users, roleUsers, aclUsers := 0, 0, 0
	if types.has(typePermission) || types.has(typeACL) {
		var writeRoles map[string]roleDefinition
		if types.has(typePermission) {
			writeRoles = roleDefs
		}
		users, roleUsers, aclUsers, err = writeImport(context.Background(), scoped, plan, writeRoles, acl)
		if err != nil {
			return err
		}
	}
	written, err := writeLegacyReports(context.Background(), scoped, reports, *force)
	if err != nil {
		return err
	}
	for _, report := range reports {
		printLegacyReport(stdout, report, false)
	}
	fmt.Fprintf(stdout, "imported permissions=%d role_users=%d acl_users=%d acl_mode=%s welcome=%d customcommands=%d autoresponder=%d state=%s\n",
		users, roleUsers, aclUsers, aclMode, written[typeWelcome], written[typeCustomCommands], written[typeAutoresponder], dir)
	return legacyUnmappedError(reports)
}

// importPlan 是 v1 permission 数据的中间表示。
type importPlan struct {
	perms         map[string]map[string]bool // user -> 展开后的权限串
	userRoles     map[string]map[string]bool // user -> v1 自定义角色名
	customRoles   map[string]bool            // 出现过、需要 v2 角色定义的名字
	reservedRoles map[string]bool            // 与 v2 内置名/通配冲突，不能安全映射
	reservedUsers map[string]map[string]bool // reserved role -> 受影响用户（仅用于报告）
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

type writeOp struct {
	namespace string
	key       string
	value     []byte
}

// writeImport 写入权限、角色与 ACL 状态。
//
// #269：直接授权、角色定义/分配与 ACL 条目都采用合并且非破坏性的语义——
// 已存在的 v2 数据保留，导入清单中记录过但已被 v2 删除的 v1 条目不会写回。
// 所有写入先规划成 ops 再执行，失败时按旧值回滚。
//
// 返回 permissions 用户数、role_users 用户数、ACL 条目数。
func writeImport(ctx context.Context, scoped state.Store, plan *importPlan, roles map[string]roleDefinition, acl aclSnapshot) (int, int, int, error) {
	if plan == nil {
		plan = &importPlan{}
	}
	var ops []writeOp

	// 直接授权。
	permUsers := make(map[string]bool, len(plan.perms))
	for user := range plan.perms {
		permUsers[user] = true
	}
	manifestPermUsers, err := listManifestUsers(ctx, scoped, "user:")
	if err != nil {
		return 0, 0, 0, err
	}
	for user := range manifestPermUsers {
		permUsers[user] = true
	}
	for _, user := range sortedKeys(permUsers) {
		desired, newManifest, err := mergeImportedSet(ctx, scoped, "user:"+user, "user:"+user, plan.perms[user])
		if err != nil {
			return 0, 0, 0, err
		}
		current, _, err := readStringSet(ctx, scoped, permissionNamespace, "user:"+user)
		if err != nil {
			return 0, 0, 0, err
		}
		if !equalSet(desired, current) {
			raw, err := marshalStringSet(desired)
			if err != nil {
				return 0, 0, 0, err
			}
			ops = append(ops, writeOp{namespace: permissionNamespace, key: "user:" + user, value: raw})
		}
		if err := appendManifestSetOp(&ops, ctx, scoped, "user:"+user, newManifest); err != nil {
			return 0, 0, 0, err
		}
	}

	// 角色定义先于分配写入；插件启动时两份状态都会加载。
	roleDefManifest, _, err := readStringSet(ctx, scoped, importNamespace, "roledef")
	if err != nil {
		return 0, 0, 0, err
	}
	newRoleDefManifest := cloneSet(roleDefManifest)
	roleNames := make([]string, 0, len(roles))
	for name := range roles {
		roleNames = append(roleNames, name)
	}
	sort.Strings(roleNames)
	for _, name := range roleNames {
		exists, err := keyExists(ctx, scoped, permissionNamespace, "role:"+name)
		if err != nil {
			return 0, 0, 0, err
		}
		if exists {
			// v2 已有定义：保留 v2，不覆盖用户调整过的等级/权限。
			newRoleDefManifest[name] = true
			continue
		}
		if roleDefManifest[name] {
			// 曾导入但已在 v2 删除：重跑不复活。
			continue
		}
		def := roles[name]
		def.Name = name
		raw, err := jsonx.Marshal(def)
		if err != nil {
			return 0, 0, 0, err
		}
		ops = append(ops, writeOp{namespace: permissionNamespace, key: "role:" + name, value: raw})
		newRoleDefManifest[name] = true
	}
	if err := appendManifestSetOp(&ops, ctx, scoped, "roledef", newRoleDefManifest); err != nil {
		return 0, 0, 0, err
	}

	// 用户角色分配。
	roleUsers := make(map[string]bool, len(plan.userRoles))
	for user := range plan.userRoles {
		roleUsers[user] = true
	}
	manifestRoleUsers, err := listManifestUsers(ctx, scoped, "roles:")
	if err != nil {
		return 0, 0, 0, err
	}
	for user := range manifestRoleUsers {
		roleUsers[user] = true
	}
	for _, user := range sortedKeys(roleUsers) {
		desired, newManifest, err := mergeImportedSet(ctx, scoped, "roles:"+user, "roles:"+user, plan.userRoles[user])
		if err != nil {
			return 0, 0, 0, err
		}
		current, _, err := readStringSet(ctx, scoped, permissionNamespace, "roles:"+user)
		if err != nil {
			return 0, 0, 0, err
		}
		if !equalSet(desired, current) {
			raw, err := marshalStringSet(desired)
			if err != nil {
				return 0, 0, 0, err
			}
			ops = append(ops, writeOp{namespace: permissionNamespace, key: "roles:" + user, value: raw})
		}
		if err := appendManifestSetOp(&ops, ctx, scoped, "roles:"+user, newManifest); err != nil {
			return 0, 0, 0, err
		}
	}

	// ACL 模式：只有 v2 尚未设置时才写入；已存在（包括用户调整过的模式）
	// 一律保留。清单记录上次导入值，防止 v2 删除后被重跑复活。
	if acl.HasMode {
		currentMode, exists, err := readRaw(ctx, scoped, aclNamespace, "mode")
		if err != nil {
			return 0, 0, 0, err
		}
		manifestMode, hasManifest, err := readRaw(ctx, scoped, importNamespace, "acl-mode")
		if err != nil {
			return 0, 0, 0, err
		}
		switch {
		case exists:
			// 保留 v2 当前模式；若清单尚未记录，则记录 v2 值作为基线。
			if !hasManifest || string(manifestMode) != string(currentMode) {
				ops = append(ops, writeOp{namespace: importNamespace, key: "acl-mode", value: currentMode})
			}
		case !hasManifest:
			// 首次导入且 v2 未设置模式：显式写入 v1 模式（包括 disabled）。
			ops = append(ops, writeOp{namespace: aclNamespace, key: "mode", value: []byte(acl.Mode)})
			ops = append(ops, writeOp{namespace: importNamespace, key: "acl-mode", value: []byte(acl.Mode)})
		}
	}

	// ACL 条目：逐个合并且不复活已删除条目。
	aclManifest, _, err := readStringSet(ctx, scoped, importNamespace, "acl")
	if err != nil {
		return 0, 0, 0, err
	}
	newACLManifest := cloneSet(aclManifest)
	for _, user := range sortedStringKeys(acl.Entries) {
		exists, err := keyExists(ctx, scoped, aclNamespace, "user:"+user)
		if err != nil {
			return 0, 0, 0, err
		}
		if exists {
			newACLManifest[user] = true
			continue
		}
		if aclManifest[user] {
			// 曾在 v1 导入但已在 v2 删除：不复活。
			continue
		}
		remark := acl.Entries[user]
		raw := []byte("1")
		if remark != "" {
			var err error
			raw, err = jsonx.Marshal(aclStateEntry{Remark: remark})
			if err != nil {
				return 0, 0, 0, err
			}
		}
		ops = append(ops, writeOp{namespace: aclNamespace, key: "user:" + user, value: raw})
		newACLManifest[user] = true
	}
	if err := appendManifestSetOp(&ops, ctx, scoped, "acl", newACLManifest); err != nil {
		return 0, 0, 0, err
	}

	if err := applyOps(ctx, scoped, ops); err != nil {
		return 0, 0, 0, err
	}
	return len(plan.perms), len(plan.userRoles), len(acl.Entries), nil
}

// writeState 保留 ACL 导入的旧签名，供只关心权限与 ACL 的调用方使用。
func writeState(ctx context.Context, scoped state.Store, perms map[string]map[string]bool, acl aclSnapshot) (int, int, error) {
	plan := &importPlan{perms: perms}
	users, _, aclUsers, err := writeImport(ctx, scoped, plan, nil, acl)
	return users, aclUsers, err
}

// mergeImportedSet 计算一次非破坏性合并。
//
// currentKey 与 manifestKey 分别指向 permission 与 permission-import
// namespace。v1 中已存在于 v2 的条目只记入清单；清单中有但 v2 已删除的
// 条目视为在 v2 撤销，不重新加回（#269）。
func mergeImportedSet(ctx context.Context, scoped state.Store, currentKey, manifestKey string, v1 map[string]bool) (map[string]bool, map[string]bool, error) {
	current, _, err := readStringSet(ctx, scoped, permissionNamespace, currentKey)
	if err != nil {
		return nil, nil, err
	}
	manifest, _, err := readStringSet(ctx, scoped, importNamespace, manifestKey)
	if err != nil {
		return nil, nil, err
	}
	desired := cloneSet(current)
	newManifest := cloneSet(manifest)
	for item := range v1 {
		switch {
		case current[item]:
			newManifest[item] = true
		case manifest[item]:
			// 曾在 v1 导入但在 v2 被撤销：不复活。
		default:
			desired[item] = true
			newManifest[item] = true
		}
	}
	return desired, newManifest, nil
}

func appendManifestSetOp(ops *[]writeOp, ctx context.Context, scoped state.Store, key string, newManifest map[string]bool) error {
	manifest, _, err := readStringSet(ctx, scoped, importNamespace, key)
	if err != nil {
		return err
	}
	if equalSet(newManifest, manifest) {
		return nil
	}
	raw, err := marshalStringSet(newManifest)
	if err != nil {
		return err
	}
	*ops = append(*ops, writeOp{namespace: importNamespace, key: key, value: raw})
	return nil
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

func listManifestUsers(ctx context.Context, scoped state.Store, prefix string) (map[string]bool, error) {
	items, err := scoped.List(ctx, importNamespace, prefix, 0)
	if err != nil {
		return nil, err
	}
	users := make(map[string]bool, len(items))
	for _, item := range items {
		user := strings.TrimPrefix(item.Key, prefix)
		if user != "" {
			users[user] = true
		}
	}
	return users, nil
}

func readRaw(ctx context.Context, scoped state.Store, namespace, key string) ([]byte, bool, error) {
	raw, err := scoped.Get(ctx, namespace, key)
	if errors.Is(err, state.ErrNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return raw, true, nil
}

func keyExists(ctx context.Context, scoped state.Store, namespace, key string) (bool, error) {
	_, exists, err := readRaw(ctx, scoped, namespace, key)
	return exists, err
}

func readStringSet(ctx context.Context, scoped state.Store, namespace, key string) (map[string]bool, bool, error) {
	set := make(map[string]bool)
	raw, exists, err := readRaw(ctx, scoped, namespace, key)
	if err != nil || !exists {
		return set, false, err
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

func sortedStringKeys(set map[string]string) []string {
	out := make([]string, 0, len(set))
	for key := range set {
		out = append(out, key)
	}
	sort.Strings(out)
	return out
}

func parseAccount(raw string) (identity.AccountRef, error) {
	parts := strings.Split(raw, "/")
	if len(parts) != 3 {
		return identity.AccountRef{}, fmt.Errorf("account must be tenant/platform/account")
	}
	ref := identity.AccountRef{Tenant: parts[0], Platform: parts[1], Account: parts[2]}
	return ref, ref.Validate()
}

func loadImport(db *sql.DB) (*importPlan, error) {
	plan := &importPlan{
		perms:         make(map[string]map[string]bool),
		userRoles:     make(map[string]map[string]bool),
		customRoles:   make(map[string]bool),
		reservedRoles: make(map[string]bool),
		reservedUsers: make(map[string]map[string]bool),
	}
	add := func(user, perm string) {
		if user == "" || perm == "" {
			return
		}
		if plan.perms[user] == nil {
			plan.perms[user] = make(map[string]bool)
		}
		plan.perms[user][perm] = true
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
			role = normalizeSourceRoleName(role)
			if role == "" {
				continue
			}
			// v1 内置角色按原语义展开为权限串。
			if isV1BuiltinRole(role) {
				for _, permission := range expandV1Role(role) {
					add(user, permission)
				}
				continue
			}
			// 自定义角色只写 roles:<user> 角色分配，不再写裸字符串授权：
			// 裸字符串会把角色名当成权限串，名称碰巧是 "*"/"owner" 时
			// 会静默提权。v2 内置名无法重新定义，必须显式报告。
			plan.customRoles[role] = true
			if isV2BuiltinRole(role) || !safeImportedRoleName(role) {
				plan.reservedRoles[role] = true
				if user != "" {
					if plan.reservedUsers[role] == nil {
						plan.reservedUsers[role] = make(map[string]bool)
					}
					plan.reservedUsers[role][user] = true
				}
				continue
			}
			if user != "" {
				if plan.userRoles[user] == nil {
					plan.userRoles[user] = make(map[string]bool)
				}
				plan.userRoles[user][role] = true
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
	return plan, nil
}

// loadPermissions 保留旧签名，返回展开后的直接授权。
func loadPermissions(db *sql.DB) (map[string]map[string]bool, error) {
	plan, err := loadImport(db)
	if err != nil {
		return nil, err
	}
	return plan.perms, nil
}

// expandV1Role 把 v1 内置角色展开为 v2 可识别的权限串。
//
// v2 现在支持自定义角色对象/等级；未知自定义角色保留角色名并写入
// roles:<user>，等用户通过 plugins.permission.roles 或 -roles 定义后生效。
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
