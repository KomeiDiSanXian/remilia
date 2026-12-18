package interaction

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/fsm"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

const (
	// pendingChoiceKey 是 FSM 会话数据里保存待选列表的键。
	pendingChoiceKey = "interaction.pending_choice"
	// defaultChoiceTTL 是 AwaitChoice 未指定 TTL 时的默认值。
	defaultChoiceTTL = 10 * time.Minute
)

// Choice 是 AwaitChoice 的一个选项。
type Choice struct {
	// Value 是点击/文本命中后写入会话状态的值。
	Value string `json:"value"`
	// Label 是按钮文字；文本兜底时用于展示，也接受用户直接输入。
	Label string `json:"label,omitempty"`
	// Style 是按钮样式（平台尽力映射）。
	Style effect.ButtonStyle `json:"style,omitempty"`
}

// AwaitChoiceOptions 控制 AwaitChoice 的行为。
type AwaitChoiceOptions struct {
	// Prompt 是选择提示正文；为空时使用默认提示。
	Prompt string
	// Options 是候选项；至少一个，Value 不能为空。
	Options []Choice
	// TTL 是每个 token 与会话待选状态的有效期；<=0 时使用 10 分钟。
	TTL time.Duration
	// Buttons 表示平台支持按钮（见 SupportsButtons）。为 false 时只发送
	// "1/2/3" 编号文本，由 ApplyTextChoice 解析后续输入。
	Buttons bool
}

// AwaitInteractionOptions 是 AwaitInteraction 的参数：单按钮确认。
type AwaitInteractionOptions struct {
	Prompt  string
	Value   string
	Label   string
	TTL     time.Duration
	Buttons bool
}

type pendingChoice struct {
	Options []Choice `json:"options"`
	Tokens  []string `json:"tokens,omitempty"`
}

// AwaitChoice 发送一条选择消息，并把点击结果写回 FSM 会话。
//
// 每个选项注册一个单次 token（绑定当前会话与用户），点击后把会话状态推进到
// 选项的 Value 并清除待选标记。会话必须已由 fsm.Manager 注册；不存在时按
// 当前事件 Begin 一个。返回的 token 已放进按钮，调用方一般不需要再使用。
//
// Buttons=false 时不发送按钮，只发送编号文本；后续文本消息用 ApplyTextChoice
// 解析并完成同样的状态推进。两条路径共用同一份待选数据，因此可以混用。
func (r *Router) AwaitChoice(c *engine.Context, mgr *fsm.Manager, machine string, opts AwaitChoiceOptions) ([]string, error) {
	if r == nil || c == nil {
		return nil, errors.New("interaction: context is required")
	}
	if mgr == nil {
		return nil, errors.New("interaction: fsm manager is required")
	}
	if machine == "" {
		return nil, errors.New("interaction: machine name is required")
	}
	if len(opts.Options) == 0 {
		return nil, errors.New("interaction: at least one choice is required")
	}
	for i, opt := range opts.Options {
		if strings.TrimSpace(opt.Value) == "" {
			return nil, fmt.Errorf("interaction: choice %d has empty value", i+1)
		}
	}
	ttl := opts.TTL
	if ttl <= 0 {
		ttl = defaultChoiceTTL
	}
	ctx := c.Context()
	sess, err := mgr.Get(ctx, c, machine)
	if err != nil {
		if !errors.Is(err, state.ErrNotFound) {
			return nil, fmt.Errorf("interaction: load session %q: %w", machine, err)
		}
		sess, err = mgr.Begin(ctx, c, machine)
		if err != nil {
			return nil, fmt.Errorf("interaction: begin session %q: %w", machine, err)
		}
	}
	prevRaw, hadPrev := sess.Get(pendingChoiceKey)
	ev := c.Event()
	tokens := make([]string, 0, len(opts.Options))
	labels := make([]string, 0, len(opts.Options))
	for _, opt := range opts.Options {
		label := choiceLabel(opt)
		labels = append(labels, label)
		value := opt.Value
		token, err := r.RegisterInteraction(ctx, ev, engine.InteractionSpec{
			Chat:      ev.Chat.ID,
			User:      ev.Sender.ID,
			Handler:   c.HandlerID(),
			Payload:   value,
			TTL:       ttl,
			SingleUse: true,
		}, func(ic *engine.Context, chosen string) error {
			current, err := mgr.Get(ic.Context(), ic, machine)
			if err != nil {
				return err
			}
			current.State = chosen
			delete(current.Data, pendingChoiceKey)
			if err := mgr.Save(ic.Context(), current); err != nil {
				return err
			}
			return ic.Reply(event.Segment{Type: event.SegmentText, Text: "已选择：" + label})
		})
		if err != nil {
			cleanupErr := r.rollbackTokens(ctx, tokens)
			return nil, errors.Join(err, cleanupErr)
		}
		tokens = append(tokens, token)
	}
	raw, err := jsonx.Marshal(pendingChoice{Options: opts.Options, Tokens: tokens})
	if err != nil {
		cleanupErr := r.rollbackTokens(ctx, tokens)
		return nil, errors.Join(fmt.Errorf("interaction: encode pending choice: %w", err), cleanupErr)
	}
	sess.Set(pendingChoiceKey, string(raw))
	if err := mgr.Save(ctx, sess); err != nil {
		if hadPrev {
			sess.Set(pendingChoiceKey, prevRaw)
		} else {
			delete(sess.Data, pendingChoiceKey)
		}
		cleanupErr := r.rollbackTokens(ctx, tokens)
		return nil, errors.Join(fmt.Errorf("interaction: save pending choice: %w", err), cleanupErr)
	}
	msg := effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: choicePrompt(opts.Prompt, labels)}}}
	if opts.Buttons {
		msg.Buttons = make([]effect.Button, 0, len(opts.Options))
		for i, opt := range opts.Options {
			msg.Buttons = append(msg.Buttons, effect.Button{
				ID:    tokens[i],
				Label: labels[i],
				Style: opt.Style,
			})
		}
	}
	if err := c.Emit(effect.ActionSend, msg); err != nil {
		cleanupErr := r.rollbackTokens(ctx, tokens)
		restoreCtx := context.WithoutCancel(ctx)
		if hadPrev {
			sess.Set(pendingChoiceKey, prevRaw)
		} else {
			delete(sess.Data, pendingChoiceKey)
		}
		rollbackErr := mgr.Save(restoreCtx, sess)
		if rollbackErr != nil {
			rollbackErr = fmt.Errorf("interaction: rollback pending choice: %w", rollbackErr)
		}
		return nil, errors.Join(err, cleanupErr, rollbackErr)
	}
	return tokens, nil
}

// AwaitInteraction 是 AwaitChoice 的单选项特例。
//
// 点击按钮或在文本兜底里输入 "1" 后，会话状态推进到 opts.Value。
func (r *Router) AwaitInteraction(c *engine.Context, mgr *fsm.Manager, machine string, opts AwaitInteractionOptions) (string, error) {
	if strings.TrimSpace(opts.Value) == "" {
		return "", errors.New("interaction: interaction value is required")
	}
	tokens, err := r.AwaitChoice(c, mgr, machine, AwaitChoiceOptions{
		Prompt:  opts.Prompt,
		Options: []Choice{{Value: opts.Value, Label: opts.Label}},
		TTL:     opts.TTL,
		Buttons: opts.Buttons,
	})
	if err != nil {
		return "", err
	}
	return tokens[0], nil
}

// ApplyTextChoice 把文本兜底输入应用到会话。
//
// 接受 "1".."N"、选项 Value 或选项 Label（忽略大小写）。命中时把会话状态
// 推进到选项 Value、清除待选标记并保存，返回命中的值；未命中返回
// (\"\", false, nil)，调用方可以继续按普通消息处理。
func ApplyTextChoice(ctx context.Context, mgr *fsm.Manager, sess *fsm.Session, text string) (string, bool, error) {
	if mgr == nil || sess == nil {
		return "", false, nil
	}
	raw, ok := sess.Get(pendingChoiceKey)
	if !ok {
		return "", false, nil
	}
	pending, ok := decodePendingChoice(raw)
	if !ok {
		return "", false, nil
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return "", false, nil
	}
	chosen, ok := matchChoice(pending.Options, text)
	if !ok {
		return "", false, nil
	}
	// 先保存副本，Save 成功后再更新调用方持有的会话视图，避免持久化失败时
	// 内存中的 sess 已被半提交修改。
	next := *sess
	next.Data = make(map[string]any, len(sess.Data))
	for key, value := range sess.Data {
		next.Data[key] = value
	}
	next.State = chosen.Value
	delete(next.Data, pendingChoiceKey)
	if err := mgr.Save(ctx, &next); err != nil {
		return "", false, err
	}
	sess.State = next.State
	sess.UpdatedAt = next.UpdatedAt
	sess.Data = next.Data
	return chosen.Value, true, nil
}

// PendingChoices 返回会话中待选的选项列表。
func PendingChoices(sess *fsm.Session) ([]Choice, bool) {
	if sess == nil {
		return nil, false
	}
	raw, ok := sess.Get(pendingChoiceKey)
	if !ok {
		return nil, false
	}
	pending, ok := decodePendingChoice(raw)
	if !ok {
		return nil, false
	}
	return append([]Choice(nil), pending.Options...), true
}

// decodePendingChoice 解析并校验会话中的待选数据；损坏、类型不符、空列表或
// 含空白 Value 的记录都按“没有待选项”处理，避免损坏会话把状态推进成空值。
func decodePendingChoice(raw any) (pendingChoice, bool) {
	encoded, ok := raw.(string)
	if !ok || encoded == "" {
		return pendingChoice{}, false
	}
	var pending pendingChoice
	if err := jsonx.Unmarshal([]byte(encoded), &pending); err != nil || len(pending.Options) == 0 {
		return pendingChoice{}, false
	}
	for _, option := range pending.Options {
		if strings.TrimSpace(option.Value) == "" {
			return pendingChoice{}, false
		}
	}
	return pending, true
}

// SupportsButtons 报告插件上下文里的平台适配器是否声明了按钮能力。
//
// 插件可用 pctx.Services 直接调用：
//
//	if !interaction.SupportsButtons(pctx.Services) {
//	    // 走文本兜底
//	}
//
// 未注入平台适配器或适配器未实现 transport.CapabilityReporter 时返回 false，
// 即默认走文本兜底（保守策略：宁可多一行编号文本，也不要发出无法点击的按钮）。
func SupportsButtons(services map[string]any) bool {
	reporter, ok := services["platform"].(transport.CapabilityReporter)
	return ok && reporter.Capabilities().Buttons
}

func matchChoice(options []Choice, text string) (Choice, bool) {
	if index, err := strconv.Atoi(text); err == nil && index >= 1 && index <= len(options) {
		return options[index-1], true
	}
	for _, opt := range options {
		if text == opt.Value || (opt.Label != "" && strings.EqualFold(text, opt.Label)) {
			return opt, true
		}
	}
	return Choice{}, false
}

func choiceLabel(opt Choice) string {
	if label := strings.TrimSpace(opt.Label); label != "" {
		return label
	}
	return opt.Value
}

func choicePrompt(prompt string, labels []string) string {
	prompt = strings.TrimSpace(prompt)
	if prompt == "" {
		prompt = "请选择："
	}
	var b strings.Builder
	b.WriteString(prompt)
	for i, label := range labels {
		b.WriteString("\n")
		b.WriteString(strconv.Itoa(i + 1))
		b.WriteString(". ")
		b.WriteString(label)
	}
	return b.String()
}
