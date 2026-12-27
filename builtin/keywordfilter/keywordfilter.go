// Package keywordfilter 过滤包含禁用词的群消息（撤回或提示）。
package keywordfilter

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/KomeiDiSanXian/remilia/v2/command"
	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

const (
	namespace = "keywordfilter"
	// blockedKey 标记本次事件已命中关键词；只有该标记存在时 gate matcher
	// 才 Block，避免未命中的普通消息吞掉后续 handler（修复 #314）。
	blockedKey = "keywordfilter.blocked"
)

// Plugin 保存禁用词与动作。
type Plugin struct {
	mu      sync.RWMutex
	store   state.Store
	engine  *engine.Engine
	words   map[string]bool
	enabled bool
	action  string
	reply   string
}

// Config 是 plugins.keywordfilter 的类型化配置，同时作为 ConfigSchema 的唯一来源。
// 字段保留 any 类型以兼容 #394 的历史容错契约：畸形配置值忽略并回退默认值，不使插件启动失败。
type Config struct {
	Action  any `yaml:"action" plugin:"description=命中禁用词后的动作（delete|kick|reply 等）"`
	Reply   any `yaml:"reply" plugin:"description=action=reply 时的回复文本"`
	Enabled any `yaml:"enabled" plugin:"description=是否启用关键词过滤"`
	Words   any `yaml:"words" plugin:"description=初始禁用词列表"`
}

// New 返回插件工厂描述符。
func New() *plugin.Descriptor {
	return &plugin.Descriptor{
		Manifest: plugin.Manifest{
			APIVersion:      "v2",
			Name:            "keywordfilter",
			Version:         "2.0.0",
			Description:     "关键词过滤（撤回/提示 + /filter 管理 + 持久化）",
			Scope:           plugin.ScopeAccount,
			Source:          plugin.SourceBuiltin,
			Isolation:       plugin.IsolationInProc,
			StateNamespaces: []string{"keywordfilter"},
		},
		ConfigSchema: plugin.MustSchemaFor[Config](),
		Setup:        setup,
	}
}

func setup(pctx *plugin.Context) (any, error) {
	if pctx.Engine == nil {
		return nil, fmt.Errorf("keywordfilter: engine is required")
	}
	cfg, err := plugin.DecodeConfig[Config](pctx.Config)
	if err != nil {
		return nil, fmt.Errorf("keywordfilter: %w", err)
	}
	st := pctx.State
	if st == nil {
		st = state.NewMemory()
	}
	action := "delete"
	if raw, ok := cfg.Action.(string); ok && raw != "" {
		action = raw
	}
	reply := "消息包含禁用词，已处理。"
	if raw, ok := cfg.Reply.(string); ok && raw != "" {
		reply = raw
	}
	enabled := true
	if raw, ok := cfg.Enabled.(bool); ok {
		enabled = raw
	}
	p := &Plugin{
		store:   st,
		engine:  pctx.Engine,
		words:   make(map[string]bool),
		enabled: enabled,
		action:  action,
		reply:   reply,
	}
	for _, word := range stringList(cfg.Words) {
		p.words[word] = true
	}
	if err := p.load(pctx.Ctx); err != nil {
		return nil, err
	}
	for _, kind := range []event.Kind{event.KindGroupMessage, event.KindPrivateMessage} {
		// #314：过滤检测对所有消息运行但不 Block；只有真正命中关键词时
		// 设置 blockedKey，第二个 gate matcher 才 Block 后续 handler。
		pctx.Engine.On(kind).
			ID("keywordfilter/" + string(kind)).
			Priority(50).
			Handle(p.filter)
		pctx.Engine.On(kind, keywordBlocked).
			ID("keywordfilter/gate/" + string(kind)).
			Priority(51).
			Block().
			Handle(func(*engine.Context) error { return nil })
	}
	if err := p.registerManage(pctx); err != nil {
		return nil, err
	}
	return p, nil
}

// keywordBlocked 只在本次事件已命中关键词时返回 true（#314）。
func keywordBlocked(c *engine.Context) bool {
	v, ok := c.Get(blockedKey)
	if !ok {
		return false
	}
	blocked, _ := v.(bool)
	return blocked
}

// isManageCommand 报告文本是否具有 /filter 管理命令形状。
//
// 仅检查命令名；是否由已授权管理员发送由 Plugin.isAuthorizedManageCommand
// 判定。非管理员的 /filter ... 消息不能绕过禁用词扫描（#548）。
func isManageCommand(_ event.Event, text string) bool {
	trimmed := strings.TrimSpace(text)
	if !strings.HasPrefix(trimmed, "/") {
		return false
	}
	return strings.EqualFold(event.CommandFromContent(trimmed), "filter")
}

// isAuthorizedManageCommand 报告发送者是否为有权执行 /filter 的管理员。
//
// 只有管理员的管理命令绕过禁用词匹配，避免禁用词命中命令文本后经 gate
// matcher 阻断管理操作（例如 /filter del <word> 或 /filter off 自锁）。
// 判权失败或无 Authorizer 时 fail closed，仍按普通消息扫描（#548）。
func (p *Plugin) isAuthorizedManageCommand(c *engine.Context, text string) bool {
	if !isManageCommand(c.Event(), text) {
		return false
	}
	return p.engine != nil && p.engine.Authorize(c.Context(), c.Event(), "admin")
}

func (p *Plugin) filter(c *engine.Context) error {
	text := event.Content(c.Event())
	// 管理命令本身不能被禁用词命中：否则 /filter del <word>、/filter off 等
	// 会先被 filter matcher 标记 blocked 并在 gate 处阻断，导致无法管理。
	if p.isAuthorizedManageCommand(c, text) {
		return nil
	}
	p.mu.RLock()
	enabled, action, reply := p.enabled, p.action, p.reply
	hit := ""
	for word := range p.words {
		if strings.Contains(text, word) {
			hit = word
			break
		}
	}
	p.mu.RUnlock()
	if !enabled || hit == "" {
		return nil
	}
	// #314：只有实际命中关键词时才让 gate matcher Block 后续 handler。
	c.Set(blockedKey, true)
	if action == "delete" && c.Event().NativeID != "" {
		if err := c.Emit(effect.ActionDelete, effect.Message{MessageID: c.Event().NativeID}); err != nil {
			return err
		}
		return nil
	}
	return c.Reply(event.Segment{Type: event.SegmentText, Text: reply})
}

func (p *Plugin) registerManage(pctx *plugin.Context) error {
	def := command.Definition{
		Name:     "filter",
		Usage:    "/filter <add|del|list|on|off> [word]",
		Summary:  "管理关键词过滤",
		Category: "管理",
		// #259：禁用词与开关是账号级 state（word:<word>/enabled），chat-admin
		// 写入会影响所有会话；在 per-chat state 落地前保持账号级 admin。
		Permissions: []string{"admin"},
		Subcommands: []command.Subcommand{
			{Name: "add", Usage: "/filter add <word>", Summary: "添加禁用词"},
			{Name: "del", Usage: "/filter del <word>", Summary: "删除禁用词"},
			{Name: "list", Summary: "列出禁用词"},
			{Name: "on/off", Summary: "开关过滤"},
		},
	}
	handler := func(c *engine.Context) error {
		args := c.Args()
		if len(args) == 0 {
			return c.Reply(event.Segment{Type: event.SegmentText, Text: "用法：" + def.Usage})
		}
		switch args[0] {
		case "add":
			if len(args) < 2 {
				return c.Reply(event.Segment{Type: event.SegmentText, Text: "用法：/filter add <word>"})
			}
			if err := p.Add(c.Context(), args[1]); err != nil {
				return err
			}
			return c.Reply(event.Segment{Type: event.SegmentText, Text: "已添加禁用词。"})
		case "del":
			if len(args) < 2 {
				return c.Reply(event.Segment{Type: event.SegmentText, Text: "用法：/filter del <word>"})
			}
			if err := p.Delete(c.Context(), args[1]); err != nil {
				return err
			}
			return c.Reply(event.Segment{Type: event.SegmentText, Text: "已删除禁用词。"})
		case "list":
			words := p.Words()
			if len(words) == 0 {
				return c.Reply(event.Segment{Type: event.SegmentText, Text: "暂无禁用词。"})
			}
			return c.Reply(event.Segment{Type: event.SegmentText, Text: "禁用词：" + strings.Join(words, ", ")})
		case "on", "off":
			if err := p.SetEnabled(c.Context(), args[0] == "on"); err != nil {
				return err
			}
			return c.Reply(event.Segment{Type: event.SegmentText, Text: "过滤已" + map[string]string{"on": "开启", "off": "关闭"}[args[0]] + "。"})
		default:
			return c.Reply(event.Segment{Type: event.SegmentText, Text: "未知子命令：" + args[0]})
		}
	}
	return plugin.RegisterCommandWith(pctx, def, handler, plugin.CommandOptions{
		OnDenied: func(c *engine.Context) error {
			return c.Reply(event.Segment{Type: event.SegmentText, Text: "权限不足：需要 admin 权限。"})
		},
	}, event.KindGroupMessage, event.KindPrivateMessage)
}

// Add 添加禁用词。
func (p *Plugin) Add(ctx context.Context, word string) error {
	word = strings.TrimSpace(word)
	if word == "" {
		return fmt.Errorf("keywordfilter: empty word")
	}
	raw, _ := jsonx.Marshal(true)
	if err := p.store.Put(ctx, namespace, "word:"+word, raw); err != nil {
		return err
	}
	p.mu.Lock()
	p.words[word] = true
	p.mu.Unlock()
	return nil
}

// Delete 删除禁用词。
func (p *Plugin) Delete(ctx context.Context, word string) error {
	if err := p.store.Delete(ctx, namespace, "word:"+strings.TrimSpace(word)); err != nil {
		return err
	}
	p.mu.Lock()
	delete(p.words, strings.TrimSpace(word))
	p.mu.Unlock()
	return nil
}

// SetEnabled 持久化开关。
func (p *Plugin) SetEnabled(ctx context.Context, enabled bool) error {
	if err := p.store.Put(ctx, namespace, "enabled", []byte(fmt.Sprintf("%v", enabled))); err != nil {
		return err
	}
	p.mu.Lock()
	p.enabled = enabled
	p.mu.Unlock()
	return nil
}

// Words 返回禁用词（排序）。
func (p *Plugin) Words() []string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := make([]string, 0, len(p.words))
	for word := range p.words {
		out = append(out, word)
	}
	sort.Strings(out)
	return out
}

func (p *Plugin) load(ctx context.Context) error {
	if raw, err := p.store.Get(ctx, namespace, "enabled"); err == nil {
		// 损坏的开关值忽略并保留配置默认，避免静默停用过滤。
		switch strings.TrimSpace(string(raw)) {
		case "true":
			p.enabled = true
		case "false":
			p.enabled = false
		}
	}
	items, err := p.store.List(ctx, namespace, "word:", 0)
	if err != nil {
		return err
	}
	for _, item := range items {
		// 键名是禁用词本体；损坏或空白的残留键（如 "word:"）不能变成
		// 空串匹配，否则所有消息都会被误判命中。
		word := strings.TrimSpace(strings.TrimPrefix(item.Key, "word:"))
		if word == "" {
			continue
		}
		p.words[word] = true
	}
	return nil
}

func stringList(raw any) []string {
	switch v := raw.(type) {
	case []string:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if item = strings.TrimSpace(item); item != "" {
				out = append(out, item)
			}
		}
		return out
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok {
				if s = strings.TrimSpace(s); s != "" {
					out = append(out, s)
				}
			}
		}
		return out
	default:
		return nil
	}
}
