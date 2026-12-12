// Package customcommands 提供可配置/可持久化的自定义命令。
package customcommands

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/KomeiDiSanXian/remilia/v2/command"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

const (
	namespace = "customcommands"
	// pluginName 同时用作 manifest 名与 matcher 生命周期分组（#280）。
	// 运行期 /cmd add 注册的 matcher 必须挂在同一分组下，/plugin off 与
	// reload 才能通过 Engine.RemoveGroup 移除它们。
	pluginName = "customcommands"
)

// Plugin 保存 命令名 -> 回复文本。
type Plugin struct {
	mu     sync.RWMutex
	store  state.Store
	engine *engine.Engine
	cmds   map[string]string
	loaded map[string]bool
	group  string
}

// New 返回插件工厂描述符。
func New() *plugin.Descriptor {
	return &plugin.Descriptor{
		Manifest: plugin.Manifest{
			APIVersion:  "v2",
			Name:        pluginName,
			Version:     "2.0.0",
			Description: "自定义命令（配置 + /cmd 管理 + 持久化）",
			Scope:       plugin.ScopeAccount,
			Source:      plugin.SourceBuiltin,
			Isolation:   plugin.IsolationInProc,
		},
		Setup: setup,
	}
}

func setup(pctx *plugin.Context) (any, error) {
	if pctx.Engine == nil {
		return nil, fmt.Errorf("customcommands: engine is required")
	}
	st := pctx.State
	if st == nil {
		st = state.NewMemory()
	}
	p := &Plugin{
		store:  st,
		engine: pctx.Engine,
		cmds:   make(map[string]string),
		loaded: make(map[string]bool),
		group:  pluginName,
	}
	for name, reply := range stringMap(pctx.Config["commands"]) {
		p.cmds[name] = reply
	}
	if err := p.load(pctx.Ctx); err != nil {
		return nil, err
	}
	for name := range p.cmds {
		p.register(name)
	}
	p.registerManage()
	return p, nil
}

// register 为运行期命令注册 matcher。
//
// #280：`loaded` 与 `cmds` 共用 p.mu，避免并发 /cmd add 触发 concurrent
// map read/write；matcher 显式挂到插件分组，停用/重载时随 RemoveGroup 移除。
func (p *Plugin) register(name string) {
	if name == "" {
		return
	}
	p.mu.Lock()
	if p.loaded[name] {
		p.mu.Unlock()
		return
	}
	p.loaded[name] = true
	p.mu.Unlock()
	p.engine.OnDefinition(event.KindGroupMessage, command.Definition{
		Name:     name,
		Summary:  "自定义命令",
		Category: "自定义",
	}).ID("customcommands/" + name).
		Group(p.group).
		Handle(func(c *engine.Context) error {
			p.mu.RLock()
			reply, ok := p.cmds[name]
			p.mu.RUnlock()
			if !ok {
				return nil
			}
			return c.Reply(event.Segment{Type: event.SegmentText, Text: reply})
		})
}

func (p *Plugin) registerManage() {
	def := command.Definition{
		Name:     "cmd",
		Aliases:  []string{"custom"},
		Usage:    "/cmd <add|del|list> [name] [reply]",
		Summary:  "管理自定义命令",
		Category: "管理",
		// #259：自定义命令保存为账号级 cmd:<name>，chat-admin 注入会影响
		// 所有会话；在 per-chat state 落地前保持账号级 admin。
		Permissions: []string{"admin"},
		Subcommands: []command.Subcommand{
			{Name: "add", Usage: "/cmd add <name> <reply>", Summary: "添加/覆盖命令"},
			{Name: "del", Usage: "/cmd del <name>", Summary: "删除命令"},
			{Name: "list", Usage: "/cmd list", Summary: "列出命令"},
		},
	}
	handler := func(c *engine.Context) error {
		args := c.Args()
		if len(args) == 0 {
			return c.Reply(event.Segment{Type: event.SegmentText, Text: "用法：" + def.Usage})
		}
		switch args[0] {
		case "add":
			if len(args) < 3 {
				return c.Reply(event.Segment{Type: event.SegmentText, Text: "用法：/cmd add <name> <reply>"})
			}
			name := args[1]
			reply := strings.Join(args[2:], " ")
			if err := p.Set(c.Context(), name, reply); err != nil {
				return err
			}
			return c.Reply(event.Segment{Type: event.SegmentText, Text: fmt.Sprintf("已添加命令 /%s。", name)})
		case "del":
			if len(args) < 2 {
				return c.Reply(event.Segment{Type: event.SegmentText, Text: "用法：/cmd del <name>"})
			}
			if err := p.Delete(c.Context(), args[1]); err != nil {
				return err
			}
			return c.Reply(event.Segment{Type: event.SegmentText, Text: "已删除命令 /" + args[1] + "。"})
		case "list":
			names := p.Names()
			if len(names) == 0 {
				return c.Reply(event.Segment{Type: event.SegmentText, Text: "暂无自定义命令。"})
			}
			return c.Reply(event.Segment{Type: event.SegmentText, Text: "自定义命令：" + strings.Join(names, ", ")})
		default:
			return c.Reply(event.Segment{Type: event.SegmentText, Text: "未知子命令：" + args[0]})
		}
	}
	for _, kind := range []event.Kind{event.KindGroupMessage, event.KindPrivateMessage} {
		p.engine.OnDefinition(kind, def).
			ID("customcommands/manage/" + string(kind)).
			OnDenied(func(c *engine.Context) error {
				return c.Reply(event.Segment{Type: event.SegmentText, Text: "权限不足：需要 admin 权限。"})
			}).
			Handle(handler)
	}
}

// Set 新增/覆盖命令并持久化。
func (p *Plugin) Set(ctx context.Context, name, reply string) error {
	name = strings.TrimPrefix(strings.TrimSpace(name), "/")
	if name == "" || strings.ContainsAny(name, " \t\r\n") {
		return fmt.Errorf("customcommands: invalid name %q", name)
	}
	if reply == "" {
		return fmt.Errorf("customcommands: reply is required")
	}
	raw, err := jsonx.Marshal(reply)
	if err != nil {
		return err
	}
	if err := p.store.Put(ctx, namespace, "cmd:"+name, raw); err != nil {
		return err
	}
	p.mu.Lock()
	p.cmds[name] = reply
	p.mu.Unlock()
	p.register(name)
	return nil
}

// Delete 删除命令。
func (p *Plugin) Delete(ctx context.Context, name string) error {
	name = strings.TrimPrefix(strings.TrimSpace(name), "/")
	if err := p.store.Delete(ctx, namespace, "cmd:"+name); err != nil {
		return err
	}
	p.mu.Lock()
	delete(p.cmds, name)
	p.mu.Unlock()
	return nil
}

// Get 读取命令回复。
func (p *Plugin) Get(name string) (string, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	reply, ok := p.cmds[name]
	return reply, ok
}

// Names 返回命令名（排序）。
func (p *Plugin) Names() []string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := make([]string, 0, len(p.cmds))
	for name := range p.cmds {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

func (p *Plugin) load(ctx context.Context) error {
	items, err := p.store.List(ctx, namespace, "cmd:", 0)
	if err != nil {
		return err
	}
	for _, item := range items {
		var reply string
		if err := jsonx.Unmarshal(item.Value, &reply); err != nil {
			continue
		}
		p.cmds[strings.TrimPrefix(item.Key, "cmd:")] = reply
	}
	return nil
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
