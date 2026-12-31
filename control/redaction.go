package control

import (
	"reflect"
	"sort"
	"strings"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

// redactionVariants 返回 secret 的原文与 JSON 字符串转义形式（#919）。
//
// 响应正文在最终写出前是 JSON；包含引号、反斜杠、换行或 HTML 敏感字符的
// secret 在 JSON 中会被转义，直接对已序列化字节做原文替换会漏掉。这里预先生成
// 原文、jsonx 转义形式以及兼容旧版 JSON HTML 转义的变体，并按长度降序替换，
// 避免先替换较短的原文而破坏较长的转义形式。
func redactionVariants(secret string) []string {
	if secret == "" {
		return nil
	}
	seen := make(map[string]struct{}, 3)
	variants := make([]string, 0, 3)
	add := func(value string) {
		if value == "" {
			return
		}
		if _, ok := seen[value]; ok {
			return
		}
		seen[value] = struct{}{}
		variants = append(variants, value)
	}
	add(secret)
	if raw, err := jsonx.Marshal(secret); err == nil {
		quoted := string(raw)
		if len(quoted) >= 2 && quoted[0] == '"' && quoted[len(quoted)-1] == '"' {
			escaped := quoted[1 : len(quoted)-1]
			add(escaped)
			legacy := strings.NewReplacer(
				"<", `\u003c`,
				">", `\u003e`,
				"&", `\u0026`,
				"\u2028", `\u2028`,
				"\u2029", `\u2029`,
			).Replace(escaped)
			add(legacy)
		}
	}
	sort.Slice(variants, func(i, j int) bool {
		if len(variants[i]) != len(variants[j]) {
			return len(variants[i]) > len(variants[j])
		}
		return variants[i] < variants[j]
	})
	return variants
}

// redactValue 用单个 secret 的原文与转义变体替换文本中的敏感内容。
func redactValue(value, secret string) string {
	return redactValueWithVariants(value, redactionVariants(secret))
}

func redactValueWithVariants(value string, variants []string) string {
	if value == "" || len(variants) == 0 {
		return value
	}
	for _, variant := range variants {
		if variant == "" {
			continue
		}
		value = strings.ReplaceAll(value, variant, redactedValue)
	}
	return value
}

func (s *Server) redactionPlans() [][]string {
	secrets := s.redactionSecrets()
	plans := make([][]string, 0, len(secrets))
	for _, secret := range secrets {
		if variants := redactionVariants(secret); len(variants) > 0 {
			plans = append(plans, variants)
		}
	}
	return plans
}

func redactStringWithPlans(value string, plans [][]string) string {
	if value == "" {
		return value
	}
	for _, variants := range plans {
		value = redactValueWithVariants(value, variants)
	}
	return value
}

// redactPayload 在序列化前递归清洗响应 payload 中的字符串字段（#919）。
//
// 返回新值而不修改原对象，避免污染回调可能复用的 map/slice/指针；结构化清洗
// 能保证幂等记录落盘与在线响应一致。对自定义 Marshaler/RawMessage 等无法通过
// 反射触达的内容，executeMutation 还会对序列化后的 JSON 做转义变体兜底清洗。
func (s *Server) redactPayload(payload any) any {
	if payload == nil {
		return nil
	}
	plans := s.redactionPlans()
	if len(plans) == 0 {
		return payload
	}
	value := redactPayloadValue(reflect.ValueOf(payload), plans)
	if !value.IsValid() {
		return payload
	}
	return value.Interface()
}

func redactPayloadValue(v reflect.Value, plans [][]string) reflect.Value {
	if !v.IsValid() {
		return v
	}
	switch v.Kind() {
	case reflect.String:
		out := reflect.New(v.Type()).Elem()
		out.SetString(redactStringWithPlans(v.String(), plans))
		return out
	case reflect.Interface:
		if v.IsNil() {
			return v
		}
		elem := redactPayloadValue(v.Elem(), plans)
		if !elem.IsValid() || !elem.Type().Implements(v.Type()) {
			return v
		}
		out := reflect.New(v.Type()).Elem()
		out.Set(elem)
		return out
	case reflect.Pointer:
		if v.IsNil() {
			return v
		}
		out := reflect.New(v.Type().Elem())
		out.Elem().Set(redactPayloadValue(v.Elem(), plans))
		return out
	case reflect.Struct:
		out := reflect.New(v.Type()).Elem()
		out.Set(v)
		for i := 0; i < v.NumField(); i++ {
			if v.Type().Field(i).PkgPath != "" {
				continue // 未导出字段保持原样
			}
			field := out.Field(i)
			if !field.CanSet() {
				continue
			}
			value := redactPayloadValue(v.Field(i), plans)
			if value.IsValid() && value.Type().AssignableTo(field.Type()) {
				field.Set(value)
			}
		}
		return out
	case reflect.Slice:
		if v.IsNil() {
			return v
		}
		out := reflect.MakeSlice(v.Type(), v.Len(), v.Len())
		for i := 0; i < v.Len(); i++ {
			out.Index(i).Set(redactPayloadValue(v.Index(i), plans))
		}
		return out
	case reflect.Array:
		out := reflect.New(v.Type()).Elem()
		for i := 0; i < v.Len(); i++ {
			out.Index(i).Set(redactPayloadValue(v.Index(i), plans))
		}
		return out
	case reflect.Map:
		if v.IsNil() {
			return v
		}
		out := reflect.MakeMapWithSize(v.Type(), v.Len())
		iter := v.MapRange()
		for iter.Next() {
			key := iter.Key()
			if key.Kind() == reflect.String {
				key = redactPayloadValue(key, plans)
			}
			out.SetMapIndex(key, redactPayloadValue(iter.Value(), plans))
		}
		return out
	default:
		return v
	}
}
