package messagelog

import (
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/event"
)

// directionIn 是入站消息的固定方向标记。
const directionIn = "in"

// record 是一条消息归档记录。
//
// 实时捕获的 direction 固定为 "in"：v2 还没有插件级出站钩子，本插件看不到其他
// 插件发送的消息，在线出站记录在 #167 中明确不在范围内（见包注释）。v1
// messagelog 导入可保留历史出站记录为 direction="out"（#453）。
type record struct {
	Time        time.Time    `json:"time"`
	EventID     string       `json:"event_id"`
	NativeID    string       `json:"native_id,omitempty"`
	ChatID      string       `json:"chat_id"`
	UserID      string       `json:"user_id"`
	Kind        string       `json:"kind"`
	Direction   string       `json:"direction,omitempty"`
	Text        string       `json:"text,omitempty"`
	Attachments []attachment `json:"attachments,omitempty"`
}

// attachment 是消息附件的元数据；本插件只记录元数据，不下载二进制。
type attachment struct {
	Type    string `json:"type"`
	URL     string `json:"url,omitempty"`
	MIME    string `json:"mime,omitempty"`
	Name    string `json:"name,omitempty"`
	Size    int64  `json:"size,omitempty"`
	MediaID string `json:"media_id,omitempty"`
}

// recordFromEvent 从事件中提取入站记录。
func recordFromEvent(ev event.Event, now time.Time) record {
	rec := record{
		Time:        now.UTC(),
		EventID:     ev.ID,
		NativeID:    ev.NativeID,
		ChatID:      ev.Chat.ID,
		UserID:      ev.Sender.ID,
		Kind:        string(ev.Kind),
		Direction:   directionIn,
		Text:        event.Content(ev),
		Attachments: attachmentsFromSegments(ev.Segments),
	}
	return rec
}

// attachmentsFromSegments 提取图片/音频/视频/文件段的附件元数据。
// 回复、@、表情、合并转发等段不是附件，交由 text/kind 表达。
func attachmentsFromSegments(segments []event.Segment) []attachment {
	var out []attachment
	for _, seg := range segments {
		switch seg.Type {
		case event.SegmentImage, event.SegmentAudio, event.SegmentVideo, event.SegmentFile:
		default:
			continue
		}
		out = append(out, attachment{
			Type:    string(seg.Type),
			URL:     seg.URL,
			MIME:    seg.MIME,
			Name:    seg.Name,
			Size:    seg.Size,
			MediaID: seg.MediaID,
		})
	}
	return out
}
