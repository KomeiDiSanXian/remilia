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

	"github.com/KomeiDiSanXian/remilia/v2/internal/httpguard"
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

// errEgressRedirect 标记默认客户端的重定向策略拒绝；对调用方只暴露固定原因，
// 不包含目标 URL/Location/签名密钥，避免进入日志或 DLQ。
var errEgressRedirect = errors.New("egress: redirect rejected")

// redirectPolicyError 保存默认重定向策略的固定拒绝原因（不含任何 URL/Location）。
type redirectPolicyError struct {
	reason string
}

// Error 实现 error。
func (e *redirectPolicyError) Error() string {
	if e == nil || e.reason == "" {
		return errEgressRedirect.Error()
	}
	return errEgressRedirect.Error() + ": " + e.reason
}

// Unwrap 返回哨兵错误，便于 errors.Is 分类。
func (e *redirectPolicyError) Unwrap() error { return errEgressRedirect }

// newDefaultHTTPClient 构造默认 webhook 客户端：复用连接池并强制执行安全的
// 重定向策略（见 checkEgressRedirect）。单次请求超时仍由 Dispatcher 通过
// context 控制。
func newDefaultHTTPClient() *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			Proxy:               http.ProxyFromEnvironment,
			DialContext:         (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
			TLSHandshakeTimeout: 5 * time.Second,
			MaxIdleConns:        16,
			MaxIdleConnsPerHost: 4,
			IdleConnTimeout:     90 * time.Second,
			ForceAttemptHTTP2:   true,
		},
		CheckRedirect: checkEgressRedirect,
	}
}

// checkEgressRedirect 对每一跳重定向执行端点与同源校验（#562）：
//   - 只允许 https，或显式回环地址的 http；禁止 userinfo/非 http(s)；
//   - 只允许与初始/每个已访问跳同源（scheme、host、有效端口一致），
//     拒绝跨主机/跨端口/HTTPS→HTTP 降级与重定向循环；
//   - 最多 10 跳；
//   - 拒绝会改写 POST 方法或丢弃签名请求体的 301/302/303，避免把签名 POST
//     变成无 body 的 GET 后误报成功；同源 307/308 保留方法、请求体与签名头。
//
// 拒绝前清空请求头，确保 X-Remilia-Signature/Delivery/Timestamp/Schema 等
// 签名头不会残留在待发送请求中；返回错误只含固定原因，不含 URL/Location。
func checkEgressRedirect(req *http.Request, via []*http.Request) error {
	reject := func(reason string) error {
		httpguard.ClearRequestHeaders(req)
		return &redirectPolicyError{reason: reason}
	}
	if req == nil || req.URL == nil {
		return reject("invalid redirect target")
	}
	if len(via) >= httpguard.MaxRedirects {
		return reject("too many redirects")
	}
	u := req.URL
	if u.Host == "" || u.Hostname() == "" || u.Opaque != "" {
		return reject("invalid redirect target")
	}
	if u.User != nil {
		return reject("redirect userinfo refused")
	}
	switch strings.ToLower(strings.TrimSpace(u.Scheme)) {
	case "https":
	case "http":
		if !httpguard.IsLoopbackHost(u.Hostname()) {
			return reject("non-loopback http redirect refused")
		}
	default:
		return reject("unsupported redirect scheme")
	}
	for _, previous := range via {
		if previous == nil || previous.URL == nil {
			return reject("invalid redirect chain")
		}
		if httpguard.IsHTTPSDowngrade(previous.URL, u) {
			return reject("https downgrade redirect refused")
		}
		if !httpguard.SameOrigin(previous.URL, u) {
			return reject("cross-origin/cross-host redirect refused")
		}
	}
	if len(via) > 0 {
		origin := via[0]
		if origin.Method != "" && !strings.EqualFold(req.Method, origin.Method) {
			return reject("method-changing redirect refused")
		}
		if strings.EqualFold(origin.Method, http.MethodPost) && origin.ContentLength > 0 && req.Body == nil {
			return reject("signed body not preserved")
		}
	}
	return nil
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
		h.http = newDefaultHTTPClient()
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
		var redirectErr *redirectPolicyError
		redirectRejected := errors.As(err, &redirectErr)
		// 去掉 net/url 包装里的完整 URL/Location，避免接收方地址（可能带临时
		// 查询参数）进入日志/DLQ。
		if urlErr, ok := errors.AsType[*url.Error](err); ok && urlErr.Err != nil {
			err = urlErr.Err
		}
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		if redirectRejected {
			reason := ""
			if redirectErr != nil {
				reason = redirectErr.reason
			}
			if resp != nil && resp.StatusCode >= 300 && resp.StatusCode < 400 {
				return &StatusError{
					Code:            resp.StatusCode,
					Status:          resp.Status,
					Redirect:        true,
					redirectReason:  reason,
					RetryAfterDelay: parseRetryAfter(resp.Header.Get("Retry-After"), h.now()),
				}
			}
			return &PermanentError{Err: &redirectPolicyError{reason: reason}}
		}
		// Go 在解析畸形 Location 时返回的错误包含原始 Location；统一替换为
		// 固定分类，避免其中的查询参数/凭据进入日志或 DLQ。
		if strings.Contains(err.Error(), "failed to parse Location header") {
			return &PermanentError{Err: &redirectPolicyError{reason: "malformed Location"}}
		}
		return &RetryableError{Err: fmt.Errorf("egress: post: %w", err)}
	}
	defer func() { _ = resp.Body.Close() }()
	// 只读取少量响应体并丢弃：接收方的错误正文可能包含敏感数据，不进入日志。
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 8<<10))
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return &StatusError{
			Code:            resp.StatusCode,
			Status:          resp.Status,
			Redirect:        true,
			RetryAfterDelay: parseRetryAfter(resp.Header.Get("Retry-After"), h.now()),
		}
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
// 3xx 中未被默认策略明确允许跟随的重定向（以及方法改写/循环/畸形 Location）
// 是不可重试错误，直接进入 DLQ；4xx（429 除外）同样不可重试；429 与 5xx 可重试。
type StatusError struct {
	Code            int
	Status          string
	RetryAfterDelay time.Duration
	// Redirect 标记 3xx 重定向响应被拒绝（未跟随或策略拒绝）。
	Redirect bool
	// redirectReason 是固定的安全拒绝原因，不包含 URL/Location/secret。
	redirectReason string
}

// Error 实现 error。
func (e *StatusError) Error() string {
	status := e.Status
	if status == "" {
		status = http.StatusText(e.Code)
	}
	if e.Redirect {
		if e.redirectReason != "" {
			return fmt.Sprintf("egress: redirect rejected: %s (receiver returned %d %s)", e.redirectReason, e.Code, status)
		}
		return fmt.Sprintf("egress: redirect rejected: receiver returned %d %s", e.Code, status)
	}
	return fmt.Sprintf("egress: receiver returned %d %s", e.Code, status)
}

// Retryable 报告该状态码是否值得重试。
func (e *StatusError) Retryable() bool {
	if e.Code >= 300 && e.Code < 400 {
		return false
	}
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
