// Package broadcast 记录活跃会话并支持管理员群发。
package broadcast

import (
	"context"
	"fmt"
	"sort"
	"strconv"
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

const namespace = "broadcast"

// Plugin 记录会话并执行群发。
type Plugin struct {
	mu         sync.RWMutex
	store      state.Store
	engine     *engine.Engine
	chats      map[string]event.Chat
	pending    map[string]chan struct{}
	groupsOnly bool
	maxChats   int
}

type chatRecord struct {
	ID      string `json:"id"`
	Name    string `json:"name,omitempty"`
	IsGroup bool   `json:"is_group,omitempty"`
}

// Config 是 plugins.broadcast 的类型化配置，同时作为 ConfigSchema 的唯一来源。
type Config struct {
	GroupsOnly bool `yaml:"groups_only" plugin:"default=false;description=仅记录群聊会话"`
	MaxChats   int  `yaml:"max_chats" plugin:"default=200;description=记录会话数量上限"`
}

// New 返回插件工厂描述符。
func New() *plugin.Descriptor {
	return &plugin.Descriptor{
		Manifest: plugin.Manifest{
			APIVersion:      "v2",
			Name:            "broadcast",
			Version:         "2.0.0",
			Description:     "记录活跃会话并支持 /broadcast 群发",
			Scope:           plugin.ScopeAccount,
			Source:          plugin.SourceBuiltin,
			Isolation:       plugin.IsolationInProc,
			StateNamespaces: []string{"broadcast"},
		},
		ConfigSchema: plugin.MustSchemaFor[Config](),
		Setup:        setup,
	}
}

func setup(pctx *plugin.Context) (any, error) {
	if pctx.Engine == nil {
		return nil, fmt.Errorf("broadcast: engine is required")
	}
	cfg, err := plugin.DecodeConfig[Config](pctx.Config)
	if err != nil {
		return nil, fmt.Errorf("broadcast: %w", err)
	}
	st := pctx.State
	if st == nil {
		st = state.NewMemory()
	}
	maxChats := 200
	if cfg.MaxChats > 0 {
		maxChats = cfg.MaxChats
	}
	p := &Plugin{
		store: st, engine: pctx.Engine,
		chats: make(map[string]event.Chat), pending: make(map[string]chan struct{}),
		groupsOnly: cfg.GroupsOnly,
		maxChats:   maxChats,
	}
	if err := p.load(pctx.Ctx); err != nil {
		return nil, err
	}
	for _, kind := range []event.Kind{event.KindGroupMessage, event.KindPrivateMessage, event.KindGuildMessage} {
		pctx.Engine.On(kind).
			ID("broadcast/track/" + string(kind)).
			Priority(1000).
			Handle(p.track)
	}
	if err := p.registerCommand(pctx); err != nil {
		return nil, err
	}
	return p, nil
}

func (p *Plugin) track(c *engine.Context) error {
	chat := c.Event().Chat
	if chat.ID == "" {
		return nil
	}
	raw, err := jsonx.Marshal(chatRecord{ID: chat.ID, Name: chat.Name, IsGroup: chat.IsGroup})
	if err != nil {
		return nil
	}
	ctx := c.Context()
	for {
		// 只在持久化成功后把会话发布到内存映射，Put 失败不占用 maxChats 名额，
		// 下一个事件会重新尝试持久化（#579）。
		p.mu.Lock()
		if _, exists := p.chats[chat.ID]; exists {
			p.mu.Unlock()
			return nil
		}
		if len(p.chats)+len(p.pending) >= p.maxChats {
			p.mu.Unlock()
			return nil
		}
		if wait, inFlight := p.pending[chat.ID]; inFlight {
			p.mu.Unlock()
			select {
			case <-wait:
				continue
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		done := make(chan struct{})
		p.pending[chat.ID] = done
		p.mu.Unlock()

		putErr := p.store.Put(ctx, namespace, "chat:"+chat.ID, raw)

		p.mu.Lock()
		if putErr == nil {
			p.chats[chat.ID] = chat
		}
		delete(p.pending, chat.ID)
		close(done)
		p.mu.Unlock()
		return putErr
	}
}

func (p *Plugin) registerCommand(pctx *plugin.Context) error {
	def := command.Definition{
		Name:        "broadcast",
		Aliases:     []string{"bc"},
		Usage:       "/broadcast <text>",
		Summary:     "向已知会话群发消息",
		Category:    "管理",
		Permissions: []string{"admin"},
	}
	handler := func(c *engine.Context) error {
		text := strings.TrimSpace(strings.Join(c.Args(), " "))
		if text == "" {
			return c.Reply(event.Segment{Type: event.SegmentText, Text: "用法：" + def.Usage})
		}
		p.mu.RLock()
		chats := make([]event.Chat, 0, len(p.chats))
		for _, chat := range p.chats {
			if p.groupsOnly && !chat.IsGroup {
				continue
			}
			if chat.ID == c.Event().Chat.ID {
				continue
			}
			chats = append(chats, chat)
		}
		p.mu.RUnlock()
		sort.Slice(chats, func(i, j int) bool { return chats[i].ID < chats[j].ID })
		sent := 0
		var errs []error
		for _, chat := range chats {
			if err := c.EmitTo(chat, effect.ActionSend, effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: text}}}); err != nil {
				errs = append(errs, err)
				continue
			}
			sent++
		}
		if len(errs) > 0 {
			return fmt.Errorf("broadcast: %d/%d failed: %w", len(errs), len(chats), errs[0])
		}
		return c.Reply(event.Segment{Type: event.SegmentText, Text: "已发送到 " + strconv.Itoa(sent) + " 个会话。"})
	}
	return plugin.RegisterCommandWith(pctx, def, handler, plugin.CommandOptions{
		OnDenied: func(c *engine.Context) error {
			return c.Reply(event.Segment{Type: event.SegmentText, Text: "权限不足：需要 admin 权限。"})
		},
	}, event.KindGroupMessage, event.KindPrivateMessage)
}

// Chats 返回已记录会话（排序）。
func (p *Plugin) Chats() []event.Chat {
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := make([]event.Chat, 0, len(p.chats))
	for _, chat := range p.chats {
		out = append(out, chat)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func (p *Plugin) load(ctx context.Context) error {
	items, err := p.store.List(ctx, namespace, "chat:", 0)
	if err != nil {
		return err
	}
	for _, item := range items {
		var rec chatRecord
		if err := jsonx.Unmarshal(item.Value, &rec); err != nil {
			continue
		}
		p.chats[rec.ID] = event.Chat{ID: rec.ID, Name: rec.Name, IsGroup: rec.IsGroup}
	}
	return nil
}
