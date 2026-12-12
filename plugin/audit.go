package plugin

import "time"

// AuditRecord 是一条结构化审计记录，字段与 v1 auditlog 的记录模型对齐。
//
// 语义约定：
//   - UserID 是操作者（事件发送者），ChatID 是操作发生的会话；
//   - Action 是稳定的点分动作名，例如 command、interaction、permission.grant、
//     acl.deny-chat、plugin.off；
//   - Content 是原始命令或简短描述，Meta 存放动作相关的结构化附加信息
//     （如 target、permission、plugin、chat）。
//
// Time 为零时由 plugin.Host 填充当前 UTC 时间；Account 为空时由 auditlog
// 插件按账号补齐。记录由 builtin/auditlog 的实例持久化，插件通过
// [Context.Audit] 写入，不直接依赖该插件的具体类型。
type AuditRecord struct {
	Time    time.Time      `json:"time"`
	UserID  string         `json:"user_id"`
	ChatID  string         `json:"chat_id"`
	Action  string         `json:"action"`
	Content string         `json:"content,omitempty"`
	Account string         `json:"account,omitempty"`
	Meta    map[string]any `json:"meta,omitempty"`
}

// AuditSink 接收结构化审计记录。
//
// builtin/auditlog 的插件实例实现该接口；Host 每次按名字解析当前实例，
// 因此重载/停用后不会持有过期实例。
type AuditSink interface {
	Audit(AuditRecord) error
}
