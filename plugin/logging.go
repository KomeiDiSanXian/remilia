package plugin

// #606：插件声明为 secret 的配置值也会从插件日志（pctx.Logger）中脱敏，
// 与 WASM 宿主、控制面健康/指标/admin 路由保持一致。

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"strings"
)

// redactingHandler 包装外部 slog.Handler，在输出前替换声明 secret 值。
type redactingHandler struct {
	next    slog.Handler
	secrets []string
}

func newRedactingHandler(next slog.Handler, secrets []string) slog.Handler {
	if next == nil || len(secrets) == 0 {
		return next
	}
	seen := make(map[string]struct{}, len(secrets))
	ordered := make([]string, 0, len(secrets))
	for _, secret := range secrets {
		if secret == "" {
			continue
		}
		if _, ok := seen[secret]; ok {
			continue
		}
		seen[secret] = struct{}{}
		ordered = append(ordered, secret)
	}
	if len(ordered) == 0 {
		return next
	}
	sort.Slice(ordered, func(i, j int) bool {
		if len(ordered[i]) != len(ordered[j]) {
			return len(ordered[i]) > len(ordered[j])
		}
		return ordered[i] < ordered[j]
	})
	return &redactingHandler{next: next, secrets: ordered}
}

func (h *redactingHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h == nil || h.next == nil || h.next.Enabled(ctx, level)
}

func (h *redactingHandler) Handle(ctx context.Context, record slog.Record) error {
	if h == nil || h.next == nil {
		return nil
	}
	if len(h.secrets) == 0 {
		return h.next.Handle(ctx, record)
	}
	cloned := slog.NewRecord(record.Time, record.Level, h.redactText(record.Message), record.PC)
	record.Attrs(func(attr slog.Attr) bool {
		cloned.AddAttrs(h.redactAttr(attr))
		return true
	})
	return h.next.Handle(ctx, cloned)
}

func (h *redactingHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	if h == nil || h.next == nil {
		return h
	}
	redacted := make([]slog.Attr, len(attrs))
	for i, attr := range attrs {
		redacted[i] = h.redactAttr(attr)
	}
	return &redactingHandler{next: h.next.WithAttrs(redacted), secrets: h.secrets}
}

func (h *redactingHandler) WithGroup(name string) slog.Handler {
	if h == nil || h.next == nil {
		return h
	}
	return &redactingHandler{next: h.next.WithGroup(name), secrets: h.secrets}
}

func (h *redactingHandler) redactAttr(attr slog.Attr) slog.Attr {
	attr.Value = attr.Value.Resolve()
	value := attr.Value
	switch value.Kind() {
	case slog.KindString:
		return slog.String(attr.Key, h.redactText(value.String()))
	case slog.KindGroup:
		group := value.Group()
		if len(group) == 0 {
			return attr
		}
		redacted := make([]slog.Attr, len(group))
		for i, item := range group {
			redacted[i] = h.redactAttr(item)
		}
		return slog.Attr{Key: attr.Key, Value: slog.GroupValue(redacted...)}
	case slog.KindAny:
		switch v := value.Any().(type) {
		case string:
			return slog.String(attr.Key, h.redactText(v))
		case error:
			return slog.String(attr.Key, h.redactText(v.Error()))
		case fmt.Stringer:
			return slog.String(attr.Key, h.redactText(v.String()))
		}
	}
	// 对数字/布尔/映射/切片等任意属性的文本形态兜底脱敏；命中时转换为字符串属性。
	text := value.String()
	if redacted := h.redactText(text); redacted != text {
		return slog.String(attr.Key, redacted)
	}
	return attr
}

func (h *redactingHandler) redactText(text string) string {
	if text == "" || h == nil || len(h.secrets) == 0 {
		return text
	}
	for _, secret := range h.secrets {
		if secret != "" {
			text = strings.ReplaceAll(text, secret, "[REDACTED]")
		}
	}
	return text
}
