// Package pluginctrl 提供插件查看与按会话/账号级启停的管理命令（/plugin）。
//
// 命令面：
//   - /plugin list：列出当前 scope 注册的插件及账号级状态；
//   - /plugin info <name>：列出单个插件的 Manifest 元数据与本会话状态；
//   - /plugin off|on <name>：按会话停用/启用插件（v2 原有的会话级开关）；
//   - /plugin unload <name>：账号级停用插件（等价 /admin disable，可用
//     /admin enable <name> 恢复），审计动作 plugin.unload；
//   - /plugin reload <name>：重新 Setup/Activate 插件。
//
// 核心插件 pluginctrl/admin/permission 不能被 off/on/unload：它们是命令入口、
// 恢复入口与授权器，卸载后管理员可能失去恢复手段。所有操作都需要 admin 权限。
package pluginctrl

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/command"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

const namespace = "pluginctrl"

// Plugin 保存会话级插件开关。
type Plugin struct {
	mu        sync.RWMutex
	store     state.Store
	off       map[string]map[string]bool
	engine    *engine.Engine
	names     func() []string
	manifests func() []plugin.Manifest
	reload    func(string) error
	disable   func(string) error
	audit     func(plugin.AuditRecord)
}

// New 返回插件工厂描述符。
func New() *plugin.Descriptor {
	return &plugin.Descriptor{
		Manifest: plugin.Manifest{
			APIVersion:  "v2",
			Name:        "pluginctrl",
			Version:     "2.1.0",
			Description: "插件查看与启停（/plugin list|info|off|on|reload|unload）",
			Scope:       plugin.ScopeAccount,
			Source:      plugin.SourceBuiltin,
			Isolation:   plugin.IsolationInProc,
		},
		Setup: setup,
	}
}

func setup(pctx *plugin.Context) (any, error) {
	if pctx.Engine == nil {
		return nil, fmt.Errorf("pluginctrl: engine is required")
	}
	st := pctx.State
	if st == nil {
		st = state.NewMemory()
	}
	p := &Plugin{
		store: st, engine: pctx.Engine, off: make(map[string]map[string]bool),
		names: pctx.PluginNames, manifests: pctx.PluginManifests,
		reload: pctx.ReloadPlugin, disable: pctx.DisablePlugin, audit: pctx.Audit,
	}
	if err := p.load(pctx.Ctx); err != nil {
		return nil, err
	}
	// #281：具名注册。reload 时同名中间件原位替换，不会叠加读取旧 off 表的
	// 闭包，也不会泄漏中间件实例。
	pctx.Engine.UseNamed("pluginctrl", p.middleware)
	p.register()
	return p, nil
}

func (p *Plugin) middleware(next engine.Handler) engine.Handler {
	return func(c *engine.Context) error {
		group := c.MatcherGroup()
		if group == "" || group == "pluginctrl" || group == "admin" || group == "permission" {
			return next(c)
		}
		if p.disabled(group, c.Event().Chat.ID) {
			return nil
		}
		return next(c)
	}
}

func (p *Plugin) disabled(pluginName, chatID string) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.off[pluginName][chatID]
}

func (p *Plugin) register() {
	def := command.Definition{
		Name:        "plugin",
		Aliases:     []string{"pluginctrl", "service"},
		Usage:       "/plugin <list|info|off|on|reload|unload> [name]",
		Summary:     "查看插件信息并按会话/账号启停插件",
		Category:    "管理",
		Permissions: []string{"admin"},
		Subcommands: []command.Subcommand{
			{Name: "list", Usage: "/plugin list", Summary: "列出插件及启用状态"},
			{Name: "info", Usage: "/plugin info <name>", Summary: "查看插件 Manifest 元数据"},
			{Name: "off", Usage: "/plugin off <name>", Summary: "在当前会话停用插件"},
			{Name: "on", Usage: "/plugin on <name>", Summary: "在当前会话启用插件"},
			{Name: "reload", Usage: "/plugin reload <name>", Summary: "重新加载插件"},
			{Name: "unload", Usage: "/plugin unload <name>", Summary: "账号级停用插件（等价 /admin disable）"},
		},
		Examples: []string{"/plugin list", "/plugin info permission", "/plugin unload dice"},
	}
	handler := func(c *engine.Context) error {
		args := c.Args()
		if len(args) == 0 || args[0] == "list" {
			return c.Reply(event.Segment{Type: event.SegmentText, Text: p.listText(c.Event().Chat.ID)})
		}
		switch args[0] {
		case "info":
			if len(args) < 2 {
				return c.Reply(event.Segment{Type: event.SegmentText, Text: "用法：/plugin info <name>"})
			}
			return c.Reply(event.Segment{Type: event.SegmentText, Text: p.infoText(args[1], c.Event().Chat.ID)})
		case "off", "on", "reload", "unload":
		default:
			return c.Reply(event.Segment{Type: event.SegmentText, Text: "未知子命令：" + args[0]})
		}
		if len(args) < 2 {
			return c.Reply(event.Segment{Type: event.SegmentText, Text: "用法：" + def.Usage})
		}
		name := args[1]
		if reason, core := corePlugin(name); core {
			return c.Reply(event.Segment{Type: event.SegmentText, Text: "不能操作核心插件 " + name + "：" + reason + "。"})
		}
		switch args[0] {
		case "off", "on":
			disabled := args[0] == "off"
			if err := p.set(c.Context(), name, c.Event().Chat.ID, disabled); err != nil {
				return err
			}
			p.auditChange(c, "plugin."+args[0], map[string]any{
				"plugin": name,
				"chat":   c.Event().Chat.ID,
				"state":  args[0],
			})
			return c.Reply(event.Segment{Type: event.SegmentText, Text: "已" + map[bool]string{true: "停用", false: "启用"}[disabled] + " " + name + "。"})
		case "reload":
			if p.reload == nil {
				return c.Reply(event.Segment{Type: event.SegmentText, Text: "插件重载不可用。"})
			}
			if err := p.reload(name); err != nil {
				return c.Reply(event.Segment{Type: event.SegmentText, Text: "重载失败：" + err.Error()})
			}
			p.auditChange(c, "plugin.reload", map[string]any{"plugin": name})
			return c.Reply(event.Segment{Type: event.SegmentText, Text: "已重载 " + name + "。"})
		case "unload":
			// 账号级停用：teardown 实例并移除 matcher，可用 /admin enable 恢复。
			if p.disable == nil {
				return c.Reply(event.Segment{Type: event.SegmentText, Text: "插件卸载不可用。"})
			}
			// #360：必须在停用/拆除之前写入 plugin.unload 审计记录。否则
			// 卸载 auditlog 自身时 sink 与 capture matcher 会先被移除，卸载
			// 动作以及后续管理操作都会失去审计痕迹。
			p.auditChange(c, "plugin.unload", map[string]any{
				"plugin": name,
				"chat":   c.Event().Chat.ID,
				"state":  "unloaded",
			})
			if err := p.disable(name); err != nil {
				return c.Reply(event.Segment{Type: event.SegmentText, Text: "卸载失败：" + err.Error()})
			}
			return c.Reply(event.Segment{Type: event.SegmentText, Text: "已卸载 " + name + "（账号级停用，可用 /admin enable " + name + " 恢复）。"})
		default:
			return c.Reply(event.Segment{Type: event.SegmentText, Text: "未知子命令：" + args[0]})
		}
	}
	for _, kind := range []event.Kind{event.KindGroupMessage, event.KindPrivateMessage} {
		p.engine.OnDefinition(kind, def).
			ID("pluginctrl/" + string(kind)).
			OnDenied(func(c *engine.Context) error {
				return c.Reply(event.Segment{Type: event.SegmentText, Text: "权限不足：需要 admin 权限。"})
			}).
			Handle(handler)
	}
}

// corePlugin 返回核心插件不可操作的原因；非核心插件第二个返回值为 false。
func corePlugin(name string) (string, bool) {
	switch name {
	case "pluginctrl":
		return "它是 /plugin 命令自身", true
	case "permission":
		return "它是权限执行器", true
	case "admin":
		return "它是插件恢复入口", true
	default:
		return "", false
	}
}

// manifestMap 返回当前 scope 的 Manifest 索引；Host 未接线或不可用时返回 nil。
func (p *Plugin) manifestMap() map[string]plugin.Manifest {
	if p.manifests == nil {
		return nil
	}
	out := make(map[string]plugin.Manifest)
	for _, m := range p.manifests() {
		out[m.Name] = m
	}
	return out
}

// runningSet 返回当前 Host 已加载的插件名集合。
func (p *Plugin) runningSet() map[string]bool {
	out := make(map[string]bool)
	if p.names == nil {
		return out
	}
	for _, name := range p.names() {
		out[name] = true
	}
	return out
}

func (p *Plugin) listText(chatID string) string {
	manifests := p.manifestMap()
	running := p.runningSet()
	if len(manifests) == 0 {
		// 回退：没有 Manifest 源时只列已加载插件名（兼容旧 Host/测试）。
		if p.names == nil {
			return "插件列表不可用。"
		}
		names := make([]string, 0, len(running))
		for name := range running {
			names = append(names, name)
		}
		sort.Strings(names)
		if len(names) == 0 {
			return "暂无插件。"
		}
		lines := make([]string, 0, len(names))
		for _, name := range names {
			state := "enabled"
			if p.disabled(name, chatID) {
				state = "disabled（本会话）"
			}
			lines = append(lines, name+" ("+state+")")
		}
		return "插件：\n" + strings.Join(lines, "\n")
	}
	names := make([]string, 0, len(manifests))
	for name := range manifests {
		names = append(names, name)
	}
	sort.Strings(names)
	lines := make([]string, 0, len(names))
	for _, name := range names {
		m := manifests[name]
		state := "enabled"
		if !running[name] {
			state = "disabled"
		}
		line := fmt.Sprintf("%s (%s, %s)", name, m.Version, state)
		if p.disabled(name, chatID) {
			line += " [本会话已关闭]"
		}
		lines = append(lines, line)
	}
	if len(lines) == 0 {
		return "暂无插件。"
	}
	return "插件：\n" + strings.Join(lines, "\n")
}

func (p *Plugin) infoText(name, chatID string) string {
	manifests := p.manifestMap()
	if manifests == nil {
		return "插件信息不可用。"
	}
	m, ok := manifests[name]
	if !ok {
		return "未找到插件：" + name
	}
	running := p.runningSet()
	state := "enabled"
	if !running[name] {
		state = "disabled（账号级停用，可用 /admin enable " + name + " 恢复）"
	}
	session := "on"
	if p.disabled(name, chatID) {
		session = "off（本会话已关闭，/plugin on " + name + " 恢复）"
	}
	deps := "无"
	if len(m.Deps) > 0 {
		deps = strings.Join(m.Deps, ", ")
	}
	desc := m.Description
	if desc == "" {
		desc = "无"
	}
	lines := []string{
		fmt.Sprintf("插件：%s (%s)", m.Name, m.Version),
		"说明：" + desc,
		fmt.Sprintf("作用域：%s", m.Scope),
		fmt.Sprintf("来源：%s", m.Source),
		fmt.Sprintf("隔离：%s", m.Isolation),
		"依赖：" + deps,
		"状态：" + state,
		"本会话：" + session,
	}
	return strings.Join(lines, "\n")
}

// auditChange 记录一次成功的插件控制操作（#168）；未启用 auditlog 时是空操作。
func (p *Plugin) auditChange(c *engine.Context, action string, meta map[string]any) {
	if p.audit == nil {
		return
	}
	ev := c.Event()
	p.audit(plugin.AuditRecord{
		Time:    time.Now().UTC(),
		UserID:  ev.Sender.ID,
		ChatID:  ev.Chat.ID,
		Action:  action,
		Content: strings.TrimSpace(event.Content(ev)),
		Account: ev.AccountRef().Key(),
		Meta:    meta,
	})
}

func (p *Plugin) set(ctx context.Context, name, chatID string, disabled bool) error {
	key := "off:" + name + ":" + chatID
	if disabled {
		if err := p.store.Put(ctx, namespace, key, []byte("1")); err != nil {
			return err
		}
	} else {
		if err := p.store.Delete(ctx, namespace, key); err != nil {
			return err
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if disabled {
		if p.off[name] == nil {
			p.off[name] = make(map[string]bool)
		}
		p.off[name][chatID] = true
		return nil
	}
	delete(p.off[name], chatID)
	if len(p.off[name]) == 0 {
		delete(p.off, name)
	}
	return nil
}

func (p *Plugin) load(ctx context.Context) error {
	items, err := p.store.List(ctx, namespace, "off:", 0)
	if err != nil {
		return err
	}
	for _, item := range items {
		trimmed := strings.TrimPrefix(item.Key, "off:")
		idx := strings.LastIndex(trimmed, ":")
		if idx <= 0 {
			continue
		}
		name, chat := trimmed[:idx], trimmed[idx+1:]
		if p.off[name] == nil {
			p.off[name] = make(map[string]bool)
		}
		p.off[name][chat] = true
	}
	return nil
}
