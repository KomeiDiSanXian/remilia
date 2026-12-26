package ai

import "encoding/json/jsontext"

// RawMessage 是工具参数、Schema 与提供方消息中的原始 JSON 片段。
//
// 等价于标准库 encoding/json/jsontext.Value；外部插件可使用本别名或
// jsontext.Value，无需依赖框架内部 JSON 封装。
type RawMessage = jsontext.Value
