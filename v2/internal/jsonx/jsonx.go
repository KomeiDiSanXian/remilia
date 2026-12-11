// Package jsonx 是 v2 的 JSON 唯一入口。
//
// 它固定 Deterministic、忽略未知字段的语义，避免 v2 与 encoding/json v1 混用。
package jsonx

import (
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
)

// RawMessage 是未解析的 JSON 片段。
type RawMessage = jsontext.Value

var (
	marshalOptions = jsonv2.JoinOptions(
		jsonv2.Deterministic(true),
	)
	unmarshalOptions = jsonv2.JoinOptions(
		jsonv2.RejectUnknownMembers(false),
	)
)

// Marshal 序列化 v，map 键顺序确定。
func Marshal(v any) ([]byte, error) {
	return jsonv2.Marshal(v, marshalOptions)
}

// Unmarshal 反序列化并忽略未知成员，保证 schema 只增不改。
func Unmarshal(data []byte, out any) error {
	return jsonv2.Unmarshal(data, out, unmarshalOptions)
}
