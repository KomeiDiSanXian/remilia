// Package customcommands 提供可配置/可持久化的自定义命令。
//
// # 规则模型
//
// 每条规则保存为 state.Store（命名空间 customcommands）中的 rule:<ID> 条目：
//
//	{"id":"cc-...","name":"greet","aliases":["hi"],"response":"你好 {user}",
//	 "cooldown_seconds":30,"created_by":"10001","created_at":"..."}
//
// 启动时通过 List(rule:) 重建 ID 索引与 name/alias 索引，不额外维护索引键。
// 旧 v2 的 cmd:<名称> -> "回复" 条目会在加载时迁移为 rule:<ID>，成功后删除
// 旧键；失败时保留旧键，下次启动重试。
//
// # 变量
//
// 回复在触发时渲染；只依赖事件与触发时刻，未知占位符原样保留：
//
//	{user}      发送者显示名 -> 发送者 ID -> "用户"
//	{group}     会话名 -> 会话 ID -> "当前会话"（{chat} 同义）
//	{time}      本地时间 HH:MM（v1 兼容）
//	{date}      本地日期 MM-DD（v1 兼容）
//	{datetime}  本地时间 RFC3339
//
// 生产环境使用 time.Now()，即服务器本地时区；测试通过 Plugin.now 注入固定时钟。
//
// # 冷却
//
// 冷却按（会话 ID, 用户 ID, 规则 ID）计，使用带过期时间的内存表（与 v1 的
// lastTrigger 一致，不持久化）。首条命中回复并开始冷却；冷却期间静默，不再
// 回复提示，也不会回退到其他规则。每个规则独立计算，重启后清空。
//
// # 稳定 ID
//
// 运行时新增的规则 ID 为 cc-<unixnano>-<seq>，删除后不会复用。配置声明
// （commands）使用 cc-cfg-<hash>，v1/旧 v2 迁移使用 cc-legacy-<hash>，
// 因此升级或重启后 ID 保持不变。
//
// # 管理命令
//
//	/cmd add <名称> <回复> [--alias=a,b] [--cooldown=30s]
//	/cmd remove <名称|ID>        （del / delete 同义）
//	/cmd list
//	/cmd show <名称|ID>          （raw 同义）
//	/cmd cooldown <名称|ID> <30s|off>
//
// /cmd 需要账号级 admin 权限；/cc、/custom 是兼容别名，/cc 对应 v1 的写法。
// 触发本身公开，不需要权限。flag 采用 `--key=value`：engine 的 command.Parse
// 不会把下一个 token 当作 flag 值。若命令名与其他插件命令重名，两者会被
// 分别匹配（v2 引擎不做跨插件去重），因此保留名列表只覆盖本插件与同族命令。
//
// # 从 v1 / 旧 v2 迁移
//
// 见 LegacyCommand、MapLegacy。v1 在 kv 的 "state" 键里保存整张表：
//
//	{"<名称>":{"name":"...","response":"...","author_id":"...","created":"..."}}
//
// v1 的 name/response/author_id/created 全部可映射；v1 没有别名与冷却，
// 映射后为空值（可通过 /cmd 补充）。v1 允许但 v2 拒绝的名称（非字母/数字/
// 下划线/连字符，或保留名）以及空回复会被报告为不可映射，由导入器跳过。
// MapLegacy 对同一名称返回确定性的 cc-legacy-<hash> ID，重复导入幂等。
// v1 的 {time}/{date} 变量含义保持不变。
package customcommands

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/KomeiDiSanXian/remilia/v2/command"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

const (
	namespace = "customcommands"
	// pluginName 同时用作 manifest 名与 matcher 公开分组标签（#280）。
	// #531：显式 Group 只影响 Context.MatcherGroup() 可见标签；运行期
	// matcher 的实际注册键仍由所属 Host 的隔离命名空间决定，停用/重载时
	// 由 Host 仅清理自己的注册组。
	pluginName = "customcommands"

	defaultUserName = "用户"
	defaultChatName = "当前会话"

	maxNameLen = 32
)

var (
	// ErrRuleNotFound 表示按名称/别名/ID 找不到规则。
	ErrRuleNotFound = errors.New("customcommands: rule not found")
	// ErrDuplicateRule 表示名称或别名已被其他规则占用。
	ErrDuplicateRule = errors.New("customcommands: rule already exists")
)

// Rule 是一条自定义命令规则。
type Rule struct {
	ID              string    `json:"id"`
	Name            string    `json:"name"`
	Aliases         []string  `json:"aliases,omitempty"`
	Response        string    `json:"response"`
	CooldownSeconds int       `json:"cooldown_seconds,omitempty"`
	CreatedBy       string    `json:"created_by,omitempty"`
	CreatedAt       time.Time `json:"created_at,omitzero"`
}

// RuleSpec 是新增/更新规则的输入。
type RuleSpec struct {
	Name      string
	Aliases   []string
	Response  string
	Cooldown  time.Duration
	CreatedBy string
}

// LegacyCommand 是 v1 customcommands 持久化（kv "state" 中的 map 值）的单条规则。
type LegacyCommand struct {
	Name     string    `json:"name"`
	Response string    `json:"response"`
	AuthorID string    `json:"author_id"`
	Created  time.Time `json:"created"`
}

// Plugin 保存规则、索引与冷却状态。
type Plugin struct {
	mu     sync.RWMutex
	store  state.Store
	engine *engine.Engine
	log    *slog.Logger

	rules      map[string]*Rule // ID -> 规则
	byName     map[string]string
	registered map[string]struct{} // 已注册 matcher 的命令名/别名
	seq        uint64
	now        func() time.Time
	// accountKey 是插件所属账号（tenant/platform/account）；多个 Host 共享
	// 同一 Engine 时用于拒绝跨账号事件（#531）。为空表示未绑定账号（兼容
	// 直接 Setup 的旧用法）。
	accountKey string

	cdMu     sync.Mutex
	cooldown map[string]time.Time // (chat,user,rule) -> 到期时间
}

// Config 是 plugins.customcommands 的类型化配置，同时作为 ConfigSchema 的唯一来源。
type Config struct {
	Commands any `yaml:"commands" plugin:"description=初始自定义命令定义（名称到回复或规则对象的映射）"`
}

// New 返回插件工厂描述符。
func New() *plugin.Descriptor {
	return &plugin.Descriptor{
		Manifest: plugin.Manifest{
			APIVersion:      "v2",
			Name:            pluginName,
			Version:         "2.1.0",
			Description:     "自定义命令（变量/别名/冷却 + /cmd 管理 + 持久化）",
			Scope:           plugin.ScopeAccount,
			Source:          plugin.SourceBuiltin,
			Isolation:       plugin.IsolationInProc,
			StateNamespaces: []string{"customcommands"},
		},
		ConfigSchema: plugin.MustSchemaFor[Config](),
		Setup:        setup,
	}
}

func setup(pctx *plugin.Context) (any, error) {
	if pctx.Engine == nil {
		return nil, fmt.Errorf("customcommands: engine is required")
	}
	cfg, err := plugin.DecodeConfig[Config](pctx.Config)
	if err != nil {
		return nil, fmt.Errorf("customcommands: %w", err)
	}
	st := pctx.State
	if st == nil {
		st = state.NewMemory()
	}
	log := pctx.Logger
	if log == nil {
		log = slog.Default()
	}
	accountKey := ""
	if pctx.Account != nil {
		accountKey = pctx.Account.Key()
	}
	p := &Plugin{
		store:      st,
		engine:     pctx.Engine,
		log:        log,
		rules:      make(map[string]*Rule),
		byName:     make(map[string]string),
		registered: make(map[string]struct{}),
		cooldown:   make(map[string]time.Time),
		now:        time.Now,
		accountKey: accountKey,
	}
	p.applyConfig(cfg.Commands)
	if err := p.load(pctx.Ctx); err != nil {
		return nil, err
	}
	p.registerTriggers()
	p.registerManage()
	return p, nil
}

// applyConfig 把 plugins.customcommands.commands 的 name -> reply 映射转换为规则。
// 配置规则的 ID 由名称确定性派生，升级/重启后保持不变。
func (p *Plugin) applyConfig(raw any) {
	p.mu.Lock()
	defer p.mu.Unlock()
	commands := stringMap(raw)
	names := make([]string, 0, len(commands))
	for name := range commands {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		reply := commands[name]
		normalized, err := normalizeName(name)
		if err != nil {
			p.log.Warn("customcommands: 跳过非法配置命令名", "name", name, "err", err)
			continue
		}
		id := configID(normalized)
		p.rules[id] = &Rule{ID: id, Name: normalized, Response: reply}
		p.byName[normalized] = id
	}
}

func configID(name string) string {
	return "cc-cfg-" + hashString(name)
}

func legacyID(name string) string {
	return "cc-legacy-" + hashString(name)
}

func hashString(s string) string {
	h := fnv.New64a()
	_, _ = h.Write([]byte(s))
	return strconv.FormatUint(h.Sum64(), 16)
}

// registerTriggers 为已加载的规则注册命令 matcher（群聊与私聊）。
func (p *Plugin) registerTriggers() {
	p.mu.RLock()
	var names []string
	for _, r := range p.rules {
		names = append(names, r.Name)
		names = append(names, r.Aliases...)
	}
	p.mu.RUnlock()
	p.registerNames(names...)
}

// registerNames 为每个名称注册一次命令 matcher。旧别名对应的 matcher 不会被
// 注销（引擎只支持按分组移除），触发时按当前索引查找，找不到即静默。
//
// #280：registered 与规则表共用 p.mu，避免并发 /cmd add 竞态；matcher 显式
// 挂到插件公开分组标签，实际注册键保持 Host 隔离（#531），停用/重载时由
// Host 仅清理自己的注册组。
func (p *Plugin) registerNames(names ...string) {
	var todo []string
	p.mu.Lock()
	for _, name := range names {
		name = strings.TrimPrefix(strings.TrimSpace(name), "/")
		if name == "" {
			continue
		}
		if _, ok := p.registered[name]; ok {
			continue
		}
		p.registered[name] = struct{}{}
		todo = append(todo, name)
	}
	p.mu.Unlock()
	for _, name := range todo {
		for _, kind := range []event.Kind{event.KindGroupMessage, event.KindPrivateMessage} {
			p.engine.OnDefinition(kind, command.Definition{
				Name:     name,
				Summary:  "自定义命令",
				Category: "自定义",
			}).
				ID("customcommands/" + string(kind) + "/" + name).
				Group(pluginName).
				Handle(func(c *engine.Context) error { return p.trigger(c, name) })
		}
	}
}

// trigger 渲染并发送规则回复。同名/同别名可能有多个 matcher 共存（历史遗留），
// 通过事件级标记保证同一规则在一条事件里最多回复一次。
// ownsEvent 报告事件是否属于本插件绑定账号；未绑定账号时保持旧行为。
func (p *Plugin) ownsEvent(ev event.Event) bool {
	return p.accountKey == "" || ev.AccountRef().Key() == p.accountKey
}

func (p *Plugin) trigger(c *engine.Context, name string) error {
	// #531：共享 Engine 上其他账号的事件不能触发本账号规则。
	if !p.ownsEvent(c.Event()) {
		return nil
	}
	p.mu.RLock()
	id, ok := p.byName[name]
	var rule Rule
	if ok {
		rule = *p.rules[id]
	}
	p.mu.RUnlock()
	if !ok {
		return nil
	}
	key := "customcommands/replied/" + rule.ID
	if v, exists := c.Get(key); exists {
		if replied, _ := v.(bool); replied {
			return nil
		}
	}
	c.Set(key, true)

	now := p.clock()
	if !p.tryConsume(now, c.Event(), rule.ID, rule.CooldownSeconds) {
		return nil
	}
	return c.Reply(event.Segment{Type: event.SegmentText, Text: Render(rule.Response, c.Event(), now)})
}

// Render 渲染回复模板。同一事件与时刻的输出确定；未知占位符保持不变。
func Render(tmpl string, ev event.Event, now time.Time) string {
	user := ev.Sender.DisplayName
	if user == "" {
		user = ev.Sender.ID
	}
	if user == "" {
		user = defaultUserName
	}
	group := ev.Chat.Name
	if group == "" {
		group = ev.Chat.ID
	}
	if group == "" {
		group = defaultChatName
	}
	return strings.NewReplacer(
		"{user}", user,
		"{group}", group,
		"{chat}", group,
		"{time}", now.Format("15:04"),
		"{date}", now.Format("01-02"),
		"{datetime}", now.Format(time.RFC3339),
	).Replace(tmpl)
}

func (p *Plugin) registerManage() {
	const usage = "/cmd add <名称> <回复> | /cmd remove <名称|ID> | /cmd list | /cmd show <名称|ID> | /cmd cooldown <名称|ID> <时长|off>"
	def := command.Definition{
		Name:     "cmd",
		Aliases:  []string{"cc", "custom"},
		Usage:    usage,
		Summary:  "管理自定义命令",
		Category: "管理",
		// #259：规则表仍是账号级 state（customcommands/rule:<ID>），chat-admin
		// 写入会影响所有会话；在 master 明确提供 per-chat state 之前保持
		// 账号级 admin。
		Permissions: []string{"admin"},
		Subcommands: []command.Subcommand{
			{Name: "add", Usage: "/cmd add <名称> <回复> [--alias=a,b] [--cooldown=30s]", Summary: "添加或更新命令"},
			{Name: "remove", Usage: "/cmd remove <名称|ID>", Summary: "删除命令（del/delete 同义）"},
			{Name: "list", Usage: "/cmd list", Summary: "列出命令"},
			{Name: "show", Usage: "/cmd show <名称|ID>", Summary: "查看命令原始内容（raw 同义）"},
			{Name: "cooldown", Usage: "/cmd cooldown <名称|ID> <时长|off>", Summary: "设置规则冷却"},
		},
	}
	handler := func(c *engine.Context) error {
		return p.handleManage(c, usage)
	}
	for _, kind := range []event.Kind{event.KindGroupMessage, event.KindPrivateMessage} {
		p.engine.OnDefinition(kind, def).
			ID("customcommands/manage/" + string(kind)).
			OnDenied(func(c *engine.Context) error {
				if !p.ownsEvent(c.Event()) {
					return nil
				}
				return c.Reply(event.Segment{Type: event.SegmentText, Text: "权限不足：需要 admin 权限。"})
			}).
			Handle(handler)
	}
}

func (p *Plugin) handleManage(c *engine.Context, usage string) error {
	// #531：共享 Engine 上其他账号的事件不能执行本账号管理命令。
	if !p.ownsEvent(c.Event()) {
		return nil
	}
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
	case "show", "raw":
		return p.handleShow(c)
	case "cooldown":
		return p.handleCooldown(c)
	default:
		return replyText(c, "未知子命令："+args[0]+"\n用法："+usage)
	}
}

func (p *Plugin) handleAdd(c *engine.Context) error {
	args := c.Args()
	if len(args) < 3 {
		return replyText(c, "用法：/cmd add <名称> <回复> [--alias=a,b] [--cooldown=30s]")
	}
	var aliasRaw []string
	for _, flag := range []string{"alias", "aliases"} {
		v, ok := c.Flag(flag)
		if !ok {
			continue
		}
		if c.BoolFlag(flag) {
			// engine 的 flag 语法是 --key=value；裸 --alias 会被解析成 true。
			return replyText(c, "别名请使用 --alias=a,b 写法。")
		}
		aliasRaw = append(aliasRaw, v)
	}
	spec := RuleSpec{
		Name:      args[1],
		Aliases:   splitAliases(aliasRaw),
		Response:  strings.Join(args[2:], " "),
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
		if errors.Is(err, ErrDuplicateRule) {
			return replyText(c, "名称或别名已被占用："+err.Error())
		}
		return replyText(c, "添加失败："+err.Error())
	}
	return replyText(c, fmt.Sprintf("已保存命令 /%s（ID：%s）。", rule.Name, rule.ID))
}

func (p *Plugin) handleRemove(c *engine.Context) error {
	args := c.Args()
	if len(args) < 2 {
		return replyText(c, "用法：/cmd remove <名称|ID>")
	}
	rule, err := p.Remove(c.Context(), args[1])
	if err != nil {
		if errors.Is(err, ErrRuleNotFound) {
			return replyText(c, "命令不存在："+args[1])
		}
		return replyText(c, "删除失败："+err.Error())
	}
	return replyText(c, fmt.Sprintf("已删除命令 /%s（ID：%s）。", rule.Name, rule.ID))
}

func (p *Plugin) handleList(c *engine.Context) error {
	rules := p.Rules()
	if len(rules) == 0 {
		return replyText(c, "暂无自定义命令。")
	}
	var b strings.Builder
	fmt.Fprintf(&b, "自定义命令（共 %d 个）：", len(rules))
	for _, r := range rules {
		b.WriteString("\n")
		b.WriteString(ruleSummary(r))
	}
	return replyText(c, b.String())
}

func (p *Plugin) handleShow(c *engine.Context) error {
	args := c.Args()
	if len(args) < 2 {
		return replyText(c, "用法：/cmd show <名称|ID>")
	}
	rule, ok := p.Find(args[1])
	if !ok {
		return replyText(c, "命令不存在："+args[1])
	}
	var b strings.Builder
	fmt.Fprintf(&b, "命令 /%s\n", rule.Name)
	fmt.Fprintf(&b, "ID：%s\n", rule.ID)
	if len(rule.Aliases) > 0 {
		fmt.Fprintf(&b, "别名：%s\n", strings.Join(rule.Aliases, ", "))
	}
	fmt.Fprintf(&b, "冷却：%s\n", formatCooldown(rule.CooldownSeconds))
	if rule.CreatedAt.IsZero() {
		b.WriteString("创建：未知\n")
	} else if rule.CreatedBy != "" {
		fmt.Fprintf(&b, "创建：%s（%s）\n", rule.CreatedAt.Format(time.RFC3339), rule.CreatedBy)
	} else {
		fmt.Fprintf(&b, "创建：%s\n", rule.CreatedAt.Format(time.RFC3339))
	}
	fmt.Fprintf(&b, "响应：%s", rule.Response)
	return replyText(c, b.String())
}

func (p *Plugin) handleCooldown(c *engine.Context) error {
	args := c.Args()
	if len(args) < 3 {
		return replyText(c, "用法：/cmd cooldown <名称|ID> <时长|off>")
	}
	seconds, err := parseCooldown(args[2])
	if err != nil {
		return replyText(c, "冷却设置失败："+err.Error())
	}
	rule, err := p.SetCooldown(c.Context(), args[1], seconds)
	if err != nil {
		if errors.Is(err, ErrRuleNotFound) {
			return replyText(c, "命令不存在："+args[1])
		}
		return replyText(c, "冷却设置失败："+err.Error())
	}
	return replyText(c, fmt.Sprintf("命令 /%s 的冷却已设置为 %s。", rule.Name, formatCooldown(rule.CooldownSeconds)))
}

// Add 新增规则，或按名称更新已有规则的回复/别名/冷却。
// 已有规则保留原 ID 与创建信息；Cooldown 为 0 时保留原冷却。
func (p *Plugin) Add(ctx context.Context, spec RuleSpec) (Rule, error) {
	name, err := normalizeName(spec.Name)
	if err != nil {
		return Rule{}, err
	}
	aliases, err := normalizeAliases(spec.Aliases, name)
	if err != nil {
		return Rule{}, err
	}
	response := strings.TrimSpace(spec.Response)
	if response == "" {
		return Rule{}, fmt.Errorf("customcommands: 回复内容不能为空")
	}
	cooldown, err := cooldownSeconds(spec.Cooldown)
	if err != nil {
		return Rule{}, err
	}

	p.mu.Lock()
	if id, ok := p.byName[name]; ok {
		existing := p.rules[id]
		if existing.Name != name {
			p.mu.Unlock()
			return Rule{}, fmt.Errorf("%w: %q 是 /%s 的别名", ErrDuplicateRule, name, existing.Name)
		}
		for _, alias := range aliases {
			if owner, taken := p.byName[alias]; taken && owner != existing.ID {
				p.mu.Unlock()
				return Rule{}, fmt.Errorf("%w: %q", ErrDuplicateRule, alias)
			}
		}
		updated := *existing
		updated.Aliases = append([]string(nil), existing.Aliases...)
		updated.Response = response
		if updated.CreatedBy == "" {
			updated.CreatedBy = spec.CreatedBy
		}
		if cooldown > 0 {
			updated.CooldownSeconds = cooldown
		}
		for _, alias := range aliases {
			if _, taken := p.byName[alias]; !taken {
				updated.Aliases = append(updated.Aliases, alias)
			}
		}
		if err := p.persistLocked(ctx, updated); err != nil {
			p.mu.Unlock()
			return Rule{}, err
		}
		existing.Response = updated.Response
		existing.CreatedBy = updated.CreatedBy
		existing.CooldownSeconds = updated.CooldownSeconds
		for _, alias := range updated.Aliases[len(existing.Aliases):] {
			p.byName[alias] = existing.ID
		}
		existing.Aliases = updated.Aliases
		p.mu.Unlock()
		p.registerNames(updated.Name)
		p.registerNames(updated.Aliases...)
		return updated, nil
	}
	for _, alias := range aliases {
		if owner, taken := p.byName[alias]; taken {
			p.mu.Unlock()
			return Rule{}, fmt.Errorf("%w: %q 已被 /%s 使用", ErrDuplicateRule, alias, p.rules[owner].Name)
		}
	}
	rule := &Rule{
		ID:              p.newIDLocked(),
		Name:            name,
		Aliases:         append([]string(nil), aliases...),
		Response:        response,
		CooldownSeconds: cooldown,
		CreatedBy:       spec.CreatedBy,
		CreatedAt:       p.clock(),
	}
	if err := p.persistLocked(ctx, *rule); err != nil {
		p.mu.Unlock()
		return Rule{}, err
	}
	p.putLocked(rule)
	out := *rule
	out.Aliases = append([]string(nil), rule.Aliases...)
	p.mu.Unlock()
	p.registerNames(out.Name)
	p.registerNames(out.Aliases...)
	return out, nil
}

// Set 新增或覆盖命令回复，保留已有规则的其他属性（兼容旧接口）。
func (p *Plugin) Set(ctx context.Context, name, reply string) error {
	_, err := p.Add(ctx, RuleSpec{Name: name, Response: reply})
	return err
}

// Remove 按名称/别名/ID 删除规则。
func (p *Plugin) Remove(ctx context.Context, ref string) (Rule, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	rule, ok := p.resolveLocked(ref)
	if !ok {
		return Rule{}, fmt.Errorf("%w: %q", ErrRuleNotFound, ref)
	}
	if err := p.store.Delete(ctx, namespace, "rule:"+rule.ID); err != nil {
		return Rule{}, err
	}
	out := *rule
	out.Aliases = append([]string(nil), rule.Aliases...)
	p.removeLocked(rule)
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
		return Rule{}, fmt.Errorf("customcommands: 冷却不能为负数")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	rule, ok := p.resolveLocked(ref)
	if !ok {
		return Rule{}, fmt.Errorf("%w: %q", ErrRuleNotFound, ref)
	}
	updated := *rule
	updated.Aliases = append([]string(nil), rule.Aliases...)
	updated.CooldownSeconds = seconds
	if err := p.persistLocked(ctx, updated); err != nil {
		return Rule{}, err
	}
	rule.CooldownSeconds = seconds
	p.clearCooldown(rule.ID)
	return updated, nil
}

// Get 按名称/别名读取原始回复（兼容旧接口）。
func (p *Plugin) Get(name string) (string, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	rule, ok := p.resolveLocked(name)
	if !ok {
		return "", false
	}
	return rule.Response, true
}

// Find 按名称/别名/ID 查找规则。
func (p *Plugin) Find(ref string) (Rule, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	rule, ok := p.resolveLocked(ref)
	if !ok {
		return Rule{}, false
	}
	out := *rule
	out.Aliases = append([]string(nil), rule.Aliases...)
	return out, true
}

// Names 返回命令名（排序，不含别名）。
func (p *Plugin) Names() []string {
	rules := p.Rules()
	out := make([]string, 0, len(rules))
	for _, r := range rules {
		out = append(out, r.Name)
	}
	return out
}

// Rules 返回全部规则（按名称排序）。
func (p *Plugin) Rules() []Rule {
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := make([]Rule, 0, len(p.rules))
	for _, r := range p.rules {
		cp := *r
		cp.Aliases = append([]string(nil), r.Aliases...)
		out = append(out, cp)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// MapLegacy 把 v1 customcommands 规则映射为 v2 Rule。
//
// v1 没有别名与冷却，转换后分别为空与 0；{time}/{date} 的含义保持不变。
// 名称为空、包含 v2 不允许的字符或回复为空时返回错误（不可映射）。
func MapLegacy(legacy LegacyCommand) (Rule, error) {
	name, err := normalizeName(legacy.Name)
	if err != nil {
		return Rule{}, fmt.Errorf("customcommands: v1 规则 %q 不可映射: %w", legacy.Name, err)
	}
	response := strings.TrimSpace(legacy.Response)
	if response == "" {
		return Rule{}, fmt.Errorf("customcommands: v1 规则 %q 不可映射: 回复为空", legacy.Name)
	}
	return Rule{
		ID:        legacyID(name),
		Name:      name,
		Response:  response,
		CreatedBy: legacy.AuthorID,
		CreatedAt: legacy.Created,
	}, nil
}

func (p *Plugin) load(ctx context.Context) error {
	items, err := p.store.List(ctx, namespace, "rule:", 0)
	if err != nil {
		return err
	}
	p.mu.Lock()
	for _, item := range items {
		var rule Rule
		if err := jsonx.Unmarshal(item.Value, &rule); err != nil {
			p.log.Warn("customcommands: 跳过无法解析的规则", "key", item.Key, "err", err)
			continue
		}
		rule.ID = strings.TrimPrefix(item.Key, "rule:")
		if rule.ID == "" {
			continue
		}
		p.insertLoadedLocked(&rule)
	}
	p.mu.Unlock()

	// 旧 v2 形状：cmd:<名称> -> "回复"。
	legacyItems, err := p.store.List(ctx, namespace, "cmd:", 0)
	if err != nil {
		return err
	}
	for _, item := range legacyItems {
		var reply string
		if err := jsonx.Unmarshal(item.Value, &reply); err != nil {
			p.log.Warn("customcommands: 跳过无法解析的旧版命令", "key", item.Key, "err", err)
			continue
		}
		rule, err := MapLegacy(LegacyCommand{
			Name:     strings.TrimPrefix(item.Key, "cmd:"),
			Response: reply,
		})
		if err != nil {
			p.log.Warn("customcommands: 旧版命令不可映射", "key", item.Key, "err", err)
			continue
		}
		p.mu.Lock()
		already := p.hasIDLocked(rule.ID)
		if !already {
			if ownerID, exists := p.byName[rule.Name]; exists {
				owner := p.rules[ownerID]
				if owner != nil && strings.HasPrefix(owner.ID, "cc-cfg-") {
					// 旧版运行期数据优先于配置声明。
					p.removeLocked(owner)
					p.insertLoadedLocked(&rule)
				} else {
					p.mu.Unlock()
					p.log.Warn("customcommands: 旧版命令与现有规则同名，保留现有规则", "name", rule.Name)
					continue
				}
			} else {
				p.insertLoadedLocked(&rule)
			}
		}
		p.mu.Unlock()
		if !already {
			if err := p.persist(ctx, rule); err != nil {
				continue
			}
		}
		_ = p.store.Delete(ctx, namespace, item.Key)
	}
	return nil
}

// insertLoadedLocked 插入持久化/配置规则。同名规则被后加载者覆盖（持久化优先于
// 配置），冲突的别名被丢弃，非法名称的规则被跳过。
func (p *Plugin) insertLoadedLocked(rule *Rule) {
	name, err := normalizeName(rule.Name)
	if err != nil {
		p.log.Warn("customcommands: 跳过非法规则名", "id", rule.ID, "name", rule.Name, "err", err)
		return
	}
	rule.Name = name
	// 同一 ID 的配置规则被持久化版本覆盖（配置先加载，持久化优先）。
	if old, dup := p.rules[rule.ID]; dup {
		p.removeLocked(old)
	}
	if id, ok := p.byName[name]; ok {
		if old := p.rules[id]; old != nil {
			p.removeLocked(old)
		}
	}
	seen := map[string]bool{name: true}
	kept := make([]string, 0, len(rule.Aliases))
	for _, alias := range rule.Aliases {
		alias, err = normalizeName(alias)
		if err != nil || seen[alias] {
			continue
		}
		if _, taken := p.byName[alias]; taken {
			continue
		}
		seen[alias] = true
		kept = append(kept, alias)
	}
	rule.Aliases = kept
	p.rules[rule.ID] = rule
	p.byName[rule.Name] = rule.ID
	for _, alias := range rule.Aliases {
		p.byName[alias] = rule.ID
	}
}

// putLocked 插入运行时新增的规则；调用方已校验名称/别名冲突。
func (p *Plugin) putLocked(rule *Rule) {
	if id, ok := p.byName[rule.Name]; ok {
		if old := p.rules[id]; old != nil {
			p.removeLocked(old)
		}
	}
	p.rules[rule.ID] = rule
	p.byName[rule.Name] = rule.ID
	for _, alias := range rule.Aliases {
		p.byName[alias] = rule.ID
	}
}

func (p *Plugin) removeLocked(rule *Rule) {
	delete(p.rules, rule.ID)
	if p.byName[rule.Name] == rule.ID {
		delete(p.byName, rule.Name)
	}
	for _, alias := range rule.Aliases {
		if p.byName[alias] == rule.ID {
			delete(p.byName, alias)
		}
	}
}

func (p *Plugin) resolveLocked(ref string) (*Rule, bool) {
	ref = strings.TrimPrefix(strings.TrimSpace(ref), "/")
	if rule, ok := p.rules[ref]; ok {
		return rule, true
	}
	if id, ok := p.byName[ref]; ok {
		return p.rules[id], true
	}
	return nil, false
}

func (p *Plugin) hasIDLocked(id string) bool {
	_, ok := p.rules[id]
	return ok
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
		id := fmt.Sprintf("cc-%d-%d", p.clock().UnixNano(), p.seq)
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

func normalizeName(raw string) (string, error) {
	name := strings.TrimPrefix(strings.TrimSpace(raw), "/")
	if name == "" {
		return "", fmt.Errorf("customcommands: 命令名不能为空")
	}
	if utf8.RuneCountInString(name) > maxNameLen {
		return "", fmt.Errorf("customcommands: 命令名不能超过 %d 个字符", maxNameLen)
	}
	for _, r := range name {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '-' {
			continue
		}
		return "", fmt.Errorf("customcommands: 命令名 %q 只能包含字母、数字、下划线和连字符", name)
	}
	if isReserved(name) {
		return "", fmt.Errorf("customcommands: 命令名 %q 是保留名", name)
	}
	return name, nil
}

func normalizeAliases(raw []string, name string) ([]string, error) {
	out := make([]string, 0, len(raw))
	seen := map[string]bool{name: true}
	for _, item := range raw {
		alias, err := normalizeName(item)
		if err != nil {
			return nil, err
		}
		if seen[alias] {
			continue
		}
		seen[alias] = true
		out = append(out, alias)
	}
	return out, nil
}

// isReserved 拒绝会与内置/同族管理命令冲突的名称。
func isReserved(name string) bool {
	switch strings.ToLower(name) {
	case "cmd", "cc", "custom", "auto", "ar", "help":
		return true
	}
	return false
}

// splitAliases 解析 --alias=a,b / --aliases=a,b 的取值（逗号或空白分隔）。
func splitAliases(values []string) []string {
	var out []string
	for _, value := range values {
		for _, part := range strings.FieldsFunc(value, func(r rune) bool {
			return r == ',' || unicode.IsSpace(r)
		}) {
			if part != "" {
				out = append(out, part)
			}
		}
	}
	return out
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

func ruleSummary(rule Rule) string {
	var b strings.Builder
	fmt.Fprintf(&b, "/%s（ID %s）", rule.Name, rule.ID)
	if len(rule.Aliases) > 0 {
		fmt.Fprintf(&b, " 别名:%s", strings.Join(rule.Aliases, ","))
	}
	if rule.CooldownSeconds > 0 {
		fmt.Fprintf(&b, " 冷却:%s", formatCooldown(rule.CooldownSeconds))
	}
	return b.String()
}

func replyText(c *engine.Context, text string) error {
	return c.Reply(event.Segment{Type: event.SegmentText, Text: text})
}

func stringMap(raw any) map[string]string {
	out := make(map[string]string)
	switch v := raw.(type) {
	case map[string]any:
		for key, val := range v {
			if s, ok := val.(string); ok && s != "" {
				out[key] = s
			}
		}
	case map[string]string:
		for key, val := range v {
			if val != "" {
				out[key] = val
			}
		}
	}
	return out
}
