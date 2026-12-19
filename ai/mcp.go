package ai

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

const (
	defaultMCPTimeout         = 10 * time.Second
	maxMCPTimeout             = 5 * time.Minute
	maxMCPResponseBytes       = 4 << 20
	maxMCPToolOutputBytes     = 16 << 10
	defaultMCPProtocolVersion = "2025-06-18"

	// 工具列表分页边界：服务端游标异常或工具数量失控时返回 ErrMCPProtocol/ErrMCPLimit。
	maxMCPToolPages = 64
	maxMCPTools     = 2048

	// 资源/提示词分页与内容边界（#585）：超出返回 ErrMCPProtocol/ErrMCPLimit。
	maxMCPResourcePages          = 64
	maxMCPResources              = 2048
	maxMCPResourceTemplates      = 2048
	maxMCPPromptPages            = 64
	maxMCPPrompts                = 1024
	defaultMCPResourceMaxBytes   = 64 << 10
	defaultMCPPromptMaxBytes     = 64 << 10
	defaultMCPContentMaxLines    = 2000
	maxMCPContentBytesLimit      = 1 << 20
	maxMCPContentLinesLimit      = 10000
	maxMCPResourceURILength      = 2048
	maxMCPPromptNameLength       = 128
	maxMCPPromptArguments        = 32
	maxMCPPromptArgumentValueLen = 4096
	maxMCPPromptMessages         = 64

	defaultMCPReconnectAttempts = 3
	defaultMCPReconnectBase     = 100 * time.Millisecond
	defaultMCPReconnectMax      = 2 * time.Second
	maxMCPReconnectAttempts     = 5
	maxMCPReconnectBase         = 10 * time.Second
	maxMCPReconnectMax          = 60 * time.Second

	// MCP 传输类型。
	MCPTransportStreamableHTTP = "streamable_http"
	MCPTransportSSE            = "sse"
	MCPTransportStdio          = "stdio"
)

var (
	// ErrMCPNotInitialized 表示在 Initialize 之前调用了工具方法。
	ErrMCPNotInitialized = errors.New("ai: mcp client is not initialized")
	// ErrMCPProtocol 表示 JSON-RPC/HTTP 响应不符合协议。
	ErrMCPProtocol = errors.New("ai: mcp protocol error")
	// ErrMCPTimeout 表示 MCP 请求超时或被取消。
	ErrMCPTimeout = errors.New("ai: mcp request timed out")
	// ErrMCPToolError 表示 MCP 工具返回 isError=true。
	ErrMCPToolError = errors.New("ai: mcp tool returned an error")
	// ErrMCPLimit 表示超出分页、工具数量或消息大小等资源上限。
	ErrMCPLimit = errors.New("ai: mcp limit exceeded")
	// ErrMCPTransport 表示传输层失败（连接、SSE 断流、子进程退出等）。
	ErrMCPTransport = errors.New("ai: mcp transport error")
	// ErrMCPClosed 表示客户端已关闭。
	ErrMCPClosed = errors.New("ai: mcp client is closed")
)

// MCPReconnectConfig 控制 MCP 传输失败后的有界重连/退避。
//
// 仅在显式启用时生效；MaxAttempts 含首次尝试（1..5），BaseDelay 按指数退避并
// 受 MaxDelay 约束。Sleep 可注入确定性等待（测试使用）。
type MCPReconnectConfig struct {
	Enabled     bool
	MaxAttempts int
	BaseDelay   time.Duration
	MaxDelay    time.Duration
	Sleep       func(ctx context.Context, d time.Duration) error
}

// MCPNotificationHandler 接收服务器发来的 JSON-RPC 通知（无 id 消息）。
type MCPNotificationHandler func(method string, params jsonx.RawMessage)

// mcpTransport 是 MCP JSON-RPC 传输实现契约。
type mcpTransport interface {
	// Start 建立持久连接/子进程（Streamable HTTP 为空操作）。
	Start(ctx context.Context, c *MCPClient) error
	// RoundTrip 发送一条 JSON-RPC 请求或通知，并按需等待 id 匹配的响应。
	RoundTrip(ctx context.Context, req rpcRequest, payload []byte, wantResponse bool) (jsonx.RawMessage, error)
	// Close 释放传输资源并等待后台 goroutine/子进程退出（幂等）。
	Close() error
}

// MCPConfig 是一个 MCP 服务器的配置。
//
// 传输类型（Transport）：
//   - "streamable_http"（默认）：POST JSON-RPC，Accept JSON/SSE；支持 Mcp-Session-Id；
//   - "sse"：旧版 HTTP+SSE（GET 事件流下发 endpoint，POST 消息，响应经 SSE 返回）；
//   - "stdio"：启动配置的 Command/Args 子进程，通过 stdin/stdout 交换按行 JSON-RPC。
//
// stdio 不经过 shell，参数按字面量传递；Env 是显式附加环境变量，EnvAllowlist
// 指定从父进程继承的环境变量名（nil 使用安全默认白名单，空切片表示不继承任何
// 父进程变量），Cwd 为子进程工作目录。
type MCPConfig struct {
	// Name 是服务器名，用于工具名前缀与权限串；必须是不含空白的稳定标识。
	Name string
	// Transport 是传输类型：空/streamable_http（默认）、sse、stdio。
	Transport string
	// URL 是 HTTP/SSE 端点（streamable_http 通常是 /mcp；sse 是事件流入口）。
	URL string
	// Headers 是附加 HTTP 请求头（如 Authorization）；值由配置层展开环境变量。
	Headers map[string]string
	// Timeout 是单次请求超时，默认 10s，最大 5m。
	Timeout time.Duration
	// AllowInsecureHTTP 允许非回环地址使用明文 http（默认只允许 https 或回环）。
	AllowInsecureHTTP bool

	// Command/Args/Env/EnvAllowlist/Cwd 仅用于 stdio 传输。
	Command      string
	Args         []string
	Env          map[string]string
	EnvAllowlist []string
	Cwd          string

	// ClientName/ClientVersion 是 initialize 上报的客户端信息。
	ClientName    string
	ClientVersion string
	// ProtocolVersion 默认 2025-06-18。
	ProtocolVersion string
	// Reconnect 是可选的自动重连/退避策略。
	Reconnect MCPReconnectConfig
	// HTTPClient 可用于测试注入；为空时按 Timeout 与重定向策略构造。
	HTTPClient *http.Client

	// 资源/提示词输出边界（#585）；零值使用生产默认值。
	MaxResourceBytes int64
	MaxResourceLines int
	MaxPromptBytes   int64
	MaxPromptLines   int
}

// ValidateMCPConfig 校验 MCP 配置（不访问网络、不启动子进程）。
func ValidateMCPConfig(cfg MCPConfig) error {
	_, err := normalizeMCPConfig(cfg)
	return err
}

func normalizeMCPTransport(raw string) (string, error) {
	switch strings.ReplaceAll(strings.ToLower(strings.TrimSpace(raw)), "-", "_") {
	case "", "streamable_http", "streamablehttp", "http":
		return MCPTransportStreamableHTTP, nil
	case "sse", "legacy_sse", "http_sse":
		return MCPTransportSSE, nil
	case "stdio":
		return MCPTransportStdio, nil
	default:
		return "", fmt.Errorf("ai: mcp transport must be streamable_http|sse|stdio, got %q", raw)
	}
}

func defaultMCPEnvAllowlist() []string {
	return []string{"PATH", "HOME", "USERPROFILE", "TMPDIR", "TEMP", "TMP", "LANG", "LC_ALL", "TZ", "SYSTEMROOT"}
}

func normalizeMCPConfig(cfg MCPConfig) (MCPConfig, error) {
	out := cfg
	name := strings.TrimSpace(cfg.Name)
	if !validToolName(name) {
		return out, fmt.Errorf("ai: mcp server name %q is invalid", cfg.Name)
	}
	out.Name = name
	transport, err := normalizeMCPTransport(cfg.Transport)
	if err != nil {
		return out, err
	}
	out.Transport = transport
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = defaultMCPTimeout
	}
	if timeout > maxMCPTimeout {
		return out, fmt.Errorf("ai: mcp server %s: timeout must be <= %s", name, maxMCPTimeout)
	}
	out.Timeout = timeout
	out.ClientName = strings.TrimSpace(cfg.ClientName)
	if out.ClientName == "" {
		out.ClientName = "remilia"
	}
	out.ClientVersion = strings.TrimSpace(cfg.ClientVersion)
	if out.ClientVersion == "" {
		out.ClientVersion = "v2"
	}
	out.ProtocolVersion = strings.TrimSpace(cfg.ProtocolVersion)
	if out.ProtocolVersion == "" {
		out.ProtocolVersion = defaultMCPProtocolVersion
	}
	if len(out.ProtocolVersion) > 64 || strings.ContainsAny(out.ProtocolVersion, "\r\n\t ") {
		return out, fmt.Errorf("ai: mcp server %s: protocol version is invalid", name)
	}

	headers := make(map[string]string, len(cfg.Headers))
	for key, value := range cfg.Headers {
		key = strings.TrimSpace(key)
		if key == "" {
			continue
		}
		if strings.ContainsAny(key, ":\r\n\x00") || strings.ContainsAny(value, "\r\n\x00") {
			return out, fmt.Errorf("ai: mcp server %s: invalid header %q", name, key)
		}
		headers[key] = value
	}
	out.Headers = headers

	switch transport {
	case MCPTransportStreamableHTTP, MCPTransportSSE:
		if strings.TrimSpace(out.Command) != "" || len(cfg.Args) > 0 || len(cfg.Env) > 0 ||
			strings.TrimSpace(out.Cwd) != "" || cfg.EnvAllowlist != nil {
			return out, fmt.Errorf("ai: mcp server %s: stdio fields are only valid for transport stdio", name)
		}
		rawURL := strings.TrimSpace(cfg.URL)
		if rawURL == "" {
			return out, fmt.Errorf("ai: mcp server %s: url is required", name)
		}
		u, err := url.Parse(rawURL)
		if err != nil {
			return out, fmt.Errorf("ai: mcp server %s: url: %w", name, err)
		}
		if u.Scheme != "http" && u.Scheme != "https" {
			return out, fmt.Errorf("ai: mcp server %s: url must be http(s)", name)
		}
		if u.Host == "" {
			return out, fmt.Errorf("ai: mcp server %s: url has no host", name)
		}
		if u.Scheme == "http" && !cfg.AllowInsecureHTTP && !isLoopbackHost(u.Hostname()) {
			return out, fmt.Errorf("ai: mcp server %s: http is only allowed for loopback unless allow_insecure_http is set", name)
		}
		out.URL = rawURL
	case MCPTransportStdio:
		if strings.TrimSpace(cfg.URL) != "" || len(headers) > 0 || cfg.AllowInsecureHTTP {
			return out, fmt.Errorf("ai: mcp server %s: http fields are not valid for transport stdio", name)
		}
		command := strings.TrimSpace(cfg.Command)
		if command == "" {
			return out, fmt.Errorf("ai: mcp server %s: command is required for stdio transport", name)
		}
		if len(command) > 1024 || strings.ContainsAny(command, "\x00\r\n") {
			return out, fmt.Errorf("ai: mcp server %s: command is invalid", name)
		}
		out.Command = command
		if len(cfg.Args) > 128 {
			return out, fmt.Errorf("ai: mcp server %s: too many args (max 128)", name)
		}
		args := append([]string(nil), cfg.Args...)
		for _, arg := range args {
			if strings.ContainsAny(arg, "\x00") {
				return out, fmt.Errorf("ai: mcp server %s: args must not contain NUL", name)
			}
		}
		out.Args = args
		env := make(map[string]string, len(cfg.Env))
		for key, value := range cfg.Env {
			key = strings.TrimSpace(key)
			if key == "" || strings.ContainsAny(key, "=\x00") {
				return out, fmt.Errorf("ai: mcp server %s: invalid env key %q", name, key)
			}
			if strings.ContainsAny(value, "\x00") {
				return out, fmt.Errorf("ai: mcp server %s: env %s contains NUL", name, key)
			}
			env[key] = value
		}
		out.Env = env
		out.Cwd = strings.TrimSpace(cfg.Cwd)
		if strings.ContainsAny(out.Cwd, "\x00") {
			return out, fmt.Errorf("ai: mcp server %s: cwd is invalid", name)
		}
		if cfg.EnvAllowlist != nil {
			allow := make([]string, 0, len(cfg.EnvAllowlist))
			seen := make(map[string]bool, len(cfg.EnvAllowlist))
			for _, key := range cfg.EnvAllowlist {
				key = strings.TrimSpace(key)
				if key == "" || strings.ContainsAny(key, "=\x00") || key == "*" {
					return out, fmt.Errorf("ai: mcp server %s: invalid env_allowlist entry %q", name, key)
				}
				if seen[key] {
					continue
				}
				seen[key] = true
				allow = append(allow, key)
			}
			out.EnvAllowlist = allow
		} else {
			out.EnvAllowlist = nil
		}
	}

	reconnect := cfg.Reconnect
	if reconnect.MaxAttempts == 0 {
		reconnect.MaxAttempts = defaultMCPReconnectAttempts
	}
	if reconnect.MaxAttempts < 1 || reconnect.MaxAttempts > maxMCPReconnectAttempts {
		return out, fmt.Errorf("ai: mcp server %s: reconnect.max_attempts must be in [1, %d]", name, maxMCPReconnectAttempts)
	}
	if reconnect.BaseDelay == 0 {
		reconnect.BaseDelay = defaultMCPReconnectBase
	}
	if reconnect.MaxDelay == 0 {
		reconnect.MaxDelay = defaultMCPReconnectMax
	}
	if reconnect.BaseDelay < 0 || reconnect.BaseDelay > maxMCPReconnectBase {
		return out, fmt.Errorf("ai: mcp server %s: reconnect.base_delay must be in [0, %s]", name, maxMCPReconnectBase)
	}
	if reconnect.MaxDelay < reconnect.BaseDelay || reconnect.MaxDelay > maxMCPReconnectMax {
		return out, fmt.Errorf("ai: mcp server %s: reconnect.max_delay must be in [base_delay, %s]", name, maxMCPReconnectMax)
	}
	out.Reconnect = reconnect
	switch {
	case out.MaxResourceBytes == 0:
		out.MaxResourceBytes = defaultMCPResourceMaxBytes
	case out.MaxResourceBytes < 0 || out.MaxResourceBytes > maxMCPContentBytesLimit:
		return out, fmt.Errorf("ai: mcp server %s: max resource bytes must be in (0, %d]", name, int64(maxMCPContentBytesLimit))
	}
	switch {
	case out.MaxResourceLines == 0:
		out.MaxResourceLines = defaultMCPContentMaxLines
	case out.MaxResourceLines < 0 || out.MaxResourceLines > maxMCPContentLinesLimit:
		return out, fmt.Errorf("ai: mcp server %s: max resource lines must be in (0, %d]", name, maxMCPContentLinesLimit)
	}
	switch {
	case out.MaxPromptBytes == 0:
		out.MaxPromptBytes = defaultMCPPromptMaxBytes
	case out.MaxPromptBytes < 0 || out.MaxPromptBytes > maxMCPContentBytesLimit:
		return out, fmt.Errorf("ai: mcp server %s: max prompt bytes must be in (0, %d]", name, int64(maxMCPContentBytesLimit))
	}
	switch {
	case out.MaxPromptLines == 0:
		out.MaxPromptLines = defaultMCPContentMaxLines
	case out.MaxPromptLines < 0 || out.MaxPromptLines > maxMCPContentLinesLimit:
		return out, fmt.Errorf("ai: mcp server %s: max prompt lines must be in (0, %d]", name, maxMCPContentLinesLimit)
	}
	return out, nil
}

// mcpRedactor 遮蔽 MCP 配置中的请求头凭据、显式环境变量与敏感命令行参数，
// 防止远端错误或子进程 stderr 回显进入错误/日志/审计。
type mcpRedactor struct {
	secrets []string
}

func newMCPRedactor(cfg MCPConfig) *mcpRedactor {
	var values []string
	add := func(v string) {
		v = strings.TrimSpace(v)
		if v == "" {
			return
		}
		values = append(values, v)
		if scheme, token, ok := strings.Cut(v, " "); ok {
			switch strings.ToLower(strings.TrimSpace(scheme)) {
			case "bearer", "basic", "token":
				if token = strings.TrimSpace(token); token != "" {
					values = append(values, token)
				}
			}
		}
		if key, val, ok := strings.Cut(v, "="); ok && looksSensitiveMCPName(key) {
			if val = strings.TrimSpace(val); val != "" {
				values = append(values, val)
			}
		}
	}
	for _, v := range cfg.Headers {
		add(v)
	}
	for _, v := range cfg.Env {
		add(v)
	}
	for i, arg := range cfg.Args {
		if key, val, ok := strings.Cut(arg, "="); ok && looksSensitiveMCPName(key) {
			add(val)
			continue
		}
		if looksSensitiveMCPName(arg) && i+1 < len(cfg.Args) {
			add(cfg.Args[i+1])
		}
	}
	if u, err := url.Parse(cfg.URL); err == nil && u.RawQuery != "" {
		query, _ := url.ParseQuery(u.RawQuery)
		for key, vals := range query {
			if !looksSensitiveMCPName(key) {
				continue
			}
			for _, val := range vals {
				add(val)
			}
		}
	}
	return &mcpRedactor{secrets: sortedSecrets(values)}
}

func looksSensitiveMCPName(name string) bool {
	name = strings.ToLower(strings.TrimLeft(strings.TrimSpace(name), "-"))
	if name == "" {
		return false
	}
	for _, marker := range []string{"token", "secret", "password", "passwd", "api_key", "api-key", "apikey", "auth", "credential", "cookie"} {
		if strings.Contains(name, marker) {
			return true
		}
	}
	return false
}

func (r *mcpRedactor) redact(text string) string {
	if r == nil || text == "" || len(r.secrets) == 0 {
		return text
	}
	for _, secret := range r.secrets {
		if secret != "" {
			text = strings.ReplaceAll(text, secret, "[REDACTED]")
		}
	}
	return text
}

// MCPClient 是支持 Streamable HTTP、旧版 SSE 与 stdio 的 MCP 客户端。
//
// 会话 ID 由 initialize 响应头 Mcp-Session-Id（HTTP/SSE）或旧版 SSE endpoint
// 查询参数建立；可选的重连策略在瞬态传输/会话失败时重新握手并刷新连接。
// 使用完毕后调用 Close 终止后台监听、重连与 stdio 子进程。
type MCPClient struct {
	name           string
	cfg            MCPConfig
	client         *http.Client
	redactor       *mcpRedactor
	resourceLimits mcpLimits

	mu              sync.RWMutex
	transport       mcpTransport
	initialized     bool
	sessionID       string
	protocolVersion string
	negotiated      string
	generation      uint64
	closed          bool
	lifeCtx         context.Context
	lifeCancel      context.CancelFunc

	initMu sync.Mutex
	nextID atomic.Int64

	watchMu     sync.Mutex
	watchCancel context.CancelFunc

	bgMu      sync.Mutex
	bgClosing bool
	bgWG      sync.WaitGroup

	notifMu          sync.RWMutex
	notification     MCPNotificationHandler
	toolsChanged     func()
	resourcesChanged func()
	promptsChanged   func()
	reconnect        func()
}

type mcpLimits struct {
	maxResponseBytes int64
	maxToolOutput    int
	maxToolPages     int
	maxTools         int
	maxResourceBytes int64
	maxResourceLines int
	maxPromptBytes   int64
	maxPromptLines   int
	maxResources     int
	maxPromptPages   int
	maxPrompts       int
}

func defaultMCPLimits() mcpLimits {
	return mcpLimits{
		maxResponseBytes: maxMCPResponseBytes,
		maxToolOutput:    maxMCPToolOutputBytes,
		maxToolPages:     maxMCPToolPages,
		maxTools:         maxMCPTools,
		maxResourceBytes: defaultMCPResourceMaxBytes,
		maxResourceLines: defaultMCPContentMaxLines,
		maxPromptBytes:   defaultMCPPromptMaxBytes,
		maxPromptLines:   defaultMCPContentMaxLines,
		maxResources:     maxMCPResources,
		maxPromptPages:   maxMCPPromptPages,
		maxPrompts:       maxMCPPrompts,
	}
}

// NewMCPClient 校验配置并创建客户端；构造函数不访问网络、不启动子进程。
func NewMCPClient(cfg MCPConfig) (*MCPClient, error) {
	normalized, err := normalizeMCPConfig(cfg)
	if err != nil {
		return nil, err
	}
	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = newMCPHTTPClient(normalized.AllowInsecureHTTP)
	}
	limits := defaultMCPLimits()
	if normalized.MaxResourceBytes > 0 {
		limits.maxResourceBytes = normalized.MaxResourceBytes
	}
	if normalized.MaxResourceLines > 0 {
		limits.maxResourceLines = normalized.MaxResourceLines
	}
	if normalized.MaxPromptBytes > 0 {
		limits.maxPromptBytes = normalized.MaxPromptBytes
	}
	if normalized.MaxPromptLines > 0 {
		limits.maxPromptLines = normalized.MaxPromptLines
	}
	return &MCPClient{
		name:           normalized.Name,
		cfg:            normalized,
		client:         httpClient,
		redactor:       newMCPRedactor(normalized),
		resourceLimits: limits,
	}, nil
}

// Name 返回服务器名。
func (c *MCPClient) Name() string {
	if c == nil {
		return ""
	}
	return c.name
}

// Transport 返回规范化后的传输类型。
func (c *MCPClient) Transport() string {
	if c == nil {
		return ""
	}
	return c.cfg.Transport
}

// Initialized 报告是否已完成 initialize 握手。
func (c *MCPClient) Initialized() bool {
	if c == nil {
		return false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.initialized
}

// SessionID 返回当前会话 ID（可能为空）。
func (c *MCPClient) SessionID() string {
	if c == nil {
		return ""
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.sessionID
}

func (c *MCPClient) setSessionID(session string) {
	session = strings.TrimSpace(session)
	if session == "" {
		return
	}
	c.mu.Lock()
	c.sessionID = session
	c.mu.Unlock()
}

func (c *MCPClient) sessionSnapshot() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.sessionID
}

func (c *MCPClient) protocolVersionSnapshot() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.negotiated != "" {
		return c.negotiated
	}
	return c.cfg.ProtocolVersion
}

// InitializeResult 是 initialize 响应的必要字段。
type InitializeResult struct {
	ProtocolVersion string           `json:"protocolVersion"`
	Capabilities    jsonx.RawMessage `json:"capabilities,omitempty"`
	ServerInfo      struct {
		Name    string `json:"name"`
		Version string `json:"version"`
	} `json:"serverInfo"`
}

// SetNotificationHandler 设置服务器通知处理器（任意方法）；对 Streamable HTTP
// 会在已完成初始化后开启/关闭 GET SSE 通知监听。可在 Initialize 前调用。
func (c *MCPClient) SetNotificationHandler(handler MCPNotificationHandler) {
	if c == nil {
		return
	}
	c.notifMu.Lock()
	c.notification = handler
	c.notifMu.Unlock()
	if c.cfg.Transport == MCPTransportStreamableHTTP {
		c.syncWatch()
	}
}

// SetToolsChangedHandler 设置 `notifications/tools/list_changed` 通知回调。
func (c *MCPClient) SetToolsChangedHandler(handler func()) {
	if c == nil {
		return
	}
	c.notifMu.Lock()
	c.toolsChanged = handler
	c.notifMu.Unlock()
	if c.cfg.Transport == MCPTransportStreamableHTTP {
		c.syncWatch()
	}
}

// SetReconnectHandler 设置自动重连成功后的回调（便于上层刷新工具定义）。
// 回调应快速返回（通常仅投递异步刷新任务），不要在回调中阻塞等待客户端重连。
func (c *MCPClient) SetReconnectHandler(handler func()) {
	if c == nil {
		return
	}
	c.notifMu.Lock()
	c.reconnect = handler
	c.notifMu.Unlock()
}

// SetResourcesChangedHandler 设置 `notifications/resources/list_changed` 通知回调。
func (c *MCPClient) SetResourcesChangedHandler(handler func()) {
	if c == nil {
		return
	}
	c.notifMu.Lock()
	c.resourcesChanged = handler
	c.notifMu.Unlock()
	if c.cfg.Transport == MCPTransportStreamableHTTP {
		c.syncWatch()
	}
}

// SetPromptsChangedHandler 设置 `notifications/prompts/list_changed` 通知回调。
func (c *MCPClient) SetPromptsChangedHandler(handler func()) {
	if c == nil {
		return
	}
	c.notifMu.Lock()
	c.promptsChanged = handler
	c.notifMu.Unlock()
	if c.cfg.Transport == MCPTransportStreamableHTTP {
		c.syncWatch()
	}
}

func (c *MCPClient) hasNotificationHandler() bool {
	c.notifMu.RLock()
	defer c.notifMu.RUnlock()
	return c.notification != nil || c.toolsChanged != nil || c.resourcesChanged != nil || c.promptsChanged != nil
}

func (c *MCPClient) dispatchNotification(method string, params jsonx.RawMessage) {
	if method == "" {
		return
	}
	c.notifMu.RLock()
	handler := c.notification
	toolsChanged := c.toolsChanged
	resourcesChanged := c.resourcesChanged
	promptsChanged := c.promptsChanged
	c.notifMu.RUnlock()
	if handler != nil {
		safeNotifyCall(func() { handler(method, params) })
	}
	if toolsChanged != nil && method == "notifications/tools/list_changed" {
		safeNotifyCall(toolsChanged)
	}
	if resourcesChanged != nil && method == "notifications/resources/list_changed" {
		safeNotifyCall(resourcesChanged)
	}
	if promptsChanged != nil && method == "notifications/prompts/list_changed" {
		safeNotifyCall(promptsChanged)
	}
}

func (c *MCPClient) notifyReconnect() {
	c.notifMu.RLock()
	handler := c.reconnect
	c.notifMu.RUnlock()
	if handler != nil {
		safeNotifyCall(handler)
	}
}

func safeNotifyCall(fn func()) {
	defer func() { _ = recover() }()
	fn()
}

// Initialize 执行 MCP 生命周期握手（initialize -> notifications/initialized）。
//
// 启用 Reconnect 时，对瞬态握手失败按策略重试；已有传输会在重试/重建前关闭。
func (c *MCPClient) Initialize(ctx context.Context) (InitializeResult, error) {
	if c == nil {
		return InitializeResult{}, errors.New("ai: mcp client is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	attempts := 1
	if c.cfg.Reconnect.Enabled {
		attempts = c.cfg.Reconnect.MaxAttempts
	}
	var result InitializeResult
	var lastErr error
	for attempt := 0; attempt < attempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return result, c.wrapTimeoutError("initialize", err)
		}
		if c.isClosed() {
			return result, ErrMCPClosed
		}
		if attempt > 0 {
			if err := c.sleepReconnect(ctx, attempt-1); err != nil {
				return result, c.wrapTimeoutError("initialize", err)
			}
		}
		var err error
		result, err = c.initializeAttempt(ctx, true)
		if err == nil {
			return result, nil
		}
		lastErr = err
		if !c.cfg.Reconnect.Enabled || !c.isRetryableError(ctx, err) || attempt+1 >= attempts {
			return result, err
		}
	}
	return result, lastErr
}

func (c *MCPClient) initializeAttempt(ctx context.Context, startWatch bool) (InitializeResult, error) {
	c.initMu.Lock()
	defer c.initMu.Unlock()
	return c.initializeLocked(ctx, startWatch)
}

func (c *MCPClient) ensureLifecycleLocked(ctx context.Context) context.Context {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.lifeCtx == nil {
		base := context.Background()
		if ctx != nil {
			base = context.WithoutCancel(ctx)
		}
		c.lifeCtx, c.lifeCancel = context.WithCancel(base)
	}
	return c.lifeCtx
}

// initializeLocked 要求调用方持有 initMu。
func (c *MCPClient) initializeLocked(ctx context.Context, startWatch bool) (InitializeResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if c.isClosed() {
		return InitializeResult{}, ErrMCPClosed
	}
	c.ensureLifecycleLocked(ctx)

	c.mu.Lock()
	oldTransport := c.transport
	c.transport = nil
	c.initialized = false
	c.sessionID = ""
	c.protocolVersion = ""
	c.negotiated = ""
	c.generation++
	gen := c.generation
	c.mu.Unlock()
	c.cancelWatch()
	if oldTransport != nil {
		if err := oldTransport.Close(); err != nil {
			// 旧传输关闭错误不阻断重新初始化；保留诊断在后续请求错误中。
			_ = err
		}
	}
	if c.isClosed() {
		return InitializeResult{}, ErrMCPClosed
	}

	transport, err := newMCPTransport(c.cfg, c)
	if err != nil {
		return InitializeResult{}, c.wrapTransportError("initialize", err)
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		_ = transport.Close()
		return InitializeResult{}, ErrMCPClosed
	}
	c.transport = transport
	c.mu.Unlock()

	if err := transport.Start(ctx, c); err != nil {
		c.clearTransport(transport)
		_ = transport.Close()
		return InitializeResult{}, c.wrapCallError(ctx, "initialize", err)
	}
	if c.isClosed() {
		c.clearTransport(transport)
		_ = transport.Close()
		return InitializeResult{}, ErrMCPClosed
	}

	params := struct {
		ProtocolVersion string            `json:"protocolVersion"`
		Capabilities    map[string]any    `json:"capabilities"`
		ClientInfo      map[string]string `json:"clientInfo"`
	}{
		ProtocolVersion: c.cfg.ProtocolVersion,
		Capabilities:    map[string]any{},
		ClientInfo: map[string]string{
			"name":    c.cfg.ClientName,
			"version": c.cfg.ClientVersion,
		},
	}
	raw, callErr := c.doTimedCall(ctx, transport, "initialize", params, true)
	if callErr != nil {
		c.clearTransport(transport)
		_ = transport.Close()
		return InitializeResult{}, callErr
	}
	var result InitializeResult
	if err := jsonx.Unmarshal(raw, &result); err != nil {
		c.clearTransport(transport)
		_ = transport.Close()
		return InitializeResult{}, c.wrapCallError(ctx, "initialize", fmt.Errorf("%w: decode initialize result: %w", ErrMCPProtocol, err))
	}
	result.ProtocolVersion = strings.TrimSpace(result.ProtocolVersion)
	if result.ProtocolVersion == "" || len(result.ProtocolVersion) > 64 || strings.ContainsAny(result.ProtocolVersion, "\r\n") {
		c.clearTransport(transport)
		_ = transport.Close()
		return InitializeResult{}, c.wrapCallError(ctx, "initialize", fmt.Errorf("%w: initialize result has invalid protocolVersion", ErrMCPProtocol))
	}
	c.mu.Lock()
	if c.transport == transport {
		c.negotiated = result.ProtocolVersion
	}
	c.mu.Unlock()

	if err := c.doTimedNotify(ctx, transport, "notifications/initialized", nil); err != nil {
		c.clearTransport(transport)
		_ = transport.Close()
		return result, err
	}
	if c.isClosed() {
		c.clearTransport(transport)
		_ = transport.Close()
		return result, ErrMCPClosed
	}
	c.mu.Lock()
	if c.transport == transport {
		c.initialized = true
	}
	c.mu.Unlock()
	if startWatch {
		c.syncWatchFor(gen)
	}
	return result, nil
}

func (c *MCPClient) clearTransport(transport mcpTransport) {
	c.mu.Lock()
	if c.transport == transport {
		c.transport = nil
		c.initialized = false
		c.sessionID = ""
	}
	c.mu.Unlock()
}

func (c *MCPClient) generationSnapshot() (uint64, bool, mcpTransport) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.generation, c.initialized, c.transport
}

func (c *MCPClient) isClosed() bool {
	if c == nil {
		return true
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.closed
}

// Close 关闭传输、取消在途请求与后台监听/重连，并等待 stdio 子进程和 goroutine 退出。
// Close 可重复调用。
func (c *MCPClient) Close() error {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	c.mu.Unlock()

	c.bgMu.Lock()
	c.bgClosing = true
	c.bgMu.Unlock()
	c.cancelWatch()
	c.mu.RLock()
	cancel := c.lifeCancel
	c.mu.RUnlock()
	if cancel != nil {
		cancel()
	}

	// 取消生命周期上下文后再等待初始化锁：正在进行的握手/传输启动会因
	// 请求上下文取消而返回，避免与 Close 并发创建子进程或挂起连接。
	c.initMu.Lock()
	c.mu.Lock()
	current := c.transport
	c.transport = nil
	c.initialized = false
	c.sessionID = ""
	c.mu.Unlock()
	c.initMu.Unlock()
	if current != nil {
		_ = current.Close()
	}
	c.bgWG.Wait()
	c.cancelWatch()
	return nil
}

func (c *MCPClient) startBackground(fn func()) bool {
	c.bgMu.Lock()
	defer c.bgMu.Unlock()
	if c.bgClosing || c.isClosed() {
		return false
	}
	c.bgWG.Go(func() {
		fn()
	})
	return true
}

func (c *MCPClient) sleepReconnect(ctx context.Context, attempt int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	policy := c.cfg.Reconnect
	delay := policy.BaseDelay
	for range attempt {
		if delay >= policy.MaxDelay/2 {
			delay = policy.MaxDelay
			break
		}
		delay *= 2
	}
	if delay > policy.MaxDelay {
		delay = policy.MaxDelay
	}
	if delay < 0 {
		delay = 0
	}
	if policy.Sleep != nil {
		if err := policy.Sleep(ctx, delay); err != nil {
			return err
		}
		return ctx.Err()
	}
	return WaitRetry(ctx, delay)
}

func (c *MCPClient) isRetryableError(ctx context.Context, err error) bool {
	if err == nil || ctx.Err() != nil || c.isClosed() {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, ErrMCPClosed) || errors.Is(err, ErrMCPTimeout) ||
		errors.Is(err, ErrMCPProtocol) || errors.Is(err, ErrMCPLimit) ||
		errors.Is(err, ErrMCPToolError) || errors.Is(err, ErrMCPNotInitialized) ||
		errors.Is(err, ErrInvalidArguments) {
		return false
	}
	if mcpErr, ok := errors.AsType[*MCPError](err); ok {
		if mcpErr.Status > 0 {
			return mcpErr.Status == http.StatusNotFound ||
				mcpErr.Status == http.StatusRequestTimeout ||
				mcpErr.Status == http.StatusTooEarly ||
				mcpErr.Status == http.StatusTooManyRequests ||
				mcpErr.Status >= 500
		}
		return false
	}
	if errors.Is(err, ErrMCPTransport) {
		return true
	}
	if netErr, ok := errors.AsType[net.Error](err); ok {
		return netErr.Timeout()
	}
	return IsTransientError(err)
}

func (c *MCPClient) markSessionExpired(failedGen uint64) {
	c.mu.Lock()
	if c.generation == failedGen {
		c.sessionID = ""
		c.initialized = false
	}
	c.mu.Unlock()
}

type mcpCallTimeoutError struct {
	text  string
	cause error
}

func (e *mcpCallTimeoutError) Error() string { return e.text }
func (e *mcpCallTimeoutError) Unwrap() error { return e.cause }
func (e *mcpCallTimeoutError) Is(target error) bool {
	return target == ErrMCPTimeout || errors.Is(e.cause, target)
}

type mcpTransportError struct {
	text  string
	cause error
}

func (e *mcpTransportError) Error() string { return e.text }
func (e *mcpTransportError) Unwrap() error { return e.cause }
func (e *mcpTransportError) Is(target error) bool {
	return target == ErrMCPTransport || errors.Is(e.cause, target)
}

// mcpRedactedError 保留 errors.Is/As 链但对外 Error() 文本已脱敏。
type mcpRedactedError struct {
	text  string
	cause error
}

func (e *mcpRedactedError) Error() string { return e.text }
func (e *mcpRedactedError) Unwrap() error { return e.cause }

func (c *MCPClient) wrapTimeoutError(method string, err error) error {
	if err == nil {
		return nil
	}
	return &mcpCallTimeoutError{
		text:  fmt.Sprintf("%s: mcp %s %s: %s", ErrMCPTimeout.Error(), c.name, method, c.redactor.redact(err.Error())),
		cause: err,
	}
}

func (c *MCPClient) wrapTransportError(method string, err error) error {
	if err == nil {
		return nil
	}
	return &mcpTransportError{
		text:  fmt.Sprintf("ai: mcp %s %s: %s", c.name, method, c.redactor.redact(err.Error())),
		cause: err,
	}
}

func (c *MCPClient) wrapCallError(ctx context.Context, method string, err error) error {
	if err == nil {
		return nil
	}
	if mcpErr, ok := errors.AsType[*MCPError](err); ok {
		return c.sanitizeMCPError(mcpErr)
	}
	if errors.Is(err, ErrMCPClosed) {
		return ErrMCPClosed
	}
	if errors.Is(err, ErrMCPProtocol) || errors.Is(err, ErrMCPLimit) || errors.Is(err, ErrMCPToolError) ||
		errors.Is(err, ErrInvalidArguments) {
		return &mcpRedactedError{
			text:  fmt.Sprintf("ai: mcp %s %s: %s", c.name, method, c.redactor.redact(err.Error())),
			cause: err,
		}
	}
	if ctx != nil && ctx.Err() != nil {
		return c.wrapTimeoutError(method, err)
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || isTimeout(err) {
		return c.wrapTimeoutError(method, err)
	}
	if errors.Is(err, ErrMCPTimeout) {
		// 已带 ErrMCPTimeout 的传输错误：保持可识别并脱敏。
		if timeoutErr, ok := errors.AsType[*mcpCallTimeoutError](err); ok {
			return timeoutErr
		}
		return &mcpCallTimeoutError{text: c.redactor.redact(err.Error()), cause: err}
	}
	return &mcpTransportError{
		text:  fmt.Sprintf("ai: mcp %s %s: %s", c.name, method, c.redactor.redact(err.Error())),
		cause: err,
	}
}

func (c *MCPClient) sanitizeMCPError(e *MCPError) *MCPError {
	if e == nil {
		return nil
	}
	out := *e
	out.Message = c.redactor.redact(out.Message)
	if len(out.Data) > 0 {
		out.Data = jsonx.RawMessage(c.redactor.redact(string(out.Data)))
	}
	return &out
}

func (c *MCPClient) doTimedCall(ctx context.Context, transport mcpTransport, method string, params any, wantResponse bool) (jsonx.RawMessage, error) {
	if transport == nil {
		return nil, c.wrapCallError(ctx, method, ErrMCPNotInitialized)
	}
	var id int64
	var payload []byte
	var err error
	if wantResponse {
		id = c.nextID.Add(1)
		payload, err = jsonx.Marshal(rpcRequest{JSONRPC: "2.0", ID: id, Method: method, Params: params})
	} else {
		payload, err = jsonx.Marshal(rpcRequest{JSONRPC: "2.0", Method: method, Params: params})
	}
	if err != nil {
		return nil, fmt.Errorf("ai: mcp %s %s encode: %w", c.name, method, err)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	callCtx, cancel := context.WithTimeout(ctx, c.cfg.Timeout)
	defer cancel()
	stop := c.bindLifecycleCancel(callCtx, cancel)
	if stop != nil {
		defer stop()
	}
	req := rpcRequest{JSONRPC: "2.0", ID: id, Method: method, Params: params}
	raw, callErr := transport.RoundTrip(callCtx, req, payload, wantResponse)
	if callErr != nil {
		return nil, c.wrapCallError(ctx, method, callErr)
	}
	if wantResponse {
		if len(bytes.TrimSpace(raw)) == 0 {
			return nil, fmt.Errorf("%w: mcp %s %s returned an empty result", ErrMCPProtocol, c.name, method)
		}
		return resultOrNull(raw), nil
	}
	return nil, nil
}

func (c *MCPClient) doTimedNotify(ctx context.Context, transport mcpTransport, method string, params any) error {
	_, err := c.doTimedCall(ctx, transport, method, params, false)
	return err
}

func (c *MCPClient) bindLifecycleCancel(ctx context.Context, cancel context.CancelFunc) func() bool {
	c.mu.RLock()
	life := c.lifeCtx
	c.mu.RUnlock()
	if life == nil {
		return nil
	}
	select {
	case <-life.Done():
		cancel()
		return nil
	default:
	}
	return context.AfterFunc(life, cancel)
}

// call 发送一次带 id 的 JSON-RPC 请求，并按配置在可重试错误上重连重试。
func (c *MCPClient) call(ctx context.Context, method string, params any) (jsonx.RawMessage, error) {
	if c == nil {
		return nil, errors.New("ai: mcp client is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	_, initialized, _ := c.generationSnapshot()
	if !initialized {
		return nil, ErrMCPNotInitialized
	}
	attempts := 1
	if c.cfg.Reconnect.Enabled {
		attempts = c.cfg.Reconnect.MaxAttempts
	}
	var lastErr error
	var failedGen uint64
	needReinit := false
	for attempt := 0; attempt < attempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, c.wrapTimeoutError(method, err)
		}
		if c.isClosed() {
			return nil, ErrMCPClosed
		}
		if attempt > 0 {
			if err := c.sleepReconnect(ctx, attempt-1); err != nil {
				return nil, c.wrapTimeoutError(method, err)
			}
			if needReinit {
				if _, err := c.reinitializeForGen(ctx, failedGen); err != nil {
					lastErr = err
					if !c.cfg.Reconnect.Enabled || !c.isRetryableError(ctx, err) || attempt+1 >= attempts {
						return nil, err
					}
					needReinit = true
					continue
				}
			}
		}
		gen, initialized, transport := c.generationSnapshot()
		if !initialized || transport == nil {
			return nil, ErrMCPNotInitialized
		}
		raw, err := c.doTimedCall(ctx, transport, method, params, true)
		if err == nil {
			return raw, nil
		}
		lastErr = err
		if mcpErr, ok := errors.AsType[*MCPError](err); ok && mcpErr.Status == http.StatusNotFound {
			c.markSessionExpired(gen)
		}
		if !c.cfg.Reconnect.Enabled || !c.isRetryableError(ctx, err) || attempt+1 >= attempts {
			return nil, err
		}
		failedGen = gen
		needReinit = true
	}
	return nil, lastErr
}

// reinitializeForGen 在初始化互斥下重建传输/握手；若其他协程已经完成重连则复用。
// 返回 performed=true 表示本次确实重新初始化了传输（调用方/内部负责触发重连回调）。
func (c *MCPClient) ensureCallable(ctx context.Context) error {
	if c == nil {
		return errors.New("ai: mcp client is nil")
	}
	if c.isClosed() {
		return ErrMCPClosed
	}
	if c.Initialized() {
		return nil
	}
	if !c.cfg.Reconnect.Enabled {
		return ErrMCPNotInitialized
	}
	gen, _, tr := c.generationSnapshot()
	if gen == 0 || tr == nil || c.isClosed() {
		return ErrMCPNotInitialized
	}
	attempts := max(c.cfg.Reconnect.MaxAttempts, 1)
	var lastErr error
	for attempt := range attempts {
		if err := ctx.Err(); err != nil {
			return c.wrapTimeoutError("initialize", err)
		}
		if attempt > 0 {
			if err := c.sleepReconnect(ctx, attempt-1); err != nil {
				return c.wrapTimeoutError("initialize", err)
			}
		}
		_, err := c.reinitializeForGen(ctx, gen)
		if err == nil && c.Initialized() {
			return nil
		}
		if err == nil {
			err = ErrMCPNotInitialized
		}
		lastErr = err
		if !c.isRetryableError(ctx, err) {
			return err
		}
	}
	if lastErr == nil {
		lastErr = ErrMCPNotInitialized
	}
	return lastErr
}

func (c *MCPClient) reinitializeForGen(ctx context.Context, failedGen uint64) (bool, error) {
	c.initMu.Lock()
	if c.isClosed() {
		c.initMu.Unlock()
		return false, ErrMCPClosed
	}
	c.mu.RLock()
	gen := c.generation
	initialized := c.initialized
	c.mu.RUnlock()
	if gen != failedGen && initialized {
		c.initMu.Unlock()
		return false, nil
	}
	_, err := c.initializeLocked(ctx, true)
	c.initMu.Unlock()
	if err != nil {
		return false, err
	}
	c.notifyReconnect()
	return true, nil
}

func (c *MCPClient) reconnectBackground(failedGen uint64) {
	attempts := max(c.cfg.Reconnect.MaxAttempts, 1)
	ctx := c.lifecycleContext()
	for attempt := range attempts {
		if ctx.Err() != nil || c.isClosed() {
			return
		}
		if err := c.sleepReconnect(ctx, attempt); err != nil {
			return
		}
		_, err := c.reinitializeForGen(ctx, failedGen)
		if err == nil {
			return
		}
		if ctx.Err() != nil || c.isClosed() || !c.isRetryableError(ctx, err) {
			return
		}
	}
}

func (c *MCPClient) lifecycleContext() context.Context {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.lifeCtx != nil {
		return c.lifeCtx
	}
	return context.Background()
}

// handleTransportClosed 由持久传输在意外 EOF/子进程退出/协议流错误时调用。
func (c *MCPClient) handleTransportClosed(gen uint64, _ error) {
	if c == nil || c.isClosed() || !c.cfg.Reconnect.Enabled {
		return
	}
	c.mu.RLock()
	current := c.generation
	c.mu.RUnlock()
	if gen != current {
		return
	}
	c.markSessionExpired(gen)
	c.cancelWatch()
	c.startBackground(func() { c.reconnectBackground(gen) })
}

// MCPTool 是 tools/list 返回的工具定义。
type MCPTool struct {
	Name        string           `json:"name"`
	Description string           `json:"description,omitempty"`
	InputSchema jsonx.RawMessage `json:"inputSchema,omitempty"`
}

// Tools 调用 tools/list 并跟随 nextCursor 分页直到完成，返回按名称排序、
// 去重后的远程工具列表。分页次数/工具总数有界，畸形或循环游标返回 ErrMCPProtocol。
func (c *MCPClient) Tools(ctx context.Context) ([]MCPTool, error) {
	if c == nil {
		return nil, errors.New("ai: mcp client is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := c.ensureCallable(ctx); err != nil {
		return nil, err
	}
	limits := c.resourceLimits
	if limits.maxToolPages <= 0 {
		limits.maxToolPages = maxMCPToolPages
	}
	if limits.maxTools <= 0 {
		limits.maxTools = maxMCPTools
	}
	seenCursors := make(map[string]bool)
	var collected []MCPTool
	cursor := ""
	for page := 0; page < limits.maxToolPages; page++ {
		params := struct {
			Cursor string `json:"cursor,omitempty"`
		}{Cursor: cursor}
		raw, err := c.call(ctx, "tools/list", params)
		if err != nil {
			return nil, err
		}
		var result struct {
			Tools      []MCPTool        `json:"tools"`
			NextCursor jsonx.RawMessage `json:"nextCursor,omitempty"`
		}
		if err := jsonx.Unmarshal(raw, &result); err != nil {
			return nil, fmt.Errorf("ai: mcp %s tools/list: %w: decode: %w", c.name, ErrMCPProtocol, err)
		}
		nextCursor, err := parseMCPCursor(result.NextCursor)
		if err != nil {
			return nil, fmt.Errorf("ai: mcp %s tools/list: %w", c.name, err)
		}
		for _, tool := range result.Tools {
			if strings.TrimSpace(tool.Name) == "" {
				continue
			}
			if len(collected)+1 > limits.maxTools {
				return nil, fmt.Errorf("ai: mcp %s tools/list: %w: %w: tool count exceeds %d", c.name, ErrMCPProtocol, ErrMCPLimit, limits.maxTools)
			}
			if len(tool.InputSchema) > 0 {
				if !tool.InputSchema.IsValid() || !isJSONObject(tool.InputSchema) {
					tool.InputSchema = jsonx.RawMessage(`{"type":"object"}`)
				} else {
					tool.InputSchema = jsonx.RawMessage(append([]byte(nil), tool.InputSchema...))
				}
			}
			collected = append(collected, tool)
		}
		if nextCursor == "" {
			return dedupeSortMCPTools(collected), nil
		}
		if seenCursors[nextCursor] || nextCursor == cursor {
			return nil, fmt.Errorf("ai: mcp %s tools/list: %w: pagination cursor loop detected", c.name, ErrMCPProtocol)
		}
		seenCursors[nextCursor] = true
		cursor = nextCursor
	}
	return nil, fmt.Errorf("ai: mcp %s tools/list: %w: %w: page count exceeds %d", c.name, ErrMCPProtocol, ErrMCPLimit, limits.maxToolPages)
}

func parseMCPCursor(raw jsonx.RawMessage) (string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "", nil
	}
	if trimmed[0] != '"' {
		return "", fmt.Errorf("%w: nextCursor must be a string or null", ErrMCPProtocol)
	}
	var cursor string
	if err := jsonx.Unmarshal(trimmed, &cursor); err != nil {
		return "", fmt.Errorf("%w: decode nextCursor: %w", ErrMCPProtocol, err)
	}
	if strings.ContainsAny(cursor, "\x00") {
		return "", fmt.Errorf("%w: nextCursor contains NUL", ErrMCPProtocol)
	}
	return cursor, nil
}

func isJSONObject(raw jsonx.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && trimmed[0] == '{'
}

// dedupeSortMCPTools 保留首次出现的同名工具并确定性排序（名称相同按定义排序）。
func dedupeSortMCPTools(tools []MCPTool) []MCPTool {
	if len(tools) == 0 {
		return nil
	}
	out := make([]MCPTool, 0, len(tools))
	seen := make(map[string]bool, len(tools))
	for _, tool := range tools {
		if seen[tool.Name] {
			continue
		}
		seen[tool.Name] = true
		out = append(out, tool)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		if out[i].Description != out[j].Description {
			return out[i].Description < out[j].Description
		}
		return bytes.Compare(out[i].InputSchema, out[j].InputSchema) < 0
	})
	return out
}

// ToolPermission 返回 MCP 工具对应的权限串。
//
// 约定为 ai.tool.<server>.<name>；插件可在配置里按暴露名覆盖。
func ToolPermission(server, name string) string {
	return "ai.tool." + strings.TrimSpace(server) + "." + strings.TrimSpace(name)
}

// MCPToolName 返回暴露给模型的工具名：<server>_<tool>，只保留字母/数字/_-。
//
// 模型函数名通常只允许 [A-Za-z0-9_-]，MCP 工具名可能包含点号或斜杠；权限串
// 仍使用原始 server/name，避免暴露名变化导致授权漂移。
func MCPToolName(server, name string) string {
	out := sanitizeToolName(server) + "_" + sanitizeToolName(name)
	if len(out) > 128 {
		out = out[:128]
	}
	return out
}

func sanitizeToolName(value string) string {
	value = strings.TrimSpace(value)
	var b strings.Builder
	for _, r := range value {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	out := strings.Trim(b.String(), "_")
	if out == "" {
		return "tool"
	}
	return out
}

// AsTool 把 MCP 工具定义转成 Registry 工具。
func (t MCPTool) AsTool(server string) Tool {
	schema := t.InputSchema
	if len(schema) == 0 || !schema.IsValid() || !isJSONObject(schema) {
		schema = jsonx.RawMessage(`{"type":"object","properties":{}}`)
	}
	return Tool{
		Name:        MCPToolName(server, t.Name),
		Description: t.Description,
		Schema:      schema,
		Permission:  ToolPermission(server, t.Name),
	}
}

// ToolExecutor 返回调用指定远程工具的 executor。
func (c *MCPClient) ToolExecutor(remoteName string) ToolExecutor {
	return mcpToolExecutor{client: c, name: remoteName}
}

type mcpToolExecutor struct {
	client *MCPClient
	name   string
}

func (e mcpToolExecutor) Execute(ctx context.Context, args jsonx.RawMessage) (string, error) {
	return e.client.CallTool(ctx, e.name, args)
}

// MCPContent 是 tools/call 返回的内容项。
type MCPContent struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	Data     string `json:"data,omitempty"`
	MIMEType string `json:"mimeType,omitempty"`
}

// CallTool 调用一个远程工具，返回文本化结果。
func (c *MCPClient) CallTool(ctx context.Context, name string, args jsonx.RawMessage) (string, error) {
	if c == nil {
		return "", errors.New("ai: mcp client is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := c.ensureCallable(ctx); err != nil {
		return "", err
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return "", fmt.Errorf("%w: tool name is empty", ErrMCPProtocol)
	}
	normalized, err := normalizeToolArguments(args)
	if err != nil {
		return "", err
	}
	params := struct {
		Name      string           `json:"name"`
		Arguments jsonx.RawMessage `json:"arguments"`
	}{Name: name, Arguments: normalized}
	raw, err := c.call(ctx, "tools/call", params)
	if err != nil {
		return "", err
	}
	var result struct {
		Content []MCPContent `json:"content"`
		IsError bool         `json:"isError,omitempty"`
	}
	if err := jsonx.Unmarshal(raw, &result); err != nil {
		return "", fmt.Errorf("%w: decode tools/call: %w", ErrMCPProtocol, err)
	}
	output := renderMCPContent(result.Content, c.resourceLimits.maxToolOutput)
	if result.IsError {
		output = c.redactor.redact(output)
		return output, fmt.Errorf("%w: tool %s: %s", ErrMCPToolError, name, output)
	}
	return output, nil
}

func renderMCPContent(content []MCPContent, maxBytes int) string {
	if maxBytes <= 0 {
		maxBytes = maxMCPToolOutputBytes
	}
	var b strings.Builder
	for _, item := range content {
		switch item.Type {
		case "text":
			b.WriteString(item.Text)
			if !strings.HasSuffix(item.Text, "\n") {
				b.WriteByte('\n')
			}
		default:
			raw, err := jsonx.Marshal(item)
			if err != nil {
				fmt.Fprintf(&b, "[%s]\n", item.Type)
				continue
			}
			fmt.Fprintf(&b, "[%s] %s\n", item.Type, raw)
		}
	}
	out := strings.TrimSpace(b.String())
	if out == "" {
		return "（工具没有返回文本内容）"
	}
	if len(out) > maxBytes {
		cut := maxBytes
		for cut > 0 && !isUTF8Start(out[cut]) {
			cut--
		}
		out = out[:cut] + "\n…（结果已截断）"
	}
	return out
}

func isUTF8Start(b byte) bool { return b&0xC0 != 0x80 }

type rpcRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      int64  `json:"id,omitzero"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type rpcResponse struct {
	JSONRPC string           `json:"jsonrpc,omitempty"`
	ID      int64            `json:"id,omitzero"`
	Method  string           `json:"method,omitempty"`
	Params  jsonx.RawMessage `json:"params,omitempty"`
	Result  jsonx.RawMessage `json:"result,omitempty"`
	Error   *MCPError        `json:"error,omitempty"`
}

// MCPError 是 JSON-RPC error 或 HTTP 错误的可读表示。
type MCPError struct {
	Code    int              `json:"code,omitempty"`
	Message string           `json:"message,omitempty"`
	Data    jsonx.RawMessage `json:"data,omitempty"`
	Status  int              `json:"-"`
}

func (e *MCPError) Error() string {
	if e == nil {
		return "ai: mcp error"
	}
	prefix := "ai: mcp error"
	if e.Status > 0 {
		prefix = fmt.Sprintf("ai: mcp http %d", e.Status)
	} else if e.Code != 0 {
		prefix = fmt.Sprintf("ai: mcp rpc %d", e.Code)
	}
	message := strings.TrimSpace(e.Message)
	if message == "" {
		message = http.StatusText(e.Status)
	}
	if message == "" {
		return prefix
	}
	return prefix + ": " + message
}

func readLimited(r io.Reader, limit int64) ([]byte, error) {
	raw, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > limit {
		return nil, fmt.Errorf("%w: %w: response exceeds %d bytes", ErrMCPProtocol, ErrMCPLimit, limit)
	}
	return raw, nil
}

func resultOrNull(raw jsonx.RawMessage) jsonx.RawMessage {
	if len(bytes.TrimSpace(raw)) == 0 {
		return jsonx.RawMessage("null")
	}
	return raw
}
