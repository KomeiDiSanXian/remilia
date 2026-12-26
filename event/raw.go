package event

import "encoding/json/jsontext"

// RawMessage 是事件扩展字段中的原始 JSON 片段（等价 jsontext.Value）。
type RawMessage = jsontext.Value
