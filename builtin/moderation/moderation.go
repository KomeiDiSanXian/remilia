// Package moderation 提供禁言/踢人/警告等管理命令。
package moderation

import (
	"fmt"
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
	// #217：禁言/踢人/警告属于当前会话内的管理操作，只需 chat-admin；
	// 账号级 admin 同样满足 chat-admin，但群角色不会再获得账号级权限。
	mute := command.Definition{
		Name:        "mute",
		Aliases:     []string{"ban"},
		Usage:       "/mute <user|@mention> [duration]",
		Summary:     "禁言成员",
		Category:    "管理",
		Permissions: []string{"chat-admin"},
	}
	kick := command.Definition{
		Name:        "kick",
		Usage:       "/kick <user|@mention> [reason]",
		Summary:     "移出群聊",
		Category:    "管理",
		Permissions: []string{"chat-admin"},
	}
	warn := command.Definition{
		Name:        "warn",
		Usage:       "/warn <user|@mention> [reason]",
		Summary:     "警告成员",
		Category:    "管理",
		Permissions: []string{"chat-admin"},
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
	return c.Reply(event.Segment{Type: event.SegmentText, Text: "权限不足：需要群管理员（chat-admin）权限。"})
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
//
// #204：Caps.Mentions 可能包含机器人自身（如“@bot /mute @u2”），
// 取第一个非自身 mention；使用 mention 作为目标时还要剥离参数开头的
// mention token，否则 `/mute <@u2> 30m` 会把 30m 当成普通参数而退回默认时长。
//
// #268：部分适配器只产出 mention 段而没有填充 Caps.Mentions，此时回退到
// 消息段里的 @ 目标；否则 `/mute @user 15m` 会把 15m 当成目标。
func targetOf(c *engine.Context) (string, []string) {
	args := c.Args()
	mentions := mentionCandidates(c.Event())
	for _, m := range mentions {
		if m.ID == "" || m.IsSelf {
			continue
		}
		return m.ID, stripLeadingMentions(args, mentions)
	}
	if len(args) == 0 {
		return "", nil
	}
	target := normalizeTarget(args[0])
	if target == "" || isSelfMention(mentions, target) {
		return "", args
	}
	return target, args[1:]
}

// mentionCandidates 返回可用于目标解析的 mention 列表（#268）。
//
// Caps.Mentions 是权威来源；为空时回退到 mention 段，避免适配器未填充 caps
// 时丢失 @ 目标（Satori/QQ 等以段形式暴露 mention 的平台）。
func mentionCandidates(ev event.Event) []event.User {
	if len(ev.Caps.Mentions) > 0 {
		return ev.Caps.Mentions
	}
	var out []event.User
	for _, seg := range ev.Segments {
		if seg.Type != event.SegmentMention || seg.UserID == "" {
			continue
		}
		out = append(out, event.User{ID: seg.UserID})
	}
	return out
}

// normalizeTarget 去掉常见的 mention 包装，返回纯用户 ID/名称。
func normalizeTarget(token string) string {
	target := strings.TrimSpace(token)
	target = strings.TrimPrefix(target, "<@!")
	target = strings.TrimPrefix(target, "<@")
	target = strings.TrimPrefix(target, "@")
	target = strings.TrimSuffix(target, ">")
	return strings.TrimSpace(target)
}

// stripLeadingMentions 剥离参数开头连续的 mention token，保留时长/原因等参数。
func stripLeadingMentions(args []string, mentions []event.User) []string {
	ids := make(map[string]bool, len(mentions))
	for _, m := range mentions {
		if m.ID != "" {
			ids[m.ID] = true
		}
	}
	i := 0
	for i < len(args) && isMentionToken(args[i], ids) {
		i++
	}
	return args[i:]
}

// isMentionToken 判断 token 是否是 @ 语法或某个已解析 mention 的 ID。
func isMentionToken(token string, ids map[string]bool) bool {
	raw := strings.TrimSpace(token)
	if raw == "" {
		return false
	}
	if strings.HasPrefix(raw, "<@") || strings.HasPrefix(raw, "@") {
		return true
	}
	return ids[raw]
}

// isSelfMention 判断参数是否正好指向机器人自身，避免把 bot 当成处罚目标。
func isSelfMention(mentions []event.User, target string) bool {
	for _, m := range mentions {
		if m.IsSelf && m.ID != "" && m.ID == target {
			return true
		}
	}
	return false
}
