package ai

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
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
	maxMCPResponseBytes       = 4 << 20
	maxMCPToolOutputBytes     = 16 << 10
	defaultMCPProtocolVersion = "2025-06-18"
)

var (
	// ErrMCPNotInitialized 表示在 Initialize 之前调用了工具方法。
	ErrMCPNotInitialized = errors.New("ai: mcp client is not initialized")
	// ErrMCPProtocol 表示 JSON-RPC/HTTP 响应不符合协议。
	ErrMCPProtocol = errors.New("ai: mcp protocol error")
	// ErrMCPTimeout 表示 MCP 请求超时。
	ErrMCPTimeout = errors.New("ai: mcp request timed out")
	// ErrMCPToolError 表示 MCP 工具返回 isError=true。
	ErrMCPToolError = errors.New("ai: mcp tool returned an error")
)

// MCPConfig 是一个 MCP 服务器的配置。
type MCPConfig struct {
	// Name 是服务器名，用于工具名前缀与权限串；必须是不含空白的稳定标识。
	Name string
	// URL 是 Streamable HTTP 端点（通常是 /mcp）。
	URL string
	// Headers 是附加请求头（如 Authorization）；值由配置层展开环境变量。
	Headers map[string]string
	// Timeout 是单次 HTTP 请求超时，默认 10s。
	Timeout time.Duration
	// AllowInsecureHTTP 允许非回环地址使用明文 http（默认只允许 https 或回环）。
	AllowInsecureHTTP bool
	// ClientName/ClientVersion 是 initialize 上报的客户端信息。
	ClientName    string
	ClientVersion string
	// ProtocolVersion 默认 2025-06-18。
	ProtocolVersion string
	// HTTPClient 可用于测试注入。
	HTTPClient *http.Client
}

// MCPClient 是 MCP Streamable HTTP 客户端。
//
// 会话 ID 由 initialize 响应头 Mcp-Session-Id 建立，之后每个请求自动携带。
// 该客户端不做后台重连；服务器失效时由插件在下次重载/启动时重新发现。
type MCPClient struct {
	name            string
	endpoint        string
	headers         map[string]string
	client          *http.Client
	clientName      string
	clientVersion   string
	protocolVersion string

	mu          sync.RWMutex
	sessionID   string
	initialized bool
	nextID      atomic.Int64
}

// NewMCPClient 校验配置并创建客户端；构造函数不访问网络。
func NewMCPClient(cfg MCPConfig) (*MCPClient, error) {
	name := strings.TrimSpace(cfg.Name)
	if !validToolName(name) {
		return nil, fmt.Errorf("ai: mcp server name %q is invalid", cfg.Name)
	}
	rawURL := strings.TrimSpace(cfg.URL)
	if rawURL == "" {
		return nil, fmt.Errorf("ai: mcp server %s: url is required", name)
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("ai: mcp server %s: url: %w", name, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("ai: mcp server %s: url must be http(s)", name)
	}
	if u.Host == "" {
		return nil, fmt.Errorf("ai: mcp server %s: url has no host", name)
	}
	if u.Scheme == "http" && !cfg.AllowInsecureHTTP && !isLoopbackHost(u.Hostname()) {
		return nil, fmt.Errorf("ai: mcp server %s: http is only allowed for loopback unless allow_insecure_http is set", name)
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = defaultMCPTimeout
	}
	client := cfg.HTTPClient
	if client == nil {
		client = newEndpointHTTPClient(timeout, cfg.AllowInsecureHTTP)
	}
	clientName := strings.TrimSpace(cfg.ClientName)
	if clientName == "" {
		clientName = "remilia"
	}
	version := strings.TrimSpace(cfg.ClientVersion)
	if version == "" {
		version = "v2"
	}
	protocol := strings.TrimSpace(cfg.ProtocolVersion)
	if protocol == "" {
		protocol = defaultMCPProtocolVersion
	}
	headers := make(map[string]string, len(cfg.Headers))
	for key, value := range cfg.Headers {
		if key = strings.TrimSpace(key); key == "" {
			continue
		}
		headers[key] = value
	}
	return &MCPClient{
		name:            name,
		endpoint:        rawURL,
		headers:         headers,
		client:          client,
		clientName:      clientName,
		clientVersion:   version,
		protocolVersion: protocol,
	}, nil
}

// Name 返回服务器名。
func (c *MCPClient) Name() string {
	if c == nil {
		return ""
	}
	return c.name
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

// InitializeResult 是 initialize 响应的必要字段。
type InitializeResult struct {
	ProtocolVersion string           `json:"protocolVersion"`
	Capabilities    jsonx.RawMessage `json:"capabilities,omitempty"`
	ServerInfo      struct {
		Name    string `json:"name"`
		Version string `json:"version"`
	} `json:"serverInfo"`
}

// Initialize 执行 MCP 生命周期握手并发送 initialized 通知。
func (c *MCPClient) Initialize(ctx context.Context) (InitializeResult, error) {
	if c == nil {
		return InitializeResult{}, errors.New("ai: mcp client is nil")
	}
	c.mu.Lock()
	c.sessionID = ""
	c.initialized = false
	c.mu.Unlock()
	params := struct {
		ProtocolVersion string            `json:"protocolVersion"`
		Capabilities    map[string]any    `json:"capabilities"`
		ClientInfo      map[string]string `json:"clientInfo"`
	}{
		ProtocolVersion: c.protocolVersion,
		Capabilities:    map[string]any{},
		ClientInfo: map[string]string{
			"name":    c.clientName,
			"version": c.clientVersion,
		},
	}
	raw, err := c.call(ctx, "initialize", params)
	if err != nil {
		return InitializeResult{}, err
	}
	var result InitializeResult
	if err := jsonx.Unmarshal(raw, &result); err != nil {
		return InitializeResult{}, fmt.Errorf("%w: decode initialize result: %w", ErrMCPProtocol, err)
	}
	if err := c.notify(ctx, "notifications/initialized", nil); err != nil {
		return result, err
	}
	c.mu.Lock()
	c.initialized = true
	c.mu.Unlock()
	return result, nil
}

// MCPTool 是 tools/list 返回的工具定义。
type MCPTool struct {
	Name        string           `json:"name"`
	Description string           `json:"description,omitempty"`
	InputSchema jsonx.RawMessage `json:"inputSchema,omitempty"`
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
	if len(schema) == 0 || !schema.IsValid() {
		schema = jsonx.RawMessage(`{"type":"object","properties":{}}`)
	}
	return Tool{
		Name:        MCPToolName(server, t.Name),
		Description: t.Description,
		Schema:      schema,
		Permission:  ToolPermission(server, t.Name),
	}
}

// Tools 调用 tools/list 并返回远程工具列表（按名称排序）。
func (c *MCPClient) Tools(ctx context.Context) ([]MCPTool, error) {
	if c == nil {
		return nil, errors.New("ai: mcp client is nil")
	}
	if !c.Initialized() {
		return nil, ErrMCPNotInitialized
	}
	raw, err := c.call(ctx, "tools/list", struct{}{})
	if err != nil {
		return nil, err
	}
	var result struct {
		Tools []MCPTool `json:"tools"`
	}
	if err := jsonx.Unmarshal(raw, &result); err != nil {
		return nil, fmt.Errorf("%w: decode tools/list: %w", ErrMCPProtocol, err)
	}
	out := make([]MCPTool, 0, len(result.Tools))
	for _, tool := range result.Tools {
		if strings.TrimSpace(tool.Name) == "" {
			continue
		}
		if len(tool.InputSchema) > 0 && !tool.InputSchema.IsValid() {
			tool.InputSchema = jsonx.RawMessage(`{"type":"object"}`)
		}
		out = append(out, tool)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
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
	if !c.Initialized() {
		return "", ErrMCPNotInitialized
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
	output := renderMCPContent(result.Content)
	if result.IsError {
		return output, fmt.Errorf("%w: tool %s: %s", ErrMCPToolError, name, output)
	}
	return output, nil
}

func renderMCPContent(content []MCPContent) string {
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
	if len(out) > maxMCPToolOutputBytes {
		cut := maxMCPToolOutputBytes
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

func (c *MCPClient) call(ctx context.Context, method string, params any) (jsonx.RawMessage, error) {
	id := c.nextID.Add(1)
	raw, err := jsonx.Marshal(rpcRequest{JSONRPC: "2.0", ID: id, Method: method, Params: params})
	if err != nil {
		return nil, fmt.Errorf("ai: mcp %s encode %s: %w", c.name, method, err)
	}
	httpReq, err := c.newHTTPRequest(ctx, raw)
	if err != nil {
		return nil, err
	}
	resp, err := c.client.Do(httpReq)
	if err != nil {
		return nil, c.wrapRequestError(method, err)
	}
	defer func() { _ = resp.Body.Close() }()
	c.captureSession(resp)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, c.httpError(resp)
	}
	var result jsonx.RawMessage
	if strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream") {
		result, err = decodeSSEResponse(resp.Body, id)
		if err != nil {
			return nil, fmt.Errorf("ai: mcp %s %s: %w", c.name, method, err)
		}
		return result, nil
	}
	rawResp, err := readLimited(resp.Body, maxMCPResponseBytes)
	if err != nil {
		return nil, fmt.Errorf("ai: mcp %s %s: %w", c.name, method, err)
	}
	if len(bytes.TrimSpace(rawResp)) == 0 {
		return nil, fmt.Errorf("%w: mcp %s %s returned an empty body", ErrMCPProtocol, c.name, method)
	}
	var decoded rpcResponse
	if err := jsonx.Unmarshal(rawResp, &decoded); err != nil {
		return nil, fmt.Errorf("%w: mcp %s %s decode: %w", ErrMCPProtocol, c.name, method, err)
	}
	if decoded.ID != id {
		return nil, fmt.Errorf("%w: mcp %s %s id mismatch (got %d want %d)", ErrMCPProtocol, c.name, method, decoded.ID, id)
	}
	if decoded.Error != nil {
		return nil, decoded.Error
	}
	return resultOrNull(decoded.Result), nil
}

func (c *MCPClient) notify(ctx context.Context, method string, params any) error {
	raw, err := jsonx.Marshal(rpcRequest{JSONRPC: "2.0", Method: method, Params: params})
	if err != nil {
		return fmt.Errorf("ai: mcp %s encode %s: %w", c.name, method, err)
	}
	httpReq, err := c.newHTTPRequest(ctx, raw)
	if err != nil {
		return err
	}
	resp, err := c.client.Do(httpReq)
	if err != nil {
		return c.wrapRequestError(method, err)
	}
	defer func() { _ = resp.Body.Close() }()
	c.captureSession(resp)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return c.httpError(resp)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxMCPResponseBytes))
	return nil
}

func (c *MCPClient) newHTTPRequest(ctx context.Context, body []byte) (*http.Request, error) {
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("ai: mcp %s request: %w", c.name, err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	// MCP Streamable HTTP 要求客户端同时接受 JSON 与 SSE。
	httpReq.Header.Set("Accept", "application/json, text/event-stream")
	for key, value := range c.headers {
		httpReq.Header.Set(key, value)
	}
	if session := c.SessionID(); session != "" {
		httpReq.Header.Set("Mcp-Session-Id", session)
	}
	return httpReq, nil
}

func (c *MCPClient) captureSession(resp *http.Response) {
	if resp == nil {
		return
	}
	if session := strings.TrimSpace(resp.Header.Get("Mcp-Session-Id")); session != "" {
		c.mu.Lock()
		c.sessionID = session
		c.mu.Unlock()
	}
}

func (c *MCPClient) httpError(resp *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
	message := strings.TrimSpace(string(body))
	var rpc rpcResponse
	if jsonx.Unmarshal(body, &rpc) == nil && rpc.Error != nil {
		rpc.Error.Status = resp.StatusCode
		return rpc.Error
	}
	if resp.StatusCode == http.StatusNotFound {
		c.mu.Lock()
		c.sessionID = ""
		c.initialized = false
		c.mu.Unlock()
	}
	return &MCPError{Status: resp.StatusCode, Message: message}
}

func (c *MCPClient) wrapRequestError(method string, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) || isTimeout(err) {
		return fmt.Errorf("%w: mcp %s %s: %w", ErrMCPTimeout, c.name, method, err)
	}
	return fmt.Errorf("ai: mcp %s %s: %w", c.name, method, err)
}

func decodeSSEResponse(r io.Reader, id int64) (jsonx.RawMessage, error) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), maxMCPResponseBytes)
	var data []string
	flush := func() (jsonx.RawMessage, bool, error) {
		if len(data) == 0 {
			return nil, false, nil
		}
		raw := []byte(strings.Join(data, "\n"))
		data = data[:0]
		var resp rpcResponse
		if err := jsonx.Unmarshal(raw, &resp); err != nil {
			return nil, false, fmt.Errorf("%w: decode sse message: %w", ErrMCPProtocol, err)
		}
		if resp.ID != id {
			return nil, false, nil
		}
		if resp.Error != nil {
			return nil, true, resp.Error
		}
		return resultOrNull(resp.Result), true, nil
	}
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			result, found, err := flush()
			if err != nil {
				return nil, err
			}
			if found {
				return result, nil
			}
			continue
		}
		if strings.HasPrefix(line, ":") || strings.HasPrefix(line, "event:") || strings.HasPrefix(line, "id:") {
			continue
		}
		if after, ok := strings.CutPrefix(line, "data:"); ok {
			data = append(data, strings.TrimSpace(after))
		}
	}
	result, found, err := flush()
	if err != nil {
		return nil, err
	}
	if found {
		return result, nil
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("%w: read sse stream: %w", ErrMCPProtocol, err)
	}
	return nil, fmt.Errorf("%w: sse stream ended without response %d", ErrMCPProtocol, id)
}

func readLimited(r io.Reader, limit int64) ([]byte, error) {
	raw, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > limit {
		return nil, fmt.Errorf("%w: response exceeds %d bytes", ErrMCPProtocol, limit)
	}
	return raw, nil
}

func resultOrNull(raw jsonx.RawMessage) jsonx.RawMessage {
	if len(bytes.TrimSpace(raw)) == 0 {
		return jsonx.RawMessage("null")
	}
	return raw
}
