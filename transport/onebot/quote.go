package onebot

// quote.go 实现引用消息回查。
//
// OneBot 的 reply 段只有被引用消息 ID，不含正文；图片、文件等附件需要
// get_msg 回查。回查是可选能力（Config.EnrichQuote），默认关闭以避免每条
// 引用消息多一次 API 调用。

import (
	"context"
	"strconv"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

// quoteFetchTimeout 是单次 get_msg 回查的上限；回查在 Decode 中同步执行，
// 超时只放弃附件，不影响事件本身。
const quoteFetchTimeout = time.Second

// enrichQuoted 回查首个 reply 段引用的消息，把其消息段与发送者/时间写入
// 该段的 Extra。任何错误都静默忽略，事件照常投递。
func (a *Adapter) enrichQuoted(segments []event.Segment) []event.Segment {
	index := -1
	for i := range segments {
		if segments[i].Type == event.SegmentReply {
			index = i
			break
		}
	}
	if index < 0 || segments[index].ReplyToID == "" {
		return segments
	}
	if _, ok := segments[index].Extra["quoted"]; ok {
		return segments
	}

	ctx, cancel := context.WithTimeout(a.quoteBaseContext(), quoteFetchTimeout)
	defer cancel()
	var quoted historyMessage
	if err := a.callAPI(ctx, "get_msg", map[string]any{"message_id": segments[index].ReplyToID}, &quoted); err != nil {
		return segments
	}
	quotedSegments, _, _ := parseSegments(quoted.Message, quoted.RawMessage, 0)
	if len(quotedSegments) == 0 {
		return segments
	}

	extra := segments[index].Extra
	if extra == nil {
		extra = make(map[string]jsonx.RawMessage, 3)
	}
	if raw, err := jsonx.Marshal(quotedSegments); err == nil {
		extra["quoted"] = raw
	}
	sender := event.User{DisplayName: firstNonEmpty(quoted.Sender.Card, quoted.Sender.Nickname)}
	if quoted.Sender.UserID != 0 {
		sender.ID = strconv.FormatInt(quoted.Sender.UserID, 10)
	}
	if sender.ID != "" || sender.DisplayName != "" {
		if raw, err := jsonx.Marshal(sender); err == nil {
			extra["quoted_sender"] = raw
		}
	}
	if quoted.Time != 0 {
		// 与事件 wire 的 occurred_at 一致，使用 RFC3339（UTC）。
		if raw, err := jsonx.Marshal(time.Unix(quoted.Time, 0).UTC().Format(time.RFC3339)); err == nil {
			extra["quoted_time"] = raw
		}
	}
	segments[index].Extra = extra
	return segments
}

// quoteBaseContext 复用适配器生命周期；未 Connect 时退化为 Background。
func (a *Adapter) quoteBaseContext() context.Context {
	a.mu.Lock()
	ctx := a.ctx
	a.mu.Unlock()
	if ctx == nil {
		return context.Background()
	}
	return ctx
}
