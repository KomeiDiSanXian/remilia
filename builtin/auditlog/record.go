package auditlog

import (
	"strings"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

// Record 是一条结构化审计记录，等同 plugin.AuditRecord。
//
// 保留别名是为了让 v2 插件可以写 auditlog.Record（与 v1 的
// auditlog.LogEntry 用法相近），同时避免 builtin 包与框架包之间的类型转换。
// 字段定义与语义见 plugin.AuditRecord。
type Record = plugin.AuditRecord

const (
	// ActionCommand 是命令调用的动作名。
	ActionCommand = "command"
	// ActionInteraction 是平台交互（按钮/回调）的动作名。
	ActionInteraction = "interaction"
)

// recordFromEvent 把一条命令/交互事件转成审计记录。
func recordFromEvent(ev event.Event, now time.Time) Record {
	action := ActionCommand
	if ev.Kind == event.KindInteraction {
		action = ActionInteraction
	}
	meta := map[string]any{
		"event_id": ev.ID,
		"kind":     string(ev.Kind),
	}
	if ev.NativeID != "" {
		meta["native_id"] = ev.NativeID
	}
	return Record{
		Time:    now.UTC(),
		UserID:  ev.Sender.ID,
		ChatID:  ev.Chat.ID,
		Action:  action,
		Content: strings.TrimSpace(event.Content(ev)),
		Account: ev.AccountRef().Key(),
		Meta:    meta,
	}
}

// legacyRecord 兼容旧版 audit.jsonl 的字段（kind/text/event_id）。
type legacyRecord struct {
	Time    time.Time      `json:"time"`
	UserID  string         `json:"user_id"`
	ChatID  string         `json:"chat_id"`
	Action  string         `json:"action,omitempty"`
	Content string         `json:"content,omitempty"`
	Account string         `json:"account,omitempty"`
	Meta    map[string]any `json:"meta,omitempty"`
	EventID string         `json:"event_id,omitempty"`
	Kind    string         `json:"kind,omitempty"`
	Text    string         `json:"text,omitempty"`
}

// toRecord 把旧版记录补成结构化记录。
//
// 旧版 JSONL 没有 action/content：按 kind 推导 command/interaction，
// 正文取 text，event_id 放进 meta，保证旧文件仍可查询。
func (r legacyRecord) toRecord() Record {
	rec := Record{
		Time:    r.Time,
		UserID:  r.UserID,
		ChatID:  r.ChatID,
		Action:  r.Action,
		Content: r.Content,
		Account: r.Account,
		Meta:    r.Meta,
	}
	if rec.Action == "" {
		if r.Kind == string(event.KindInteraction) {
			rec.Action = ActionInteraction
		} else {
			rec.Action = ActionCommand
		}
	}
	if rec.Content == "" {
		rec.Content = r.Text
	}
	if len(rec.Meta) == 0 && r.EventID != "" {
		rec.Meta = map[string]any{"event_id": r.EventID}
	}
	return rec
}
