// Package autoresponder 提供关键词自动回复。
//
// # 规则模型
//
// 每条规则保存为 state.Store（命名空间 autoresponder）中的 rule:<ID> 条目：
//
//	{"id":"auto-...","mode":"exact","pattern":"签到","reply":"签到成功",
//	 "cooldown_seconds":60,"enabled":true,"created_at":"..."}
//
// 启动时通过 List(rule:) 重建规则表；旧 v2 的 rule:<关键词> -> "回复" 条目
// 会在加载时迁移为包含（contains）规则，成功后删除旧键。
//
// # 匹配模式
//
//	exact     完整匹配（消息首尾空白已裁剪）
//	prefix    前缀匹配
//	regex     正则匹配；编译一次并缓存，非法表达式在写入前拒绝
//	contains  包含匹配（默认；兼容 v1 与旧 v2 的关键词行为）
//
// 匹配按“优先级顺序”进行，首条命中的规则决定是否回复，不再继续尝试：
//
//  1. 模式优先级：exact > prefix > regex > contains；
//  2. 同模式时更长的 pattern 优先；
//  3. 仍相同则按创建时间升序，最后按 ID 升序（完全确定）。
//
// 语法：/auto add [模式] <pattern> => <回复>；省略 => 时按
// /auto add [模式] <pattern> <回复...> 解析（兼容 v1/旧 v2 写法）。
// pattern 遵循 command.Parse 的转义规则：正则里的反斜杠需要写成 `\\d`。
//
// # 冷却
//
// 冷却按（会话 ID, 用户 ID, 规则 ID）计，使用带过期时间的内存表（与 v1 的
// lastTrigger 一致，不持久化）。首条命中回复并开始冷却；冷却期间静默，不再
// 回复提示，也不会回退到后续规则。重启后清空。
//
// # 稳定 ID
//
// 运行时新增的规则 ID 为 auto-<unixnano>-<seq>，删除后不会复用。配置声明
// 使用 auto-cfg-<hash>，v1/旧 v2 迁移使用 auto-legacy-<hash>，升级或重启后
// ID 保持不变。
//
// # 管理命令
//
//	/auto add [模式] <pattern> => <回复> [--cooldown=30s] [--disabled]
//	/auto remove <ID|pattern>
//	/auto list
//	/auto cooldown <ID|pattern> <30s|off>
//	/auto enable|disable <ID|pattern>
//
// /auto 需要 chat-admin 权限；/ar 是 v1 兼容别名。触发本身公开，不需要权限。
// flag 采用 `--key=value`：engine 的 command.Parse 不会把下一个 token 当作
// flag 值。
//
// # 配置
//
// plugins.autoresponder.rules 既支持旧的 pattern -> reply 映射（contains），
// 也支持列表：
//
//	rules:
//	  - mode: regex
//	    pattern: "^签到$"
//	    reply: "签到成功"
//	    cooldown: 60
//	    enabled: true
//
// 配置规则不写回 state；同名（模式 + pattern）的持久化规则优先。
//
// # 从 v1 迁移
//
// 见 LegacyRule、MapLegacy。v1 在 kv 的 "state" 键里保存：
//
//	{"rules":[{"id":"1","keyword":"...","response":"...","mode":1,...}],"next_id":1}
//
// v1 的 keyword/response/mode/created_at/author_id/cooldown 全部可映射；
// v1 的 MatchMode 枚举按 0=exact、1=contains、2=prefix、3=regex 转换。
// v1 没有“停用”状态，映射后 Enabled=true。空关键词、未知模式、非法正则、
// 空回复或负冷却会被报告为不可映射，由导入器跳过。MapLegacy 返回确定性的
// auto-legacy-<hash> ID，重复导入幂等（v1 数字 ID 不保留）。
package autoresponder

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"log/slog"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/command"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

const namespace = "autoresponder"

// Mode 是匹配模式。
type Mode string

// 支持的匹配模式。
const (
	ModeExact    Mode = "exact"
	ModePrefix   Mode = "prefix"
	ModeRegex    Mode = "regex"
	ModeContains Mode = "contains"
)

var (
	// ErrRuleNotFound 表示按 ID/pattern 找不到规则。
	ErrRuleNotFound = errors.New("autoresponder: rule not found")
	// ErrAmbiguous 表示 pattern 对应多条规则，需要改用 ID。
	ErrAmbiguous = errors.New("autoresponder: ambiguous reference")
)

// Rule 是一条自动回复规则。
type Rule struct {
	ID              string    `json:"id"`
	Mode            Mode      `json:"mode"`
	Pattern         string    `json:"pattern"`
	Reply           string    `json:"reply"`
	CooldownSeconds int       `json:"cooldown_seconds,omitempty"`
	Enabled         bool      `json:"enabled"`
	CreatedBy       string    `json:"created_by,omitempty"`
	CreatedAt       time.Time `json:"created_at,omitzero"`
}

// RuleSpec 是新增/更新规则的输入。
type RuleSpec struct {
	Mode      Mode
	Pattern   string
	Reply     string
	Cooldown  time.Duration
	Disabled  bool
	CreatedBy string
}

// LegacyRule 是 v1 autoresponder 持久化（kv "state" 的 rules 数组元素）的规则形状。
//
// Mode 使用 v1 枚举：0=exact、1=contains、2=prefix、3=regex。
type LegacyRule struct {
	ID        string    `json:"id"`
	Keyword   string    `json:"keyword"`
	Response  string    `json:"response"`
	Mode      int       `json:"mode"`
	CreatedAt time.Time `json:"created_at"`
	AuthorID  string    `json:"author_id"`
	Cooldown  int       `json:"cooldown"`
}

// Plugin 保存规则、优先级视图、正则缓存与冷却状态。
type Plugin struct {
	mu     sync.RWMutex
	store  state.Store
	engine *engine.Engine
	log    *slog.Logger

	rules map[string]*Rule // ID -> 规则
	view  []*Rule          // 按匹配优先级排序
	regex map[string]*regexp.Regexp
	seq   uint64
	now   func() time.Time

	cdMu     sync.Mutex
	cooldown map[string]time.Time // (chat,user,rule) -> 到期时间
}

// Config 是 plugins.autoresponder 的类型化配置，同时作为 ConfigSchema 的唯一来源。
type Config struct {
	Rules any `yaml:"rules" plugin:"description=初始自动回复规则（规则数组或匹配文本到回复的映射）"`
}

// New 返回插件工厂描述符。
func New() *plugin.Descriptor {
	return &plugin.Descriptor{
		Manifest: plugin.Manifest{
			APIVersion:      "v2",
			Name:            "autoresponder",
			Version:         "2.1.0",
			Description:     "关键词自动回复（exact/prefix/regex/contains + 冷却 + 持久化）",
			Scope:           plugin.ScopeAccount,
			Source:          plugin.SourceBuiltin,
			Isolation:       plugin.IsolationInProc,
			StateNamespaces: []string{"autoresponder"},
		},
		ConfigSchema: plugin.MustSchemaFor[Config](),
		Setup:        setup,
	}
}

func setup(pctx *plugin.Context) (any, error) {
	if pctx.Engine == nil {
		return nil, fmt.Errorf("autoresponder: engine is required")
	}
	cfg, err := plugin.DecodeConfig[Config](pctx.Config)
	if err != nil {
		return nil, fmt.Errorf("autoresponder: %w", err)
	}
	st := pctx.State
	if st == nil {
		st = state.NewMemory()
	}
	log := pctx.Logger
	if log == nil {
		log = slog.Default()
	}
	p := &Plugin{
		store:    st,
		engine:   pctx.Engine,
		log:      log,
		rules:    make(map[string]*Rule),
		regex:    make(map[string]*regexp.Regexp),
		cooldown: make(map[string]time.Time),
		now:      time.Now,
	}
	p.applyConfig(cfg.Rules)
	if err := p.load(pctx.Ctx); err != nil {
		return nil, err
	}
	p.mu.Lock()
	p.rebuildLocked()
	p.mu.Unlock()

	for _, kind := range []event.Kind{event.KindGroupMessage, event.KindPrivateMessage} {
		p.engine.On(kind, func(c *engine.Context) bool {
			text := strings.TrimSpace(event.Content(c.Event()))
			return text != "" && !strings.HasPrefix(text, "/")
		}).
			ID("autoresponder/" + string(kind)).
			Priority(100).
			Handle(p.handleMessage)
	}
	p.registerManage()
	return p, nil
}

// applyConfig 解析 plugins.autoresponder.rules。支持映射（旧格式）与列表。
func (p *Plugin) applyConfig(raw any) {
	switch v := raw.(type) {
	case map[string]any:
		keys := make([]string, 0, len(v))
		for key := range v {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, pattern := range keys {
			reply, ok := v[pattern].(string)
			if !ok || strings.TrimSpace(reply) == "" {
				continue
			}
			p.addConfigRule(ModeContains, pattern, reply, 0, true)
		}
	case map[string]string:
		keys := make([]string, 0, len(v))
		for key := range v {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, pattern := range keys {
			p.addConfigRule(ModeContains, pattern, v[pattern], 0, true)
		}
	case []any:
		for _, item := range v {
			entry, ok := item.(map[string]any)
			if !ok {
				p.log.Warn("autoresponder: 跳过无法解析的配置规则")
				continue
			}
			p.addConfigEntry(entry)
		}
	}
}

func (p *Plugin) addConfigEntry(entry map[string]any) {
	mode := ModeContains
	if raw, ok := entry["mode"]; ok {
		text, ok := raw.(string)
		if !ok {
			p.log.Warn("autoresponder: 配置规则 mode 必须是字符串")
			return
		}
		parsed, ok := parseMode(text)
		if !ok {
			p.log.Warn("autoresponder: 跳过未知匹配模式", "mode", text)
			return
		}
		mode = parsed
	}
	pattern := firstString(entry, "pattern", "keyword")
	reply := firstString(entry, "reply", "response")
	cooldown := firstInt(entry, "cooldown", "cooldown_seconds")
	enabled := true
	if raw, ok := entry["enabled"]; ok {
		if flag, ok := raw.(bool); ok {
			enabled = flag
		}
	}
	p.addConfigRule(mode, pattern, reply, cooldown, enabled)
}

func (p *Plugin) addConfigRule(mode Mode, pattern, reply string, cooldown int, enabled bool) {
	pattern = strings.TrimSpace(pattern)
	reply = strings.TrimSpace(reply)
	if pattern == "" || reply == "" {
		p.log.Warn("autoresponder: 跳过空白 pattern/回复的配置规则", "pattern", pattern)
		return
	}
	if !validMode(mode) {
		p.log.Warn("autoresponder: 跳过未知匹配模式", "mode", mode)
		return
	}
	if mode == ModeRegex {
		if _, err := regexp.Compile(pattern); err != nil {
			p.log.Warn("autoresponder: 跳过非法正则配置", "pattern", pattern, "err", err)
			return
		}
	}
	if cooldown < 0 {
		cooldown = 0
	}
	rule := &Rule{
		ID:              configID(mode, pattern),
		Mode:            mode,
		Pattern:         pattern,
		Reply:           reply,
		CooldownSeconds: cooldown,
		Enabled:         enabled,
	}
	p.mu.Lock()
	p.insertLoadedLocked(rule)
	p.mu.Unlock()
}

func configID(mode Mode, pattern string) string {
	return "auto-cfg-" + hashString(string(mode)+"\x00"+pattern)
}

func legacyRuleID(mode Mode, pattern string) string {
	return "auto-legacy-" + hashString(string(mode)+"\x00"+pattern)
}

func hashString(s string) string {
	h := fnv.New64a()
	_, _ = h.Write([]byte(s))
	return strconv.FormatUint(h.Sum64(), 16)
}

func (p *Plugin) registerManage() {
	const usage = "/auto add [模式] <pattern> => <回复> | /auto remove <ID|pattern> | /auto list | /auto cooldown <ID|pattern> <时长|off> | /auto enable|disable <ID|pattern>"
	def := command.Definition{
		Name:     "auto",
		Aliases:  []string{"ar"},
		Usage:    usage,
		Summary:  "管理关键词自动回复",
		Category: "管理",
		// #259：自动回复保存为账号级 rule:<keyword>，chat-admin 写入会影响
		// 所有会话；在 per-chat state 落地前保持账号级 admin。
		Permissions: []string{"admin"},
		Subcommands: []command.Subcommand{
			{Name: "add", Usage: "/auto add [exact|prefix|regex|contains] <pattern> => <回复> [--cooldown=30s]", Summary: "添加/更新规则"},
			{Name: "remove", Usage: "/auto remove <ID|pattern>", Summary: "删除规则（del/delete 同义）"},
			{Name: "list", Usage: "/auto list", Summary: "按优先级列出规则"},
			{Name: "cooldown", Usage: "/auto cooldown <ID|pattern> <时长|off>", Summary: "设置规则冷却"},
			{Name: "enable", Usage: "/auto enable <ID|pattern>", Summary: "启用规则"},
			{Name: "disable", Usage: "/auto disable <ID|pattern>", Summary: "停用规则"},
		},
	}
	for _, kind := range []event.Kind{event.KindGroupMessage, event.KindPrivateMessage} {
		p.engine.OnDefinition(kind, def).
			ID("autoresponder/manage/" + string(kind)).
			OnDenied(func(c *engine.Context) error {
				return c.Reply(event.Segment{Type: event.SegmentText, Text: "权限不足：需要 admin 权限。"})
			}).
			Handle(func(c *engine.Context) error { return p.handleManage(c, usage) })
	}
}

func (p *Plugin) handleManage(c *engine.Context, usage string) error {
	args := c.Args()
	if len(args) == 0 {
		return replyText(c, "用法："+usage)
	}
	switch args[0] {
	case "add":
		return p.handleAdd(c)
	case "del", "delete", "remove":
		return p.handleRemove(c)
	case "list":
		return p.handleList(c)
	case "cooldown":
		return p.handleCooldown(c)
	case "enable", "on":
		return p.handleEnabled(c, true)
	case "disable", "off":
		return p.handleEnabled(c, false)
	default:
		return replyText(c, "未知子命令："+args[0]+"\n用法："+usage)
	}
}

func (p *Plugin) handleAdd(c *engine.Context) error {
	args := c.Args()[1:]
	mode := ModeContains
	if len(args) > 0 {
		if parsed, ok := parseMode(args[0]); ok {
			mode = parsed
			args = args[1:]
		}
	}
	pattern, reply, ok := splitAddArgs(args)
	if !ok {
		return replyText(c, "用法：/auto add [exact|prefix|regex|contains] <pattern> => <回复>")
	}
	spec := RuleSpec{
		Mode:      mode,
		Pattern:   pattern,
		Reply:     reply,
		Disabled:  c.BoolFlag("disabled"),
		CreatedBy: c.Event().Sender.ID,
	}
	if v, ok := c.Flag("cooldown"); ok {
		if c.BoolFlag("cooldown") {
			return replyText(c, "冷却请使用 --cooldown=30s 写法。")
		}
		seconds, err := parseCooldown(v)
		if err != nil {
			return replyText(c, "冷却设置失败："+err.Error())
		}
		spec.Cooldown = time.Duration(seconds) * time.Second
	}
	rule, err := p.Add(c.Context(), spec)
	if err != nil {
		return replyText(c, "添加失败："+err.Error())
	}
	return replyText(c, fmt.Sprintf("已保存规则 #%s（模式：%s）。", rule.ID, rule.Mode))
}

// splitAddArgs 解析 "pattern => reply" 或旧式 "pattern reply..."。
func splitAddArgs(args []string) (pattern, reply string, ok bool) {
	if len(args) == 0 {
		return "", "", false
	}
	separator := -1
	for i, arg := range args {
		if arg == "=>" {
			separator = i
			break
		}
	}
	if separator >= 0 {
		if separator == 0 || separator == len(args)-1 {
			return "", "", false
		}
		return strings.Join(args[:separator], " "), strings.Join(args[separator+1:], " "), true
	}
	if len(args) < 2 {
		return "", "", false
	}
	return args[0], strings.Join(args[1:], " "), true
}

func (p *Plugin) handleRemove(c *engine.Context) error {
	args := c.Args()
	if len(args) < 2 {
		return replyText(c, "用法：/auto remove <ID|pattern>")
	}
	rule, err := p.Remove(c.Context(), args[1])
	if err != nil {
		if errors.Is(err, ErrRuleNotFound) {
			return replyText(c, "规则不存在："+args[1])
		}
		if errors.Is(err, ErrAmbiguous) {
			return replyText(c, "匹配到多条规则，请改用 ID："+args[1])
		}
		return replyText(c, "删除失败："+err.Error())
	}
	return replyText(c, fmt.Sprintf("已删除规则 #%s（%s %q）。", rule.ID, rule.Mode, rule.Pattern))
}

func (p *Plugin) handleList(c *engine.Context) error {
	rules := p.Rules()
	if len(rules) == 0 {
		return replyText(c, "暂无自动回复规则。")
	}
	var b strings.Builder
	fmt.Fprintf(&b, "自动回复规则（共 %d 条，按优先级）：", len(rules))
	for _, rule := range rules {
		b.WriteString("\n")
		fmt.Fprintf(&b, "#%s [%s] %q -> %q", rule.ID, rule.Mode, rule.Pattern, preview(rule.Reply, 40))
		if rule.CooldownSeconds > 0 {
			fmt.Fprintf(&b, " 冷却:%s", formatCooldown(rule.CooldownSeconds))
		}
		if !rule.Enabled {
			b.WriteString(" 已停用")
		}
	}
	return replyText(c, b.String())
}

func (p *Plugin) handleCooldown(c *engine.Context) error {
	args := c.Args()
	if len(args) < 3 {
		return replyText(c, "用法：/auto cooldown <ID|pattern> <时长|off>")
	}
	seconds, err := parseCooldown(args[2])
	if err != nil {
		return replyText(c, "冷却设置失败："+err.Error())
	}
	rule, err := p.SetCooldown(c.Context(), args[1], seconds)
	if err != nil {
		return p.manageError(c, err)
	}
	return replyText(c, fmt.Sprintf("规则 #%s 的冷却已设置为 %s。", rule.ID, formatCooldown(rule.CooldownSeconds)))
}

func (p *Plugin) handleEnabled(c *engine.Context, enabled bool) error {
	args := c.Args()
	if len(args) < 2 {
		return replyText(c, "用法：/auto enable|disable <ID|pattern>")
	}
	rule, err := p.SetEnabled(c.Context(), args[1], enabled)
	if err != nil {
		return p.manageError(c, err)
	}
	state := "已启用"
	if !rule.Enabled {
		state = "已停用"
	}
	return replyText(c, fmt.Sprintf("规则 #%s %s。", rule.ID, state))
}

func (p *Plugin) manageError(c *engine.Context, err error) error {
	if errors.Is(err, ErrRuleNotFound) {
		return replyText(c, "规则不存在。")
	}
	if errors.Is(err, ErrAmbiguous) {
		return replyText(c, "匹配到多条规则，请改用 ID。")
	}
	return replyText(c, "操作失败："+err.Error())
}

// handleMessage 按优先级匹配第一条规则；冷却期间静默，不回退到后续规则。
func (p *Plugin) handleMessage(c *engine.Context) error {
	text := strings.TrimSpace(event.Content(c.Event()))
	p.mu.RLock()
	matched := p.matchLocked(text)
	var rule Rule
	if matched != nil {
		rule = *matched
	}
	p.mu.RUnlock()
	if matched == nil {
		return nil
	}
	if !p.tryConsume(p.clock(), c.Event(), rule.ID, rule.CooldownSeconds) {
		return nil
	}
	return c.Reply(event.Segment{Type: event.SegmentText, Text: rule.Reply})
}

// Match 返回第一条命中的启用规则（忽略冷却，供诊断/测试使用）。
func (p *Plugin) Match(text string) (Rule, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	matched := p.matchLocked(strings.TrimSpace(text))
	if matched == nil {
		return Rule{}, false
	}
	return *matched, true
}

func (p *Plugin) matchLocked(text string) *Rule {
	for _, rule := range p.view {
		if !rule.Enabled || rule.Pattern == "" {
			continue
		}
		switch rule.Mode {
		case ModeExact:
			if text == rule.Pattern {
				return rule
			}
		case ModePrefix:
			if strings.HasPrefix(text, rule.Pattern) {
				return rule
			}
		case ModeContains:
			if strings.Contains(text, rule.Pattern) {
				return rule
			}
		case ModeRegex:
			if re := p.regex[rule.ID]; re != nil && re.MatchString(text) {
				return rule
			}
		}
	}
	return nil
}

// Add 新增规则；同一（模式, pattern）已存在时更新回复/冷却/启用状态并保留 ID。
func (p *Plugin) Add(ctx context.Context, spec RuleSpec) (Rule, error) {
	mode := spec.Mode
	if mode == "" {
		mode = ModeContains
	}
	if !validMode(mode) {
		return Rule{}, fmt.Errorf("autoresponder: 未知匹配模式 %q", spec.Mode)
	}
	pattern := strings.TrimSpace(spec.Pattern)
	if pattern == "" {
		return Rule{}, fmt.Errorf("autoresponder: pattern 不能为空")
	}
	reply := strings.TrimSpace(spec.Reply)
	if reply == "" {
		return Rule{}, fmt.Errorf("autoresponder: 回复内容不能为空")
	}
	if mode == ModeRegex {
		if _, err := regexp.Compile(pattern); err != nil {
			return Rule{}, fmt.Errorf("autoresponder: 正则表达式无效: %w", err)
		}
	}
	cooldown, err := cooldownSeconds(spec.Cooldown)
	if err != nil {
		return Rule{}, err
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	if existing := p.ruleByPatternLocked(mode, pattern); existing != nil {
		updated := *existing
		updated.Reply = reply
		updated.Enabled = !spec.Disabled
		if cooldown > 0 {
			updated.CooldownSeconds = cooldown
		}
		if updated.CreatedBy == "" {
			updated.CreatedBy = spec.CreatedBy
		}
		if err := p.persistLocked(ctx, updated); err != nil {
			return Rule{}, err
		}
		*existing = updated
		return updated, nil
	}
	rule := &Rule{
		ID:              p.newIDLocked(),
		Mode:            mode,
		Pattern:         pattern,
		Reply:           reply,
		CooldownSeconds: cooldown,
		Enabled:         !spec.Disabled,
		CreatedBy:       spec.CreatedBy,
		CreatedAt:       p.clock(),
	}
	if err := p.persistLocked(ctx, *rule); err != nil {
		return Rule{}, err
	}
	p.rules[rule.ID] = rule
	p.rebuildLocked()
	return *rule, nil
}

// Set 新增或覆盖包含（contains）规则（兼容旧接口）。
func (p *Plugin) Set(ctx context.Context, keyword, reply string) error {
	_, err := p.Add(ctx, RuleSpec{Mode: ModeContains, Pattern: keyword, Reply: reply})
	return err
}

// Remove 按 ID 或唯一 pattern 删除规则。
func (p *Plugin) Remove(ctx context.Context, ref string) (Rule, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	rule, err := p.resolveLocked(ref)
	if err != nil {
		return Rule{}, err
	}
	if err := p.store.Delete(ctx, namespace, "rule:"+rule.ID); err != nil {
		return Rule{}, err
	}
	out := *rule
	delete(p.rules, rule.ID)
	p.rebuildLocked()
	return out, nil
}

// Delete 删除规则（兼容旧接口）。
func (p *Plugin) Delete(ctx context.Context, ref string) error {
	_, err := p.Remove(ctx, ref)
	return err
}

// SetCooldown 设置规则冷却秒数；0 表示关闭。
func (p *Plugin) SetCooldown(ctx context.Context, ref string, seconds int) (Rule, error) {
	if seconds < 0 {
		return Rule{}, fmt.Errorf("autoresponder: 冷却不能为负数")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	rule, err := p.resolveLocked(ref)
	if err != nil {
		return Rule{}, err
	}
	updated := *rule
	updated.CooldownSeconds = seconds
	if err := p.persistLocked(ctx, updated); err != nil {
		return Rule{}, err
	}
	rule.CooldownSeconds = seconds
	p.clearCooldown(rule.ID)
	return updated, nil
}

// SetEnabled 启用/停用规则。
func (p *Plugin) SetEnabled(ctx context.Context, ref string, enabled bool) (Rule, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	rule, err := p.resolveLocked(ref)
	if err != nil {
		return Rule{}, err
	}
	updated := *rule
	updated.Enabled = enabled
	if err := p.persistLocked(ctx, updated); err != nil {
		return Rule{}, err
	}
	rule.Enabled = enabled
	return updated, nil
}

// Find 按 ID 或唯一 pattern 查找规则。
func (p *Plugin) Find(ref string) (Rule, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	rule, err := p.resolveLocked(ref)
	if err != nil {
		return Rule{}, false
	}
	return *rule, true
}

// Rules 返回全部规则（按匹配优先级排序）。
func (p *Plugin) Rules() []Rule {
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := make([]Rule, 0, len(p.view))
	for _, rule := range p.view {
		out = append(out, *rule)
	}
	return out
}

// MapLegacy 把 v1 autoresponder 规则映射为 v2 Rule。
//
// v1 的 MatchMode 枚举：0=exact、1=contains、2=prefix、3=regex。
// 空关键词、未知模式、非法正则、空回复或负冷却返回错误（不可映射）。
func MapLegacy(legacy LegacyRule) (Rule, error) {
	pattern := strings.TrimSpace(legacy.Keyword)
	if pattern == "" {
		return Rule{}, fmt.Errorf("autoresponder: v1 规则 #%s 不可映射: 关键词为空", legacy.ID)
	}
	mode, ok := legacyMode(legacy.Mode)
	if !ok {
		return Rule{}, fmt.Errorf("autoresponder: v1 规则 #%s 不可映射: 未知模式 %d", legacy.ID, legacy.Mode)
	}
	reply := strings.TrimSpace(legacy.Response)
	if reply == "" {
		return Rule{}, fmt.Errorf("autoresponder: v1 规则 #%s 不可映射: 回复为空", legacy.ID)
	}
	if legacy.Cooldown < 0 {
		return Rule{}, fmt.Errorf("autoresponder: v1 规则 #%s 不可映射: 负冷却 %d", legacy.ID, legacy.Cooldown)
	}
	if mode == ModeRegex {
		if _, err := regexp.Compile(pattern); err != nil {
			return Rule{}, fmt.Errorf("autoresponder: v1 规则 #%s 不可映射: 非法正则: %w", legacy.ID, err)
		}
	}
	return Rule{
		ID:              legacyRuleID(mode, pattern),
		Mode:            mode,
		Pattern:         pattern,
		Reply:           reply,
		CooldownSeconds: legacy.Cooldown,
		Enabled:         true,
		CreatedBy:       legacy.AuthorID,
		CreatedAt:       legacy.CreatedAt,
	}, nil
}

func legacyMode(raw int) (Mode, bool) {
	switch raw {
	case 0:
		return ModeExact, true
	case 1:
		return ModeContains, true
	case 2:
		return ModePrefix, true
	case 3:
		return ModeRegex, true
	default:
		return "", false
	}
}

func (p *Plugin) load(ctx context.Context) error {
	items, err := p.store.List(ctx, namespace, "rule:", 0)
	if err != nil {
		return err
	}
	type legacyItem struct {
		key     string
		keyword string
		reply   string
	}
	var legacy []legacyItem
	p.mu.Lock()
	for _, item := range items {
		var rule Rule
		if err := jsonx.Unmarshal(item.Value, &rule); err == nil {
			rule.ID = strings.TrimPrefix(item.Key, "rule:")
			if rule.ID == "" {
				continue
			}
			p.insertLoadedLocked(&rule)
			continue
		}
		var reply string
		if err := jsonx.Unmarshal(item.Value, &reply); err != nil {
			p.log.Warn("autoresponder: 跳过无法解析的规则", "key", item.Key, "err", err)
			continue
		}
		legacy = append(legacy, legacyItem{
			key:     item.Key,
			keyword: strings.TrimPrefix(item.Key, "rule:"),
			reply:   reply,
		})
	}
	p.mu.Unlock()

	for _, item := range legacy {
		rule, err := MapLegacy(LegacyRule{Keyword: item.keyword, Response: item.reply, Mode: 1})
		if err != nil {
			p.log.Warn("autoresponder: 旧版规则不可映射", "key", item.key, "err", err)
			continue
		}
		p.mu.Lock()
		already := false
		if _, ok := p.rules[rule.ID]; ok {
			already = true
		} else if existing := p.ruleByPatternLocked(rule.Mode, rule.Pattern); existing != nil {
			if strings.HasPrefix(existing.ID, "auto-cfg-") {
				// 旧版运行期数据优先于配置声明。
				delete(p.rules, existing.ID)
				p.insertLoadedLocked(&rule)
			} else {
				already = true
			}
		} else {
			p.insertLoadedLocked(&rule)
		}
		p.mu.Unlock()
		if !already {
			if err := p.persist(ctx, rule); err != nil {
				continue
			}
		}
		_ = p.store.Delete(ctx, namespace, item.key)
	}
	return nil
}

// insertLoadedLocked 插入持久化/配置规则；同一（模式, pattern）的后加载者覆盖
// 先加载者（持久化优先于配置），非法规则被跳过。
func (p *Plugin) insertLoadedLocked(rule *Rule) {
	mode, ok := parseMode(string(rule.Mode))
	if !ok {
		p.log.Warn("autoresponder: 跳过未知模式的规则", "id", rule.ID, "mode", rule.Mode)
		return
	}
	rule.Mode = mode
	rule.Pattern = strings.TrimSpace(rule.Pattern)
	rule.Reply = strings.TrimSpace(rule.Reply)
	if rule.Pattern == "" || rule.Reply == "" {
		p.log.Warn("autoresponder: 跳过 pattern/回复为空的规则", "id", rule.ID)
		return
	}
	if rule.Mode == ModeRegex {
		if _, err := regexp.Compile(rule.Pattern); err != nil {
			p.log.Warn("autoresponder: 跳过非法正则规则", "id", rule.ID, "pattern", rule.Pattern, "err", err)
			return
		}
	}
	if rule.CooldownSeconds < 0 {
		rule.CooldownSeconds = 0
	}
	// 同一 ID 的配置规则被持久化版本覆盖（配置先加载，持久化优先）。
	if old, dup := p.rules[rule.ID]; dup {
		delete(p.rules, old.ID)
	}
	if existing := p.ruleByPatternLocked(rule.Mode, rule.Pattern); existing != nil {
		delete(p.rules, existing.ID)
	}
	p.rules[rule.ID] = rule
}

// rebuildLocked 重建优先级视图与正则缓存。
func (p *Plugin) rebuildLocked() {
	view := make([]*Rule, 0, len(p.rules))
	for _, rule := range p.rules {
		view = append(view, rule)
	}
	sort.Slice(view, func(i, j int) bool { return ruleLess(view[i], view[j]) })
	regexes := make(map[string]*regexp.Regexp)
	for _, rule := range view {
		if rule.Mode != ModeRegex {
			continue
		}
		re, err := regexp.Compile(rule.Pattern)
		if err != nil {
			p.log.Warn("autoresponder: 规则正则已失效", "id", rule.ID, "err", err)
			continue
		}
		regexes[rule.ID] = re
	}
	p.view = view
	p.regex = regexes
}

// ruleLess 定义匹配优先级：模式 > pattern 长度（降序）> 创建时间 > ID。
func ruleLess(a, b *Rule) bool {
	if modeRank(a.Mode) != modeRank(b.Mode) {
		return modeRank(a.Mode) < modeRank(b.Mode)
	}
	if len(a.Pattern) != len(b.Pattern) {
		return len(a.Pattern) > len(b.Pattern)
	}
	if !a.CreatedAt.Equal(b.CreatedAt) {
		return a.CreatedAt.Before(b.CreatedAt)
	}
	return a.ID < b.ID
}

func modeRank(mode Mode) int {
	switch mode {
	case ModeExact:
		return 0
	case ModePrefix:
		return 1
	case ModeRegex:
		return 2
	default:
		return 3
	}
}

func (p *Plugin) ruleByPatternLocked(mode Mode, pattern string) *Rule {
	for _, rule := range p.rules {
		if rule.Mode == mode && rule.Pattern == pattern {
			return rule
		}
	}
	return nil
}

// resolveLocked 先按 ID，再按唯一 pattern 解析引用。
func (p *Plugin) resolveLocked(ref string) (*Rule, error) {
	ref = strings.TrimSpace(ref)
	ref = strings.TrimPrefix(ref, "#")
	if rule, ok := p.rules[ref]; ok {
		return rule, nil
	}
	var found *Rule
	for _, rule := range p.rules {
		if rule.Pattern == ref {
			if found != nil {
				return nil, fmt.Errorf("%w: %q", ErrAmbiguous, ref)
			}
			found = rule
		}
	}
	if found == nil {
		return nil, fmt.Errorf("%w: %q", ErrRuleNotFound, ref)
	}
	return found, nil
}

func (p *Plugin) persistLocked(ctx context.Context, rule Rule) error {
	return p.persist(ctx, rule)
}

func (p *Plugin) persist(ctx context.Context, rule Rule) error {
	raw, err := jsonx.Marshal(rule)
	if err != nil {
		return err
	}
	return p.store.Put(ctx, namespace, "rule:"+rule.ID, raw)
}

func (p *Plugin) newIDLocked() string {
	for {
		p.seq++
		id := fmt.Sprintf("auto-%d-%d", p.clock().UnixNano(), p.seq)
		if _, ok := p.rules[id]; !ok {
			return id
		}
	}
}

func (p *Plugin) clock() time.Time {
	if p.now != nil {
		return p.now()
	}
	return time.Now()
}

// tryConsume 在允许触发时记录冷却并返回 true；否则返回 false。
func (p *Plugin) tryConsume(now time.Time, ev event.Event, ruleID string, seconds int) bool {
	if seconds <= 0 {
		return true
	}
	key := ev.Chat.ID + "\x00" + ev.Sender.ID + "\x00" + ruleID
	expiry := now.Add(time.Duration(seconds) * time.Second)

	p.cdMu.Lock()
	defer p.cdMu.Unlock()
	if until, ok := p.cooldown[key]; ok {
		if now.Before(until) {
			return false
		}
	}
	p.cooldown[key] = expiry
	if len(p.cooldown) > 4096 {
		for k, until := range p.cooldown {
			if !now.Before(until) {
				delete(p.cooldown, k)
			}
		}
	}
	return true
}

// clearCooldown 丢弃某个规则的冷却记录（规则冷却被修改时避免旧到期时间误伤）。
func (p *Plugin) clearCooldown(ruleID string) {
	suffix := "\x00" + ruleID
	p.cdMu.Lock()
	defer p.cdMu.Unlock()
	for key := range p.cooldown {
		if strings.HasSuffix(key, suffix) {
			delete(p.cooldown, key)
		}
	}
}

func parseMode(raw string) (Mode, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case string(ModeExact):
		return ModeExact, true
	case string(ModePrefix):
		return ModePrefix, true
	case string(ModeRegex), "re":
		return ModeRegex, true
	case string(ModeContains), "contain", "keyword":
		return ModeContains, true
	default:
		return "", false
	}
}

func validMode(mode Mode) bool {
	_, ok := parseMode(string(mode))
	return ok
}

// parseCooldown 接受 off/none/0、纯秒数或 Go duration（30s、5m）。
func parseCooldown(raw string) (int, error) {
	value := strings.ToLower(strings.TrimSpace(raw))
	switch value {
	case "", "off", "none", "false":
		return 0, nil
	}
	if seconds, err := strconv.Atoi(value); err == nil {
		if seconds < 0 {
			return 0, fmt.Errorf("冷却不能为负数")
		}
		return seconds, nil
	}
	d, err := time.ParseDuration(value)
	if err != nil {
		return 0, fmt.Errorf("无法解析冷却 %q（示例：30s、5m、off）", raw)
	}
	return cooldownSeconds(d)
}

func cooldownSeconds(d time.Duration) (int, error) {
	if d < 0 {
		return 0, fmt.Errorf("冷却不能为负数")
	}
	if d == 0 {
		return 0, nil
	}
	seconds := max(int((d+time.Second-1)/time.Second), 1)
	return seconds, nil
}

func formatCooldown(seconds int) string {
	if seconds <= 0 {
		return "off"
	}
	return fmt.Sprintf("%ds", seconds)
}

func firstString(entry map[string]any, keys ...string) string {
	for _, key := range keys {
		if raw, ok := entry[key]; ok {
			if text, ok := raw.(string); ok {
				return text
			}
		}
	}
	return ""
}

func firstInt(entry map[string]any, keys ...string) int {
	for _, key := range keys {
		raw, ok := entry[key]
		if !ok {
			continue
		}
		switch v := raw.(type) {
		case int:
			return v
		case int64:
			return int(v)
		case float64:
			return int(v)
		case string:
			if n, err := strconv.Atoi(v); err == nil {
				return n
			}
		}
	}
	return 0
}

func preview(text string, limit int) string {
	runes := []rune(text)
	if len(runes) <= limit {
		return text
	}
	return string(runes[:limit]) + "..."
}

func replyText(c *engine.Context, text string) error {
	return c.Reply(event.Segment{Type: event.SegmentText, Text: text})
}
