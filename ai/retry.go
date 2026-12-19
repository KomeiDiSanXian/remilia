package ai

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	defaultRetryMaxAttempts   = 3
	defaultRetryBaseDelay     = 200 * time.Millisecond
	defaultRetryMaxDelay      = 5 * time.Second
	defaultRetryMaxRetryAfter = 30 * time.Second
)

// RetryPolicy 是 Provider 瞬态错误重试策略。
//
// 仅对 IsTransientError 分类为瞬态的错误重试；非瞬态错误、上下文取消/超时
// 立即返回；最多尝试 MaxAttempts 次（含首次）。退避从 BaseDelay 翻倍并受
// MaxDelay 上限约束；429/503 携带的 Retry-After 优先于退避，但超过
// MaxRetryAfter 时不重试（直接返回原错误，尊重上游冷却窗口）。
type RetryPolicy struct {
	MaxAttempts   int
	BaseDelay     time.Duration
	MaxDelay      time.Duration
	MaxRetryAfter time.Duration
	// Sleep 可注入确定性等待（测试使用）；返回 ctx 错误表示取消。nil 使用
	// 生产计时器 + ctx.Done 选择。
	Sleep func(ctx context.Context, d time.Duration) error
}

// DefaultRetryPolicy 返回默认策略。
func DefaultRetryPolicy() RetryPolicy {
	return RetryPolicy{
		MaxAttempts:   defaultRetryMaxAttempts,
		BaseDelay:     defaultRetryBaseDelay,
		MaxDelay:      defaultRetryMaxDelay,
		MaxRetryAfter: defaultRetryMaxRetryAfter,
	}
}

// NormalizeRetryPolicy 填充默认值并校验上下界。
func NormalizeRetryPolicy(policy RetryPolicy) (RetryPolicy, error) {
	out := policy
	if out.MaxAttempts == 0 {
		out.MaxAttempts = defaultRetryMaxAttempts
	}
	if out.BaseDelay == 0 {
		out.BaseDelay = defaultRetryBaseDelay
	}
	if out.MaxDelay == 0 {
		out.MaxDelay = defaultRetryMaxDelay
	}
	if out.MaxRetryAfter == 0 {
		out.MaxRetryAfter = defaultRetryMaxRetryAfter
	}
	switch {
	case out.MaxAttempts < 1 || out.MaxAttempts > 5:
		return RetryPolicy{}, fmt.Errorf("%w: retry max_attempts must be in [1, 5], got %d", ErrInvalidRequest, out.MaxAttempts)
	case out.BaseDelay < 0 || out.BaseDelay > 10*time.Second:
		return RetryPolicy{}, fmt.Errorf("%w: retry base_delay must be in [0, 10s], got %s", ErrInvalidRequest, out.BaseDelay)
	case out.MaxDelay < out.BaseDelay || out.MaxDelay > 60*time.Second:
		return RetryPolicy{}, fmt.Errorf("%w: retry max_delay must be in [base_delay, 60s], got %s", ErrInvalidRequest, out.MaxDelay)
	case out.MaxRetryAfter < 0 || out.MaxRetryAfter > 5*time.Minute:
		return RetryPolicy{}, fmt.Errorf("%w: retry max_retry_after must be in [0, 5m], got %s", ErrInvalidRequest, out.MaxRetryAfter)
	}
	return out, nil
}

// WaitRetry 使用生产计时器等待 d，并响应 ctx 取消。
func WaitRetry(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// RetryDelay 返回第 attempt 次失败（从 0 开始）后的等待时间。retryAfter 来自
// 上游 Retry-After；若超过 MaxRetryAfter 返回 shouldRetry=false。
func (p RetryPolicy) RetryDelay(attempt int, retryAfter time.Duration) (time.Duration, bool) {
	if attempt < 0 {
		attempt = 0
	}
	delay := p.BaseDelay
	for i := 0; i < attempt; i++ {
		if delay >= p.MaxDelay/2 {
			delay = p.MaxDelay
			break
		}
		delay *= 2
	}
	if delay > p.MaxDelay {
		delay = p.MaxDelay
	}
	if retryAfter > 0 {
		if p.MaxRetryAfter > 0 && retryAfter > p.MaxRetryAfter {
			return 0, false
		}
		if retryAfter > delay {
			delay = retryAfter
		}
	}
	if delay < 0 {
		delay = 0
	}
	return delay, true
}

// IsTransientError 对 Provider 错误分类，只有明确瞬态的错误返回 true。
//
// 非瞬态：nil、context.Canceled/DeadlineExceeded、HTTP 400/401/403/404/409/422
// 等 4xx（除 408/425/429）、解码/协议错误、普通哨兵错误。
// 瞬态：HTTP 408/425/429/500/502/503/504/529、ProviderError.Transient、
// 网络超时/临时错误、连接重置/意外 EOF/服务器无响应。
func IsTransientError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if providerErr, ok := errors.AsType[*ProviderError](err); ok {
		if providerErr.Transient {
			return true
		}
		switch providerErr.Status {
		case http.StatusRequestTimeout, // 408
			http.StatusTooEarly,            // 425
			http.StatusTooManyRequests,     // 429
			http.StatusInternalServerError, // 500
			http.StatusBadGateway,          // 502
			http.StatusServiceUnavailable,  // 503
			http.StatusGatewayTimeout,      // 504
			529:                            // Anthropic overloaded
			return true
		default:
			return false
		}
	}
	if errors.Is(err, ErrUnsupportedCapability) || errors.Is(err, ErrInvalidRequest) ||
		errors.Is(err, ErrInvalidContent) || errors.Is(err, ErrStreamProtocol) ||
		errors.Is(err, ErrRawMediaNotAllowed) || errors.Is(err, ErrMediaReferenceMissing) {
		return false
	}
	if netErr, ok := errors.AsType[net.Error](err); ok {
		if netErr.Timeout() {
			return true
		}
		if temporary, ok := any(netErr).(interface{ Temporary() bool }); ok && temporary.Temporary() {
			return true
		}
	}
	if errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, syscall.EPIPE) {
		return true
	}
	return false
}

// parseRetryAfter 解析 Retry-After（秒数或 HTTP-date）；无效/过去返回 0。
func parseRetryAfter(raw string, now func() time.Time) time.Duration {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0
	}
	if seconds, err := strconv.ParseFloat(raw, 64); err == nil {
		if seconds <= 0 || seconds > 24*60*60 {
			return 0
		}
		return time.Duration(seconds * float64(time.Second))
	}
	parsed, err := http.ParseTime(raw)
	if err != nil {
		return 0
	}
	if now == nil {
		now = time.Now
	}
	delay := parsed.Sub(now())
	if delay <= 0 {
		return 0
	}
	return delay
}

// ResilientProvider 为 Provider 增加瞬态错误重试与可选 fallback。
//
// 它是 Provider 包装器：只重试模型调用本身，不执行工具；内置工具循环在
// Provider 调用成功后每轮执行一次工具，因此重试不会重复执行已执行的工具。
// 流式调用只在尚未回调任何增量前重试/fallback，已经输出部分内容后失败直接
// 返回错误，避免重复内容。能力矩阵沿用 primary；fallback 仅在 primary 瞬态
// 错误耗尽后尝试，并在调用前重新做能力/内容校验。
type ResilientProvider struct {
	primary  Provider
	fallback Provider
	policy   RetryPolicy
}

// NewRetryProvider 包装 Provider 使用重试策略（无 fallback）。
func NewRetryProvider(primary Provider, policy RetryPolicy) (*ResilientProvider, error) {
	return NewResilientProvider(primary, nil, policy)
}

// NewResilientProvider 包装 primary 与可选 fallback。primary 必填。
func NewResilientProvider(primary, fallback Provider, policy RetryPolicy) (*ResilientProvider, error) {
	if primary == nil {
		return nil, errors.New("ai: resilient provider requires primary provider")
	}
	normalized, err := NormalizeRetryPolicy(policy)
	if err != nil {
		return nil, err
	}
	if normalized.Sleep == nil {
		normalized.Sleep = WaitRetry
	}
	return &ResilientProvider{primary: primary, fallback: fallback, policy: normalized}, nil
}

// ProviderName 实现 NamedProvider。
func (p *ResilientProvider) ProviderName() string {
	if p == nil || p.primary == nil {
		return "provider"
	}
	return ProviderNameOf(p.primary)
}

// Capabilities 实现 CapabilityProvider：沿用 primary 的能力矩阵。
func (p *ResilientProvider) Capabilities() ProviderCapabilities {
	if p == nil || p.primary == nil {
		return ProviderCapabilities{}
	}
	return CapabilitiesOf(p.primary)
}

// ListModels 转发 primary 的模型列表能力。
func (p *ResilientProvider) ListModels(ctx context.Context) ([]ModelInfo, error) {
	if p == nil || p.primary == nil {
		return nil, &CapabilityError{Provider: "provider", Capability: CapabilityModelListing, Detail: "provider is nil"}
	}
	return ListModels(ctx, p.primary)
}

// EmbedTexts 转发 primary 的内嵌嵌入能力。
func (p *ResilientProvider) EmbedTexts(ctx context.Context, req EmbedTextsRequest) (EmbedTextsResponse, error) {
	if p == nil || p.primary == nil {
		return EmbedTextsResponse{}, &CapabilityError{Provider: "provider", Capability: CapabilityEmbeddings, Detail: "provider is nil"}
	}
	return EmbedTexts(ctx, p.primary, req)
}

// Chat 实现 Provider：仅在瞬态错误上重试/fallback。
func (p *ResilientProvider) Chat(ctx context.Context, req Request) (Response, error) {
	if p == nil || p.primary == nil {
		return Response{}, errors.New("ai: resilient provider is not initialized")
	}
	if err := checkContext(ctx); err != nil {
		return Response{}, err
	}
	if err := ValidateRequestCapabilities(p.primary, req); err != nil {
		return Response{}, err
	}
	var lastErr error
	for attempt := 0; attempt < p.policy.MaxAttempts; attempt++ {
		if err := checkContext(ctx); err != nil {
			return Response{}, err
		}
		resp, err := p.primary.Chat(ctx, req)
		if err == nil {
			return resp, nil
		}
		if ctxErr := checkContext(ctx); ctxErr != nil {
			return Response{}, ctxErr
		}
		lastErr = err
		if !IsTransientError(err) {
			return Response{}, err
		}
		if attempt+1 >= p.policy.MaxAttempts {
			break
		}
		delay, ok := p.policy.RetryDelay(attempt, retryAfterOf(err))
		if !ok {
			return Response{}, err
		}
		if sleepErr := p.sleep(ctx, delay); sleepErr != nil {
			return Response{}, sleepErr
		}
	}
	if p.fallback == nil {
		return Response{}, lastErr
	}
	if ctxErr := checkContext(ctx); ctxErr != nil {
		return Response{}, ctxErr
	}
	if err := ValidateRequestCapabilities(p.fallback, req); err != nil {
		return Response{}, err
	}
	return p.fallback.Chat(ctx, req)
}

// Stream 实现 Provider：只有未发出任何增量时才会重试/fallback。
func (p *ResilientProvider) Stream(ctx context.Context, req Request, fn func(Delta) error) error {
	if p == nil || p.primary == nil {
		return errors.New("ai: resilient provider is not initialized")
	}
	if fn == nil {
		return errors.New("ai: stream callback is nil")
	}
	if err := checkContext(ctx); err != nil {
		return err
	}
	if err := ValidateStreamRequestCapabilities(p.primary, req); err != nil {
		return err
	}
	attemptStream := func(provider Provider) error {
		emitted := false
		var callbackErr error
		err := provider.Stream(ctx, req, func(delta Delta) error {
			emitted = true
			if callbackErr = fn(delta); callbackErr != nil {
				return callbackErr
			}
			return nil
		})
		if callbackErr != nil {
			return callbackErr
		}
		if err != nil && emitted {
			return &partialStreamError{err: err}
		}
		return err
	}
	var lastErr error
	for attempt := 0; attempt < p.policy.MaxAttempts; attempt++ {
		if err := checkContext(ctx); err != nil {
			return err
		}
		err := attemptStream(p.primary)
		if err == nil {
			return nil
		}
		if ctxErr := checkContext(ctx); ctxErr != nil {
			return ctxErr
		}
		if partialErr, ok := errors.AsType[*partialStreamError](err); ok {
			// 已有增量输出，不能重试/fallback 以免重复内容。
			return partialErr.err
		}
		lastErr = err
		if !IsTransientError(err) {
			return err
		}
		if attempt+1 >= p.policy.MaxAttempts {
			break
		}
		delay, ok := p.policy.RetryDelay(attempt, retryAfterOf(err))
		if !ok {
			return err
		}
		if sleepErr := p.sleep(ctx, delay); sleepErr != nil {
			return sleepErr
		}
	}
	if p.fallback == nil {
		return lastErr
	}
	if ctxErr := checkContext(ctx); ctxErr != nil {
		return ctxErr
	}
	if err := ValidateStreamRequestCapabilities(p.fallback, req); err != nil {
		return err
	}
	err := attemptStream(p.fallback)
	if partialErr, ok := errors.AsType[*partialStreamError](err); ok {
		return partialErr.err
	}
	return err
}

type partialStreamError struct {
	err error
}

func (e *partialStreamError) Error() string {
	if e == nil || e.err == nil {
		return "ai: stream failed after partial output"
	}
	return e.err.Error()
}

func (e *partialStreamError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.err
}

func (p *ResilientProvider) sleep(ctx context.Context, d time.Duration) error {
	if err := checkContext(ctx); err != nil {
		return err
	}
	if p.policy.Sleep != nil {
		if err := p.policy.Sleep(ctx, d); err != nil {
			return err
		}
	}
	return checkContext(ctx)
}

func retryAfterOf(err error) time.Duration {
	if providerErr, ok := errors.AsType[*ProviderError](err); ok {
		return providerErr.RetryAfter
	}
	return 0
}
