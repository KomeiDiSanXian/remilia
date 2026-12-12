// Package moderation 提供禁言/踢人/警告等管理命令。
package moderation

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/command"
	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

// Plugin 是管理命令插件。
type Plugin struct {
	engine      *engine.Engine
	defaultMute time.Duration
	maxMute     time.Duration
}

// New 返回插件工厂描述符。
func New() *plugin.Descriptor {
	return &plugin.Descriptor{
		Manifest: plugin.Manifest{
			APIVersion:  "v2",
			Name:        "moderation",
			Version:     "2.0.0",
			Description: "禁言/踢人/警告（/mute、/kick、/warn）",
			Scope:       plugin.ScopeAccount,
			Source:      plugin.SourceBuiltin,
			Isolation:   plugin.IsolationInProc,
		},
		Setup: setup,
	}
}

func setup(pctx *plugin.Context) (any, error) {
	if pctx.Engine == nil {
		return nil, fmt.Errorf("moderation: engine is required")
	}
	p := &Plugin{engine: pctx.Engine, defaultMute: 10 * time.Minute, maxMute: time.Hour}
	if raw, ok := pctx.Config["default_mute"].(string); ok {
		if d, err := time.ParseDuration(raw); err == nil && d > 0 {
			p.defaultMute = d
		}
	}
	if raw, ok := pctx.Config["max_mute"].(string); ok {
		if d, err := time.ParseDuration(raw); err == nil && d > 0 {
			p.maxMute = d
		}
	}
	p.register()
	return p, nil
}

func (p *Plugin) register() {
	mute := command.Definition{
		Name:        "mute",
		Aliases:     []string{"ban"},
		Usage:       "/mute <user|@mention> [duration]",
		Summary:     "禁言成员",
		Category:    "管理",
		Permissions: []string{"admin"},
	}
	kick := command.Definition{
		Name:        "kick",
		Usage:       "/kick <user|@mention> [reason]",
		Summary:     "移出群聊",
		Category:    "管理",
		Permissions: []string{"admin"},
	}
	warn := command.Definition{
		Name:        "warn",
		Usage:       "/warn <user|@mention> [reason]",
		Summary:     "警告成员",
		Category:    "管理",
		Permissions: []string{"admin"},
	}
	for _, kind := range []event.Kind{event.KindGroupMessage} {
		m := p.engine.OnDefinition(kind, mute).ID("moderation/mute/" + string(kind))
		m.OnDenied(deny).Handle(p.handleMute)
		k := p.engine.OnDefinition(kind, kick).ID("moderation/kick/" + string(kind))
		k.OnDenied(deny).Handle(p.handleKick)
		w := p.engine.OnDefinition(kind, warn).ID("moderation/warn/" + string(kind))
		w.OnDenied(deny).Handle(p.handleWarn)
	}
}

func deny(c *engine.Context) error {
	return c.Reply(event.Segment{Type: event.SegmentText, Text: "权限不足：需要 admin 权限。"})
}

func (p *Plugin) handleMute(c *engine.Context) error {
	target, rest := targetOf(c)
	if target == "" {
		return c.Reply(event.Segment{Type: event.SegmentText, Text: "请指定成员（@ 或 ID）。"})
	}
	d := p.defaultMute
	if len(rest) > 0 {
		if parsed, err := time.ParseDuration(rest[0]); err == nil && parsed > 0 {
			d = parsed
		}
	}
	if p.maxMute > 0 && d > p.maxMute {
		d = p.maxMute
	}
	if err := c.EmitToTarget(c.Event().Chat, target, effect.ActionMute, effect.Message{Duration: d}); err != nil {
		return err
	}
	return c.Reply(event.Segment{Type: event.SegmentText, Text: fmt.Sprintf("已禁言 %s %s。", target, d)})
}

func (p *Plugin) handleKick(c *engine.Context) error {
	target, _ := targetOf(c)
	if target == "" {
		return c.Reply(event.Segment{Type: event.SegmentText, Text: "请指定成员（@ 或 ID）。"})
	}
	if err := c.EmitToTarget(c.Event().Chat, target, effect.ActionKick, effect.Message{}); err != nil {
		return err
	}
	return c.Reply(event.Segment{Type: event.SegmentText, Text: "已移出 " + target + "。"})
}

func (p *Plugin) handleWarn(c *engine.Context) error {
	target, rest := targetOf(c)
	if target == "" {
		return c.Reply(event.Segment{Type: event.SegmentText, Text: "请指定成员（@ 或 ID）。"})
	}
	reason := strings.TrimSpace(strings.Join(rest, " "))
	text := "已警告 " + target + "。"
	if reason != "" {
		text += "原因：" + reason
	}
	return c.Reply(event.Segment{Type: event.SegmentText, Text: text})
}

// targetOf 从 mention 段或首个参数提取目标用户；返回目标与剩余参数。
func targetOf(c *engine.Context) (string, []string) {
	args := c.Args()
	if m := c.Event().Caps.Mentions; len(m) > 0 && m[0].ID != "" {
		return m[0].ID, args
	}
	if len(args) == 0 {
		return "", nil
	}
	target := strings.TrimSpace(args[0])
	target = strings.TrimPrefix(target, "<@!")
	target = strings.TrimPrefix(target, "<@")
	target = strings.TrimPrefix(target, "@")
	target = strings.TrimSuffix(target, ">")
	if _, err := strconv.ParseUint(target, 10, 64); err != nil && target == "" {
		return "", args
	}
	return target, args[1:]
}
