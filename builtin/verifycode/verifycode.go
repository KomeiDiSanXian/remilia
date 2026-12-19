// Package verifycode 实现入群验证码：新成员需在窗口内发送正确验证码。
//
// 本包只负责“入群准入”：新成员入群时生成一次性数字验证码，超时或失败
// 次数过多时按配置禁言/踢出。
//
// 注意与 builtin/permission 的 /perm code 区分：
//   - 本包的验证码只验证“是不是新人本人”，不授予任何角色或权限，状态键为
//     pending:<chat>:<user>；
//   - /perm code 发放的是“角色邀请码”，任何用户可兑换并因此获得角色，
//     状态键为 permission 命名空间的 code:<CODE>；
//   - 两者互不复用状态，也不互相触发。
package verifycode

import (
	"context"
	"crypto/rand"
	"fmt"
	"math/big"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/command"
	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

const namespace = "verifycode"

// Plugin 管理入群验证。
type Plugin struct {
	mu          sync.RWMutex
	store       state.Store
	engine      *engine.Engine
	enabled     bool
	timeout     time.Duration
	maxAttempts int
	action      string
	mute        time.Duration
	// now 返回当前时间；默认 time.Now，测试可注入可控时钟。
	now func() time.Time
}

type challenge struct {
	ChatID   string    `json:"chat_id"`
	UserID   string    `json:"user_id"`
	Code     string    `json:"code"`
	Attempts int       `json:"attempts"`
	Expires  time.Time `json:"expires"`
}

// New 返回插件工厂描述符。
func New() *plugin.Descriptor {
	return &plugin.Descriptor{
		Manifest: plugin.Manifest{
			APIVersion:      "v2",
			Name:            "verifycode",
			Version:         "2.0.0",
			Description:     "入群验证码（超限禁言/踢出）",
			Scope:           plugin.ScopeAccount,
			Source:          plugin.SourceBuiltin,
			Isolation:       plugin.IsolationInProc,
			StateNamespaces: []string{"verifycode"},
		},
		Setup: setup,
	}
}

func setup(pctx *plugin.Context) (any, error) {
	if pctx.Engine == nil {
		return nil, fmt.Errorf("verifycode: engine is required")
	}
	st := pctx.State
	if st == nil {
		st = state.NewMemory()
	}
	p := &Plugin{
		store: st, engine: pctx.Engine, enabled: true,
		timeout: 2 * time.Minute, maxAttempts: 3, action: "mute", mute: 10 * time.Minute,
		now: pctx.Now,
	}
	if raw, ok := pctx.Config["enabled"].(bool); ok {
		p.enabled = raw
	}
	if raw, ok := pctx.Config["timeout"].(string); ok {
		if d, err := time.ParseDuration(raw); err == nil && d > 0 {
			p.timeout = d
		}
	}
	if raw, ok := pctx.Config["max_attempts"].(int); ok && raw > 0 {
		p.maxAttempts = raw
	}
	if raw, ok := pctx.Config["action"].(string); ok && raw != "" {
		p.action = raw
	}
	if raw, ok := pctx.Config["mute_duration"].(string); ok {
		if d, err := time.ParseDuration(raw); err == nil && d > 0 {
			p.mute = d
		}
	}
	if err := p.load(pctx.Ctx); err != nil {
		return nil, err
	}
	pctx.Engine.On(event.KindMemberJoin).
		ID("verifycode/join").
		Handle(p.onJoin)
	pctx.Engine.On(event.KindGroupMessage, p.pending).
		ID("verifycode/answer").
		Priority(-700).
		Block().
		Handle(p.answer)
	p.registerCommand()
	return p, nil
}

func (p *Plugin) onJoin(c *engine.Context) error {
	p.mu.RLock()
	enabled := p.enabled
	p.mu.RUnlock()
	if !enabled {
		return nil
	}
	chat := c.Event().Chat.ID
	user := c.Event().Sender.ID
	if chat == "" || user == "" {
		return nil
	}
	code, err := randomCode(4)
	if err != nil {
		return err
	}
	ch := challenge{ChatID: chat, UserID: user, Code: code, Expires: p.now().Add(p.timeout)}
	raw, err := jsonx.Marshal(ch)
	if err != nil {
		return err
	}
	if err := p.store.Put(c.Context(), namespace, key(chat, user), raw, state.WithTTL(p.timeout)); err != nil {
		return err
	}
	return c.Reply(
		event.Segment{Type: event.SegmentMention, UserID: user},
		event.Segment{Type: event.SegmentText, Text: fmt.Sprintf(" 请在 %s 内发送验证码：%s", p.timeout, code)},
	)
}

func (p *Plugin) pending(c *engine.Context) bool {
	if c.Event().Sender.ID == "" || c.Event().Chat.ID == "" {
		return false
	}
	_, err := p.store.Get(c.Context(), namespace, key(c.Event().Chat.ID, c.Event().Sender.ID))
	return err == nil
}

func (p *Plugin) answer(c *engine.Context) error {
	ch, err := p.loadChallenge(c.Context(), c.Event().Chat.ID, c.Event().Sender.ID)
	if err != nil {
		return nil
	}
	if strings.TrimSpace(event.Content(c.Event())) == ch.Code {
		_ = p.store.Delete(c.Context(), namespace, key(ch.ChatID, ch.UserID))
		return c.Reply(event.Segment{Type: event.SegmentText, Text: "验证通过。"})
	}
	ch.Attempts++
	if ch.Attempts >= p.maxAttempts {
		_ = p.store.Delete(c.Context(), namespace, key(ch.ChatID, ch.UserID))
		if err := p.punish(c, ch); err != nil {
			return err
		}
		return c.Reply(event.Segment{Type: event.SegmentText, Text: "验证失败次数过多，已处理。"})
	}
	raw, _ := jsonx.Marshal(ch)
	_ = p.store.Put(c.Context(), namespace, key(ch.ChatID, ch.UserID), raw, state.WithTTL(ch.Expires.Sub(p.now())))
	return c.Reply(event.Segment{Type: event.SegmentText, Text: fmt.Sprintf("验证码错误，还可尝试 %d 次。", p.maxAttempts-ch.Attempts)})
}

func (p *Plugin) punish(c *engine.Context, ch challenge) error {
	p.mu.RLock()
	action, d := p.action, p.mute
	p.mu.RUnlock()
	switch action {
	case "kick":
		return c.EmitToTarget(c.Event().Chat, ch.UserID, effect.ActionKick, effect.Message{})
	case "mute":
		return c.EmitToTarget(c.Event().Chat, ch.UserID, effect.ActionMute, effect.Message{Duration: d})
	default:
		return nil
	}
}

func (p *Plugin) loadChallenge(ctx context.Context, chat, user string) (challenge, error) {
	raw, err := p.store.Get(ctx, namespace, key(chat, user))
	if err != nil {
		return challenge{}, err
	}
	var ch challenge
	if err := jsonx.Unmarshal(raw, &ch); err != nil {
		return challenge{}, err
	}
	if p.now().After(ch.Expires) {
		_ = p.store.Delete(ctx, namespace, key(chat, user))
		return challenge{}, state.ErrNotFound
	}
	return ch, nil
}

func (p *Plugin) registerCommand() {
	def := command.Definition{
		Name:     "verify",
		Usage:    "/verify <on|off|status>",
		Summary:  "管理入群验证",
		Category: "管理",
		// #259：验证开关持久化在账号级 key "enabled"，chat-admin 写入会关闭
		// 所有群的入群验证；在 per-chat state 落地前保持账号级 admin。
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
			raw := []byte(strconv.FormatBool(enabled))
			if err := p.store.Put(c.Context(), namespace, "enabled", raw); err != nil {
				return err
			}
			p.mu.Lock()
			p.enabled = enabled
			p.mu.Unlock()
			return c.Reply(event.Segment{Type: event.SegmentText, Text: "入群验证已" + map[bool]string{true: "开启", false: "关闭"}[enabled] + "。"})
		case "status":
			p.mu.RLock()
			enabled, action := p.enabled, p.action
			p.mu.RUnlock()
			return c.Reply(event.Segment{Type: event.SegmentText, Text: fmt.Sprintf("入群验证：%v（失败动作：%s）", enabled, action)})
		default:
			return c.Reply(event.Segment{Type: event.SegmentText, Text: "未知子命令：" + args[0]})
		}
	}
	for _, kind := range []event.Kind{event.KindGroupMessage, event.KindPrivateMessage} {
		p.engine.OnDefinition(kind, def).
			ID("verifycode/cmd/" + string(kind)).
			OnDenied(func(c *engine.Context) error {
				return c.Reply(event.Segment{Type: event.SegmentText, Text: "权限不足：需要 admin 权限。"})
			}).
			Handle(handler)
	}
}

func (p *Plugin) load(ctx context.Context) error {
	if raw, err := p.store.Get(ctx, namespace, "enabled"); err == nil {
		p.enabled = strings.TrimSpace(string(raw)) == "true"
	}
	return nil
}

func key(chat, user string) string { return "pending:" + chat + ":" + user }

func randomCode(n int) (string, error) {
	var b strings.Builder
	for range n {
		v, err := rand.Int(rand.Reader, big.NewInt(10))
		if err != nil {
			return "", err
		}
		b.WriteString(v.String())
	}
	return b.String(), nil
}
