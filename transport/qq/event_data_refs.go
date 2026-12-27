package qq

// event_data_refs.go 将事件特有结构化字段的原始内层 d JSON 保留到 Event.Refs（#861）。

import (
	"bytes"

	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

// RefEventData 是 QQ 白名单事件的原始内层 d JSON（event.Refs 键）。
// 仅非消息/非互动且字段未完全映射的事件类型写入；DLQ 脱敏会整体剥离 Refs。
const RefEventData = "qq:event_data"

var eventDataRefTypes = map[string]struct{}{
	"GROUP_MEMBER_ROLE_CHANGE":       {},
	"GROUP_JOIN_REQUEST":             {},
	"FRIEND_ADD":                     {},
	"FRIEND_DEL":                     {},
	"GROUP_BOT_PERMISSION_CHANGE":    {},
	"GROUP_BOT_PROACTIVE_MSG_CHANGE": {},
	"GROUP_BOT_RECV_SCOPE_CHANGE":    {},
	"SUBSCRIBE_MESSAGE_STATUS":       {},
	"GUILD_CREATE":                   {},
	"GUILD_UPDATE":                   {},
	"GUILD_DELETE":                   {},
	"CHANNEL_CREATE":                 {},
	"CHANNEL_UPDATE":                 {},
	"CHANNEL_DELETE":                 {},
	"MESSAGE_AUDIT_PASS":             {},
	"MESSAGE_AUDIT_REJECT":           {},
	// #865：论坛/开放论坛与语音成员事件（与 #861 白名单共用 qq:event_data）。
	"FORUM_THREAD_CREATE":                {},
	"FORUM_THREAD_UPDATE":                {},
	"FORUM_THREAD_DELETE":                {},
	"FORUM_POST_CREATE":                  {},
	"FORUM_POST_DELETE":                  {},
	"FORUM_REPLY_CREATE":                 {},
	"FORUM_REPLY_DELETE":                 {},
	"FORUM_PUBLISH_AUDIT_RESULT":         {},
	"OPEN_FORUM_THREAD_CREATE":           {},
	"OPEN_FORUM_THREAD_UPDATE":           {},
	"OPEN_FORUM_THREAD_DELETE":           {},
	"OPEN_FORUM_POST_CREATE":             {},
	"OPEN_FORUM_POST_DELETE":             {},
	"OPEN_FORUM_REPLY_CREATE":            {},
	"OPEN_FORUM_REPLY_DELETE":            {},
	"AUDIO_OR_LIVE_CHANNEL_MEMBER_ENTER": {},
	"AUDIO_OR_LIVE_CHANNEL_MEMBER_EXIT":  {},
}

func applyEventDataRef(ev *event.Event, eventType string, dataRaw []byte) {
	if _, ok := eventDataRefTypes[eventType]; !ok {
		return
	}
	trimmed := bytes.TrimSpace(dataRaw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) || bytes.Equal(trimmed, []byte(`""`)) ||
		bytes.Equal(trimmed, []byte("{}")) {
		return
	}
	if ev.Refs == nil {
		ev.Refs = event.Refs{}
	}
	ev.Refs[RefEventData] = append(jsonx.RawMessage(nil), trimmed...)
}
