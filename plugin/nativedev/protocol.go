package nativedev

import (
	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

const (
	// DefaultStartTime 是本地 Native dev 的确定性时钟起点（UTC）。
	DefaultStartTime = "2026-01-01T00:00:00Z"
	defaultTenant    = "default"
	defaultPlatform  = "onebot"
	defaultAccount   = "10001"
	defaultChatID    = "20002"
	defaultSenderID  = "30003"
)

// StateEntry 是 state namespace/key/value 的确定性快照条目。
type StateEntry struct {
	Namespace string `json:"namespace"`
	Key       string `json:"key"`
	Value     string `json:"value"`
}

// Result 是一次 dev 事件执行后可观察的结果。
type Result struct {
	Effects []effect.Effect      `json:"effects"`
	Audits  []plugin.AuditRecord `json:"audits"`
	State   []StateEntry         `json:"state"`
	Error   string               `json:"error,omitempty"`
}

// EventSpec 描述一条确定性测试事件；未填字段使用本地 mock 账号与时钟默认值。
type EventSpec struct {
	Kind       string `json:"kind,omitempty"`
	Text       string `json:"text,omitempty"`
	ChatID     string `json:"chat_id,omitempty"`
	ChatName   string `json:"chat_name,omitempty"`
	IsGroup    *bool  `json:"is_group,omitempty"`
	SenderID   string `json:"sender_id,omitempty"`
	SenderName string `json:"sender_name,omitempty"`
	NativeID   string `json:"native_id,omitempty"`
	DedupKey   string `json:"dedup_key,omitempty"`
	Tenant     string `json:"tenant,omitempty"`
	Platform   string `json:"platform,omitempty"`
	Account    string `json:"account,omitempty"`
	Proactive  bool   `json:"proactive,omitempty"`
}

type runnerRequest struct {
	Op    string       `json:"op"`
	Event *event.Event `json:"event,omitempty"`
}

type runnerResponse struct {
	Op       string               `json:"op"`
	Error    string               `json:"error,omitempty"`
	Manifest plugin.Manifest      `json:"manifest,omitempty"`
	Schema   []plugin.ConfigField `json:"config_schema,omitempty"`
	Config   map[string]any       `json:"config,omitempty"`
	Result   *Result              `json:"result,omitempty"`
}
