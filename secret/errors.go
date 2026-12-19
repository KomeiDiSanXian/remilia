package secret

import (
	"context"
	"errors"
	"fmt"
)

// 哨兵错误；调用方使用 errors.Is 做类型化判断。
var (
	// ErrUnknownProvider 表示引用的 provider 未配置。
	ErrUnknownProvider = errors.New("secret: unknown provider")
	// ErrNotFound 表示密钥不存在。
	ErrNotFound = errors.New("secret: not found")
	// ErrExpired 表示密钥已过期。
	ErrExpired = errors.New("secret: expired")
	// ErrDenied 表示 provider 拒绝访问。
	ErrDenied = errors.New("secret: access denied")
	// ErrUnavailable 表示 provider 暂时不可用或响应非法。
	ErrUnavailable = errors.New("secret: provider unavailable")
	// ErrTimeout 表示 provider 调用超时（同时包装 context.DeadlineExceeded）。
	ErrTimeout = errors.New("secret: provider timeout")
	// ErrTooLarge 表示密钥内容超过大小上限。
	ErrTooLarge = errors.New("secret: value exceeds size limit")
	// ErrInvalidProviderConfig 表示 provider 配置缺失或非法。
	ErrInvalidProviderConfig = errors.New("secret: invalid provider config")
)

// ProviderError 是 provider 解析/检查失败的统一错误类型。
//
// 错误文本只包含 provider 名、密钥名/版本与内部固定说明，绝不包含密钥值、
// HTTP 头、响应正文或任意底层错误文本。
type ProviderError struct {
	Provider string
	Name     string
	Version  string
	Kind     error
	Detail   string
	Cause    error
}

// Error 实现 error。
func (e *ProviderError) Error() string {
	if e == nil {
		return ""
	}
	target := e.Provider
	if e.Name != "" {
		target += "/" + e.Name
		if e.Version != "" {
			target += "@" + e.Version
		}
	}
	msg := fmt.Sprintf("secret: provider %q (%s)", target, e.Kind)
	if e.Detail != "" {
		msg += ": " + e.Detail
	}
	return msg
}

// Unwrap 让 errors.Is/As 同时匹配 Kind 与 Cause。
func (e *ProviderError) Unwrap() []error {
	if e == nil {
		return nil
	}
	out := []error{e.Kind}
	if e.Cause != nil {
		out = append(out, e.Cause)
	}
	return out
}

// providerError 构造统一错误；detail 必须是代码内固定文本，不能拼接密钥内容。
func providerError(provider string, req Request, kind error, detail string, cause error) error {
	if kind == nil {
		kind = ErrUnavailable
	}
	return &ProviderError{
		Provider: provider,
		Name:     req.Name,
		Version:  req.Version,
		Kind:     kind,
		Detail:   detail,
		Cause:    cause,
	}
}

// classifyCause 将底层 context/网络错误归类为稳定哨兵，不保留可能含凭据的文本。
func classifyCause(provider string, req Request, err error) error {
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return providerError(provider, req, ErrTimeout, "context deadline exceeded", context.DeadlineExceeded)
	case errors.Is(err, context.Canceled):
		return providerError(provider, req, context.Canceled, "context canceled", nil)
	default:
		return providerError(provider, req, ErrUnavailable, "request failed", nil)
	}
}
