// Command remilia-import 将 v1 的权限/ACL、插件数据与 messagelog 历史导入 v2。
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
// # SQLite（messagelog，#453）
//
// 读取 v1 messagelog 的只读 SQLite（默认与 -db 同目录的 messagelog.db，或
// -msglog-db 显式指定；v1 配置 messagelog.db_path 可指向其他路径），把
// message_records / message_attachments（旧库兼容 attachment_records）与
// message_mentions 映射到 v2 messagelog 的 JSONL 或 SQLite 后端（-msglog-backend，
// 目录 -msglog-dir，默认 data/<tenant>/<platform>/<account>/messages）：
// timestamp、chat/user/event ID、platform_message_id→native_id、kind、text、
// direction（is_outbound→out）与附件元数据 type/url/mime/name/size/media_id
// 保留；v1 的 request/reply 链、撤回/编辑墓碑、出站发送状态、消息提及
// （mentions）等无法映射的字段在报告中显式列出（note: unmappable v1 fields），
// 不会中止有效记录。导入按 event_id 幂等、-dry-run 不打开/创建目标存储、按批
// 原子提交，中断后重跑不会产生重复记录或半批数据。v1 数据库（含 -wal/-shm/-journal）
// 只读复制到私有临时快照后读取，源文件不修改；v1 与 v2 不要同时运行同一账号。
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
	"os/signal"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	_ "github.com/glebarez/go-sqlite"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/app"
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
	// 信号取消会经由原子批次写入传播：当前批回滚，已提交批保留，重跑幂等。
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	return runWithContext(ctx, os.Args[1:], os.Stdout, os.Stderr)
}

// runWith 是 run 的可测试入口：参数与输出显式注入，便于验证 dry-run 报告。
func runWith(args []string, stdout, stderr io.Writer) error {
	return runWithContext(context.Background(), args, stdout, stderr)
}

func runWithContext(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if ctx == nil {
		ctx = context.Background()
	}
	fs := flag.NewFlagSet("remilia-import", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dbPath := fs.String("db", "data/bot.db", "v1 SQLite database path")
	stateDir := fs.String("state-dir", "", "v2 state directory (default data/<tenant>/<platform>/<account>/state; must match runtime state_dir/state.dir)")
	stateBackend := fs.String("state-backend", "file", "v2 state backend: file | sqlite (must match runtime state.backend; recommended: sqlite)")
	configPath := fs.String("config", "", "optional v2 config path; infer and verify -state-backend/-state-dir against runtime state.backend/accounts[].state_dir")
	account := fs.String("account", "", "account ref: tenant/platform/account")
	rolesPath := fs.String("roles", "", "custom v2 role definitions (JSON/YAML)")
	dryRun := fs.Bool("dry-run", false, "print changes without writing")
	kvRoot := fs.String("v1-kv-root", "", "v1 data root containing welcome/, customcommands/, autoresponder/ LevelDB directories")
	welcomeKV := fs.String("v1-welcome-kv", "", "explicit v1 welcome LevelDB directory (overrides -v1-kv-root)")
	customCommandsKV := fs.String("v1-customcommands-kv", "", "explicit v1 customcommands LevelDB directory (overrides -v1-kv-root)")
	autoresponderKV := fs.String("v1-autoresponder-kv", "", "explicit v1 autoresponder LevelDB directory (overrides -v1-kv-root)")
	msglogDB := fs.String("msglog-db", "", "v1 messagelog SQLite database path (default <dir of -db>/messagelog.db or <v1-kv-root>/db/messagelog.db)")
	msglogDir := fs.String("msglog-dir", "", "v2 messagelog messages directory (default data/<tenant>/<platform>/<account>/messages)")
	msglogBackend := fs.String("msglog-backend", "jsonl", "v2 messagelog backend: jsonl | sqlite")
	typesRaw := fs.String("types", "all", "data types: all or comma list of permission,acl,welcome,customcommands,autoresponder,messagelog")
	force := fs.Bool("force", false, "overwrite conflicting non-empty v2 values in welcome/customcommands/autoresponder")
	var roleLevels roleLevelFlags
	fs.Var(&roleLevels, "role-level", "custom role level name=level (repeatable)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	msglogDBExplicit := false
	stateDirExplicit := false
	stateBackendExplicit := false
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "msglog-db":
			msglogDBExplicit = true
		case "state-dir":
			stateDirExplicit = true
		case "state-backend":
			stateBackendExplicit = true
		}
	})
	types, err := parseImportTypes(*typesRaw)
	if err != nil {
		return err
	}
	stateBackendName, err := normalizeImportStateBackend(*stateBackend)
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
	if err := ctx.Err(); err != nil {
		return err
	}
	dir := *stateDir
	if dir == "" {
		dir = fmt.Sprintf("data/%s/%s/%s/state", ref.Tenant, ref.Platform, ref.Account)
	}
	msglogDBPath := strings.TrimSpace(*msglogDB)
	if msglogDBPath == "" {
		if root := strings.TrimSpace(*kvRoot); root != "" {
			msglogDBPath = filepath.Join(root, "db", "messagelog.db")
		} else {
			msglogDBPath = filepath.Join(filepath.Dir(*dbPath), "messagelog.db")
		}
		// 兼容把 message_records 表放在 -db 同一 SQLite 文件中的导出/夹具。
		if _, statErr := os.Stat(msglogDBPath); errors.Is(statErr, os.ErrNotExist) &&
			sqliteFileHasTable(*dbPath, "message_records") {
			msglogDBPath = strings.TrimSpace(*dbPath)
		}
	}
	msglogDirPath := strings.TrimSpace(*msglogDir)
	if msglogDirPath == "" {
		msglogDirPath = filepath.Join("data", ref.Tenant, ref.Platform, ref.Account, "messages")
	}
	msglogBackendName := strings.ToLower(strings.TrimSpace(*msglogBackend))
	if msglogBackendName == "" {
		msglogBackendName = "jsonl"
	}
	// permission/acl/welcome/customcommands/autoresponder 依赖 v2 state 快照；
	// 只导入 messagelog 时不读取也不创建 state。
	needState := types.has(typePermission) || types.has(typeACL) || types.has(typeWelcome) ||
		types.has(typeCustomCommands) || types.has(typeAutoresponder)
	if needState && strings.TrimSpace(*configPath) != "" {
		// #647：显式传入运行时配置时，校验（或推断）目标后端/目录与 v2 配置一致，
		// 避免把 state 写入 v2 永远不会读取的后端或目录。
		cfg, cfgErr := app.LoadConfigForDoctor(*configPath)
		if cfgErr != nil {
			return fmt.Errorf("load -config %s: %w", *configPath, cfgErr)
		}
		target, targetErr := resolveRuntimeStateTarget(cfg, ref)
		if targetErr != nil {
			return targetErr
		}
		if !stateBackendExplicit {
			stateBackendName = target.Backend
		}
		if !stateDirExplicit {
			dir = target.Dir
		}
		if stateBackendName != target.Backend {
			return fmt.Errorf("state backend mismatch: -state-backend=%s but config %s has state.backend=%s for account %s; import with -state-backend %s (or omit it with -config) so v2 can read the imported state",
				stateBackendName, *configPath, target.Backend, ref.Key(), target.Backend)
		}
		if !sameStateDir(dir, target.Dir) {
			return fmt.Errorf("state dir mismatch: target %s but config %s expects account %s state dir %s; pass -state-dir %s (or omit it with -config)",
				dir, *configPath, ref.Key(), target.Dir, target.Dir)
		}
	}
	if needState {
		if err := guardStateDirBackend(dir, stateBackendName); err != nil {
			return err
		}
	}
	var snapshot *snapshotStore
	if needState {
		// dry-run 与正常导入都需要读取现有 v2 state（只读快照），用于报告有效的
		// acl/mode 以及逐项 add/remove/skip 差异决策（#269/#347）。
		snapshot, err = loadStateSnapshot(ctx, stateBackendName, dir, ref.Key())
		if err != nil {
			return err
		}
	} else {
		snapshot = newSnapshotStore()
	}
	snapshotScoped := state.Scoped(snapshot, ref.Key())

	// SQLite 只在选中 permission/acl 时打开；只迁移 KV 数据时不需要 v1 数据库。
	var plan *importPlan
	acl := aclSnapshot{Entries: make(map[string]string)}
	var db *sql.DB
	if types.has(typePermission) || types.has(typeACL) {
		snap, err := openV1Database(*dbPath, types)
		if err != nil {
			return err
		}
		defer func() { _ = snap.Close() }()
		db = snap.DB()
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
	aclMode := "not-selected"
	if types.has(typeACL) {
		aclMode, err = effectiveACLMode(ctx, snapshotScoped, acl)
		if err != nil {
			return err
		}
	}
	if needState {
		fmt.Fprintf(stdout, "account=%s types=%s state_backend=%s state_dir=%s users=%d acl_mode=%s acl_users=%d acl_unmapped=%d\n",
			ref.Key(), strings.Join(types.names(), ","), stateBackendName, dir, len(plan.perms), aclMode, len(acl.Entries), acl.Unmapped)
	} else {
		fmt.Fprintf(stdout, "account=%s types=%s users=%d acl_mode=%s acl_users=%d acl_unmapped=%d\n",
			ref.Key(), strings.Join(types.names(), ","), len(plan.perms), aclMode, len(acl.Entries), acl.Unmapped)
	}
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

	msglogImported := 0
	var msglogReport *legacyReport
	var msglogErr error
	if types.has(typeMessagelog) {
		msglogReport, msglogImported, msglogErr = importV1Messagelog(ctx, msglogImportOptions{
			sourcePath:      msglogDBPath,
			targetDir:       msglogDirPath,
			targetBackend:   msglogBackendName,
			dryRun:          *dryRun,
			missingSourceOK: !msglogDBExplicit && types.all,
		})
		if msglogReport != nil {
			reports = append(reports, msglogReport)
		}
		if msglogErr != nil {
			if !*dryRun {
				for _, report := range reports {
					printLegacyReport(stdout, report, false)
				}
			}
			return msglogErr
		}
	}

	writeRoles := roleDefs
	if !types.has(typePermission) {
		writeRoles = nil
	}
	if *dryRun {
		if types.has(typePermission) {
			printPermissions(stdout, plan.perms)
		}
		if types.has(typeACL) {
			printACL(stdout, acl)
		}
		var decisions []importDecision
		if types.has(typePermission) || types.has(typeACL) {
			_, importDecisions, err := buildImportOps(ctx, snapshotScoped, plan, writeRoles, acl)
			if err != nil {
				return err
			}
			decisions = append(decisions, importDecisions...)
		}
		legacyDecisions, err := planLegacyDecisions(ctx, snapshotScoped, reports, *force)
		if err != nil {
			return err
		}
		decisions = append(decisions, legacyDecisions...)
		for _, report := range reports {
			printLegacyReport(stdout, report, true)
		}
		printDecisions(stdout, decisions)
		if types.has(typeMessagelog) {
			fmt.Fprintln(stdout, "dry-run: no messages written")
		}
		if needState {
			fmt.Fprintf(stdout, "dry-run: state backend=%s dir=%s\n", stateBackendName, dir)
		}
		fmt.Fprintln(stdout, "dry-run: no state written")
		return errors.Join(roleReportError(plan, roleDefs), legacyUnmappedError(reports))
	}

	users, roleUsers, aclUsers := 0, 0, 0
	written := map[string]int{}
	if needState {
		var store state.Store
		switch stateBackendName {
		case importStateBackendFile:
			s, err := filestore.Open(filestore.Config{Dir: dir})
			if err != nil {
				return err
			}
			store = s
		case importStateBackendSQLite:
			s, err := sqlitestore.Open(sqlitestore.Config{Path: filepath.Join(dir, "state.db")})
			if err != nil {
				return err
			}
			defer func() { _ = s.Close() }()
			store = s
		default:
			return fmt.Errorf("unsupported state backend %q (want file or sqlite)", stateBackendName)
		}
		scoped := state.Scoped(store, ref.Key())
		if types.has(typePermission) || types.has(typeACL) {
			// 同一事务式应用 permission/ACL 与 legacy 写入：任一键失败时整体回滚，
			// 不留下“授权/ACL 已写、legacy 失败”的半成品 state。
			users, roleUsers, aclUsers, written, err = writeImportAndLegacy(ctx, scoped, plan, writeRoles, acl, reports, *force)
			if err != nil {
				return err
			}
		} else {
			written, err = writeLegacyReports(ctx, scoped, reports, *force)
			if err != nil {
				return err
			}
		}
	}
	for _, report := range reports {
		printLegacyReport(stdout, report, false)
	}
	fmt.Fprintf(stdout, "imported permissions=%d role_users=%d acl_users=%d acl_mode=%s welcome=%d customcommands=%d autoresponder=%d messagelog=%d msglog_backend=%s msglog_dir=%s state_backend=%s state=%s\n",
		users, roleUsers, aclUsers, aclMode, written[typeWelcome], written[typeCustomCommands], written[typeAutoresponder],
		msglogImported, msglogBackendName, msglogDirPath, stateBackendName, dir)
	return errors.Join(roleReportError(plan, roleDefs), legacyUnmappedError(reports))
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
	ops, _, err := buildImportOps(ctx, scoped, plan, roles, acl)
	if err != nil {
		return 0, 0, 0, err
	}
	if err := applyOps(ctx, scoped, ops); err != nil {
		return 0, 0, 0, err
	}
	return len(plan.perms), len(plan.userRoles), len(acl.Entries), nil
}

// buildImportOps 计算 permission/role/ACL 的写入操作和逐项差异决策。
//
// 该函数只读取 state，不写入；正常导入在 applyOps 前调用，dry-run 则对只读
// 快照调用并丢弃 ops，只打印决策（#269）。
func buildImportOps(ctx context.Context, scoped state.Store, plan *importPlan, roles map[string]roleDefinition, acl aclSnapshot) ([]writeOp, []importDecision, error) {
	if plan == nil {
		plan = &importPlan{}
	}
	var ops []writeOp
	var decisions []importDecision

	// 直接授权。
	permUsers := make(map[string]bool, len(plan.perms))
	for user := range plan.perms {
		permUsers[user] = true
	}
	manifestPermUsers, err := listManifestUsers(ctx, scoped, "user:")
	if err != nil {
		return nil, nil, err
	}
	for user := range manifestPermUsers {
		permUsers[user] = true
	}
	for _, user := range sortedKeys(permUsers) {
		key := "user:" + user
		current, _, err := readStringSet(ctx, scoped, permissionNamespace, key)
		if err != nil {
			return nil, nil, err
		}
		manifest, _, err := readStringSet(ctx, scoped, importNamespace, key)
		if err != nil {
			return nil, nil, err
		}
		merge := mergeImportedSetValues(current, manifest, plan.perms[user])
		desired, newManifest := merge.desired, merge.manifest
		decisions = append(decisions, setMergeDecisions(permissionNamespace, key, merge)...)
		if !equalSet(desired, current) {
			raw, err := marshalStringSet(desired)
			if err != nil {
				return nil, nil, err
			}
			ops = append(ops, writeOp{namespace: permissionNamespace, key: key, value: raw})
		}
		if err := appendManifestSetOp(&ops, ctx, scoped, key, newManifest); err != nil {
			return nil, nil, err
		}
	}

	// 角色定义先于分配写入；插件启动时两份状态都会加载。
	roleDefManifest, _, err := readStringSet(ctx, scoped, importNamespace, "roledef")
	if err != nil {
		return nil, nil, err
	}
	newRoleDefManifest := cloneSet(roleDefManifest)
	roleNames := make([]string, 0, len(roles))
	for name := range roles {
		roleNames = append(roleNames, name)
	}
	sort.Strings(roleNames)
	for _, name := range roleNames {
		key := "role:" + name
		exists, err := keyExists(ctx, scoped, permissionNamespace, key)
		if err != nil {
			return nil, nil, err
		}
		if exists {
			// v2 已有定义：保留 v2，不覆盖用户调整过的等级/权限。
			newRoleDefManifest[name] = true
			decisions = append(decisions, importDecision{
				Action: decisionSkip, Namespace: permissionNamespace, Key: key, Item: name, Reason: reasonAlreadyInV2,
			})
			continue
		}
		if roleDefManifest[name] {
			// 曾导入但已在 v2 删除：重跑不复活。
			decisions = append(decisions, importDecision{
				Action: decisionSkip, Namespace: permissionNamespace, Key: key, Item: name, Reason: reasonRevokedNotRestored,
			})
			continue
		}
		def := roles[name]
		def.Name = name
		raw, err := jsonx.Marshal(def)
		if err != nil {
			return nil, nil, err
		}
		ops = append(ops, writeOp{namespace: permissionNamespace, key: key, value: raw})
		newRoleDefManifest[name] = true
		decisions = append(decisions, importDecision{
			Action: decisionAdd, Namespace: permissionNamespace, Key: key, Item: name, Reason: reasonMissingInV2,
		})
	}
	if err := appendManifestSetOp(&ops, ctx, scoped, "roledef", newRoleDefManifest); err != nil {
		return nil, nil, err
	}
	currentRoleDefs, err := scoped.List(ctx, permissionNamespace, "role:", 0)
	if err != nil {
		return nil, nil, err
	}
	for _, item := range currentRoleDefs {
		name := strings.TrimPrefix(item.Key, "role:")
		if _, ok := roles[name]; ok {
			continue
		}
		decisions = append(decisions, importDecision{
			Action: decisionSkip, Namespace: permissionNamespace, Key: item.Key, Item: name,
			Reason: reasonPreservedV2Only, Preserved: true,
		})
	}

	// 用户角色分配。
	roleUsers := make(map[string]bool, len(plan.userRoles))
	for user := range plan.userRoles {
		roleUsers[user] = true
	}
	manifestRoleUsers, err := listManifestUsers(ctx, scoped, "roles:")
	if err != nil {
		return nil, nil, err
	}
	for user := range manifestRoleUsers {
		roleUsers[user] = true
	}
	for _, user := range sortedKeys(roleUsers) {
		key := "roles:" + user
		current, _, err := readStringSet(ctx, scoped, permissionNamespace, key)
		if err != nil {
			return nil, nil, err
		}
		manifest, _, err := readStringSet(ctx, scoped, importNamespace, key)
		if err != nil {
			return nil, nil, err
		}
		merge := mergeImportedSetValues(current, manifest, plan.userRoles[user])
		desired, newManifest := merge.desired, merge.manifest
		decisions = append(decisions, setMergeDecisions(permissionNamespace, key, merge)...)
		if !equalSet(desired, current) {
			raw, err := marshalStringSet(desired)
			if err != nil {
				return nil, nil, err
			}
			ops = append(ops, writeOp{namespace: permissionNamespace, key: key, value: raw})
		}
		if err := appendManifestSetOp(&ops, ctx, scoped, key, newManifest); err != nil {
			return nil, nil, err
		}
	}

	// ACL 模式：与现有 v2 模式不一致时拒绝导入（#347），一致时保留 v2 当前
	// 模式；清单记录上次导入值，防止 v2 删除后被重跑复活。
	currentMode, modeExists, err := readRaw(ctx, scoped, aclNamespace, "mode")
	if err != nil {
		return nil, nil, err
	}
	manifestMode, hasManifest, err := readRaw(ctx, scoped, importNamespace, "acl-mode")
	if err != nil {
		return nil, nil, err
	}
	if acl.HasMode {
		effectiveMode, mismatch := resolveACLMode(currentMode, modeExists, hasManifest, acl)
		if mismatch {
			return nil, nil, aclModeMismatchError(effectiveMode, acl.Mode)
		}
		switch {
		case modeExists:
			// 保留 v2 当前模式；若清单尚未记录，则记录 v2 值作为基线。
			decisions = append(decisions, importDecision{
				Action: decisionSkip, Namespace: aclNamespace, Key: "mode", Item: string(currentMode), Reason: reasonExistingMode,
			})
			if !hasManifest || string(manifestMode) != string(currentMode) {
				ops = append(ops, writeOp{namespace: importNamespace, key: "acl-mode", value: currentMode})
			}
		case !hasManifest:
			// 首次导入且 v2 未设置模式：显式写入 v1 模式（包括 disabled）。
			ops = append(ops, writeOp{namespace: aclNamespace, key: "mode", value: []byte(acl.Mode)})
			ops = append(ops, writeOp{namespace: importNamespace, key: "acl-mode", value: []byte(acl.Mode)})
			decisions = append(decisions, importDecision{
				Action: decisionAdd, Namespace: aclNamespace, Key: "mode", Item: acl.Mode, Reason: reasonFirstImport,
			})
		default:
			// v2 删除了曾导入的模式：不复活。
			decisions = append(decisions, importDecision{
				Action: decisionSkip, Namespace: aclNamespace, Key: "mode", Item: acl.Mode, Reason: reasonDeletedNotRestore,
			})
		}
	} else if modeExists {
		decisions = append(decisions, importDecision{
			Action: decisionSkip, Namespace: aclNamespace, Key: "mode", Item: string(currentMode), Reason: reasonExistingMode,
		})
	} else {
		decisions = append(decisions, importDecision{
			Action: decisionSkip, Namespace: aclNamespace, Key: "mode", Reason: reasonV1NoACLMode,
		})
	}

	// ACL 条目：逐个合并且不复活已删除条目。
	aclManifest, _, err := readStringSet(ctx, scoped, importNamespace, "acl")
	if err != nil {
		return nil, nil, err
	}
	newACLManifest := cloneSet(aclManifest)
	for _, user := range sortedStringKeys(acl.Entries) {
		key := "user:" + user
		exists, err := keyExists(ctx, scoped, aclNamespace, key)
		if err != nil {
			return nil, nil, err
		}
		if exists {
			newACLManifest[user] = true
			decisions = append(decisions, importDecision{
				Action: decisionSkip, Namespace: aclNamespace, Key: key, Item: user, Reason: reasonAlreadyInV2,
			})
			continue
		}
		if aclManifest[user] {
			// 曾在 v1 导入但已在 v2 删除：不复活。
			decisions = append(decisions, importDecision{
				Action: decisionSkip, Namespace: aclNamespace, Key: key, Item: user, Reason: reasonDeletedNotRestore,
			})
			continue
		}
		remark := acl.Entries[user]
		raw := []byte("1")
		if remark != "" {
			var err error
			raw, err = jsonx.Marshal(aclStateEntry{Remark: remark})
			if err != nil {
				return nil, nil, err
			}
		}
		ops = append(ops, writeOp{namespace: aclNamespace, key: key, value: raw})
		newACLManifest[user] = true
		decisions = append(decisions, importDecision{
			Action: decisionAdd, Namespace: aclNamespace, Key: key, Item: user, Reason: reasonMissingInV2,
		})
	}
	if err := appendManifestSetOp(&ops, ctx, scoped, "acl", newACLManifest); err != nil {
		return nil, nil, err
	}
	currentACLEntries, err := scoped.List(ctx, aclNamespace, "user:", 0)
	if err != nil {
		return nil, nil, err
	}
	for _, item := range currentACLEntries {
		user := strings.TrimPrefix(item.Key, "user:")
		if _, ok := acl.Entries[user]; ok {
			continue
		}
		decisions = append(decisions, importDecision{
			Action: decisionSkip, Namespace: aclNamespace, Key: item.Key, Item: user,
			Reason: reasonPreservedV2Only, Preserved: true,
		})
	}
	return ops, decisions, nil
}

// writeState 保留 ACL 导入的旧签名，供只关心权限与 ACL 的调用方使用。
func writeState(ctx context.Context, scoped state.Store, perms map[string]map[string]bool, acl aclSnapshot) (int, int, error) {
	plan := &importPlan{perms: perms}
	users, _, aclUsers, err := writeImport(ctx, scoped, plan, nil, acl)
	return users, aclUsers, err
}

// setMergeResult 是一次非破坏性集合合并的结果与决策分类。
type setMergeResult struct {
	desired   map[string]bool
	manifest  map[string]bool
	added     []string
	already   []string
	revoked   []string
	preserved []string
}

// mergeImportedSetValues 计算一次非破坏性合并（#269）。
//
// v1 中已存在于 v2 的条目只记入清单；清单中有但 v2 已删除的条目视为在
// v2 撤销，不重新加回；v2 中存在但 v1 没有的条目保留并标记为 preserved。
func mergeImportedSetValues(current, manifest, v1 map[string]bool) setMergeResult {
	result := setMergeResult{
		desired:  cloneSet(current),
		manifest: cloneSet(manifest),
	}
	for _, item := range sortedKeys(v1) {
		switch {
		case current[item]:
			result.already = append(result.already, item)
			result.manifest[item] = true
		case manifest[item]:
			result.revoked = append(result.revoked, item)
		default:
			result.added = append(result.added, item)
			result.desired[item] = true
			result.manifest[item] = true
		}
	}
	for _, item := range sortedKeys(current) {
		if !v1[item] {
			result.preserved = append(result.preserved, item)
		}
	}
	return result
}

func setMergeDecisions(namespace, key string, merge setMergeResult) []importDecision {
	decisions := make([]importDecision, 0, len(merge.added)+len(merge.already)+len(merge.revoked)+len(merge.preserved))
	for _, item := range merge.added {
		decisions = append(decisions, importDecision{
			Action: decisionAdd, Namespace: namespace, Key: key, Item: item, Reason: reasonMissingInV2,
		})
	}
	for _, item := range merge.already {
		decisions = append(decisions, importDecision{
			Action: decisionSkip, Namespace: namespace, Key: key, Item: item, Reason: reasonAlreadyInV2,
		})
	}
	for _, item := range merge.revoked {
		decisions = append(decisions, importDecision{
			Action: decisionSkip, Namespace: namespace, Key: key, Item: item, Reason: reasonRevokedNotRestored,
		})
	}
	for _, item := range merge.preserved {
		decisions = append(decisions, importDecision{
			Action: decisionSkip, Namespace: namespace, Key: key, Item: item,
			Reason: reasonPreservedV2Only, Preserved: true,
		})
	}
	return decisions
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

const importRollbackTimeout = 10 * time.Second

// applyOps 顺序写入并记录旧值；任一写入失败时回滚已写入的 key。
// 回滚使用脱离调用方取消信号的独立有界上下文，避免 SIGINT/超时后
// 回滚写入同样以 context canceled 失败而留下部分导入状态（#566）。
func applyOps(ctx context.Context, scoped state.Store, ops []writeOp) error {
	if ctx == nil {
		ctx = context.Background()
	}
	type applied struct {
		op      writeOp
		old     []byte
		existed bool
	}
	done := make([]applied, 0, len(ops))
	rollback := func(cause error) error {
		rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), importRollbackTimeout)
		defer cancel()
		var rollbackErrs []error
		for _, item := range slices.Backward(done) {

			var err error
			if item.existed {
				err = scoped.Put(rollbackCtx, item.op.namespace, item.op.key, item.old)
			} else {
				err = scoped.Delete(rollbackCtx, item.op.namespace, item.op.key)
			}
			if err != nil {
				rollbackErrs = append(rollbackErrs, fmt.Errorf("rollback %s/%s: %w", item.op.namespace, item.op.key, err))
			}
		}
		if len(rollbackErrs) > 0 {
			return errors.Join(append([]error{cause, errors.New("rollback incomplete; partial import state may remain")}, rollbackErrs...)...)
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

// defaultACLEffectiveMode 是 v2 acl 插件在未持久化 acl/mode 时的默认模式。
const defaultACLEffectiveMode = "blacklist"

// resolveACLMode 计算 v2 实际生效的 ACL 模式并判断是否与 v1 不一致（#347）。
//
// 已存在的 v2 acl/mode 代表用户当前生效的策略；v1 模式与之不同时拒绝导入，
// 避免把白名单条目写成黑名单拒绝项（或反之）。若 acl/mode 被 v2 删除，运行时
// 使用默认黑名单，同样与 v1 模式比较；只有两者一致时才允许继续合并条目。
func resolveACLMode(currentMode []byte, modeExists, hasManifest bool, acl aclSnapshot) (string, bool) {
	if !acl.HasMode {
		if modeExists {
			return string(currentMode), false
		}
		return "unset", false
	}
	if modeExists {
		effective := string(currentMode)
		return effective, effective != acl.Mode
	}
	if hasManifest {
		return defaultACLEffectiveMode, acl.Mode != defaultACLEffectiveMode
	}
	return acl.Mode, false
}

// effectiveACLMode 返回导入后 v2 实际生效/持久化的 ACL 模式，用于汇总输出。
func effectiveACLMode(ctx context.Context, scoped state.Store, acl aclSnapshot) (string, error) {
	currentMode, modeExists, err := readRaw(ctx, scoped, aclNamespace, "mode")
	if err != nil {
		return "", err
	}
	_, hasManifest, err := readRaw(ctx, scoped, importNamespace, "acl-mode")
	if err != nil {
		return "", err
	}
	effective, _ := resolveACLMode(currentMode, modeExists, hasManifest, acl)
	return effective, nil
}

func aclModeMismatchError(effective, v1Mode string) error {
	return fmt.Errorf("acl mode mismatch: effective v2 acl/mode=%q differs from v1 ACL mode=%q; "+
		"refusing to merge ACL entries to avoid inverting access control; align acl/mode before re-running import",
		effective, v1Mode)
}

// openV1Database 在私有临时快照上打开 v1 SQLite 数据库（#348/#566）。
//
// 源库与 -wal/-shm/-journal 旁路文件只读复制后，以读写模式打开副本，保证
// 未 checkpoint 的 WAL 提交可见且绝不写入 v1 源文件。路径不存在、为空文件、
// 不是文件或所选 -types 没有任何对应 v1 表时返回可操作错误并清理快照。
func openV1Database(path string, types importTypes) (*sqliteSnapshot, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("v1 db path is empty (set -db)")
	}
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("open v1 db %s: file does not exist; check -db (importer reads v1 data through a private read-only snapshot and never creates a new database)", path)
	}
	if err != nil {
		return nil, fmt.Errorf("open v1 db %s: %w", path, err)
	}
	if info.IsDir() {
		return nil, fmt.Errorf("open v1 db %s: path is a directory, want a SQLite database file", path)
	}
	if info.Size() == 0 {
		return nil, fmt.Errorf("open v1 db %s: file is empty (0 bytes); check -db or copy the complete v1 bot.db", path)
	}
	snap, err := openSQLiteSnapshot(path)
	if err != nil {
		return nil, fmt.Errorf("open v1 db %s via private snapshot: %w", path, err)
	}
	requested := requestedV1Tables(types)
	if len(requested) > 0 {
		found := make([]string, 0, len(requested))
		for _, table := range requested {
			ok, err := tableExists(snap.DB(), table)
			if err != nil {
				_ = snap.Close()
				return nil, fmt.Errorf("inspect v1 db %s: %w", path, err)
			}
			if ok {
				found = append(found, table)
			}
		}
		if len(found) == 0 {
			_ = snap.Close()
			return nil, fmt.Errorf("v1 db %s contains none of the requested tables for -types %s (want one of: %s); check -db path and -types",
				path, strings.Join(types.names(), ","), strings.Join(requested, ", "))
		}
	}
	return snap, nil
}

func requestedV1Tables(types importTypes) []string {
	var tables []string
	if types.has(typePermission) {
		tables = append(tables, "user_roles", "user_permissions")
	}
	if types.has(typeACL) {
		tables = append(tables, "acl_config_models", "acl_entry_models")
	}
	return tables
}

// roleReportError 把 role report 中的 unmapped 角色汇总为导入失败（#348）。
//
// 未定义的自定义角色和保留名冲突角色都会让用户丢失授权或无法安全映射，
// 必须在正常导入与 dry-run 中一致地返回非零错误，而不是仅打印报告。
func roleReportError(plan *importPlan, defs map[string]roleDefinition) error {
	if plan == nil {
		return nil
	}
	lines, _, unmapped := roleReportLines(plan, defs)
	if unmapped == 0 {
		return nil
	}
	return fmt.Errorf("role report: unmapped=%d; %s（请定义缺失角色或人工迁移后重试，参考 cmd/remilia-import/README.md）",
		unmapped, strings.Join(lines, "; "))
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
