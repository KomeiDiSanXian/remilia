// Package jsonx 是 v2 的 JSON 唯一入口。
//
// 它固定 Deterministic、忽略未知字段的语义，避免 v2 与 encoding/json v1 混用；
// 同时把 time.Duration 编码为纳秒数字（v2 没有默认表示，v1 是纳秒）。
package jsonx

import (
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"strconv"
	"time"
)

// RawMessage 是未解析的 JSON 片段。
type RawMessage = jsontext.Value

var (
	options = jsonv2.JoinOptions(
		jsonv2.Deterministic(true),
		jsonv2.WithMarshalers(jsonv2.JoinMarshalers(
			jsonv2.MarshalFunc(marshalDuration),
		)),
		jsonv2.WithUnmarshalers(jsonv2.JoinUnmarshalers(
			jsonv2.UnmarshalFunc(unmarshalDuration),
		)),
	)
	unmarshalOptions = jsonv2.JoinOptions(
		options,
		jsonv2.RejectUnknownMembers(false),
	)
)

// Marshal 序列化 v，map 键顺序确定。
func Marshal(v any) ([]byte, error) {
	return jsonv2.Marshal(v, options)
}

// MarshalIndent 序列化 v，输出两空格缩进的确定性 JSON。
//
// 用于需要人工审查的仓库文件（如 plugin.lock、密钥文件）；字段顺序与
// Marshal 完全一致，只是增加换行和缩进。
func MarshalIndent(v any) ([]byte, error) {
	return jsonv2.Marshal(v, options, jsontext.WithIndent("  "))
}

// Unmarshal 反序列化并忽略未知成员，保证 schema 只增不改。
func Unmarshal(data []byte, out any) error {
	return jsonv2.Unmarshal(data, out, unmarshalOptions)
}

func marshalDuration(d time.Duration) ([]byte, error) {
	return strconv.AppendInt(nil, int64(d), 10), nil
}

func unmarshalDuration(src []byte, d *time.Duration) error {
	if string(src) == "null" {
		return nil
	}
	if len(src) > 0 && src[0] == '"' {
		unquoted, err := jsontext.AppendUnquote(nil, src)
		if err != nil {
			return err
		}
		parsed, err := time.ParseDuration(string(unquoted))
		if err != nil {
			return err
		}
		*d = parsed
		return nil
	}
	n, err := strconv.ParseInt(string(src), 10, 64)
	if err != nil {
		return err
	}
	*d = time.Duration(n)
	return nil
}
