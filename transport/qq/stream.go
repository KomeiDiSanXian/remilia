package qq

// stream.go 实现 QQ 官方单聊流式消息（#829）。
//
// 文档：POST /v2/users/{user_openid}/stream_messages
//   - 首片不传 stream_msg_id，由服务端响应 id 返回 stream_msg_id；
//   - 后续分片携带上一片返回的 stream_msg_id 与递增 index；
//   - effect.Message.Stream 为累计快照语义，因此使用 input_mode=replace；
//   - input_state=1 生成中，10 生成结束；群聊不支持流式（typed ErrNotSupported）。

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

const (
	// maxStreamBindings 限制适配器内 stream_msg_id 缓存条目数。
	maxStreamBindings = 4096
	// streamBindingTTL 是逻辑流到平台 stream_msg_id 的缓存时间，覆盖最大被动窗口。
	streamBindingTTL = 60 * time.Minute
)

type streamBinding struct {
	id      string
	expires time.Time
}

// encodeStream 校验并编码单聊流式分片。被动 msg_id/msg_seq 或 event_id 由
// Encode 外层的 marshalPassiveReply 统一附加。
func (a *Adapter) encodeStream(e effect.Effect, params map[string]any, chatID string) (method, path string, err error) {
	spec := e.Message.Stream
	if spec == nil {
		return "", "", errors.New("qq: missing stream spec")
	}
	if err := spec.Validate(); err != nil {
		return "", "", err
	}
	if !e.Chat.IsDM || e.Chat.ParentID != "" {
		return "", "", fmt.Errorf("%w: qq streaming is only supported in C2C chats", transport.ErrNotSupported)
	}
	if len(e.Message.Buttons) > 0 {
		return "", "", fmt.Errorf("%w: qq streaming does not support buttons", transport.ErrNotSupported)
	}
	if e.Message.Wakeup && e.ReplyTo != "" {
		return "", "", errors.New("qq: is_wakeup cannot be combined with a passive reply")
	}
	// #847/#867：流式仅支持 text/markdown 正文，支持 suggest_prompt/is_wakeup；
	// 其余发送选项不能静默丢弃。
	if e.Message.Card != nil || e.Message.MarkdownTemplate != nil || e.Message.ForceVerifyImageResource ||
		(e.Message.ARK != nil && (e.Message.ARK.TemplateID > 0 || len(e.Message.ARK.Fields) > 0)) {
		return "", "", fmt.Errorf("%w: qq streaming does not support message card/markdown template/verify/ark options", transport.ErrNotSupported)
	}
	var suggestPrompts []any
	if len(e.Message.SuggestPrompts) > 0 {
		if !spec.Final {
			return "", "", errors.New("qq: stream suggest_prompt requires the final fragment")
		}
		list, err := qqSuggestPrompts(e.Message.SuggestPrompts)
		if err != nil {
			return "", "", err
		}
		suggestPrompts = list
	}
	for _, seg := range e.Message.Segments {
		switch seg.Type {
		case event.SegmentText, event.SegmentMention, event.SegmentMentionAll:
			continue
		default:
			return "", "", fmt.Errorf("%w: qq streaming does not support %s segments", transport.ErrNotSupported, seg.Type)
		}
	}
	contentType := "text"
	content := e.Message.Markdown
	if strings.TrimSpace(content) != "" {
		contentType = "markdown"
	} else {
		content = textOf(e.Message.Segments)
	}
	if strings.TrimSpace(content) == "" {
		return "", "", errors.New("qq: empty stream content")
	}
	state := 1
	if spec.Final {
		// QQ 文档对流式结束使用 input_state=10（生成结束）；携带自动建议的
		// 完成态使用 20（仅状态 20 的消息可带 suggest_prompt）。
		state = 10
		if len(suggestPrompts) > 0 {
			state = 20
			params["suggest_prompt"] = suggestPrompts
		}
	}
	if e.Message.Wakeup {
		params["is_wakeup"] = true
	}
	params["input_mode"] = "replace"
	params["input_state"] = state
	params["index"] = spec.Seq
	params["content_type"] = contentType
	params["content_raw"] = content
	params["_stream_id"] = spec.ID
	return "send_stream", "/v2/users/" + url.PathEscape(chatID) + "/stream_messages", nil
}

// sendStream 发送一个流式分片，维护逻辑流到平台 stream_msg_id 的绑定。
func (a *Adapter) sendStream(ctx context.Context, chatID string, params map[string]any) (transport.Receipt, error) {
	logicalID, _ := params["_stream_id"].(string)
	delete(params, "_stream_id")
	if logicalID == "" {
		return "", errors.New("qq: stream command missing stream id")
	}
	index := intValue(params["index"])
	isWakeup, _ := params["is_wakeup"].(bool)
	anchor := ""
	if v, ok := params["msg_id"].(string); ok && v != "" {
		anchor = "m:" + v
	} else if v, ok := params["event_id"].(string); ok && v != "" {
		anchor = "e:" + v
	}
	now := a.timeNow()
	wakeupKey := chatID + "\x00wakeup\x00" + logicalID

	a.streamMu.Lock()
	for k, binding := range a.streams {
		if now.After(binding.expires) {
			delete(a.streams, k)
		}
	}
	key := chatID + "\x00" + anchor + "\x00" + logicalID
	if anchor == "" {
		// #867：is_wakeup 消息不依赖被动 msg_id/event_id；首片必须是 wakeup，
		// 后续分片复用同一逻辑流的 wakeup 绑定。
		if !isWakeup {
			if _, ok := a.streams[wakeupKey]; !ok {
				a.streamMu.Unlock()
				return "", effect.ErrReplyWindowExpired
			}
		}
		key = wakeupKey
	}
	binding, hasBinding := a.streams[key]
	if hasBinding && now.After(binding.expires) {
		delete(a.streams, key)
		hasBinding = false
	}
	a.streamMu.Unlock()

	if hasBinding {
		params["stream_msg_id"] = binding.id
	} else if index > 0 {
		return "", fmt.Errorf("qq: stream seq %d has no stream_msg_id; send seq 0 first", index)
	}
	raw, err := a.doJSON(ctx, http.MethodPost, "/v2/users/"+url.PathEscape(chatID)+"/stream_messages", params)
	if err != nil {
		if qqDuplicatePassiveReply(err, params) {
			if hasBinding {
				return transport.Receipt(binding.id), nil
			}
			return transport.Receipt("qq:ok"), nil
		}
		return "", err
	}
	var out struct {
		ID string `json:"id"`
	}
	if len(raw) > 0 {
		if err := jsonx.Unmarshal(raw, &out); err != nil {
			return "", fmt.Errorf("qq: decode stream response: %w", err)
		}
	}
	if out.ID == "" {
		return "", errors.New("qq: stream response missing id")
	}
	expires := a.timeNow().Add(streamBindingTTL)
	a.streamMu.Lock()
	if a.streams == nil {
		a.streams = make(map[string]streamBinding)
	}
	if len(a.streams) >= maxStreamBindings {
		a.evictOldestStreamLocked(now)
	}
	a.streams[key] = streamBinding{id: out.ID, expires: expires}
	a.streamMu.Unlock()
	return transport.Receipt(out.ID), nil
}

// evictOldestStreamLocked 在流绑定缓存达到上限时淘汰最早过期条目。
// 调用方必须持有 a.streamMu。
func (a *Adapter) evictOldestStreamLocked(now time.Time) {
	var oldestKey string
	var oldest time.Time
	for key, binding := range a.streams {
		if now.After(binding.expires) {
			delete(a.streams, key)
			continue
		}
		if oldestKey == "" || binding.expires.Before(oldest) {
			oldestKey, oldest = key, binding.expires
		}
	}
	if oldestKey != "" && len(a.streams) >= maxStreamBindings {
		delete(a.streams, oldestKey)
	}
}
