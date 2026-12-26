package command

import "encoding/json/jsontext"

// RawMessage 是命令工具参数/Schema 的原始 JSON 片段（等价 jsontext.Value）。
type RawMessage = jsontext.Value
