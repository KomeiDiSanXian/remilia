package wasm

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

const (
	// DefaultHTTPMaxRequestBytes 是受控 HTTP 请求体的默认上限（64 KiB）。
	DefaultHTTPMaxRequestBytes int64 = 64 << 10
	// DefaultHTTPMaxResponseBytes 是受控 HTTP 响应体的默认上限（256 KiB）。
	DefaultHTTPMaxResponseBytes int64 = 256 << 10
	// DefaultHTTPTimeout 是单次受控 HTTP 请求的默认超时。
	DefaultHTTPTimeout = 5 * time.Second

	maxHTTPHeaders       = 64
	maxHTTPHeaderValue   = 1024
	maxHTTPHeaderBytes   = 32 << 10
	maxHTTPRequestHeader = 32
)

// HTTPDoer 是受控 HTTP 客户端的最小接口，便于测试注入。
type HTTPDoer interface {
	Do(req *http.Request) (*http.Response, error)
}

// HTTPPolicy 是 WASM 插件 HTTP 能力的宿主侧策略（#424）。
//
// 默认安全值：仅 https、仅 GET、无自定义 header、请求 64 KiB、响应 256 KiB、
// 超时 5s；AllowedHosts 为空时拒绝所有目标主机。Secrets 将 guest 可引用的
// 秘密名映射到真实值，真实值只由宿主注入请求头，永不写入 guest 结果/日志/错误。
type HTTPPolicy struct {
	AllowedHosts     []string
	AllowedSchemes   []string
	AllowedMethods   []string
	AllowedHeaders   []string
	MaxRequestBytes  int64
	MaxResponseBytes int64
	Timeout          time.Duration
	Secrets          map[string]string
}

func normalizedHTTPPolicy(policy HTTPPolicy) HTTPPolicy {
	out := HTTPPolicy{
		AllowedHosts:     trimLowerList(policy.AllowedHosts),
		AllowedSchemes:   trimLowerList(policy.AllowedSchemes),
		AllowedMethods:   trimUpperList(policy.AllowedMethods),
		AllowedHeaders:   trimLowerList(policy.AllowedHeaders),
		MaxRequestBytes:  policy.MaxRequestBytes,
		MaxResponseBytes: policy.MaxResponseBytes,
		Timeout:          policy.Timeout,
	}
	if len(out.AllowedSchemes) == 0 {
		out.AllowedSchemes = []string{"https"}
	}
	if len(out.AllowedMethods) == 0 {
		out.AllowedMethods = []string{"GET"}
	}
	if out.MaxRequestBytes <= 0 {
		out.MaxRequestBytes = DefaultHTTPMaxRequestBytes
	}
	if out.MaxResponseBytes <= 0 {
		out.MaxResponseBytes = DefaultHTTPMaxResponseBytes
	}
	if out.Timeout <= 0 {
		out.Timeout = DefaultHTTPTimeout
	}
	if len(policy.Secrets) > 0 {
		out.Secrets = make(map[string]string, len(policy.Secrets))
		for name, value := range policy.Secrets {
			out.Secrets[strings.TrimSpace(name)] = value
		}
	}
	return out
}

func trimLowerList(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, 0, len(in))
	for _, item := range in {
		if v := strings.ToLower(strings.TrimSpace(item)); v != "" {
			out = append(out, v)
		}
	}
	return out
}

func trimUpperList(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, 0, len(in))
	for _, item := range in {
		if v := strings.ToUpper(strings.TrimSpace(item)); v != "" {
			out = append(out, v)
		}
	}
	return out
}

func validateHTTPPolicy(policy HTTPPolicy) error {
	for _, host := range policy.AllowedHosts {
		if host == "" || strings.ContainsAny(host, " /\\?#@") {
			return fmt.Errorf("%w: invalid http allowed_hosts entry %q", ErrInvalidOptions, host)
		}
	}
	for _, scheme := range policy.AllowedSchemes {
		if scheme != "http" && scheme != "https" {
			return fmt.Errorf("%w: unsupported http allowed_schemes entry %q (want http|https)", ErrInvalidOptions, scheme)
		}
	}
	for _, method := range policy.AllowedMethods {
		if !validHTTPToken(method) {
			return fmt.Errorf("%w: invalid http allowed_methods entry %q", ErrInvalidOptions, method)
		}
	}
	for _, header := range policy.AllowedHeaders {
		if !validHTTPToken(header) || forbiddenGuestHeader(header) {
			return fmt.Errorf("%w: invalid http allowed_headers entry %q", ErrInvalidOptions, header)
		}
	}
	if policy.MaxRequestBytes <= 0 || policy.MaxResponseBytes <= 0 || policy.Timeout <= 0 {
		return fmt.Errorf("%w: http max sizes/timeout must be positive", ErrInvalidOptions)
	}
	for name, value := range policy.Secrets {
		if !validSecretName(name) {
			return fmt.Errorf("%w: invalid http secret name %q", ErrInvalidOptions, name)
		}
		if value == "" || strings.ContainsAny(value, "\r\n") {
			return fmt.Errorf("%w: http secret %q has an invalid value", ErrInvalidOptions, name)
		}
	}
	return nil
}

func validHTTPToken(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' {
			continue
		}
		switch c {
		case '!', '#', '$', '%', '&', '\'', '*', '+', '-', '.', '^', '_', '`', '|', '~':
			continue
		default:
			return false
		}
	}
	return true
}

func validSecretName(name string) bool {
	if name == "" || len(name) > 64 {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-' || c == '.' {
			continue
		}
		return false
	}
	return true
}

func forbiddenGuestHeader(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "host", "content-length", "transfer-encoding", "connection", "proxy-connection", "upgrade", "te", "trailer":
		return true
	default:
		return false
	}
}

func newSafeHTTPClient() *http.Client {
	transport := &http.Transport{
		// 不允许通过环境代理绕过目标 allowlist。
		Proxy: nil,
		DialContext: (&net.Dialer{
			Timeout:   5 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		TLSHandshakeTimeout: 5 * time.Second,
		MaxIdleConns:        8,
		MaxIdleConnsPerHost: 2,
		IdleConnTimeout:     30 * time.Second,
		ForceAttemptHTTP2:   true,
	}
	return &http.Client{
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			// 不跟随重定向，避免 30x 把请求带出 allowlist。
			return http.ErrUseLastResponse
		},
	}
}

type httpHostAuth struct {
	Secret string `json:"secret"`
	Header string `json:"header,omitempty"`
	Prefix string `json:"prefix,omitempty"`
}

type httpHostRequest struct {
	Method    string            `json:"method"`
	URL       string            `json:"url"`
	Headers   map[string]string `json:"headers,omitempty"`
	Body      string            `json:"body,omitempty"`
	TimeoutMS int64             `json:"timeout_ms,omitempty"`
	Auth      *httpHostAuth     `json:"auth,omitempty"`
}

type httpHostResponse struct {
	Status     int               `json:"status"`
	Headers    map[string]string `json:"headers,omitempty"`
	Body       string            `json:"body,omitempty"`
	BodyBase64 string            `json:"body_base64,omitempty"`
}

func (p *Plugin) handleHTTP(ctx context.Context, raw []byte) (any, *HostError) {
	policy := p.httpPolicy
	var req httpHostRequest
	if err := jsonx.Unmarshal(raw, &req); err != nil {
		return nil, p.hostError(HostErrInvalidArgument, plugin.CapabilityHTTP, "decode http request: "+err.Error())
	}
	method := strings.ToUpper(strings.TrimSpace(req.Method))
	if method == "" {
		method = http.MethodGet
	}
	if !validHTTPToken(method) {
		return nil, p.hostError(HostErrInvalidArgument, plugin.CapabilityHTTP, "invalid http method")
	}
	if !containsFold(policy.AllowedMethods, method) {
		return nil, p.hostError(HostErrDenied, plugin.CapabilityHTTP, "http method is not allowlisted")
	}

	parsed, err := url.Parse(req.URL)
	if err != nil || parsed == nil || parsed.Scheme == "" || parsed.Host == "" || parsed.Opaque != "" {
		return nil, p.hostError(HostErrInvalidArgument, plugin.CapabilityHTTP, "invalid http url")
	}
	if parsed.User != nil {
		return nil, p.hostError(HostErrDenied, plugin.CapabilityHTTP, "http url credentials are not allowed")
	}
	scheme := strings.ToLower(parsed.Scheme)
	if !containsFold(policy.AllowedSchemes, scheme) {
		return nil, p.hostError(HostErrDenied, plugin.CapabilityHTTP, "http scheme is not allowlisted")
	}
	if !hostAllowlisted(parsed, policy.AllowedHosts) {
		return nil, p.hostError(HostErrDenied, plugin.CapabilityHTTP, "http host is not allowlisted")
	}

	if len(req.Headers) > maxHTTPRequestHeader {
		return nil, p.hostError(HostErrLimitExceeded, plugin.CapabilityHTTP, "too many http request headers")
	}
	if int64(len(req.Body)) > policy.MaxRequestBytes {
		return nil, p.hostError(HostErrLimitExceeded, plugin.CapabilityHTTP, fmt.Sprintf("http request body %d bytes exceeds limit %d", len(req.Body), policy.MaxRequestBytes))
	}
	headerBytes := 0
	type headerPair struct{ name, value string }
	headers := make([]headerPair, 0, len(req.Headers))
	for name, value := range req.Headers {
		trimmed := strings.TrimSpace(name)
		if !validHTTPToken(trimmed) || forbiddenGuestHeader(trimmed) {
			return nil, p.hostError(HostErrInvalidArgument, plugin.CapabilityHTTP, "invalid http request header name")
		}
		if strings.ContainsAny(value, "\r\n") {
			return nil, p.hostError(HostErrInvalidArgument, plugin.CapabilityHTTP, "invalid http request header value")
		}
		if !containsFold(policy.AllowedHeaders, strings.ToLower(trimmed)) {
			return nil, p.hostError(HostErrDenied, plugin.CapabilityHTTP, "http request header is not allowlisted")
		}
		headerBytes += len(trimmed) + len(value)
		if headerBytes > int(policy.MaxRequestBytes)+maxHTTPHeaderBytes {
			return nil, p.hostError(HostErrLimitExceeded, plugin.CapabilityHTTP, "http request headers exceed limit")
		}
		headers = append(headers, headerPair{name: trimmed, value: value})
	}
	sort.Slice(headers, func(i, j int) bool { return headers[i].name < headers[j].name })

	authHeader, authValue := "", ""
	if req.Auth != nil {
		name := strings.TrimSpace(req.Auth.Secret)
		secret, ok := policy.Secrets[name]
		if name == "" || !ok {
			return nil, p.hostError(HostErrDenied, plugin.CapabilityHTTP, "http secret reference is not allowed")
		}
		header := strings.TrimSpace(req.Auth.Header)
		if header == "" {
			header = "Authorization"
		}
		if !validHTTPToken(header) || forbiddenGuestHeader(header) {
			return nil, p.hostError(HostErrInvalidArgument, plugin.CapabilityHTTP, "invalid http auth header name")
		}
		prefix := req.Auth.Prefix
		if prefix == "" && strings.EqualFold(header, "Authorization") {
			prefix = "Bearer "
		}
		if strings.ContainsAny(prefix, "\r\n") {
			return nil, p.hostError(HostErrInvalidArgument, plugin.CapabilityHTTP, "invalid http auth prefix")
		}
		authHeader = header
		authValue = prefix + secret
	}

	timeout := policy.Timeout
	if req.TimeoutMS < 0 {
		return nil, p.hostError(HostErrInvalidArgument, plugin.CapabilityHTTP, "timeout_ms must be >= 0")
	}
	if req.TimeoutMS > 0 {
		requested := time.Duration(req.TimeoutMS) * time.Millisecond
		if requested < timeout {
			timeout = requested
		}
	}
	ctx = normalizeHostContext(ctx)
	if err := ctx.Err(); err != nil {
		return nil, stateContextError(ctx, err)
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	httpReq, err := http.NewRequestWithContext(reqCtx, method, parsed.String(), bytes.NewReader([]byte(req.Body)))
	if err != nil {
		return nil, p.hostError(HostErrInvalidArgument, plugin.CapabilityHTTP, "build http request failed")
	}
	for _, h := range headers {
		httpReq.Header.Set(h.name, h.value)
	}
	if authHeader != "" {
		httpReq.Header.Set(authHeader, authValue)
	}
	p.stats.httpRequests.Add(1)
	client := p.httpClient
	if client == nil {
		client = newSafeHTTPClient()
	}
	resp, err := client.Do(httpReq)
	if err != nil {
		return nil, p.httpRequestError(ctx, reqCtx, err)
	}
	defer func() { _ = resp.Body.Close() }()
	limit := policy.MaxResponseBytes
	data, readErr := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if readErr != nil {
		return nil, p.httpRequestError(ctx, reqCtx, readErr)
	}
	if int64(len(data)) > limit {
		return nil, p.hostError(HostErrLimitExceeded, plugin.CapabilityHTTP, fmt.Sprintf("http response body exceeds limit %d", limit))
	}
	data = p.redactBytes(data)
	out := httpHostResponse{Status: resp.StatusCode}
	if len(resp.Header) > 0 {
		names := make([]string, 0, len(resp.Header))
		for name := range resp.Header {
			names = append(names, name)
		}
		sort.Strings(names)
		if len(names) > maxHTTPHeaders {
			names = names[:maxHTTPHeaders]
		}
		headersOut := make(map[string]string, len(names))
		total := 0
		for _, name := range names {
			value := truncateUTF8(p.redactString(strings.Join(resp.Header.Values(name), ", ")), maxHTTPHeaderValue)
			total += len(name) + len(value)
			if total > maxHTTPHeaderBytes {
				break
			}
			headersOut[name] = value
		}
		if len(headersOut) > 0 {
			out.Headers = headersOut
		}
	}
	if utf8.Valid(data) {
		out.Body = string(data)
	} else {
		out.BodyBase64 = base64.StdEncoding.EncodeToString(data)
	}
	return out, nil
}

func (p *Plugin) httpRequestError(ctx, reqCtx context.Context, err error) *HostError {
	switch {
	case errors.Is(err, context.DeadlineExceeded), errors.Is(reqCtx.Err(), context.DeadlineExceeded):
		return p.hostError(HostErrTimeout, plugin.CapabilityHTTP, "http request timed out")
	case errors.Is(err, context.Canceled), errors.Is(ctx.Err(), context.Canceled):
		return p.hostError(HostErrCanceled, plugin.CapabilityHTTP, "http request canceled")
	default:
		if urlErr, ok := errors.AsType[*url.Error](err); ok {
			err = urlErr.Err
		}
		return p.hostError(HostErrUnavailable, plugin.CapabilityHTTP, "http request failed: "+err.Error())
	}
}

func (p *Plugin) redactBytes(data []byte) []byte {
	if p == nil || len(p.secretValues) == 0 || len(data) == 0 {
		return data
	}
	const replacement = "[REDACTED]"
	for _, secret := range p.secretValues {
		if secret == "" {
			continue
		}
		data = bytes.ReplaceAll(data, []byte(secret), []byte(replacement))
	}
	return data
}

func hostAllowlisted(u *url.URL, allowed []string) bool {
	if u == nil {
		return false
	}
	hostname := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	hostport := strings.ToLower(u.Host)
	for _, raw := range allowed {
		entry := strings.ToLower(strings.TrimSpace(raw))
		if entry == "" {
			continue
		}
		if strings.Contains(entry, ":") {
			if entry == hostport {
				return true
			}
			continue
		}
		if entry == hostname {
			return true
		}
	}
	return false
}

func containsFold(list []string, value string) bool {
	for _, item := range list {
		if strings.EqualFold(item, value) {
			return true
		}
	}
	return false
}
