package plugintest

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
)

// Outbox 捕获插件在测试期间产生的全部出站效果（effect.Effect）。
//
// Outbox 实现 effect.Emitter，可在 Engine.Process、HostConfig.Emitter 与
// pctx.Emitter 之间共享；所有方法并发安全。Effects/Texts 返回副本，调用方修改
// 返回值不会影响已捕获的数据。
type Outbox struct {
	mu      sync.Mutex
	effects []effect.Effect
	tb      testing.TB
}

func newOutbox(tb testing.TB) *Outbox {
	return &Outbox{tb: tb}
}

// Emit 实现 effect.Emitter，同步记录一个效果并返回 nil。
func (o *Outbox) Emit(_ context.Context, eff effect.Effect) error {
	if o == nil {
		return fmt.Errorf("plugintest: nil outbox")
	}
	o.mu.Lock()
	o.effects = append(o.effects, cloneEffect(eff))
	o.mu.Unlock()
	return nil
}

// Effects 返回按产生顺序捕获的效果副本。
func (o *Outbox) Effects() []effect.Effect {
	if o == nil {
		return nil
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	out := make([]effect.Effect, len(o.effects))
	for i, eff := range o.effects {
		out[i] = cloneEffect(eff)
	}
	return out
}

// Texts 返回每个捕获效果的文本投影（按产生顺序）。
//
// 文本优先取 Segments 中的 text 段并拼接；没有文本段时按 effect.Message
// 的 Markdown/ARK 兜底规则生成纯文本；非文本效果（如 react）对应空字符串。
func (o *Outbox) Texts() []string {
	effects := o.Effects()
	out := make([]string, len(effects))
	for i, eff := range effects {
		out[i] = messageText(eff.Message)
	}
	return out
}

// HasMessage 报告是否捕获到文本恰好等于 text 的效果。
func (o *Outbox) HasMessage(text string) bool {
	for _, got := range o.Texts() {
		if got == text {
			return true
		}
	}
	return false
}

// HasMessageContaining 报告是否捕获到文本包含 substr 的效果。
func (o *Outbox) HasMessageContaining(substr string) bool {
	for _, got := range o.Texts() {
		if strings.Contains(got, substr) {
			return true
		}
	}
	return false
}

// Reset 清空已捕获的效果，保留与 Environment 的关联（后续断言仍使用同一个 TB）。
func (o *Outbox) Reset() {
	if o == nil {
		return
	}
	o.mu.Lock()
	o.effects = nil
	o.mu.Unlock()
}

// AssertReply 断言恰好捕获到一条文本为 text 的回复。
func (o *Outbox) AssertReply(text string) {
	o.AssertReplies(text)
}

// AssertReplies 断言捕获到的回复文本序列与 want 完全一致（顺序、数量与文本）。
func (o *Outbox) AssertReplies(want ...string) {
	tb := o.testingTB()
	tb.Helper()
	got := o.Texts()
	if slices.Equal(got, want) {
		return
	}
	tb.Errorf("%s", replyDiff(want, got))
}

// AssertNoReplies 断言没有捕获到任何回复/效果。
func (o *Outbox) AssertNoReplies() {
	tb := o.testingTB()
	tb.Helper()
	effects := o.Effects()
	if len(effects) == 0 {
		return
	}
	got := make([]string, len(effects))
	for i, eff := range effects {
		got[i] = messageText(eff.Message)
	}
	tb.Errorf("plugintest: expected no replies, got %d: %s", len(got), formatTextList(got))
}

func (o *Outbox) testingTB() testing.TB {
	if o == nil || o.tb == nil {
		panic("plugintest: reply assertion requires a non-nil testing.TB")
	}
	return o.tb
}

func messageText(msg effect.Message) string {
	msg = msg.WithTextFallback()
	var b strings.Builder
	for _, seg := range msg.Segments {
		if seg.Type == event.SegmentText {
			b.WriteString(seg.Text)
		}
	}
	return b.String()
}

func cloneEffect(eff effect.Effect) effect.Effect {
	eff.Message.Segments = append([]event.Segment(nil), eff.Message.Segments...)
	eff.Message.Buttons = append([]effect.Button(nil), eff.Message.Buttons...)
	eff.Message.Embeds = append([]effect.Embed(nil), eff.Message.Embeds...)
	eff.Message.Forward = append([]effect.ForwardNode(nil), eff.Message.Forward...)
	if eff.Message.Stream != nil {
		stream := *eff.Message.Stream
		eff.Message.Stream = &stream
	}
	return eff
}

func replyDiff(want, got []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "plugintest: captured replies differ: want %d, got %d\n", len(want), len(got))
	b.WriteString("want:\n")
	b.WriteString(formatTextList(want))
	b.WriteString("\ngot:\n")
	b.WriteString(formatTextList(got))
	for i := 0; i < len(want) || i < len(got); i++ {
		switch {
		case i >= len(want):
			fmt.Fprintf(&b, "\nextra reply [%d]: %q", i, got[i])
		case i >= len(got):
			fmt.Fprintf(&b, "\nmissing reply [%d]: %q", i, want[i])
		case want[i] != got[i]:
			fmt.Fprintf(&b, "\nfirst mismatch at [%d]: want %q, got %q", i, want[i], got[i])
			return b.String()
		}
	}
	return b.String()
}

func formatTextList(items []string) string {
	if len(items) == 0 {
		return "  (none)"
	}
	var b strings.Builder
	for i, item := range items {
		if i > 0 {
			b.WriteByte('\n')
		}
		fmt.Fprintf(&b, "  [%d] %q", i, item)
	}
	return b.String()
}
