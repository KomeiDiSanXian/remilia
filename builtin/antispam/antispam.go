// Package antispam 对短时间内高频发言做撤回/提示。
package antispam

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/command"
	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

const (
	namespace = "antispam"
	// blockedKey 标记本次事件已被判定为刷屏；只有该标记存在时 gate matcher
	// 才 Block，避免普通消息吞掉后续 handler（修复 #314）。
	blockedKey = "antispam.blocked"
)

// Plugin 维护窗口计数。
type Plugin struct {
	mu      sync.Mutex
	store   state.Store
	engine  *engine.Engine
	window  time.Duration
	limit   int
	enabled bool
	reply   string
	counts  map[string][]time.Time
	warned  map[string]time.Time
}

// Config 是 plugins.antispam 的类型化配置，同时作为 ConfigSchema 的唯一来源。
type Config struct {
	Window  time.Duration `yaml:"window" plugin:"default=5s;description=高频检测时间窗口"`
	Limit   int           `yaml:"limit" plugin:"default=5;description=窗口内允许的消息条数上限"`
	Enabled bool          `yaml:"enabled" plugin:"default=true;description=是否启用高频检测"`
	Reply   string        `yaml:"reply" plugin:"default=发言太快，请稍后再试。;description=触发限流时的提示文本"`
}

// New 返回插件工厂描述符。
func New() *plugin.Descriptor {
	return &plugin.Descriptor{
		Manifest: plugin.Manifest{
			APIVersion:      "v2",
			Name:            "antispam",
			Version:         "2.0.0",
			Description:     "高频发言检测（撤回 + 提示 + /antispam 开关）",
			Scope:           plugin.ScopeAccount,
			Source:          plugin.SourceBuiltin,
			Isolation:       plugin.IsolationInProc,
			StateNamespaces: []string{"antispam"},
		},
		ConfigSchema: plugin.MustSchemaFor[Config](),
		Setup:        setup,
	}
}

func setup(pctx *plugin.Context) (any, error) {
	if pctx.Engine == nil {
		return nil, fmt.Errorf("antispam: engine is required")
	}
	cfg, err := plugin.DecodeConfig[Config](pctx.Config)
	if err != nil {
		return nil, fmt.Errorf("antispam: %w", err)
	}
	st := pctx.State
	if st == nil {
		st = state.NewMemory()
	}
	window := 5 * time.Second
	if cfg.Window > 0 {
		window = cfg.Window
	}
	limit := 5
	if cfg.Limit > 0 {
		limit = cfg.Limit
	}
	reply := "发言太快，请稍后再试。"
	if cfg.Reply != "" {
		reply = cfg.Reply
	}
	p := &Plugin{
		store: st, engine: pctx.Engine,
		window: window, limit: limit, enabled: cfg.Enabled,
		reply:  reply,
		counts: make(map[string][]time.Time),
		warned: make(map[string]time.Time),
	}
	if err := p.load(pctx.Ctx); err != nil {
		return nil, err
	}
	for _, kind := range []event.Kind{event.KindGroupMessage, event.KindPrivateMessage} {
		// #314：检测与拦截拆成两个 matcher。检测对所有消息运行但不 Block；
		// 只有真正命中刷屏时设置 blockedKey，第二个 gate matcher 才 Block。
		pctx.Engine.On(kind).
			ID("antispam/" + string(kind)).
			Priority(40).
			Handle(p.check)
		pctx.Engine.On(kind, spamBlocked).
			ID("antispam/gate/" + string(kind)).
			Priority(41).
			Block().
			Handle(func(*engine.Context) error { return nil })
	}
	if err := p.registerCommand(pctx); err != nil {
		return nil, err
	}
	return p, nil
}

// spamBlocked 只在本次事件已被 check 判定为刷屏时返回 true（#314）。
func spamBlocked(c *engine.Context) bool {
	v, ok := c.Get(blockedKey)
	if !ok {
		return false
	}
	blocked, _ := v.(bool)
	return blocked
}

func (p *Plugin) check(c *engine.Context) error {
	if c.Event().Sender.IsSelf {
		return nil
	}
	p.mu.Lock()
	enabled := p.enabled
	if !enabled {
		p.mu.Unlock()
		return nil
	}
	key := c.Event().Chat.ID + "/" + c.Event().Sender.ID
	now := time.Now()
	windowStart := now.Add(-p.window)
	times := p.counts[key]
	kept := times[:0]
	for _, t := range times {
		if t.After(windowStart) {
			kept = append(kept, t)
		}
	}
	kept = append(kept, now)
	p.counts[key] = kept
	over := len(kept) > p.limit
	warn := false
	if over {
		if last, ok := p.warned[key]; !ok || now.Sub(last) > p.window {
			p.warned[key] = now
			warn = true
		}
	}
	p.mu.Unlock()
	if !over {
		return nil
	}
	// #314：只有实际命中刷屏时才让 gate matcher Block 后续 handler。
	c.Set(blockedKey, true)
	var errs []error
	if id := c.Event().NativeID; id != "" {
		if err := c.Emit(effect.ActionDelete, effect.Message{MessageID: id}); err != nil {
			errs = append(errs, err)
		}
	}
	if warn {
		if err := c.Reply(event.Segment{Type: event.SegmentText, Text: p.reply}); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (p *Plugin) registerCommand(pctx *plugin.Context) error {
	def := command.Definition{
		Name:     "antispam",
		Usage:    "/antispam <on|off|status>",
		Summary:  "管理高频发言检测",
		Category: "管理",
		// #259：反刷屏开关是账号级 state（enabled），chat-admin 写入会关闭
		// 所有会话的检测；在 per-chat state 落地前保持账号级 admin。
		Permissions: []string{"admin"},
	}
	handler := func(c *engine.Context) error {
		args := c.Args()
		if len(args) == 0 {
			return c.Reply(event.Segment{Type: event.SegmentText, Text: "用法：" + def.Usage})
		}
		switch args[0] {
		case "on", "off":
			enabled := args[0] == "on"
			if err := p.SetEnabled(c.Context(), enabled); err != nil {
				return err
			}
			return c.Reply(event.Segment{Type: event.SegmentText, Text: "高频检测已" + map[bool]string{true: "开启", false: "关闭"}[enabled] + "。"})
		case "status":
			p.mu.Lock()
			enabled, limit := p.enabled, p.limit
			p.mu.Unlock()
			return c.Reply(event.Segment{Type: event.SegmentText, Text: fmt.Sprintf("高频检测：%v（%d 条/%s）", enabled, limit, p.window)})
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

// SetEnabled 持久化开关。
func (p *Plugin) SetEnabled(ctx context.Context, enabled bool) error {
	if err := p.store.Put(ctx, namespace, "enabled", []byte(strconv.FormatBool(enabled))); err != nil {
		return err
	}
	p.mu.Lock()
	p.enabled = enabled
	p.mu.Unlock()
	return nil
}

func (p *Plugin) load(ctx context.Context) error {
	if raw, err := p.store.Get(ctx, namespace, "enabled"); err == nil {
		p.enabled = strings.TrimSpace(string(raw)) == "true"
	}
	return nil
}
