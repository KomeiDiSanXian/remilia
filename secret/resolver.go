package secret

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"
)

// ResolverOptions 是 Resolver 的可注入依赖。
type ResolverOptions struct {
	HTTPClient *http.Client
	Now        func() time.Time
	Offline    bool
	// Providers 追加或覆盖 provider（外部契约测试/扩展实现）。
	Providers []Provider
}

// Resolver 按 provider 名称解析密钥引用，并施加统一超时与过期检查。
type Resolver struct {
	providers map[string]Provider
	timeout   time.Duration
	now       func() time.Time
	offline   bool
}

// NewResolver 根据配置构造解析器；只做静态校验，不访问网络。
func NewResolver(cfg Config, opts ResolverOptions) (*Resolver, error) {
	if err := cfg.ValidateProviders(); err != nil {
		return nil, err
	}
	timeout, err := cfg.TimeoutDuration()
	if err != nil {
		return nil, err
	}
	fileProvider, err := NewFileProvider(cfg.Providers.File)
	if err != nil {
		return nil, err
	}
	vaultCfg := cfg.Providers.Vault
	vaultProvider, err := NewVaultProvider(vaultCfg, opts.HTTPClient)
	if err != nil {
		return nil, err
	}
	r := &Resolver{
		providers: map[string]Provider{
			"env":   EnvProvider{},
			"file":  fileProvider,
			"vault": vaultProvider,
		},
		timeout: timeout,
		now:     opts.Now,
		offline: opts.Offline,
	}
	if r.now == nil {
		r.now = time.Now
	}
	for _, provider := range opts.Providers {
		if provider == nil || strings.TrimSpace(provider.Name()) == "" {
			continue
		}
		r.providers[provider.Name()] = provider
	}
	return r, nil
}

// Offline 报告解析器是否跳过外部 provider 调用。
func (r *Resolver) Offline() bool { return r != nil && r.offline }

// Timeout 返回单次 provider 调用超时。
func (r *Resolver) Timeout() time.Duration {
	if r == nil || r.timeout <= 0 {
		return DefaultTimeout
	}
	return r.timeout
}

// Provider 返回命名 provider。
func (r *Resolver) Provider(name string) (Provider, bool) {
	if r == nil {
		return nil, false
	}
	p, ok := r.providers[name]
	return p, ok
}

// HasProvider 报告 provider 名称是否存在。
func (r *Resolver) HasProvider(name string) bool {
	_, ok := r.Provider(name)
	return ok
}

// IsLocal 报告 provider 是否无网络副作用。
func (r *Resolver) IsLocal(name string) bool {
	p, ok := r.Provider(name)
	if !ok {
		return false
	}
	if local, ok := p.(LocalProvider); ok {
		return local.Local()
	}
	return false
}

// ProviderNames 返回已注册 provider 名称（排序）。
func (r *Resolver) ProviderNames() []string {
	if r == nil {
		return nil
	}
	out := make([]string, 0, len(r.providers))
	for name := range r.providers {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// Resolve 解析一个密钥引用字符串并返回值。
//
// 引用语法非法、provider 未知、超时、缺失、拒绝访问或过期都返回类型化错误；
// 返回错误文本不包含密钥值。
func (r *Resolver) Resolve(ctx context.Context, raw string) (Value, error) {
	ref, err := ParseRef(raw)
	if err != nil {
		return Value{}, err
	}
	value, err := r.ResolveRef(ctx, ref)
	if err != nil {
		return Value{}, err
	}
	return value, nil
}

// ResolveRef 解析已解析的引用。
func (r *Resolver) ResolveRef(ctx context.Context, ref Ref) (Value, error) {
	if err := ref.Validate(); err != nil {
		return Value{}, err
	}
	if r == nil {
		return Value{}, providerError(ref.Provider, Request{Name: ref.Name, Version: ref.Version}, ErrUnknownProvider, "resolver is nil", nil)
	}
	provider, ok := r.providers[ref.Provider]
	if !ok {
		return Value{}, providerError(ref.Provider, Request{Name: ref.Name, Version: ref.Version}, ErrUnknownProvider, "provider is not configured", nil)
	}
	req := Request{Name: ref.Name, Version: ref.Version}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return Value{}, classifyCause(ref.Provider, req, err)
	}
	callCtx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	value, err := provider.Resolve(callCtx, req)
	if err != nil {
		return Value{}, r.normalizeError(ref.Provider, req, err)
	}
	if !value.ExpiresAt.IsZero() && !r.now().Before(value.ExpiresAt) {
		return Value{}, providerError(ref.Provider, req, ErrExpired, "secret expired", nil)
	}
	return value, nil
}

// CheckProvider 在统一超时下检查单个 provider 的健康/配置。
func (r *Resolver) CheckProvider(ctx context.Context, name string) error {
	if r == nil {
		return providerError(name, Request{}, ErrUnknownProvider, "resolver is nil", nil)
	}
	provider, ok := r.providers[name]
	if !ok {
		return providerError(name, Request{}, ErrUnknownProvider, "provider is not configured", nil)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	callCtx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	if err := provider.Check(callCtx); err != nil {
		return r.normalizeError(name, Request{}, err)
	}
	return nil
}

// normalizeError 保证 provider 返回的错误不会泄漏任意文本或密钥值。
func (r *Resolver) normalizeError(provider string, req Request, err error) error {
	if err == nil {
		return nil
	}
	if pe, ok := errors.AsType[*ProviderError](err); ok {
		// 保留内部 Sentinel 分类，但错误文本只使用固定短语，避免外部实现把
		// 密钥值/响应正文塞进 Detail 后经错误链泄漏。
		return &ProviderError{
			Provider: provider,
			Name:     req.Name,
			Version:  req.Version,
			Kind:     pe.Kind,
			Detail:   fixedProviderDetail(pe.Kind),
			Cause:    pe.Cause,
		}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return providerError(provider, req, ErrTimeout, "context deadline exceeded", context.DeadlineExceeded)
	}
	if errors.Is(err, context.Canceled) {
		return providerError(provider, req, context.Canceled, "context canceled", nil)
	}
	switch {
	case errors.Is(err, ErrNotFound):
		return providerError(provider, req, ErrNotFound, "not found", nil)
	case errors.Is(err, ErrDenied):
		return providerError(provider, req, ErrDenied, "access denied", nil)
	case errors.Is(err, ErrExpired):
		return providerError(provider, req, ErrExpired, "secret expired", nil)
	case errors.Is(err, ErrTooLarge):
		return providerError(provider, req, ErrTooLarge, "value exceeds size limit", nil)
	case errors.Is(err, ErrTimeout):
		return providerError(provider, req, ErrTimeout, "provider timeout", nil)
	case errors.Is(err, ErrInvalidProviderConfig):
		return providerError(provider, req, ErrInvalidProviderConfig, "invalid provider config", nil)
	default:
		// 外部自定义错误文本可能含敏感信息：只保留不可用分类。
		return providerError(provider, req, ErrUnavailable, "provider error", nil)
	}
}

func fixedProviderDetail(kind error) string {
	switch {
	case errors.Is(kind, ErrNotFound):
		return "not found"
	case errors.Is(kind, ErrExpired):
		return "secret expired"
	case errors.Is(kind, ErrDenied):
		return "access denied"
	case errors.Is(kind, ErrTooLarge):
		return "value exceeds size limit"
	case errors.Is(kind, ErrTimeout):
		return "provider timeout"
	case errors.Is(kind, ErrInvalidProviderConfig):
		return "invalid provider config"
	case errors.Is(kind, context.Canceled):
		return "context canceled"
	default:
		return "provider unavailable"
	}
}

// ResolveString 解析引用并返回字符串值。
func (r *Resolver) ResolveString(ctx context.Context, raw string) (string, error) {
	v, err := r.Resolve(ctx, raw)
	if err != nil {
		return "", err
	}
	return v.Value, nil
}

// ResolveErrorPath 为配置路径错误提供统一包装；不包含引用原文或值。
func ResolveErrorPath(path string, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, ErrMalformedRef) {
		return fmt.Errorf("config: %s: malformed secret reference (expected secret:<provider>/<name>[@<version>])", path)
	}
	if pe, ok := errors.AsType[*ProviderError](err); ok {
		ref := pe.Provider
		if pe.Name != "" {
			ref += "/" + pe.Name
			if pe.Version != "" {
				ref += "@" + pe.Version
			}
		}
		return fmt.Errorf("config: %s: secret:%s: %v", path, ref, pe.Kind)
	}
	if errors.Is(err, context.Canceled) {
		return fmt.Errorf("config: %s: secret resolution canceled", path)
	}
	return fmt.Errorf("config: %s: secret resolution failed", path)
}
