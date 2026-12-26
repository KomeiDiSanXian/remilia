package egress

import "encoding/json/jsontext"

// RawMessage 是 DLQ 记录中保存的原始信封 JSON（等价 jsontext.Value）。
type RawMessage = jsontext.Value
