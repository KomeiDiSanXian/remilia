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
	"net/netip"
	"net/url"
	"slices"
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
	// AllowPrivateNetworks 显式允许目标解析到回环/私有/链路本地/ULA/CGNAT 等
	// 非公网地址（#683），默认 false（拒绝所有非公网地址）。即使为 true，
	// 多播/未指定/已知云元数据地址仍始终拒绝。不要在不可信插件上开启。
	AllowPrivateNetworks bool
}

func normalizedHTTPPolicy(policy HTTPPolicy) HTTPPolicy {
	out := HTTPPolicy{
		AllowedHosts:         trimLowerList(policy.AllowedHosts),
		AllowedSchemes:       trimLowerList(policy.AllowedSchemes),
		AllowedMethods:       trimUpperList(policy.AllowedMethods),
		AllowedHeaders:       trimLowerList(policy.AllowedHeaders),
		MaxRequestBytes:      policy.MaxRequestBytes,
		MaxResponseBytes:     policy.MaxResponseBytes,
		Timeout:              policy.Timeout,
		AllowPrivateNetworks: policy.AllowPrivateNetworks,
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

// HTTPResolveFunc 解析受控 HTTP 目标主机名为 IP 列表（测试/嵌入注入）。
type HTTPResolveFunc func(ctx context.Context, host string) ([]netip.Addr, error)

// HTTPDialFunc 在校验并固定目标 IP 后执行底层直连拨号（测试/嵌入注入）。
// address 始终是已校验的字面量 IP:port，而不是原始主机名。
type HTTPDialFunc func(ctx context.Context, network, address string) (net.Conn, error)

// errHTTPTargetResolveFailed 表示目标主机名解析失败或未返回地址；宿主对外只
// 返回安全分类，不回显解析器错误中的内部地址。
var errHTTPTargetResolveFailed = errors.New("wasm: http target resolution failed")

func defaultHTTPResolve(ctx context.Context, host string) ([]netip.Addr, error) {
	return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
}

type safeHTTPDialer struct {
	resolver     HTTPResolveFunc
	dial         HTTPDialFunc
	allowPrivate bool
}

func newSafeHTTPClient(policy HTTPPolicy, resolver HTTPResolveFunc, dial HTTPDialFunc) *http.Client {
	if resolver == nil {
		resolver = defaultHTTPResolve
	}
	if dial == nil {
		dialer := &net.Dialer{
			Timeout:   5 * time.Second,
			KeepAlive: 30 * time.Second,
		}
		dial = dialer.DialContext
	}
	d := &safeHTTPDialer{
		resolver:     resolver,
		dial:         dial,
		allowPrivate: policy.AllowPrivateNetworks,
	}
	transport := &http.Transport{
		// 不允许通过环境代理绕过目标 allowlist。
		Proxy:               nil,
		DialContext:         d.dialContext,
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

// dialContext 只把已校验的字面量 IP 交给底层拨号器，避免解析后再按主机名
// 二次解析造成 DNS rebinding。DNS 返回多条记录时要求全部通过 IP 策略。
func (d *safeHTTPDialer) dialContext(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, errHTTPTargetResolveFailed
	}
	addrs, err := resolveHTTPTargetAddrs(ctx, host, d.resolver)
	if err != nil {
		return nil, err
	}
	validated := make([]netip.Addr, 0, len(addrs))
	for _, addr := range addrs {
		if err := validateHTTPTargetAddr(addr, d.allowPrivate); err != nil {
			return nil, err
		}
		validated = append(validated, addr.Unmap())
	}
	var lastErr error
	for _, addr := range validated {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		pinned := net.JoinHostPort(addr.String(), port)
		conn, dialErr := d.dial(ctx, network, pinned)
		if dialErr == nil {
			return conn, nil
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		lastErr = dialErr
	}
	if lastErr == nil {
		return nil, errHTTPTargetResolveFailed
	}
	return nil, fmt.Errorf("dial target failed: %w", lastErr)
}

func resolveHTTPTargetAddrs(ctx context.Context, host string, resolver HTTPResolveFunc) ([]netip.Addr, error) {
	normalized := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if normalized == "" {
		return nil, errHTTPTargetResolveFailed
	}
	if addr, err := netip.ParseAddr(normalized); err == nil {
		if addr.Zone() != "" || !addr.IsValid() {
			return nil, fmt.Errorf("%w: scoped address", ErrHTTPTargetDenied)
		}
		return []netip.Addr{addr}, nil
	}
	if resolver == nil {
		resolver = defaultHTTPResolve
	}
	addrs, err := resolver(ctx, normalized)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, errHTTPTargetResolveFailed
	}
	if len(addrs) == 0 {
		return nil, errHTTPTargetResolveFailed
	}
	for _, addr := range addrs {
		if !addr.IsValid() {
			return nil, errHTTPTargetResolveFailed
		}
		if addr.Zone() != "" {
			return nil, fmt.Errorf("%w: scoped address", ErrHTTPTargetDenied)
		}
	}
	return addrs, nil
}

func validateHTTPTargetAddr(addr netip.Addr, allowPrivate bool) error {
	if !addr.IsValid() {
		return fmt.Errorf("%w: invalid address", ErrHTTPTargetDenied)
	}
	if addr.Zone() != "" {
		return fmt.Errorf("%w: scoped address", ErrHTTPTargetDenied)
	}
	addr = addr.Unmap()
	if isMetadataHTTPAddr(addr) {
		return fmt.Errorf("%w: metadata address", ErrHTTPTargetDenied)
	}
	if addr.IsUnspecified() || addr.IsMulticast() || addr.IsInterfaceLocalMulticast() || addr.IsLinkLocalMulticast() {
		return fmt.Errorf("%w: non-public address", ErrHTTPTargetDenied)
	}
	if !isNonPublicHTTPAddr(addr) {
		return nil
	}
	if allowPrivate && isPrivateOptInHTTPAddr(addr) {
		return nil
	}
	return fmt.Errorf("%w: non-public address", ErrHTTPTargetDenied)
}

func httpAddrInPrefix(addr netip.Addr, prefix string) bool {
	parsed, err := netip.ParsePrefix(prefix)
	if err != nil {
		return false
	}
	return parsed.Contains(addr)
}

// embeddedIPv4HTTPAddrs 返回 IPv4 嵌入型 IPv6 地址（NAT64/6to4/Teredo/
// IPv4-compatible/IPv4-translated）携带的 IPv4 目标，用于复用统一私网/
// 元数据策略（#915）。addr 先经 Unmap 归一化。
func embeddedIPv4HTTPAddrs(addr netip.Addr) []netip.Addr {
	addr = addr.Unmap()
	if !addr.IsValid() || addr.Is4() {
		return nil
	}
	b := addr.As16()
	out := make([]netip.Addr, 0, 2)
	add4 := func(bs []byte) {
		out = append(out, netip.AddrFrom4([4]byte{bs[0], bs[1], bs[2], bs[3]}))
	}
	switch {
	case httpAddrInPrefix(addr, "64:ff9b::/96"):
		// RFC 6052 well-known NAT64 prefix：低 32 位为 IPv4。
		add4(b[12:16])
	case httpAddrInPrefix(addr, "64:ff9b:1::/48"):
		// RFC 8215 local-use NAT64：按 RFC 6052 /48 格式提取；同时检查
		// 常见的低 32 位嵌入形式，避免漏判元数据目标。
		add4([]byte{b[6], b[7], b[9], b[10]})
		last := netip.AddrFrom4([4]byte{b[12], b[13], b[14], b[15]})
		if !last.IsUnspecified() && last != out[0] {
			out = append(out, last)
		}
	case httpAddrInPrefix(addr, "2002::/16"):
		// 6to4：bits 16..47 嵌入 IPv4。
		add4(b[2:6])
	case httpAddrInPrefix(addr, "2001::/32"):
		// Teredo：bits 32..63 为 server IPv4；bits 96..127 为 XOR 0xffffffff
		// 的 client IPv4。
		add4(b[4:8])
		add4([]byte{b[12] ^ 0xff, b[13] ^ 0xff, b[14] ^ 0xff, b[15] ^ 0xff})
	case httpAddrInPrefix(addr, "::ffff:0:0:0/96"):
		// IPv4-translated（RFC 2765）。
		add4(b[12:16])
	case httpAddrInPrefix(addr, "::/96"):
		// IPv4-compatible（已废弃，排除 :: 与 ::1）。
		if !addr.IsUnspecified() && !addr.IsLoopback() {
			add4(b[12:16])
		}
	}
	return out
}

func isMetadataHTTPAddr(addr netip.Addr) bool {
	if !addr.IsValid() {
		return false
	}
	addr = addr.Unmap()
	if addr.Is4() {
		a := addr.As4()
		switch a {
		case [4]byte{169, 254, 169, 254}, // AWS/GCP/Azure IMDS
			[4]byte{169, 254, 170, 2},   // AWS ECS task metadata
			[4]byte{100, 100, 100, 200}, // Alibaba Cloud metadata
			[4]byte{192, 0, 0, 192}:     // Oracle Cloud metadata
			return true
		}
		return false
	}
	if addr == netip.MustParseAddr("fd00:ec2::254") { // AWS IPv6 IMDS
		return true
	}
	return slices.ContainsFunc(embeddedIPv4HTTPAddrs(addr), isMetadataHTTPAddr)
}

func isNonPublicHTTPAddr(addr netip.Addr) bool {
	if !addr.IsValid() {
		return true
	}
	addr = addr.Unmap()
	if !addr.IsGlobalUnicast() || addr.IsLoopback() || addr.IsPrivate() || addr.IsLinkLocalUnicast() {
		return true
	}
	if addr.Is4() {
		a := addr.As4()
		switch {
		case a[0] == 0: // 0.0.0.0/8
			return true
		case a[0] == 100 && a[1]&0xc0 == 64: // 100.64.0.0/10 CGNAT
			return true
		case a[0] == 192 && a[1] == 0 && a[2] == 0: // 192.0.0.0/24
			return true
		case a[0] == 192 && a[1] == 0 && a[2] == 2: // 192.0.2.0/24 TEST-NET-1
			return true
		case a[0] == 198 && a[1] == 51 && a[2] == 100: // 198.51.100.0/24 TEST-NET-2
			return true
		case a[0] == 203 && a[1] == 0 && a[2] == 113: // 203.0.113.0/24 TEST-NET-3
			return true
		case a[0] == 192 && a[1] == 88 && a[2] == 99: // 192.88.99.0/24 6to4 relay
			return true
		case a[0] == 198 && a[1]&0xfe == 18: // 198.18.0.0/15 benchmark
			return true
		case a[0] >= 224: // multicast/reserved/broadcast
			return true
		}
		return false
	}
	if httpAddrInPrefix(addr, "fec0::/10") || // deprecated site-local
		httpAddrInPrefix(addr, "::/96") || // IPv4-compatible（已废弃）
		httpAddrInPrefix(addr, "64:ff9b:1::/48") || // local-use NAT64
		httpAddrInPrefix(addr, "100::/64") || // discard-only
		httpAddrInPrefix(addr, "2001:db8::/32") { // documentation
		return true
	}
	return slices.ContainsFunc(embeddedIPv4HTTPAddrs(addr), isNonPublicHTTPAddr)
}

func isPrivateOptInHTTPAddr(addr netip.Addr) bool {
	if !addr.IsValid() {
		return false
	}
	addr = addr.Unmap()
	if addr.IsLoopback() || addr.IsPrivate() || addr.IsLinkLocalUnicast() {
		return true
	}
	if addr.Is4() {
		a := addr.As4()
		return a[0] == 100 && a[1]&0xc0 == 64
	}
	if isMetadataHTTPAddr(addr) {
		return false
	}
	embedded := embeddedIPv4HTTPAddrs(addr)
	if len(embedded) == 0 {
		return false
	}
	allowed := httpAddrInPrefix(addr, "64:ff9b:1::/48")
	for _, v4 := range embedded {
		if isMetadataHTTPAddr(v4) {
			return false
		}
		if !isNonPublicHTTPAddr(v4) {
			continue
		}
		if !isPrivateOptInHTTPAddr(v4) {
			return false
		}
		allowed = true
	}
	return allowed
}

func parseLiteralHostIP(hostname string) (netip.Addr, bool) {
	trimmed := strings.TrimSuffix(strings.TrimSpace(hostname), ".")
	if trimmed == "" {
		return netip.Addr{}, false
	}
	addr, err := netip.ParseAddr(trimmed)
	if err != nil {
		return netip.Addr{}, false
	}
	return addr, true
}

func (p *Plugin) httpTargetDeniedError() *HostError {
	herr := p.hostError(HostErrDenied, plugin.CapabilityHTTP, "http target address is not allowed by network policy")
	herr.cause = ErrHTTPTargetDenied
	return herr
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
	// 字面量 IP 主机同样受网络策略约束，且必须在发出请求/拨号前拒绝。
	if literal, ok := parseLiteralHostIP(parsed.Hostname()); ok {
		if err := validateHTTPTargetAddr(literal, policy.AllowPrivateNetworks); err != nil {
			return nil, p.httpTargetDeniedError()
		}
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
		client = newSafeHTTPClient(policy, p.httpResolver, p.httpDialContext)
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
	case errors.Is(err, ErrHTTPTargetDenied):
		return p.httpTargetDeniedError()
	case errors.Is(err, context.DeadlineExceeded), errors.Is(reqCtx.Err(), context.DeadlineExceeded):
		return p.hostError(HostErrTimeout, plugin.CapabilityHTTP, "http request timed out")
	case errors.Is(err, context.Canceled), errors.Is(ctx.Err(), context.Canceled):
		return p.hostError(HostErrCanceled, plugin.CapabilityHTTP, "http request canceled")
	case errors.Is(err, errHTTPTargetResolveFailed):
		return p.hostError(HostErrUnavailable, plugin.CapabilityHTTP, "http target resolution failed")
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
	port := u.Port()
	for _, raw := range allowed {
		entry := strings.ToLower(strings.TrimSpace(raw))
		if entry == "" {
			continue
		}
		if host, entryPort, err := net.SplitHostPort(entry); err == nil {
			if entryPort != "" && strings.TrimSuffix(host, ".") == hostname && entryPort == port {
				return true
			}
			continue
		}
		if strings.HasPrefix(entry, "[") && strings.HasSuffix(entry, "]") {
			if strings.TrimSuffix(strings.TrimPrefix(entry, "["), "]") == hostname {
				return true
			}
			continue
		}
		if strings.Contains(entry, ":") {
			if _, err := netip.ParseAddr(strings.TrimSuffix(entry, ".")); err == nil &&
				strings.TrimSuffix(entry, ".") == hostname {
				return true
			}
			continue
		}
		if strings.TrimSuffix(entry, ".") == hostname {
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
