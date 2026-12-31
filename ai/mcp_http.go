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
	"strings"
	"sync"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

func newMCPHTTPClient(allowInsecureHTTP bool) *http.Client {
	return &http.Client{
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return checkEndpointRedirect(req, via, allowInsecureHTTP)
		},
	}
}

func newMCPTransport(cfg MCPConfig, client *MCPClient) (mcpTransport, error) {
	switch cfg.Transport {
	case MCPTransportStdio:
		return newStdioTransport(cfg, client), nil
	case MCPTransportSSE:
		return &legacySSETransport{
			client:        client,
			endpoint:      cfg.URL,
			headers:       cfg.Headers,
			httpClient:    client.client,
			pending:       make(map[int64]chan mcpAsyncResult),
			closed:        make(chan struct{}),
			allowInsecure: cfg.AllowInsecureHTTP,
		}, nil
	default:
		return &streamableHTTPTransport{
			client:     client,
			endpoint:   cfg.URL,
			headers:    cfg.Headers,
			httpClient: client.client,
		}, nil
	}
}

// --- Streamable HTTP transport ---

type streamableHTTPTransport struct {
	client     *MCPClient
	endpoint   string
	headers    map[string]string
	httpClient *http.Client
}

func (t *streamableHTTPTransport) Start(context.Context, *MCPClient) error { return nil }

func (t *streamableHTTPTransport) Close() error { return nil }

func (t *streamableHTTPTransport) RoundTrip(ctx context.Context, req rpcRequest, payload []byte, wantResponse bool) (RawMessage, error) {
	httpReq, err := t.newRequest(ctx, http.MethodPost, t.endpoint, payload, req.Method != "initialize")
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	// MCP Streamable HTTP 要求客户端同时接受 JSON 与 SSE。
	httpReq.Header.Set("Accept", "application/json, text/event-stream")
	resp, err := t.httpClient.Do(httpReq)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	t.client.captureSession(resp)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, t.client.httpError(resp)
	}
	if !wantResponse {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, t.client.resourceLimits.maxResponseBytes+1))
		return nil, nil
	}
	if strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream") {
		return t.decodeEventStream(ctx, resp.Body, req.ID)
	}
	rawResp, err := readLimited(resp.Body, t.client.resourceLimits.maxResponseBytes)
	if err != nil {
		return nil, err
	}
	if len(bytes.TrimSpace(rawResp)) == 0 {
		return nil, fmt.Errorf("%w: mcp %s %s returned an empty body", ErrMCPProtocol, t.client.name, req.Method)
	}
	var decoded rpcResponse
	if err := jsonx.Unmarshal(rawResp, &decoded); err != nil {
		return nil, fmt.Errorf("%w: decode: %w", ErrMCPProtocol, err)
	}
	if decoded.ID != req.ID {
		return nil, fmt.Errorf("%w: id mismatch (got %d want %d)", ErrMCPProtocol, decoded.ID, req.ID)
	}
	if decoded.Error != nil {
		return nil, decoded.Error
	}
	return resultOrNull(decoded.Result), nil
}

func (t *streamableHTTPTransport) newRequest(ctx context.Context, method, endpoint string, payload []byte, withSession bool) (*http.Request, error) {
	var body io.Reader
	if payload != nil {
		body = bytes.NewReader(payload)
	}
	httpReq, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return nil, fmt.Errorf("ai: mcp %s request: %w", t.client.name, err)
	}
	for key, value := range t.headers {
		httpReq.Header.Set(key, value)
	}
	if withSession {
		if session := t.client.sessionSnapshot(); session != "" {
			httpReq.Header.Set("Mcp-Session-Id", session)
		}
		if version := t.client.protocolVersionSnapshot(); version != "" {
			httpReq.Header.Set("MCP-Protocol-Version", version)
		}
	}
	return httpReq, nil
}

// isMCPSSEDecoderLimitError 报告错误是否来自共享 SSE 解码器的容量/大小限制。
func isMCPSSEDecoderLimitError(err error) bool {
	return errors.Is(err, errSSELineTooLong) ||
		errors.Is(err, errSSEStreamTooLarge) ||
		errors.Is(err, errSSETooManyEvents)
}

// wrapMCPSSEDecoderError 将 MCP SSE 解码器错误映射为稳定的协议错误；
// 所有解码器超限错误同时携带 ErrMCPProtocol 与 ErrMCPLimit。
func wrapMCPSSEDecoderError(err error) error {
	if isMCPSSEDecoderLimitError(err) {
		return fmt.Errorf("%w: %w: read sse stream: %w", ErrMCPProtocol, ErrMCPLimit, err)
	}
	return fmt.Errorf("%w: read sse stream: %w", ErrMCPProtocol, err)
}

func (t *streamableHTTPTransport) decodeEventStream(ctx context.Context, r io.Reader, id int64) (RawMessage, error) {
	decoder := newSSEDecoder(r)
	decoder.maxLine = int(t.client.resourceLimits.maxResponseBytes)
	if decoder.maxLine <= 0 {
		decoder.maxLine = maxMCPResponseBytes
	}
	decoder.maxTotal = decoder.maxLine
	var data []string
	dataSize := 0
	flush := func() (RawMessage, bool, error) {
		if len(data) == 0 {
			return nil, false, nil
		}
		raw := []byte(strings.Join(data, "\n"))
		data = data[:0]
		dataSize = 0
		if len(raw) > decoder.maxLine {
			return nil, false, fmt.Errorf("%w: %w: response exceeds %d bytes", ErrMCPProtocol, ErrMCPLimit, decoder.maxLine)
		}
		var resp rpcResponse
		if err := jsonx.Unmarshal(raw, &resp); err != nil {
			return nil, false, fmt.Errorf("%w: decode sse message: %w", ErrMCPProtocol, err)
		}
		if resp.Method != "" && resp.ID == 0 {
			t.client.dispatchNotification(resp.Method, resp.Params)
			return nil, false, nil
		}
		if resp.ID != id {
			return nil, false, nil
		}
		if resp.Error != nil {
			return nil, true, resp.Error
		}
		return resultOrNull(resp.Result), true, nil
	}
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		line, err := readMCPEventLine(decoder, ctx)
		if err != nil {
			if errors.Is(err, io.EOF) {
				raw, found, flushErr := flush()
				if flushErr != nil {
					return nil, flushErr
				}
				if found {
					return raw, nil
				}
				return nil, fmt.Errorf("%w: sse stream ended without response %d", ErrMCPProtocol, id)
			}
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return nil, err
			}
			return nil, wrapMCPSSEDecoderError(err)
		}
		if line == "" {
			raw, found, flushErr := flush()
			if flushErr != nil {
				return nil, flushErr
			}
			if found {
				return raw, nil
			}
			continue
		}
		if strings.HasPrefix(line, ":") || strings.HasPrefix(line, "event:") || strings.HasPrefix(line, "id:") || strings.HasPrefix(line, "retry:") {
			continue
		}
		if after, ok := strings.CutPrefix(line, "data:"); ok {
			value := strings.TrimSpace(after)
			if dataSize+len(value)+1 > decoder.maxLine {
				return nil, fmt.Errorf("%w: %w: read sse stream: response exceeds %d bytes", ErrMCPProtocol, ErrMCPLimit, decoder.maxLine)
			}
			data = append(data, value)
			dataSize += len(value) + 1
		}
	}
}

// readMCPEventLine 从 sseDecoder 底层按行读取，复用其大小限制语义。
func readMCPEventLine(d *sseDecoder, ctx context.Context) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return d.readLine()
}

func (c *MCPClient) captureSession(resp *http.Response) {
	if resp == nil {
		return
	}
	if session := strings.TrimSpace(resp.Header.Get("Mcp-Session-Id")); session != "" {
		c.setSessionID(session)
	}
}

func (c *MCPClient) httpError(resp *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
	var rpc rpcResponse
	if jsonx.Unmarshal(body, &rpc) == nil && rpc.Error != nil {
		err := c.sanitizeMCPError(rpc.Error)
		err.Status = resp.StatusCode
		return err
	}
	message := strings.TrimSpace(string(body))
	if message == "" {
		message = http.StatusText(resp.StatusCode)
	}
	return &MCPError{Status: resp.StatusCode, Message: c.redactor.redact(message)}
}

// decodeSSEResponse 解析完整响应体中的 SSE 消息（兼容旧测试与 fuzz 入口）。
func decodeSSEResponse(r io.Reader, id int64) (RawMessage, error) {
	return decodeSSEResponseWithHandler(r, id, nil)
}

func decodeSSEResponseWithHandler(r io.Reader, id int64, onNotification MCPNotificationHandler) (RawMessage, error) {
	scanner := bufio.NewScanner(&mcpLimitedStream{r: r, left: maxMCPResponseBytes})
	scanner.Buffer(make([]byte, 64*1024), maxMCPResponseBytes)
	var data []string
	flush := func() (RawMessage, bool, error) {
		if len(data) == 0 {
			return nil, false, nil
		}
		raw := []byte(strings.Join(data, "\n"))
		data = data[:0]
		var resp rpcResponse
		if err := jsonx.Unmarshal(raw, &resp); err != nil {
			return nil, false, fmt.Errorf("%w: decode sse message: %w", ErrMCPProtocol, err)
		}
		if resp.Method != "" && resp.ID == 0 {
			if onNotification != nil {
				onNotification(resp.Method, resp.Params)
			}
			return nil, false, nil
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
		if strings.HasPrefix(line, ":") || strings.HasPrefix(line, "event:") || strings.HasPrefix(line, "id:") || strings.HasPrefix(line, "retry:") {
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
		if errors.Is(err, errMCPStreamExceeded) || errors.Is(err, bufio.ErrTooLong) {
			return nil, fmt.Errorf("%w: %w: read sse stream: response exceeds %d bytes", ErrMCPProtocol, ErrMCPLimit, maxMCPResponseBytes)
		}
		return nil, fmt.Errorf("%w: read sse stream: %w", ErrMCPProtocol, err)
	}
	return nil, fmt.Errorf("%w: sse stream ended without response %d", ErrMCPProtocol, id)
}

var errMCPStreamExceeded = errors.New("ai: mcp sse stream exceeds size limit")

type mcpLimitedStream struct {
	r       io.Reader
	left    int64
	expired bool
}

func (l *mcpLimitedStream) Read(p []byte) (int, error) {
	if l == nil || l.r == nil {
		return 0, io.EOF
	}
	if l.left <= 0 {
		l.expired = true
		return 0, errMCPStreamExceeded
	}
	if int64(len(p)) > l.left {
		p = p[:l.left]
	}
	n, err := l.r.Read(p)
	l.left -= int64(n)
	return n, err
}

// streamableHTTP watch: 服务器通过 GET SSE 推送 tools/list_changed 等通知。

func (c *MCPClient) syncWatch() {
	if c == nil || c.cfg.Transport != MCPTransportStreamableHTTP {
		return
	}
	c.mu.RLock()
	gen := c.generation
	c.mu.RUnlock()
	c.syncWatchFor(gen)
}

func (c *MCPClient) syncWatchFor(gen uint64) {
	if c == nil || c.cfg.Transport != MCPTransportStreamableHTTP {
		return
	}
	c.mu.RLock()
	initialized := c.initialized
	currentGen := c.generation
	closed := c.closed
	c.mu.RUnlock()
	if closed || !initialized || gen != currentGen || !c.hasNotificationHandler() {
		c.cancelWatch()
		return
	}
	c.startWatch(gen)
}

func (c *MCPClient) cancelWatch() {
	c.watchMu.Lock()
	cancel := c.watchCancel
	c.watchCancel = nil
	c.watchMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (c *MCPClient) startWatch(gen uint64) {
	c.cancelWatch()
	c.mu.RLock()
	life := c.lifeCtx
	closed := c.closed
	c.mu.RUnlock()
	if life == nil || closed {
		return
	}
	ctx, cancel := context.WithCancel(life)
	c.watchMu.Lock()
	c.watchCancel = cancel
	c.watchMu.Unlock()
	if !c.startBackground(func() {
		defer cancel()
		c.watchLoop(ctx, gen)
	}) {
		cancel()
		c.watchMu.Lock()
		c.watchCancel = nil
		c.watchMu.Unlock()
	}
}

func (c *MCPClient) watchLoop(ctx context.Context, gen uint64) {
	if ctx.Err() != nil || c.isClosed() {
		return
	}
	err, retry := c.runHTTPWatch(ctx)
	if !retry || ctx.Err() != nil || c.isClosed() {
		return
	}
	if !c.cfg.Reconnect.Enabled || !c.isRetryableError(ctx, err) {
		return
	}
	// watch 流断开使当前会话失效，协调后续调用等待同一次重连。
	c.markSessionExpired(gen)
	// 触发重连；reinitializeForGen 成功后会重新启动新的 watch 并取消本 watch。
	c.reconnectBackground(gen)
}

func (c *MCPClient) runHTTPWatch(ctx context.Context) (error, bool) {
	_, _, tr := c.generationSnapshot()
	httpTransport, ok := tr.(*streamableHTTPTransport)
	if !ok {
		return nil, false
	}
	c.mu.RLock()
	life := c.lifeCtx
	c.mu.RUnlock()
	if life == nil {
		return nil, false
	}
	req, err := httpTransport.newRequest(ctx, http.MethodGet, httpTransport.endpoint, nil, true)
	if err != nil {
		return err, true
	}
	req.Header.Set("Accept", "text/event-stream")
	resp, err := httpTransport.httpClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, false
		}
		return err, true
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		httpErr := c.httpError(resp)
		if mcpErr, ok := errors.AsType[*MCPError](httpErr); ok {
			switch mcpErr.Status {
			case http.StatusMethodNotAllowed, http.StatusNotFound, http.StatusForbidden,
				http.StatusUnauthorized, http.StatusBadRequest, http.StatusNotImplemented:
				if mcpErr.Status == http.StatusNotFound && c.cfg.Reconnect.Enabled {
					return httpErr, true
				}
				return nil, false
			}
		}
		return httpErr, true
	}
	if !strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream") {
		return nil, false
	}
	decoder := newSSEDecoder(resp.Body)
	decoder.maxLine = int(c.resourceLimits.maxResponseBytes)
	if decoder.maxLine <= 0 {
		decoder.maxLine = maxMCPResponseBytes
	}
	// watch 是随客户端生命周期长期存活的持久通知流，只保留单行/单帧限制；
	// 禁用累计字节/事件配额，避免长连接在正常通知累积后被误判为协议错误。
	decoder.maxTotal = 0
	decoder.maxEvents = 0
	for {
		frame, err := decoder.Next(ctx)
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return nil, false
			}
			if errors.Is(err, io.EOF) {
				return &mcpTransportError{text: "ai: mcp watch stream ended", cause: io.EOF}, true
			}
			return wrapMCPSSEDecoderError(err), true
		}
		data := strings.TrimSpace(frame.Data)
		if data == "" {
			continue
		}
		var msg rpcResponse
		if err := jsonx.Unmarshal([]byte(data), &msg); err != nil {
			return fmt.Errorf("%w: decode sse message: %w", ErrMCPProtocol, err), true
		}
		if msg.Method != "" && msg.ID == 0 {
			c.dispatchNotification(msg.Method, msg.Params)
		}
	}
}

// --- Legacy HTTP+SSE transport (protocol 2024-11-05) ---

type mcpAsyncResult struct {
	result RawMessage
	err    error
}

type legacySSETransport struct {
	client        *MCPClient
	endpoint      string
	headers       map[string]string
	httpClient    *http.Client
	allowInsecure bool

	mu           sync.Mutex
	messageURL   string
	streamCancel context.CancelFunc
	streamBody   io.Closer
	pending      map[int64]chan mcpAsyncResult
	closed       chan struct{}
	closeOnce    sync.Once
	closing      bool
	wg           sync.WaitGroup
}

func (t *legacySSETransport) Start(ctx context.Context, c *MCPClient) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	life := c.lifecycleContext()
	streamCtx, cancel := context.WithCancel(life)
	t.mu.Lock()
	t.streamCancel = cancel
	t.mu.Unlock()

	req, err := http.NewRequestWithContext(streamCtx, http.MethodGet, t.endpoint, nil)
	if err != nil {
		cancel()
		return err
	}
	for key, value := range t.headers {
		req.Header.Set(key, value)
	}
	req.Header.Set("Accept", "text/event-stream")

	type connectResult struct {
		resp *http.Response
		err  error
	}
	connCh := make(chan connectResult, 1)
	go func() {
		resp, doErr := t.httpClient.Do(req)
		connCh <- connectResult{resp: resp, err: doErr}
	}()

	var resp *http.Response
	select {
	case <-ctx.Done():
		cancel()
		res := <-connCh
		if res.resp != nil {
			_ = res.resp.Body.Close()
		}
		return ctx.Err()
	case res := <-connCh:
		if res.err != nil {
			cancel()
			return res.err
		}
		resp = res.resp
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		httpErr := c.httpError(resp)
		_ = resp.Body.Close()
		cancel()
		return httpErr
	}
	c.captureSession(resp)
	if !strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream") {
		_ = resp.Body.Close()
		cancel()
		return fmt.Errorf("%w: legacy sse endpoint did not return text/event-stream", ErrMCPProtocol)
	}
	t.mu.Lock()
	t.streamBody = resp.Body
	t.mu.Unlock()

	decoder := newSSEDecoder(resp.Body)
	decoder.maxLine = int(c.resourceLimits.maxResponseBytes)
	if decoder.maxLine <= 0 {
		decoder.maxLine = maxMCPResponseBytes
	}
	// 旧版 SSE 事件流为持久连接，仅限制单行/单帧大小，不限制生命周期累计量。
	decoder.maxTotal = 0
	decoder.maxEvents = 0
	// 先同步读取 endpoint 事件，再移交后台持续消费。
	// 启动阶段用等待 context 限制握手，同时流本身绑定客户端生命周期。
	for {
		type frameResult struct {
			frame sseFrame
			err   error
		}
		frameCh := make(chan frameResult, 1)
		go func() {
			frame, err := decoder.Next(streamCtx)
			frameCh <- frameResult{frame: frame, err: err}
		}()
		var frame sseFrame
		var frameErr error
		select {
		case <-ctx.Done():
			cancel()
			_ = resp.Body.Close()
			<-frameCh
			return ctx.Err()
		case res := <-frameCh:
			frame, frameErr = res.frame, res.err
		}
		if frameErr != nil {
			_ = resp.Body.Close()
			cancel()
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if errors.Is(frameErr, io.EOF) {
				return fmt.Errorf("%w: legacy sse stream ended before endpoint event", ErrMCPProtocol)
			}
			return wrapMCPSSEDecoderError(frameErr)
		}
		if frame.Event != "endpoint" {
			if frame.Event == "" && strings.HasPrefix(strings.TrimSpace(frame.Data), "/") {
				// 容忍未显式标注 event: endpoint 的实现。
			} else {
				continue
			}
		}
		rawEndpoint := strings.TrimSpace(frame.Data)
		if rawEndpoint == "" {
			_ = resp.Body.Close()
			cancel()
			return fmt.Errorf("%w: legacy sse endpoint event is empty", ErrMCPProtocol)
		}
		base, err := url.Parse(t.endpoint)
		if err != nil {
			_ = resp.Body.Close()
			cancel()
			return err
		}
		ref, err := url.Parse(rawEndpoint)
		if err != nil {
			_ = resp.Body.Close()
			cancel()
			return fmt.Errorf("%w: legacy sse endpoint url: %w", ErrMCPProtocol, err)
		}
		if ref.User != nil {
			_ = resp.Body.Close()
			cancel()
			return fmt.Errorf("%w: legacy sse endpoint must not include credentials", ErrMCPProtocol)
		}
		resolved := base.ResolveReference(ref)
		if resolved.Scheme != "http" && resolved.Scheme != "https" {
			_ = resp.Body.Close()
			cancel()
			return fmt.Errorf("%w: legacy sse endpoint must be http(s)", ErrMCPProtocol)
		}
		if !strings.EqualFold(resolved.Host, base.Host) {
			_ = resp.Body.Close()
			cancel()
			return fmt.Errorf("%w: legacy sse endpoint must stay on the configured host", ErrMCPProtocol)
		}
		if resolved.Scheme == "http" && !t.allowInsecure && !isLoopbackHost(resolved.Hostname()) {
			_ = resp.Body.Close()
			cancel()
			return fmt.Errorf("%w: legacy sse endpoint uses insecure http", ErrMCPProtocol)
		}
		t.mu.Lock()
		t.messageURL = resolved.String()
		t.mu.Unlock()
		if session := strings.TrimSpace(resolved.Query().Get("sessionId")); session != "" {
			c.setSessionID(session)
		} else if session := strings.TrimSpace(resolved.Query().Get("session_id")); session != "" {
			c.setSessionID(session)
		}
		// 后台继续消费同一 SSE 流（decoder 单 goroutine 顺序读取）。
		t.wg.Go(func() {
			defer func() { _ = resp.Body.Close() }()
			t.consumeStream(streamCtx, decoder, c)
		})
		return nil
	}
}

func (t *legacySSETransport) consumeStream(ctx context.Context, decoder *sseDecoder, c *MCPClient) {
	gen, _, _ := c.generationSnapshot()
	var terminal error
	for {
		frame, err := decoder.Next(ctx)
		if err != nil {
			if ctx.Err() != nil {
				terminal = ctx.Err()
			} else if errors.Is(err, io.EOF) {
				terminal = fmt.Errorf("%w: legacy sse stream closed", ErrMCPTransport)
			} else {
				terminal = wrapMCPSSEDecoderError(err)
			}
			break
		}
		data := strings.TrimSpace(frame.Data)
		if data == "" {
			continue
		}
		var msg rpcResponse
		if err := jsonx.Unmarshal([]byte(data), &msg); err != nil {
			terminal = fmt.Errorf("%w: decode sse message: %w", ErrMCPProtocol, err)
			break
		}
		if msg.Method != "" && msg.ID == 0 {
			c.dispatchNotification(msg.Method, msg.Params)
			continue
		}
		if msg.ID != 0 {
			t.mu.Lock()
			ch := t.pending[msg.ID]
			if ch != nil {
				delete(t.pending, msg.ID)
			}
			t.mu.Unlock()
			if ch != nil {
				if msg.Error != nil {
					ch <- mcpAsyncResult{err: msg.Error}
				} else {
					ch <- mcpAsyncResult{result: resultOrNull(msg.Result)}
				}
			}
		}
	}
	t.mu.Lock()
	closing := t.closing
	t.mu.Unlock()
	t.failPending(terminal)
	if !closing {
		c.handleTransportClosed(gen, terminal)
	}
}

func (t *legacySSETransport) failPending(err error) {
	t.mu.Lock()
	pending := t.pending
	t.pending = make(map[int64]chan mcpAsyncResult)
	t.mu.Unlock()
	for _, ch := range pending {
		select {
		case ch <- mcpAsyncResult{err: err}:
		default:
		}
	}
}

func (t *legacySSETransport) messageEndpoint() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.messageURL
}

func (t *legacySSETransport) RoundTrip(ctx context.Context, req rpcRequest, payload []byte, wantResponse bool) (RawMessage, error) {
	messageURL := t.messageEndpoint()
	if messageURL == "" {
		return nil, fmt.Errorf("%w: legacy sse message endpoint is not ready", ErrMCPTransport)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, messageURL, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json, text/event-stream")
	for key, value := range t.headers {
		httpReq.Header.Set(key, value)
	}

	var pendingCh chan mcpAsyncResult
	if wantResponse {
		pendingCh = make(chan mcpAsyncResult, 1)
		t.mu.Lock()
		select {
		case <-t.closed:
			t.mu.Unlock()
			return nil, fmt.Errorf("%w: legacy sse closed", ErrMCPTransport)
		default:
		}
		if t.closing {
			t.mu.Unlock()
			return nil, fmt.Errorf("%w: legacy sse closed", ErrMCPTransport)
		}
		t.pending[req.ID] = pendingCh
		t.mu.Unlock()
		defer func() {
			t.mu.Lock()
			if current, ok := t.pending[req.ID]; ok && current == pendingCh {
				delete(t.pending, req.ID)
			}
			t.mu.Unlock()
		}()
	}

	resp, err := t.httpClient.Do(httpReq)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	t.client.captureSession(resp)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, t.client.httpError(resp)
	}
	if !wantResponse {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, t.client.resourceLimits.maxResponseBytes+1))
		return nil, nil
	}
	body, err := readLimited(resp.Body, t.client.resourceLimits.maxResponseBytes)
	if err != nil {
		return nil, err
	}
	if trimmed := bytes.TrimSpace(body); len(trimmed) > 0 && resp.StatusCode != http.StatusAccepted && resp.StatusCode != http.StatusNoContent {
		var decoded rpcResponse
		if err := jsonx.Unmarshal(trimmed, &decoded); err == nil && decoded.ID == req.ID {
			if decoded.Error != nil {
				return nil, decoded.Error
			}
			return resultOrNull(decoded.Result), nil
		}
		if strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "application/json") {
			return nil, fmt.Errorf("%w: legacy sse post returned invalid json response", ErrMCPProtocol)
		}
	}
	select {
	case result := <-pendingCh:
		if result.err != nil {
			return nil, result.err
		}
		return result.result, nil
	case <-t.closed:
		return nil, fmt.Errorf("%w: legacy sse closed", ErrMCPTransport)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (t *legacySSETransport) Close() error {
	t.closeOnce.Do(func() {
		t.mu.Lock()
		t.closing = true
		cancel := t.streamCancel
		body := t.streamBody
		close(t.closed)
		t.mu.Unlock()
		if cancel != nil {
			cancel()
		}
		if body != nil {
			_ = body.Close()
		}
		t.failPending(fmt.Errorf("%w: legacy sse closed", ErrMCPTransport))
		t.wg.Wait()
	})
	return nil
}
