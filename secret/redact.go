package secret

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sort"
	"strings"
	"sync"
)

// Registry 是可变密钥值集合，供日志、错误、admin/doctor/audit 脱敏共享。
//
// 不提供包级可变全局状态；每个节点/配置拥有独立 Registry。
type Registry struct {
	mu     sync.RWMutex
	values []string
}

// NewRegistry 构造包含给定敏感值的 Registry。
func NewRegistry(values ...string) *Registry {
	r := &Registry{}
	r.Add(values...)
	return r
}

// Add 把新敏感值加入集合并去重（保留历史值，轮换期间旧值仍脱敏）。
func (r *Registry) Add(values ...string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	// 不把两个 len 相加作为 map hint：相加可能溢出，map 会自动扩容。
	seen := make(map[string]struct{}, len(r.values))
	for _, v := range r.values {
		seen[v] = struct{}{}
	}
	for _, v := range values {
		if v == "" {
			continue
		}
		if _, ok := seen[v]; ok {
			continue
		}
		seen[v] = struct{}{}
	}
	if len(seen) == len(r.values) {
		return
	}
	out := make([]string, 0, len(seen))
	for v := range seen {
		out = append(out, v)
	}
	sortSecretValues(out)
	r.values = out
}

// Set 用给定值替换集合。
func (r *Registry) Set(values []string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.values = nil
	r.mu.Unlock()
	r.Add(values...)
}

// Values 返回排序后的敏感值副本。
func (r *Registry) Values() []string {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]string, len(r.values))
	copy(out, r.values)
	return out
}

// Len 返回敏感值数量。
func (r *Registry) Len() int {
	if r == nil {
		return 0
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.values)
}

// Redact 替换文本中的所有敏感值；值为空时原样返回。
func (r *Registry) Redact(text string) string {
	if text == "" || r == nil {
		return text
	}
	r.mu.RLock()
	values := r.values
	r.mu.RUnlock()
	if len(values) == 0 {
		return text
	}
	return Redact(text, values...)
}

// Redact 把文本中出现的敏感值替换为 <redacted>（优先匹配较长值）。
func Redact(text string, values ...string) string {
	if text == "" || len(values) == 0 {
		return text
	}
	ordered := make([]string, 0, len(values))
	seen := make(map[string]struct{}, len(values))
	for _, v := range values {
		if v == "" {
			continue
		}
		if _, ok := seen[v]; ok {
			continue
		}
		seen[v] = struct{}{}
		ordered = append(ordered, v)
	}
	if len(ordered) == 0 {
		return text
	}
	sortSecretValues(ordered)
	for _, secret := range ordered {
		text = strings.ReplaceAll(text, secret, "<redacted>")
	}
	return text
}

func sortSecretValues(values []string) {
	sort.Slice(values, func(i, j int) bool {
		if len(values[i]) != len(values[j]) {
			return len(values[i]) > len(values[j])
		}
		return values[i] < values[j]
	})
}

// RedactError 返回脱敏后的错误；无法保留原始错误类型时仍保留 errors.Is 目标。
type redactedError struct {
	text string
	err  error
}

// Error 实现 error。
func (e *redactedError) Error() string { return e.text }

// Unwrap 保留底层错误链；调用方需注意不要让未脱敏错误直接被格式化。
func (e *redactedError) Unwrap() error { return e.err }

// RedactError 用给定敏感值脱敏错误文本。
func RedactError(err error, values ...string) error {
	if err == nil {
		return nil
	}
	text := Redact(err.Error(), values...)
	if text == err.Error() {
		return err
	}
	return &redactedError{text: text, err: err}
}

// RedactingWriter 在写入前替换敏感值。
type RedactingWriter struct {
	Writer   io.Writer
	Registry *Registry
}

// NewRedactingWriter 包装 io.Writer；registry 为 nil 时直接透传。
func NewRedactingWriter(w io.Writer, registry *Registry) io.Writer {
	if w == nil || registry == nil {
		return w
	}
	return &RedactingWriter{Writer: w, Registry: registry}
}

// Write 实现 io.Writer。
func (w *RedactingWriter) Write(p []byte) (int, error) {
	if w == nil || w.Writer == nil {
		return len(p), nil
	}
	text := w.Registry.Redact(string(p))
	if _, err := io.WriteString(w.Writer, text); err != nil {
		return 0, err
	}
	return len(p), nil
}

// RedactingHandler 包装 slog.Handler，在格式化前脱敏消息与属性。
type RedactingHandler struct {
	inner    slog.Handler
	registry *Registry
}

// NewRedactingHandler 包装 slog.Handler；registry 为 nil 时返回原 handler。
func NewRedactingHandler(inner slog.Handler, registry *Registry) slog.Handler {
	if inner == nil || registry == nil {
		return inner
	}
	return &RedactingHandler{inner: inner, registry: registry}
}

// Enabled 实现 slog.Handler。
func (h *RedactingHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.inner.Enabled(ctx, level)
}

// Handle 实现 slog.Handler。
func (h *RedactingHandler) Handle(ctx context.Context, record slog.Record) error {
	out := slog.NewRecord(record.Time, record.Level, h.registry.Redact(record.Message), record.PC)
	record.Attrs(func(attr slog.Attr) bool {
		out.AddAttrs(redactAttr(attr, h.registry))
		return true
	})
	return h.inner.Handle(ctx, out)
}

// WithAttrs 实现 slog.Handler。
func (h *RedactingHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	redacted := make([]slog.Attr, len(attrs))
	for i, attr := range attrs {
		redacted[i] = redactAttr(attr, h.registry)
	}
	return &RedactingHandler{inner: h.inner.WithAttrs(redacted), registry: h.registry}
}

// WithGroup 实现 slog.Handler。
func (h *RedactingHandler) WithGroup(name string) slog.Handler {
	return &RedactingHandler{inner: h.inner.WithGroup(name), registry: h.registry}
}

func redactAttr(attr slog.Attr, registry *Registry) slog.Attr {
	attr.Value = attr.Value.Resolve()
	if attr.Value.Kind() == slog.KindGroup {
		group := attr.Value.Group()
		out := make([]slog.Attr, len(group))
		for i, item := range group {
			out[i] = redactAttr(item, registry)
		}
		return slog.Attr{Key: attr.Key, Value: slog.GroupValue(out...)}
	}
	if attr.Value.Kind() == slog.KindString || attr.Value.Kind() == slog.KindAny {
		if err, ok := attr.Value.Any().(error); ok && err != nil {
			return slog.String(attr.Key, registry.Redact(err.Error()))
		}
		if text, ok := attr.Value.Any().(string); ok {
			return slog.String(attr.Key, registry.Redact(text))
		}
	}
	return attr
}

// RedactErrorChain 用 Registry 脱敏错误链的最终文本；保留 sentinel 包装。
func (r *Registry) RedactErrorChain(err error) error {
	if err == nil || r == nil {
		return err
	}
	return &registryError{registry: r, err: err}
}

type registryError struct {
	registry *Registry
	err      error
}

func (e *registryError) Error() string { return e.registry.Redact(e.err.Error()) }
func (e *registryError) Unwrap() error { return e.err }

// IsRetryableProviderError 报告 provider 错误是否属于可重试故障。
func IsRetryableProviderError(err error) bool {
	return errors.Is(err, ErrUnavailable) || errors.Is(err, ErrTimeout)
}
