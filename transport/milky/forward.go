package milky

// forward.go 实现合并转发的发送与展开。
//
// Milky 没有独立的转发 action：forward 是发往 send_group_message /
// send_private_message 的一个消息段（data.messages 内每条节点带
// user_id/sender_name/segments）。展开用 get_forwarded_messages。
//
// 入站 forward 段只携带 forward_id；插件需要正文时通过
// transport.ForwardResolver 展开，返回的平台无关节点可直接用于
// effect.Message.Forward 再次发送。

import (
	"context"
	"errors"
	"strconv"
	"strings"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

// forwardedMessageJSON 是 get_forwarded_messages 返回的单条转发节点。
type forwardedMessageJSON struct {
	MessageSeq int64             `json:"message_seq"`
	SenderName string            `json:"sender_name"`
	AvatarURL  string            `json:"avatar_url"`
	Time       int64             `json:"time"`
	Segments   []incomingSegment `json:"segments"`
}

// ResolveForward 实现 transport.ForwardResolver。
//
// Milky 只返回发送者昵称（没有账号 ID），因此 ForwardNode.UserID 为空、
// Name 是 sender_name；节点没有可解析正文时被跳过。
func (a *Adapter) ResolveForward(ctx context.Context, forwardID string) ([]effect.ForwardNode, error) {
	if strings.TrimSpace(forwardID) == "" {
		return nil, errors.New("milky: forward id is required")
	}
	var out struct {
		Messages []forwardedMessageJSON `json:"messages"`
	}
	if err := a.call(ctx, "get_forwarded_messages", map[string]any{"forward_id": forwardID}, &out); err != nil {
		return nil, err
	}
	nodes := make([]effect.ForwardNode, 0, len(out.Messages))
	for _, m := range out.Messages {
		segments := incomingSegments(m.Segments)
		if len(segments) == 0 {
			continue
		}
		nodes = append(nodes, effect.ForwardNode{Name: m.SenderName, Segments: segments})
	}
	return nodes, nil
}

// incomingSegments 把入站消息段转换成平台无关段。
//
// 与 Decode 的段映射保持一致；这里单独实现是因为 Decode 还要同时回填
// Caps（mention/self 判定），不适合共用。
func incomingSegments(segs []incomingSegment) []event.Segment {
	out := make([]event.Segment, 0, len(segs))
	for _, seg := range segs {
		switch seg.Type {
		case "text":
			out = append(out, event.Segment{Type: event.SegmentText, Text: seg.Data.Text})
		case "mention":
			out = append(out, event.Segment{Type: event.SegmentMention, UserID: strconv.FormatInt(seg.Data.UserID, 10), Name: seg.Data.Name})
		case "mention_all":
			out = append(out, event.Segment{Type: event.SegmentMentionAll})
		case "face":
			out = append(out, event.Segment{Type: event.SegmentFace, FaceID: seg.Data.FaceID})
		case "market_face":
			out = append(out, event.Segment{Type: event.SegmentFace, FaceID: firstNonEmpty(seg.Data.EmojiID, seg.Data.FaceID)})
		case "reply":
			out = append(out, event.Segment{Type: event.SegmentReply, ReplyToID: strconv.FormatInt(seg.Data.MessageSeq, 10)})
		case "image":
			out = append(out, event.Segment{Type: event.SegmentImage, URL: firstNonEmpty(seg.Data.TempURL, seg.Data.ResourceID)})
		case "record":
			out = append(out, event.Segment{Type: event.SegmentAudio, URL: firstNonEmpty(seg.Data.TempURL, seg.Data.ResourceID)})
		case "video":
			out = append(out, event.Segment{Type: event.SegmentVideo, URL: firstNonEmpty(seg.Data.TempURL, seg.Data.ResourceID)})
		case "file":
			out = append(out, event.Segment{
				Type: event.SegmentFile,
				Name: firstNonEmpty(seg.Data.FileName, seg.Data.Name),
				Size: seg.Data.FileSize,
				URL:  firstNonEmpty(seg.Data.TempURL, seg.Data.ResourceID),
			})
		}
	}
	return out
}

// encodeForwardSegment 把平台无关的转发节点编码成 Milky 的 forward 消息段。
//
// 节点没有 Segments 时用 Name 作为单条文本兜底；ChatID 在 Milky 中不可表达，
// 忽略。任一节点都没有可发送段时返回错误，避免发出空转发。
func encodeForwardSegment(nodes []effect.ForwardNode) (map[string]any, error) {
	messages := make([]map[string]any, 0, len(nodes))
	for _, node := range nodes {
		segs := node.Segments
		if len(segs) == 0 {
			segs = []event.Segment{{Type: event.SegmentText, Text: node.Name}}
		}
		encoded, err := encodeSegments(segs)
		if err != nil {
			return nil, err
		}
		if len(encoded) == 0 {
			return nil, errors.New("milky: forward node has no sendable segments")
		}
		item := map[string]any{"sender_name": node.Name, "segments": encoded}
		if id, err := strconv.ParseInt(node.UserID, 10, 64); err == nil && id != 0 {
			item["user_id"] = id
		}
		messages = append(messages, item)
	}
	if len(messages) == 0 {
		return nil, errors.New("milky: empty forward")
	}
	return map[string]any{
		"type": "forward",
		"data": map[string]any{"messages": messages},
	}, nil
}

var _ transport.ForwardResolver = (*Adapter)(nil)
