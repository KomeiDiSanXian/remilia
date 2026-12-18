package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/opt"

	"github.com/KomeiDiSanXian/remilia/v2/builtin/autoresponder"
	"github.com/KomeiDiSanXian/remilia/v2/builtin/customcommands"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

// 可导入的数据类型。permission/acl 来自 v1 SQLite，其余来自各插件自己的 LevelDB。
const (
	typePermission     = "permission"
	typeACL            = "acl"
	typeWelcome        = "welcome"
	typeCustomCommands = "customcommands"
	typeAutoresponder  = "autoresponder"
)

// kvImportTypes 是按 v1 插件目录布局（<root>/<type>）组织的 LevelDB 数据类型。
var kvImportTypes = []string{typeWelcome, typeCustomCommands, typeAutoresponder}

// allImportTypes 是 -types=all 展开后的完整顺序，也是报告与帮助文本的顺序。
// messagelog 追加在末尾，保持既有类型的报告顺序兼容。
var allImportTypes = []string{typePermission, typeACL, typeWelcome, typeCustomCommands, typeAutoresponder, typeMessagelog}

// legacyStateKey 是 v1 各插件写入 LevelDB 的唯一快照键。
const legacyStateKey = "state"

// legacyGlobalGroupID 是 v1 welcome 中全局默认配置的保留键。
const legacyGlobalGroupID = "__global__"

// importTypes 是 -types 解析后的集合；all 保留“完整迁移”语义。
type importTypes struct {
	set map[string]bool
	all bool
}

func parseImportTypes(raw string) (importTypes, error) {
	out := importTypes{set: make(map[string]bool, len(allImportTypes))}
	raw = strings.ToLower(strings.TrimSpace(raw))
	if raw == "" || raw == "all" {
		for _, name := range allImportTypes {
			out.set[name] = true
		}
		out.all = true
		return out, nil
	}
	for part := range strings.SplitSeq(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if part == "all" {
			return parseImportTypes("all")
		}
		if !slices.Contains(allImportTypes, part) {
			return importTypes{}, fmt.Errorf("unknown -types value %q (want all or a comma list of %s)",
				part, strings.Join(allImportTypes, ","))
		}
		out.set[part] = true
	}
	if len(out.set) == 0 {
		return importTypes{}, fmt.Errorf("-types is empty; want all or a comma list of %s", strings.Join(allImportTypes, ","))
	}
	return out, nil
}

func (t importTypes) has(name string) bool { return t.set[name] }

func (t importTypes) names() []string {
	names := make([]string, 0, len(t.set))
	for _, name := range allImportTypes {
		if t.set[name] {
			names = append(names, name)
		}
	}
	return names
}

// legacySource 描述一个 v1 插件 LevelDB 目录。
//
// explicit 为 true 表示来自 -v1-<type>-kv：路径不存在是错误（用户明确指定了
// 位置）；来自 -v1-kv-root 的子目录缺失时按“该插件从未使用”处理。
type legacySource struct {
	path     string
	explicit bool
}

func resolveLegacySources(root string, overrides map[string]string) map[string]legacySource {
	out := make(map[string]legacySource, len(kvImportTypes))
	for _, name := range kvImportTypes {
		out[name] = legacySource{path: overrides[name], explicit: overrides[name] != ""}
	}
	if root == "" {
		return out
	}
	for _, name := range kvImportTypes {
		src := out[name]
		if src.explicit {
			continue
		}
		src.path = filepath.Join(root, name)
		out[name] = src
	}
	return out
}

// legacyWrite 是一条计划写入 v2 state 的记录。
type legacyWrite struct {
	Namespace string
	Key       string
	Value     []byte
	// Record 是产生该写入的 v1 记录标识，用于按“记录”而不是按键统计导入数量。
	Record string
}

// legacyReport 汇总一个 v1 数据类型的映射结果。
//
// total 是读到的 v1 记录数；mapped 是成功映射到 v2 的记录数；
// unmapped 是无法映射（名称非法、模式未知、正则非法、回复为空、快照损坏等）；
// skipped 是合法但无需写 v2 的记录（没有任何显式设置、重复记录、冲突保留）。
type legacyReport struct {
	Type      string
	Path      string
	Total     int
	Mapped    int
	Unmapped  int
	Skipped   int
	Conflicts int
	Lines     []string
	Writes    []legacyWrite
}

func (r *legacyReport) addUnmapped(format string, args ...any) {
	if r == nil {
		return
	}
	r.Unmapped++
	r.Lines = append(r.Lines, "unmapped: "+fmt.Sprintf(format, args...))
}

func (r *legacyReport) addSkipped(format string, args ...any) {
	if r == nil {
		return
	}
	r.Skipped++
	r.Lines = append(r.Lines, "skipped: "+fmt.Sprintf(format, args...))
}

func (r *legacyReport) addInfo(format string, args ...any) {
	if r == nil {
		return
	}
	r.Lines = append(r.Lines, "note: "+fmt.Sprintf(format, args...))
}

func (r *legacyReport) addWrite(namespace, key string, value []byte, record string) {
	r.Writes = append(r.Writes, legacyWrite{
		Namespace: namespace,
		Key:       key,
		Value:     append([]byte(nil), value...),
		Record:    record,
	})
}

// legacyGroupConfig 对应 v1 welcome 的 GroupConfig。
//
// welcome_set/farewell_set 标记字段是否被显式 set/off 过；v1 加载旧数据时会把
// “消息非空或已开启”的条目补标为已设置，导入器采用同样的兼容规则。
type legacyGroupConfig struct {
	WelcomeMessage  string `json:"welcome_message"`
	FarewellMessage string `json:"farewell_message"`
	WelcomeEnabled  bool   `json:"welcome_enabled"`
	FarewellEnabled bool   `json:"farewell_enabled"`
	WelcomeSet      bool   `json:"welcome_set"`
	FarewellSet     bool   `json:"farewell_set"`
}

// legacyCommand 对应 v1 customcommands 的 CustomCommand。
type legacyCommand struct {
	Name     string    `json:"name"`
	Response string    `json:"response"`
	AuthorID string    `json:"author_id"`
	Created  time.Time `json:"created"`
}

// legacyAutoresponderState 对应 v1 autoresponder 的 kv "state" 快照。
type legacyAutoresponderState struct {
	Rules  []autoresponder.LegacyRule `json:"rules"`
	NextID int64                      `json:"next_id"`
}

// statLegacyDir 检查 v1 插件目录；返回 false 时报告里已写入说明。
func statLegacyDir(src legacySource, report *legacyReport, what string) (bool, error) {
	if src.path == "" {
		report.addInfo("未提供 v1 %s 数据目录；用 -v1-kv-root 或 -v1-%s-kv 指定（通常是 <v1 data>/%s）",
			what, what, what)
		return false, nil
	}
	info, err := os.Stat(src.path)
	if err != nil {
		if os.IsNotExist(err) && !src.explicit {
			report.addInfo("未找到 v1 %s 数据目录 %s，按无数据处理（该插件可能从未使用）", what, src.path)
			return false, nil
		}
		return false, fmt.Errorf("v1 %s kv %s: %w（应指向 v1 插件的 LevelDB 目录）", what, src.path, err)
	}
	if !info.IsDir() {
		return false, fmt.Errorf("v1 %s kv %s 不是目录（应指向 v1 插件的 LevelDB 目录）", what, src.path)
	}
	return true, nil
}

// readLegacySnapshot 以只读方式打开 v1 LevelDB 并读取 "state" 键。
//
// 只读打开不会写入/压缩 v1 数据库，也不会修改其文件内容；但 goleveldb 仍会
// 短暂持有目录锁，因此导入时应先停止 v1 bot。返回值 ok=false 表示键不存在
// （插件从未保存过数据），不是错误。
func readLegacySnapshot(path string) ([]byte, bool, error) {
	db, err := leveldb.OpenFile(path, &opt.Options{ReadOnly: true, ErrorIfMissing: true})
	if err != nil {
		return nil, false, fmt.Errorf("read-only open v1 LevelDB %s: %w", path, err)
	}
	defer func() { _ = db.Close() }()
	raw, err := db.Get([]byte(legacyStateKey), nil)
	if errors.Is(err, leveldb.ErrNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("read %q from v1 LevelDB %s: %w", legacyStateKey, path, err)
	}
	return append([]byte(nil), raw...), true, nil
}

// sortedMapKeys 返回 map 的有序键，保证报告与写入顺序稳定。
func sortedMapKeys[T any](m map[string]T) []string {
	out := make([]string, 0, len(m))
	for key := range m {
		out = append(out, key)
	}
	sort.Strings(out)
	return out
}

// safeLegacyChatID 拒绝会破坏 state key 或日志的群 ID。
func safeLegacyChatID(id string) bool {
	if strings.TrimSpace(id) == "" {
		return false
	}
	return !strings.ContainsAny(id, "\x00\n\r\t")
}

// welcomeStateKey 按 v2 welcome 插件的键格式生成 global:/chat: 键。
func welcomeStateKey(groupID, field string) string {
	if groupID == legacyGlobalGroupID {
		return "global:" + field
	}
	return "chat:" + groupID + ":" + field
}

// planWelcome 把 v1 welcome 快照映射为 v2 welcome 命名空间的写入计划。
//
// 全局条目写入 global:<field>，其余条目写入 chat:<id>:<field>；只写显式设置
// 过的字段（*_set 或旧数据补标规则），避免把 v1 的默认零值写成 v2 覆盖。
func planWelcome(src legacySource) (*legacyReport, error) {
	report := &legacyReport{Type: typeWelcome, Path: src.path}
	ok, err := statLegacyDir(src, report, typeWelcome)
	if err != nil || !ok {
		return report, err
	}
	raw, found, err := readLegacySnapshot(src.path)
	if err != nil {
		return nil, fmt.Errorf("welcome: %w", err)
	}
	if !found {
		report.addInfo("v1 welcome 未写入 kv 键 %q，视为无数据", legacyStateKey)
		return report, nil
	}
	var configs map[string]*legacyGroupConfig
	if err := jsonx.Unmarshal(raw, &configs); err != nil {
		report.Total = 1
		report.addUnmapped("v1 welcome 快照无法解析: %v；请确认 %s 是 v1 welcome 的 LevelDB（键 %q），或手工迁移后重试",
			err, src.path, legacyStateKey)
		return report, nil
	}
	for _, groupID := range sortedMapKeys(configs) {
		report.Total++
		cfg := configs[groupID]
		if cfg == nil {
			report.addUnmapped("群 %q 的配置为空", groupID)
			continue
		}
		if groupID != legacyGlobalGroupID && !safeLegacyChatID(groupID) {
			report.addUnmapped("群 ID %q 不安全（为空或包含控制字符），跳过该群配置", groupID)
			continue
		}
		before := len(report.Writes)
		welcomeSet := cfg.WelcomeSet || strings.TrimSpace(cfg.WelcomeMessage) != "" || cfg.WelcomeEnabled
		if welcomeSet {
			if strings.TrimSpace(cfg.WelcomeMessage) != "" {
				report.addWrite(typeWelcome, welcomeStateKey(groupID, "welcome"), []byte(cfg.WelcomeMessage), groupID)
			}
			report.addWrite(typeWelcome, welcomeStateKey(groupID, "enabled"), []byte(strconv.FormatBool(cfg.WelcomeEnabled)), groupID)
		}
		farewellSet := cfg.FarewellSet || strings.TrimSpace(cfg.FarewellMessage) != "" || cfg.FarewellEnabled
		if farewellSet {
			if strings.TrimSpace(cfg.FarewellMessage) != "" {
				report.addWrite(typeWelcome, welcomeStateKey(groupID, "farewell"), []byte(cfg.FarewellMessage), groupID)
			}
			report.addWrite(typeWelcome, welcomeStateKey(groupID, "farewell_enabled"), []byte(strconv.FormatBool(cfg.FarewellEnabled)), groupID)
		}
		if len(report.Writes) == before {
			report.addSkipped("群 %q 在 v1 未显式设置欢迎/告别（保持 v2 现有配置）", groupID)
			continue
		}
		report.Mapped++
	}
	return report, nil
}

// planCustomCommands 把 v1 customcommands 快照映射为 v2 rule:<id> 写入。
//
// v1 以命令名为 map 键，键才是真正注册的名称；值里的 name 仅在键为空时兜底。
// MapLegacy 负责非法名称/保留名/空回复检查，并生成确定性 ID，重复导入幂等。
func planCustomCommands(src legacySource) (*legacyReport, error) {
	report := &legacyReport{Type: typeCustomCommands, Path: src.path}
	ok, err := statLegacyDir(src, report, typeCustomCommands)
	if err != nil || !ok {
		return report, err
	}
	raw, found, err := readLegacySnapshot(src.path)
	if err != nil {
		return nil, fmt.Errorf("customcommands: %w", err)
	}
	if !found {
		report.addInfo("v1 customcommands 未写入 kv 键 %q，视为无数据", legacyStateKey)
		return report, nil
	}
	var commands map[string]legacyCommand
	if err := jsonx.Unmarshal(raw, &commands); err != nil {
		report.Total = 1
		report.addUnmapped("v1 customcommands 快照无法解析: %v；请确认 %s 是 v1 customcommands 的 LevelDB（键 %q），或手工迁移后重试",
			err, src.path, legacyStateKey)
		return report, nil
	}
	seen := make(map[string]string, len(commands))
	for _, key := range sortedMapKeys(commands) {
		report.Total++
		cmd := commands[key]
		name := strings.TrimSpace(key)
		if name == "" {
			name = strings.TrimSpace(cmd.Name)
		}
		rule, err := customcommands.MapLegacy(customcommands.LegacyCommand{
			Name:     name,
			Response: cmd.Response,
			AuthorID: cmd.AuthorID,
			Created:  cmd.Created,
		})
		if err != nil {
			report.addUnmapped("%v", err)
			continue
		}
		if previous, dup := seen[rule.ID]; dup {
			report.addSkipped("命令 %q 与 %q 归一化后同名（ID %s），保留先出现的规则", name, previous, rule.ID)
			continue
		}
		seen[rule.ID] = name
		value, err := jsonx.Marshal(rule)
		if err != nil {
			return nil, fmt.Errorf("customcommands: marshal rule %q: %w", name, err)
		}
		report.addWrite(typeCustomCommands, "rule:"+rule.ID, value, name)
		report.Mapped++
	}
	return report, nil
}

// planAutoresponder 把 v1 autoresponder 快照映射为 v2 rule:<id> 写入。
//
// v1 的 0/1/2/3 模式、关键词、回复、冷却与作者都会迁移；v1 数字 ID 与 next_id
// 不保留（v2 使用确定性 ID）。空关键词、未知模式、非法正则、空回复、负冷却
// 由 MapLegacy 报错并按 unmapped 记录。
func planAutoresponder(src legacySource) (*legacyReport, error) {
	report := &legacyReport{Type: typeAutoresponder, Path: src.path}
	ok, err := statLegacyDir(src, report, typeAutoresponder)
	if err != nil || !ok {
		return report, err
	}
	raw, found, err := readLegacySnapshot(src.path)
	if err != nil {
		return nil, fmt.Errorf("autoresponder: %w", err)
	}
	if !found {
		report.addInfo("v1 autoresponder 未写入 kv 键 %q，视为无数据", legacyStateKey)
		return report, nil
	}
	var snapshot legacyAutoresponderState
	if err := jsonx.Unmarshal(raw, &snapshot); err != nil {
		report.Total = 1
		report.addUnmapped("v1 autoresponder 快照无法解析: %v；请确认 %s 是 v1 autoresponder 的 LevelDB（键 %q），或手工迁移后重试",
			err, src.path, legacyStateKey)
		return report, nil
	}
	if snapshot.NextID > 0 {
		report.addInfo("v1 next_id=%d 不导入：v2 使用 auto-legacy-<hash> 确定性 ID，重复导入结果不变", snapshot.NextID)
	}
	seen := make(map[string]string, len(snapshot.Rules))
	for _, legacy := range snapshot.Rules {
		report.Total++
		rule, err := autoresponder.MapLegacy(legacy)
		if err != nil {
			report.addUnmapped("%v", err)
			continue
		}
		if previous, dup := seen[rule.ID]; dup {
			report.addSkipped("规则 #%s 与 #%s 的匹配模式/关键词相同（ID %s），保留先出现的规则",
				legacy.ID, previous, rule.ID)
			continue
		}
		seen[rule.ID] = legacy.ID
		value, err := jsonx.Marshal(rule)
		if err != nil {
			return nil, fmt.Errorf("autoresponder: marshal rule #%s: %w", legacy.ID, err)
		}
		report.addWrite(typeAutoresponder, "rule:"+rule.ID, value, legacy.ID)
		report.Mapped++
	}
	return report, nil
}

// jobLegacyReport 说明 v1 定时任务/后台作业无法从数据导入。
//
// v1 的 scheduler/job 任务在配置与插件代码里注册，不落 SQLite/LevelDB，
// 因此导入器只能显式报告 unmapped，并给出人工迁移指引。
func jobLegacyReport() *legacyReport {
	return &legacyReport{
		Type:     "job",
		Total:    1,
		Unmapped: 1,
		Lines: []string{
			"unmapped: v1 的定时任务/后台作业在配置与插件代码中注册，不写入 SQLite/LevelDB，无法自动读取；" +
				"请把 v1 配置里的任务定义（名称、间隔或 cron、动作）复制到 v2 并重新注册。" +
				"v2 的 /job 只能列出/运行/取消已注册任务，不能从配置导入",
		},
	}
}

// printLegacyReport 输出单个类型的汇总；dry-run 额外打印计划写入的 namespace/key。
func printLegacyReport(w io.Writer, report *legacyReport, dryRun bool) {
	if report == nil {
		return
	}
	fmt.Fprintf(w, "type=%s total=%d mapped=%d unmapped=%d skipped=%d\n",
		report.Type, report.Total, report.Mapped, report.Unmapped, report.Skipped)
	if report.Path != "" {
		fmt.Fprintf(w, "  source: %s\n", report.Path)
	}
	for _, line := range report.Lines {
		fmt.Fprintln(w, "  "+line)
	}
	if !dryRun {
		return
	}
	for _, write := range report.Writes {
		fmt.Fprintf(w, "  plan: namespace=%s key=%s value=%q\n", write.Namespace, write.Key, string(write.Value))
	}
}

// legacyUnmappedError 把逐条 unmapped 报告汇总成非零退出错误。
//
// 可映射部分已经写入，但存在无法迁移的 v1 数据时必须让调用方感知失败，
// 而不是静默丢弃；job 是始终存在的合成 unmapped 说明，不计入失败。
func legacyUnmappedError(reports []*legacyReport) error {
	parts := make([]string, 0, len(reports))
	total := 0
	for _, report := range reports {
		if report == nil || report.Type == "job" || report.Unmapped == 0 {
			continue
		}
		parts = append(parts, fmt.Sprintf("%s=%d", report.Type, report.Unmapped))
		total += report.Unmapped
	}
	if total == 0 {
		return nil
	}
	return fmt.Errorf("v1 数据中有 %d 条无法映射（%s）；可映射部分已处理，未映射项见上方报告；"+
		"请修正或手工迁移后重试（参考 cmd/remilia-import/README.md）", total, strings.Join(parts, " "))
}

// writeLegacyReports 写入 legacy 计划并按记录统计实际导入数量。
//
// 默认遇到 v2 已有不同值的键时保留 v2 值并逐条报告冲突（不静默丢弃 v1 数据）；
// -force 才以 v1 为准覆盖。相同值仍然写入，保证重复执行结果完全一致。
func writeLegacyReports(ctx context.Context, scoped state.Store, reports []*legacyReport, force bool) (map[string]int, error) {
	ops, counts, err := buildLegacyOps(ctx, scoped, reports, force)
	if err != nil {
		return nil, err
	}
	if err := applyOps(ctx, scoped, ops); err != nil {
		return nil, err
	}
	return counts, nil
}

// buildLegacyOps 规划 legacy 写入（含冲突保留语义）并返回原子执行的 ops。
//
// 规划阶段只读 state；applyOps 失败会按旧值回滚全部 legacy 写入，避免
// 部分类型已落盘、后续类型失败的半成品状态。
func buildLegacyOps(ctx context.Context, scoped state.Store, reports []*legacyReport, force bool) ([]writeOp, map[string]int, error) {
	counts := make(map[string]int, len(reports))
	var ops []writeOp
	for _, report := range reports {
		if report == nil {
			continue
		}
		applied := make(map[string]bool, len(report.Writes))
		conflicts := 0
		for _, write := range report.Writes {
			existing, err := scoped.Get(ctx, write.Namespace, write.Key)
			switch {
			case err == nil && !bytes.Equal(existing, write.Value) && !force:
				conflicts++
				report.Lines = append(report.Lines, fmt.Sprintf(
					"conflict: %s/%s 已有不同的 v2 值（保留现有值；需要以 v1 为准时加 -force 覆盖）",
					write.Namespace, write.Key))
				continue
			case err != nil && !errors.Is(err, state.ErrNotFound):
				return nil, nil, fmt.Errorf("read v2 state %s/%s: %w", write.Namespace, write.Key, err)
			}
			ops = append(ops, writeOp{namespace: write.Namespace, key: write.Key, value: write.Value})
			applied[write.Record] = true
		}
		report.Conflicts = conflicts
		counts[report.Type] = len(applied)
		if conflicts > 0 {
			report.Lines = append(report.Lines, fmt.Sprintf(
				"note: %d 个键与 v2 现有值冲突，默认保留 v2；需要以 v1 为准时重跑并加 -force", conflicts))
		}
	}
	return ops, counts, nil
}

// writeImportAndLegacy 在同一事务式写入中应用 permission/ACL 与 legacy 计划。
//
// 任意写入阶段失败都会通过 applyOps 回滚此前写入的授权、角色/ACL 与 legacy
// 键，返回错误时 state 保持导入前快照。
func writeImportAndLegacy(ctx context.Context, scoped state.Store, plan *importPlan, roles map[string]roleDefinition, acl aclSnapshot, reports []*legacyReport, force bool) (int, int, int, map[string]int, error) {
	if plan == nil {
		plan = &importPlan{}
	}
	importOps, _, err := buildImportOps(ctx, scoped, plan, roles, acl)
	if err != nil {
		return 0, 0, 0, nil, err
	}
	legacyOps, counts, err := buildLegacyOps(ctx, scoped, reports, force)
	if err != nil {
		return 0, 0, 0, nil, err
	}
	ops := append(importOps, legacyOps...)
	if err := applyOps(ctx, scoped, ops); err != nil {
		return 0, 0, 0, nil, err
	}
	return len(plan.perms), len(plan.userRoles), len(acl.Entries), counts, nil
}
