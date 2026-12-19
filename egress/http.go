package egress

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// HTTPDoer 是 *http.Client 的最小接口，便于测试注入。
type HTTPDoer interface {
	Do(req *http.Request) (*http.Response, error)
}

// httpClientProvider 让 Option 与 HTTPConfig 共用同一份客户端配置。
type httpClientProvider struct {
	client HTTPDoer
}

// HTTPConfig 是 HTTP webhook Sink 的配置。
//
// 单次请求超时由 Dispatcher 按订阅的 timeout 通过 context 控制。
type HTTPConfig struct {
	URL    string
	Secret string
	Client HTTPDoer
	// Now 是签名时间源；nil 时使用 time.Now。
	Now func() time.Time
}

// HTTP 把信封 POST 到订阅 URL。
//
// 一次 Deliver 只尝试一次，重试/退避由 Dispatcher 统一负责，这样指标、
// 死信与关闭语义只有一份实现。
type HTTP struct {
	cfg    HTTPConfig
	now    func() time.Time
	own    bool
	http   HTTPDoer
	secret atomic.Value // string；支持热重载密钥轮换（#429）
}

// NewHTTP 构造 HTTP Sink；URL 必须是 https 或回环 http。
func NewHTTP(cfg HTTPConfig) (*HTTP, error) {
	if err := validateWebhookURL(cfg.URL); err != nil {
		return nil, err
	}
	if strings.TrimSpace(cfg.Secret) == "" {
		return nil, errors.New("egress: http sink secret is required")
	}
	h := &HTTP{cfg: cfg, now: cfg.Now}
	h.secret.Store(cfg.Secret)
	if h.now == nil {
		h.now = time.Now
	}
	h.http = cfg.Client
	if h.http == nil {
		h.http = &http.Client{
			Transport: &http.Transport{
				Proxy:               http.ProxyFromEnvironment,
				DialContext:         (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
				TLSHandshakeTimeout: 5 * time.Second,
				MaxIdleConns:        16,
				MaxIdleConnsPerHost: 4,
				IdleConnTimeout:     90 * time.Second,
				ForceAttemptHTTP2:   true,
			},
		}
		h.own = true
	}
	return h, nil
}

// UpdateSecret 原子替换 HMAC 密钥，供配置热加载轮换使用（#429）。
func (h *HTTP) UpdateSecret(secret string) error {
	if h == nil {
		return errors.New("egress: nil http sink")
	}
	if strings.TrimSpace(secret) == "" {
		return errors.New("egress: http sink secret is required")
	}
	h.secret.Store(secret)
	return nil
}

// Deliver 发送一次带签名的 POST；2xx 视为成功，其余按状态码分类。
func (h *HTTP) Deliver(ctx context.Context, d Delivery) error {
	timestamp := strconv.FormatInt(h.now().Unix(), 10)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.cfg.URL, bytes.NewReader(d.Body))
	if err != nil {
		return &PermanentError{Err: fmt.Errorf("egress: build request: %w", err)}
	}
	secret, _ := h.secret.Load().(string)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", fmt.Sprintf("remilia-egress/%d", d.Envelope.Schema))
	req.Header.Set(HeaderTimestamp, timestamp)
	req.Header.Set(HeaderSignature, Sign(secret, timestamp, d.Body))
	req.Header.Set(HeaderEvent, string(d.Envelope.Type)+"."+d.Envelope.Kind)
	req.Header.Set(HeaderDelivery, d.Envelope.ID)
	req.Header.Set(HeaderSchema, strconv.FormatUint(uint64(d.Envelope.Schema), 10))

	resp, err := h.http.Do(req)
	if err != nil {
		// 去掉 net/url 包装里的完整 URL，避免接收方地址（可能带临时查询参数）
		// 进入日志/DLQ。
		if urlErr, ok := errors.AsType[*url.Error](err); ok {
			err = urlErr.Err
		}
		return &RetryableError{Err: fmt.Errorf("egress: post: %w", err)}
	}
	defer func() { _ = resp.Body.Close() }()
	// 只读取少量响应体并丢弃：接收方的错误正文可能包含敏感数据，不进入日志。
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 8<<10))
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	return &StatusError{
		Code:            resp.StatusCode,
		Status:          resp.Status,
		RetryAfterDelay: parseRetryAfter(resp.Header.Get("Retry-After"), h.now()),
	}
}

// Close 关闭自建客户端的空闲连接；共享客户端不会被关闭。
func (h *HTTP) Close(context.Context) error {
	if h.own {
		if client, ok := h.http.(*http.Client); ok {
			client.CloseIdleConnections()
		}
	}
	return nil
}

// StatusError 是接收方返回的非 2xx 响应。
//
// 4xx（429 除外）是不可重试错误，直接进入 DLQ；429 与 5xx 可重试。
type StatusError struct {
	Code            int
	Status          string
	RetryAfterDelay time.Duration
}

// Error 实现 error。
func (e *StatusError) Error() string {
	status := e.Status
	if status == "" {
		status = http.StatusText(e.Code)
	}
	return fmt.Sprintf("egress: receiver returned %d %s", e.Code, status)
}

// Retryable 报告该状态码是否值得重试。
func (e *StatusError) Retryable() bool {
	return e.Code == http.StatusTooManyRequests || e.Code >= 500
}

// RetryAfter 返回接收方建议的等待时间（Retry-After 头）。
func (e *StatusError) RetryAfter() time.Duration { return e.RetryAfterDelay }

// parseRetryAfter 解析秒数或 HTTP 日期格式的 Retry-After。
func parseRetryAfter(value string, now time.Time) time.Duration {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0
	}
	if seconds, err := strconv.Atoi(value); err == nil {
		if seconds <= 0 {
			return 0
		}
		return time.Duration(seconds) * time.Second
	}
	if at, err := http.ParseTime(value); err == nil {
		if delay := at.Sub(now); delay > 0 {
			return delay
		}
	}
	return 0
}
