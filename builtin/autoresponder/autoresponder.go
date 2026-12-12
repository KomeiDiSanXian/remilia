// Package autoresponder 提供关键词自动回复。
package autoresponder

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

const namespace = "autoresponder"

// Plugin 保存 keyword -> reply。
type Plugin struct {
	mu     sync.RWMutex
	store  state.Store
	rules  map[string]string
	engine *engine.Engine
}

// New 返回插件工厂描述符。
func New() *plugin.Descriptor {
	return &plugin.Descriptor{
		Manifest: plugin.Manifest{
			APIVersion:  "v2",
			Name:        "autoresponder",
			Version:     "2.0.0",
			Description: "关键词自动回复（配置 + /auto 管理 + 持久化）",
			Scope:       plugin.ScopeAccount,
			Source:      plugin.SourceBuiltin,
			Isolation:   plugin.IsolationInProc,
		},
		Setup: setup,
	}
}

func setup(pctx *plugin.Context) (any, error) {
	if pctx.Engine == nil {
		return nil, fmt.Errorf("autoresponder: engine is required")
	}
	st := pctx.State
	if st == nil {
		st = state.NewMemory()
	}
	p := &Plugin{store: st, rules: make(map[string]string), engine: pctx.Engine}
	for keyword, reply := range stringMap(pctx.Config["rules"]) {
		p.rules[keyword] = reply
	}
	if err := p.load(pctx.Ctx); err != nil {
		return nil, err
	}
	for _, kind := range []event.Kind{event.KindGroupMessage, event.KindPrivateMessage} {
		pctx.Engine.On(kind, func(c *engine.Context) bool {
			text := strings.TrimSpace(event.Content(c.Event()))
			return text != "" && !strings.HasPrefix(text, "/")
		}).
			ID("autoresponder/" + string(kind)).
			Priority(100).
			Handle(func(c *engine.Context) error {
				text := strings.TrimSpace(event.Content(c.Event()))
				p.mu.RLock()
				keywords := p.sortedKeywordsLocked()
				rule := ""
				for _, keyword := range keywords {
					if strings.Contains(text, keyword) {
						rule = p.rules[keyword]
						break
					}
				}
				p.mu.RUnlock()
				if rule == "" {
					return nil
				}
				return c.Reply(event.Segment{Type: event.SegmentText, Text: rule})
			})
	}
	p.registerManage()
	return p, nil
}

func (p *Plugin) registerManage() {
	def := command.Definition{
		Name:     "auto",
		Usage:    "/auto <add|del|list> [keyword] [reply]",
		Summary:  "管理关键词自动回复",
		Category: "管理",
		// #259：自动回复保存为账号级 rule:<keyword>，chat-admin 写入会影响
		// 所有会话；在 per-chat state 落地前保持账号级 admin。
		Permissions: []string{"admin"},
		Subcommands: []command.Subcommand{
			{Name: "add", Usage: "/auto add <keyword> <reply>", Summary: "添加规则"},
			{Name: "del", Usage: "/auto del <keyword>", Summary: "删除规则"},
			{Name: "list", Usage: "/auto list", Summary: "列出规则"},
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
				return c.Reply(event.Segment{Type: event.SegmentText, Text: "用法：/auto add <keyword> <reply>"})
			}
			if err := p.Set(c.Context(), args[1], strings.Join(args[2:], " ")); err != nil {
				return err
			}
			return c.Reply(event.Segment{Type: event.SegmentText, Text: "已添加关键词：" + args[1]})
		case "del":
			if len(args) < 2 {
				return c.Reply(event.Segment{Type: event.SegmentText, Text: "用法：/auto del <keyword>"})
			}
			if err := p.Delete(c.Context(), args[1]); err != nil {
				return err
			}
			return c.Reply(event.Segment{Type: event.SegmentText, Text: "已删除关键词：" + args[1]})
		case "list":
			keywords := p.Keywords()
			if len(keywords) == 0 {
				return c.Reply(event.Segment{Type: event.SegmentText, Text: "暂无关键词规则。"})
			}
			return c.Reply(event.Segment{Type: event.SegmentText, Text: "关键词：" + strings.Join(keywords, ", ")})
		default:
			return c.Reply(event.Segment{Type: event.SegmentText, Text: "未知子命令：" + args[0]})
		}
	}
	for _, kind := range []event.Kind{event.KindGroupMessage, event.KindPrivateMessage} {
		p.engine.OnDefinition(kind, def).
			ID("autoresponder/manage/" + string(kind)).
			OnDenied(func(c *engine.Context) error {
				return c.Reply(event.Segment{Type: event.SegmentText, Text: "权限不足：需要 admin 权限。"})
			}).
			Handle(handler)
	}
}

// Set 添加规则并持久化。
func (p *Plugin) Set(ctx context.Context, keyword, reply string) error {
	keyword = strings.TrimSpace(keyword)
	if keyword == "" {
		return fmt.Errorf("autoresponder: keyword is required")
	}
	if reply == "" {
		return fmt.Errorf("autoresponder: reply is required")
	}
	raw, err := jsonx.Marshal(reply)
	if err != nil {
		return err
	}
	if err := p.store.Put(ctx, namespace, "rule:"+keyword, raw); err != nil {
		return err
	}
	p.mu.Lock()
	p.rules[keyword] = reply
	p.mu.Unlock()
	return nil
}

// Delete 删除规则。
func (p *Plugin) Delete(ctx context.Context, keyword string) error {
	keyword = strings.TrimSpace(keyword)
	if err := p.store.Delete(ctx, namespace, "rule:"+keyword); err != nil {
		return err
	}
	p.mu.Lock()
	delete(p.rules, keyword)
	p.mu.Unlock()
	return nil
}

// Keywords 返回关键词（按长度降序，长词优先）。
func (p *Plugin) Keywords() []string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.sortedKeywordsLocked()
}

func (p *Plugin) sortedKeywordsLocked() []string {
	out := make([]string, 0, len(p.rules))
	for keyword := range p.rules {
		out = append(out, keyword)
	}
	sort.Slice(out, func(i, j int) bool {
		if len(out[i]) == len(out[j]) {
			return out[i] < out[j]
		}
		return len(out[i]) > len(out[j])
	})
	return out
}

func (p *Plugin) load(ctx context.Context) error {
	items, err := p.store.List(ctx, namespace, "rule:", 0)
	if err != nil {
		return err
	}
	for _, item := range items {
		var reply string
		if err := jsonx.Unmarshal(item.Value, &reply); err != nil {
			continue
		}
		p.rules[strings.TrimPrefix(item.Key, "rule:")] = reply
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
