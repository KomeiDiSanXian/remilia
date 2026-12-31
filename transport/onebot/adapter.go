// Package onebot 提供 OneBot V11 的反向/正向 WebSocket 与 http_post 适配器。
//
// 覆盖消息事件、通知/请求、常用管理 API、合并转发、引用回查、群文件与 OCR；
// 平台不支持的 action 返回 transport.ErrNotSupported。
package onebot

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/inboundhttp"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/internal/ttlmap"
	"github.com/KomeiDiSanXian/remilia/v2/internal/wskeep"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

const (
	// chatScopeTTL 与 maxChatScopes 限定历史查询学到的 chatID -> 会话类型
	// 路由缓存（#908）。过期或容量淘汰后的裸 chatID 回落到默认 group 路由；
	// 显式 private:/group: 前缀仍然优先，不受缓存影响。
	chatScopeTTL  = 24 * time.Hour
	maxChatScopes = 4096
)

// Config 是 OneBot 适配器配置。
type Config struct {
	Account identity.AccountRef
	// Mode 是 reverse（默认，本地监听）或 forward（主动连接 OneBot 实现）。
	Mode string
	// ListenAddr 是反向 WS 监听地址，如 "127.0.0.1:8080"。
	ListenAddr string
	// WSURL 是正向 WS 地址，如 "ws://127.0.0.1:3001"。
	WSURL string
	// APIURL 是 http_post 模式的 OneBot HTTP API 地址，如 "http://127.0.0.1:5700"。
	APIURL string
	// Secret 是 http_post 事件签名（HMAC-SHA1）密钥。
	Secret string
	Path   string
	// AccessToken 可选；非零时校验 query 或 Authorization。
	AccessToken     string
	EventBufferSize int
	// AllowedOrigins 是反向 WS 允许的跨源浏览器 Origin 白名单（完整
	// http/https origin，如 https://ops.example.com；省略 scheme 时按
	// http/https 同 host 处理）。默认只允许无 Origin 的非浏览器客户端与
	// 同源请求，跨源浏览器握手默认拒绝（#902）。
	AllowedOrigins []string
	// ReadHeaderTimeout/ReadTimeout/IdleTimeout 控制入站 HTTP/WS 服务器超时；
	// 零值使用 10s/30s/120s。
	ReadHeaderTimeout time.Duration
	ReadTimeout       time.Duration
	IdleTimeout       time.Duration
	// APITimeout 是 API 调用超时（WS API 与 http_post 请求上下文；nil HTTPClient
	// 时的默认 HTTP 客户端也使用该超时），<=0 时默认 10s。
	APITimeout time.Duration
	// HTTPClient 可选；用于 HTTP POST API、管理 API 与入站媒体下载。提供时保留
	// 调用方传输/TLS/代理/重定向策略；nil 时使用带 APITimeout 的默认客户端。
	HTTPClient   *http.Client
	ReconnectMin time.Duration
	ReconnectMax time.Duration
	// EnrichQuote 为 true 时，Decode 通过 get_msg 回查被引用消息，把其中的
	// 消息段写入 reply 段的 Extra["quoted"]（另附 quoted_sender/quoted_time）。
	// 默认关闭：每条引用消息会多一次平台 API 调用。
	EnrichQuote bool
	// Spool 是入站持久化队列；http_post 模式非 nil 时必须在回 204 前 Append（#349）。
	Spool spool.Spool
}

// Adapter 同时实现 transport.Source、Codec、Sink。
type Adapter struct {
	cfg    Config
	client *http.Client

	mu       sync.Mutex
	server   *http.Server
	listener net.Listener
	addr     string
	conns    map[*wsConn]struct{}
	events   chan transport.Delivery
	pending  map[string]chan apiResponse
	echo     atomic.Uint64
	// chatScopes 记录从 Decode/历史响应学到的 chatID -> "group"/"private"（#545）。
	// 裸 chatID 无法区分群号/QQ 号，历史查询优先使用学到的会话类型，未知时
	// 默认 group 保持旧行为；显式 private:/group: 前缀始终优先。缓存有 TTL
	// 与容量上限（#908），长期运行不会随聊天数量无界增长。
	chatScopes *ttlmap.Cache
	// now 可在测试注入时钟以验证缓存过期；nil 时使用 time.Now（#908）。
	now func() time.Time

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	closed bool

	forward      *wsConn
	reconnecting bool
	// afterReadLoopStarted 仅测试使用：成功重连并启动 readLoop 后调用（生产为 nil）。
	// 用于确定性复现“新连接立即断开时旧调度 goroutine 尚未退出”的竞态（#472）。
	afterReadLoopStarted func()
	originPolicy         originPolicy
	// #903：WS 保活与 deadline 默认值；仅包内测试可覆盖，不改变公开 Config。
	heartbeatInterval time.Duration
	heartbeatTimeout  time.Duration
	dialFn            func() (*wsConn, error)
}

type wsConn struct {
	conn wskeep.Conn
	mu   sync.Mutex
}

type apiResponse struct {
	Status  string           `json:"status"`
	Retcode int              `json:"retcode"`
	Message string           `json:"message"`
	Wording string           `json:"wording"`
	Echo    jsonx.RawMessage `json:"echo"`
	Data    jsonx.RawMessage `json:"data"`
}

type envelope struct {
	Echo     jsonx.RawMessage `json:"echo"`
	PostType string           `json:"post_type"`
}

type wsHeader struct {
	PostType    string `json:"post_type"`
	MessageType string `json:"message_type"`
	NoticeType  string `json:"notice_type"`
	RequestType string `json:"request_type"`
	SubType     string `json:"sub_type"`
	Time        int64  `json:"time"`
	MessageID   int64  `json:"message_id"`
	GroupID     int64  `json:"group_id"`
	UserID      int64  `json:"user_id"`
	// OperatorID / TargetID 是通知事件的标识字段（#273）：撤回、禁言、戳一戳等
	// 在同一秒内可能连续发生，缺少它们会让原生键碰撞、去重丢掉后续事件。
	OperatorID int64  `json:"operator_id"`
	TargetID   int64  `json:"target_id"`
	Flag       string `json:"flag"`
}

type wsMessage struct {
	PostType    string           `json:"post_type"`
	MessageType string           `json:"message_type"`
	NoticeType  string           `json:"notice_type"`
	RequestType string           `json:"request_type"`
	SubType     string           `json:"sub_type"`
	Time        int64            `json:"time"`
	SelfID      int64            `json:"self_id"`
	MessageID   int64            `json:"message_id"`
	GroupID     int64            `json:"group_id"`
	UserID      int64            `json:"user_id"`
	OperatorID  int64            `json:"operator_id"`
	TargetID    int64            `json:"target_id"`
	Comment     string           `json:"comment"`
	Flag        string           `json:"flag"`
	RawMessage  string           `json:"raw_message"`
	Message     jsonx.RawMessage `json:"message"`
	Sender      struct {
		UserID   int64  `json:"user_id"`
		Nickname string `json:"nickname"`
		Card     string `json:"card"`
		Role     string `json:"role"`
	} `json:"sender"`
}

func (m wsMessage) header() wsHeader {
	return wsHeader{
		PostType:    m.PostType,
		MessageType: m.MessageType,
		NoticeType:  m.NoticeType,
		RequestType: m.RequestType,
		SubType:     m.SubType,
		Time:        m.Time,
		MessageID:   m.MessageID,
		GroupID:     m.GroupID,
		UserID:      m.UserID,
		OperatorID:  m.OperatorID,
		TargetID:    m.TargetID,
		Flag:        m.Flag,
	}
}

type segmentData struct {
	Text string `json:"text"`
	QQ   string `json:"qq"`
	ID   string `json:"id"`
	URL  string `json:"url"`
	File string `json:"file"`
	Name string `json:"name"`
}

type segment struct {
	Type string      `json:"type"`
	Data segmentData `json:"data"`
}

// New 校验配置并创建适配器。
func New(cfg Config) (*Adapter, error) {
	if err := cfg.Account.Validate(); err != nil {
		return nil, err
	}
	if cfg.ListenAddr == "" {
		cfg.ListenAddr = "127.0.0.1:8080"
	}
	if cfg.Path == "" {
		cfg.Path = "/"
	}
	if cfg.Mode == "" {
		cfg.Mode = "reverse"
	}
	switch cfg.Mode {
	case "reverse":
		if cfg.ListenAddr == "" {
			cfg.ListenAddr = "127.0.0.1:8080"
		}
	case "forward":
		if cfg.WSURL == "" {
			return nil, errors.New("onebot: forward mode requires ws_url")
		}
	case "http_post":
		if cfg.ListenAddr == "" {
			return nil, errors.New("onebot: http_post mode requires listen")
		}
		if cfg.APIURL == "" {
			return nil, errors.New("onebot: http_post mode requires api_url")
		}
	default:
		return nil, fmt.Errorf("onebot: unsupported mode %q", cfg.Mode)
	}
	if cfg.ReconnectMin <= 0 {
		cfg.ReconnectMin = time.Second
	}
	if cfg.ReconnectMax <= 0 {
		cfg.ReconnectMax = time.Minute
	}
	if cfg.EventBufferSize <= 0 {
		cfg.EventBufferSize = 128
	}
	if cfg.APITimeout <= 0 {
		cfg.APITimeout = 10 * time.Second
	}
	timeouts, err := inboundhttp.Timeouts{
		ReadHeaderTimeout: cfg.ReadHeaderTimeout,
		ReadTimeout:       cfg.ReadTimeout,
		IdleTimeout:       cfg.IdleTimeout,
	}.Normalize()
	if err != nil {
		return nil, fmt.Errorf("onebot: %w", err)
	}
	cfg.ReadHeaderTimeout = timeouts.ReadHeaderTimeout
	cfg.ReadTimeout = timeouts.ReadTimeout
	cfg.IdleTimeout = timeouts.IdleTimeout
	origins, err := newOriginPolicy(cfg.AllowedOrigins)
	if err != nil {
		return nil, fmt.Errorf("onebot: allowed_origins: %w", err)
	}
	client := cfg.HTTPClient
	if client == nil {
		// 不能回落到无超时的 http.DefaultClient：fileoutbox 使用 detached context
		// 调用 Send，停滞的 OneBot API 会永久占住 worker。默认客户端使用 APITimeout
		// 作为硬超时；注入客户端时仍由 sendHTTP 的请求超时上下文兜底。
		client = &http.Client{Timeout: cfg.APITimeout}
	}
	a := &Adapter{
		cfg:               cfg,
		client:            client,
		conns:             make(map[*wsConn]struct{}),
		events:            make(chan transport.Delivery, cfg.EventBufferSize),
		pending:           make(map[string]chan apiResponse),
		originPolicy:      origins,
		heartbeatInterval: wskeep.DefaultPingInterval,
		heartbeatTimeout:  wskeep.DefaultReadTimeout,
	}
	a.chatScopes = ttlmap.New(chatScopeTTL, maxChatScopes, a.timeNow)
	return a, nil
}

func (a *Adapter) timeNow() time.Time {
	if a.now != nil {
		return a.now()
	}
	return time.Now()
}

func (a *Adapter) httpClient() *http.Client {
	if a == nil || a.client == nil {
		return http.DefaultClient
	}
	return a.client
}

// Identity 实现 transport.Source。
func (a *Adapter) Identity() identity.AccountRef { return a.cfg.Account }

// Connect 启动反向 WS server 或主动连接正向 WS。
func (a *Adapter) Connect(parent context.Context) error {
	a.mu.Lock()
	if a.server != nil || a.forward != nil {
		a.mu.Unlock()
		return errors.New("onebot: already connected")
	}
	if parent == nil {
		parent = context.Background()
	}
	a.ctx, a.cancel = context.WithCancel(parent)
	a.mu.Unlock()
	if a.cfg.Mode == "http_post" {
		return a.startHTTPPost()
	}
	if a.cfg.Mode == "forward" {
		conn, err := a.dial()
		if err != nil {
			a.cancel()
			return err
		}
		a.mu.Lock()
		a.forward = conn
		a.mu.Unlock()
		a.wg.Add(1)
		go a.readLoop(conn)
		return nil
	}
	mux := http.NewServeMux()
	mux.HandleFunc(a.cfg.Path, a.handleWS)
	ln, err := net.Listen("tcp", a.cfg.ListenAddr)
	if err != nil {
		a.cancel()
		return fmt.Errorf("onebot: listen: %w", err)
	}
	srv, err := inboundhttp.NewServer(mux, inboundhttp.Timeouts{
		ReadHeaderTimeout: a.cfg.ReadHeaderTimeout,
		ReadTimeout:       a.cfg.ReadTimeout,
		IdleTimeout:       a.cfg.IdleTimeout,
	})
	if err != nil {
		_ = ln.Close()
		a.cancel()
		return fmt.Errorf("onebot: server: %w", err)
	}
	a.mu.Lock()
	a.server = srv
	a.listener = ln
	a.addr = ln.Addr().String()
	ctx := a.ctx
	a.mu.Unlock()
	a.wg.Go(func() {
		_ = srv.Serve(ln)
	})
	go func() {
		<-ctx.Done()
		_ = a.closeServer()
	}()
	return nil
}

func (a *Adapter) startHTTPPost() error {
	mux := http.NewServeMux()
	mux.HandleFunc(a.cfg.Path, a.handleHTTPPost)
	ln, err := net.Listen("tcp", a.cfg.ListenAddr)
	if err != nil {
		a.cancel()
		return fmt.Errorf("onebot: listen: %w", err)
	}
	srv, err := inboundhttp.NewServer(mux, inboundhttp.Timeouts{
		ReadHeaderTimeout: a.cfg.ReadHeaderTimeout,
		ReadTimeout:       a.cfg.ReadTimeout,
		IdleTimeout:       a.cfg.IdleTimeout,
	})
	if err != nil {
		_ = ln.Close()
		a.cancel()
		return fmt.Errorf("onebot: server: %w", err)
	}
	a.mu.Lock()
	a.server = srv
	a.listener = ln
	a.addr = ln.Addr().String()
	ctx := a.ctx
	a.mu.Unlock()
	a.wg.Go(func() {
		_ = srv.Serve(ln)
	})
	go func() {
		<-ctx.Done()
		_ = a.closeServer()
	}()
	return nil
}

const maxHTTPPostBody = 16 << 20

func (a *Adapter) handleHTTPPost(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if r.ContentLength > maxHTTPPostBody {
		http.Error(w, "body too large", http.StatusRequestEntityTooLarge)
		return
	}
	signature := r.Header.Get("X-Signature")
	if a.cfg.Secret != "" && !validSignatureHeader(signature) {
		http.Error(w, "invalid signature", http.StatusUnauthorized)
		return
	}
	body, err := inboundhttp.ReadBody(w, r, maxHTTPPostBody, a.cfg.ReadTimeout)
	if err != nil {
		switch {
		case errors.Is(err, inboundhttp.ErrBodyTooLarge):
			http.Error(w, "body too large", http.StatusRequestEntityTooLarge)
		case errors.Is(err, inboundhttp.ErrBodyTimeout):
			http.Error(w, "request timeout", http.StatusRequestTimeout)
		default:
			http.Error(w, "read", http.StatusBadRequest)
		}
		return
	}
	if !a.validSignature(body, signature) {
		http.Error(w, "invalid signature", http.StatusUnauthorized)
		return
	}
	events := []jsonx.RawMessage{}
	if err := jsonx.Unmarshal(body, &events); err != nil {
		var single jsonx.RawMessage
		if err := jsonx.Unmarshal(body, &single); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		events = []jsonx.RawMessage{single}
	}
	for _, raw := range events {
		d, err := a.parseDelivery(raw)
		if err != nil {
			continue
		}
		// #349：先 durable append 再回 204；append 失败返回 503 让 OneBot 重投，
		// 已 append 的前序事件会在重投时由 spool 按 receipt 去重。
		if a.cfg.Spool != nil {
			if _, err := a.cfg.Spool.Append(r.Context(), d); err != nil {
				http.Error(w, "spool unavailable", http.StatusServiceUnavailable)
				return
			}
		}
		select {
		case a.events <- d:
		default:
			// 队列满时返回 503，让 OneBot 重投；dedup 会处理重复。
			http.Error(w, "busy", http.StatusServiceUnavailable)
			return
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *Adapter) validSignature(body []byte, header string) bool {
	if a.cfg.Secret == "" {
		return true
	}
	if !validSignatureHeader(header) {
		return false
	}
	sig := strings.TrimPrefix(header, "sha1=")
	mac := hmac.New(sha1.New, []byte(a.cfg.Secret))
	mac.Write(body)
	want := hex.EncodeToString(mac.Sum(nil))
	return hmac.Equal([]byte(strings.ToLower(sig)), []byte(want))
}

func validSignatureHeader(header string) bool {
	sig := strings.TrimPrefix(strings.TrimSpace(header), "sha1=")
	if len(sig) != sha1.Size*2 {
		return false
	}
	_, err := hex.DecodeString(sig)
	return err == nil
}

func (a *Adapter) dial() (*wsConn, error) {
	if a.dialFn != nil {
		return a.dialFn()
	}
	dialer := websocket.Dialer{HandshakeTimeout: 10 * time.Second}
	header := http.Header{}
	if a.cfg.AccessToken != "" {
		header.Set("Authorization", "Bearer "+a.cfg.AccessToken)
	}
	ctx, cancel := context.WithTimeout(a.ctx, 10*time.Second)
	defer cancel()
	raw, _, err := dialer.DialContext(ctx, a.cfg.WSURL, header)
	if err != nil {
		return nil, fmt.Errorf("onebot: dial %s: %w", a.cfg.WSURL, err)
	}
	return &wsConn{conn: raw}, nil
}

// Addr 返回实际监听地址（反向）或配置的 WS 地址（正向）。
func (a *Adapter) Addr() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.cfg.Mode == "forward" {
		return a.cfg.WSURL
	}
	return a.addr
}

// Recv 实现 transport.Source。
func (a *Adapter) Recv(ctx context.Context) ([]transport.Delivery, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case d, ok := <-a.events:
		if !ok {
			return nil, errors.New("onebot: closed")
		}
		return []transport.Delivery{d}, nil
	}
}

// Ack 是 no-op：OneBot WS 没有逐事件 ack；http_post 已在入站时完成 append（#349）。
func (a *Adapter) Ack(context.Context, transport.Receipt) error { return nil }

// Nack 是 no-op。
func (a *Adapter) Nack(context.Context, transport.Receipt, error) error { return nil }

// Shard 表示 OneBot 没有平台分片。
func (a *Adapter) Shard() (int, int, bool) { return 0, 1, false }

// Limits 返回默认账号配额提示。
func (a *Adapter) Limits() transport.RateLimits { return transport.RateLimits{} }

// Close 关闭连接与 server。
func (a *Adapter) Close(ctx context.Context) error {
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return nil
	}
	a.closed = true
	if a.cancel != nil {
		a.cancel()
	}
	conns := make([]*wsConn, 0, len(a.conns)+1)
	if a.forward != nil {
		conns = append(conns, a.forward)
		a.forward = nil
	}
	for c := range a.conns {
		conns = append(conns, c)
	}
	a.mu.Unlock()
	for _, c := range conns {
		_ = c.conn.Close()
	}
	err := a.closeServer()
	a.wg.Wait()
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func (a *Adapter) closeServer() error {
	a.mu.Lock()
	srv := a.server
	a.server = nil
	a.mu.Unlock()
	if srv == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func (a *Adapter) handleWS(w http.ResponseWriter, r *http.Request) {
	if !a.authorized(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	up := websocket.Upgrader{CheckOrigin: a.originPolicy.allow}
	raw, err := up.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	c := &wsConn{conn: raw}
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		_ = raw.Close()
		return
	}
	a.conns[c] = struct{}{}
	a.mu.Unlock()
	a.wg.Add(1)
	go a.readLoop(c)
}

func (a *Adapter) readLoop(c *wsConn) {
	defer a.wg.Done()
	baseCtx := a.ctx
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	hbCtx, cancelHB := context.WithCancel(baseCtx)
	var hbDone chan struct{}
	defer func() {
		cancelHB()
		_ = c.conn.Close()
		if hbDone != nil {
			<-hbDone
		}
		a.mu.Lock()
		delete(a.conns, c)
		if a.forward == c {
			a.forward = nil
		}
		closed := a.closed
		a.mu.Unlock()
		if !closed && a.cfg.Mode == "forward" {
			a.scheduleReconnect()
		}
	}()
	timeout := a.heartbeatTimeout
	if timeout <= 0 {
		timeout = wskeep.DefaultReadTimeout
	}
	if err := wskeep.ArmReadDeadline(c.conn, timeout, time.Now); err != nil {
		return
	}
	hbDone = make(chan struct{})
	go func() {
		defer close(hbDone)
		wskeep.RunPing(hbCtx, a.heartbeatInterval, func() error {
			return a.writeWS(hbCtx, c, websocket.PingMessage, []byte(wskeep.PingPayload))
		}, func(error) {
			_ = c.conn.Close()
		})
	}()
	for {
		_, data, err := c.conn.ReadMessage()
		if err != nil {
			return
		}
		if err := wskeep.RefreshReadDeadline(c.conn, timeout, time.Now); err != nil {
			return
		}
		var env envelope
		if err := jsonx.Unmarshal(data, &env); err != nil {
			continue
		}
		if len(env.Echo) > 0 && string(env.Echo) != "null" && string(env.Echo) != `""` {
			a.resolveEcho(env.Echo, data)
			continue
		}
		d, err := a.parseDelivery(data)
		if err != nil {
			continue
		}
		select {
		case <-baseCtx.Done():
			return
		case a.events <- d:
		}
	}
}

func (a *Adapter) apiTimeout() time.Duration {
	if a.cfg.APITimeout > 0 {
		return a.cfg.APITimeout
	}
	return 10 * time.Second
}

// writeWS 在写锁下执行带 deadline 的 WS 写入；失败时关闭连接，使读循环退出
// 并在 forward 模式触发重连（#903）。
func (a *Adapter) writeWS(ctx context.Context, c *wsConn, messageType int, data []byte) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if err := wskeep.Write(c.conn, &c.mu, ctx, messageType, data, a.apiTimeout()); err != nil {
		_ = c.conn.Close()
		return err
	}
	return nil
}

// wsRequest 发送 OneBot WS API 请求并等待同 echo 响应；写入与等待共用
// APITimeout/调用方 context 边界，失败时清理 pending 并关闭失效连接（#903）。
func (a *Adapter) wsRequest(parent context.Context, c *wsConn, payload []byte) (string, apiResponse, error) {
	if parent == nil {
		parent = context.Background()
	}
	echo := strconv.FormatUint(a.echo.Add(1), 10)
	data, err := injectEcho(payload, echo)
	if err != nil {
		return echo, apiResponse{}, err
	}
	ch := make(chan apiResponse, 1)
	a.mu.Lock()
	a.pending[echo] = ch
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		delete(a.pending, echo)
		a.mu.Unlock()
	}()
	reqCtx, cancel := context.WithTimeout(parent, a.apiTimeout())
	defer cancel()
	if err := a.writeWS(reqCtx, c, websocket.TextMessage, data); err != nil {
		if perr := parent.Err(); perr != nil {
			return echo, apiResponse{}, perr
		}
		if wskeep.IsTimeout(err) || reqCtx.Err() != nil {
			return echo, apiResponse{}, fmt.Errorf("onebot: api timeout: %w", context.DeadlineExceeded)
		}
		return echo, apiResponse{}, err
	}
	select {
	case <-parent.Done():
		return echo, apiResponse{}, parent.Err()
	case <-reqCtx.Done():
		return echo, apiResponse{}, fmt.Errorf("onebot: api timeout: %w", context.DeadlineExceeded)
	case resp := <-ch:
		return echo, resp, nil
	}
}

func (a *Adapter) scheduleReconnect() {
	a.mu.Lock()
	if a.reconnecting || a.closed {
		a.mu.Unlock()
		return
	}
	a.reconnecting = true
	a.mu.Unlock()
	a.wg.Go(func() {
		clearReconnecting := func() {
			a.mu.Lock()
			a.reconnecting = false
			a.mu.Unlock()
		}
		delay := a.cfg.ReconnectMin
		for {
			select {
			case <-a.ctx.Done():
				clearReconnecting()
				return
			case <-time.After(delay):
			}
			conn, err := a.dial()
			if err != nil {
				if delay < a.cfg.ReconnectMax {
					delay *= 2
					if delay > a.cfg.ReconnectMax {
						delay = a.cfg.ReconnectMax
					}
				}
				continue
			}
			a.mu.Lock()
			if a.closed {
				a.reconnecting = false
				a.mu.Unlock()
				_ = conn.conn.Close()
				return
			}
			a.forward = conn
			// 先清除 reconnecting 再启动 readLoop：新连接若立即断开，readLoop
			// 触发的 scheduleReconnect 必须能开启下一轮重连，不能因旧调度 goroutine
			// 尚未返回（defer 未执行）而永久丢失重连机会（#472）。
			a.reconnecting = false
			hook := a.afterReadLoopStarted
			a.mu.Unlock()
			a.wg.Add(1)
			go a.readLoop(conn)
			if hook != nil {
				hook()
			}
			return
		}
	})
}

func (a *Adapter) authorized(r *http.Request) bool {
	if a.cfg.AccessToken == "" {
		return true
	}
	if r.URL.Query().Get("access_token") == a.cfg.AccessToken {
		return true
	}
	auth := r.Header.Get("Authorization")
	return auth == "Bearer "+a.cfg.AccessToken || auth == a.cfg.AccessToken
}

func (a *Adapter) resolveEcho(raw jsonx.RawMessage, data []byte) {
	echo := rawString(raw)
	if echo == "" {
		return
	}
	a.mu.Lock()
	ch := a.pending[echo]
	delete(a.pending, echo)
	a.mu.Unlock()
	if ch == nil {
		return
	}
	var resp apiResponse
	if err := jsonx.Unmarshal(data, &resp); err != nil {
		resp = apiResponse{Status: "failed", Retcode: -1}
	}
	select {
	case ch <- resp:
	default:
	}
}

func (a *Adapter) parseDelivery(data []byte) (transport.Delivery, error) {
	var msg wsHeader
	if err := jsonx.Unmarshal(data, &msg); err != nil {
		return transport.Delivery{}, err
	}
	info, err := a.classifyHeader(msg)
	if err != nil {
		return transport.Delivery{}, err
	}
	receipt := event.MakeDedupKey(a.cfg.Account.Tenant, "onebot", a.cfg.Account.Account, info.chatID, info.nativeID)
	if receipt == "" {
		return transport.Delivery{}, errors.New("onebot: empty dedup key")
	}
	return transport.Delivery{
		Receipt: transport.Receipt(receipt),
		Raw:     transport.RawEvent{Payload: data},
	}, nil
}

type inbound struct {
	kind     event.Kind
	chatID   string
	nativeID string
	group    bool
}

func (a *Adapter) classify(msg wsMessage) (inbound, error) {
	return a.classifyHeader(msg.header())
}

func (a *Adapter) classifyHeader(msg wsHeader) (inbound, error) {
	switch msg.PostType {
	case "message":
		if msg.MessageID == 0 {
			return inbound{}, errors.New("onebot: missing message id")
		}
		if msg.MessageType == "group" {
			if msg.GroupID == 0 {
				return inbound{}, errors.New("onebot: missing group id")
			}
			return inbound{kind: event.KindGroupMessage, chatID: strconv.FormatInt(msg.GroupID, 10), nativeID: strconv.FormatInt(msg.MessageID, 10), group: true}, nil
		}
		if msg.UserID == 0 {
			return inbound{}, errors.New("onebot: missing user id")
		}
		return inbound{kind: event.KindPrivateMessage, chatID: strconv.FormatInt(msg.UserID, 10), nativeID: strconv.FormatInt(msg.MessageID, 10)}, nil
	case "notice":
		kind := event.KindNotice
		switch msg.NoticeType {
		case "group_recall", "friend_recall":
			kind = event.KindMessageDelete
		case "group_increase":
			kind = event.KindMemberJoin
		case "group_decrease":
			kind = event.KindMemberLeave
		case "group_admin", "group_ban", "group_card":
			kind = event.KindMemberUpdate
		case "friend_add":
			kind = event.KindFriendAdded
		}
		group := msg.GroupID != 0
		chatID := strconv.FormatInt(msg.GroupID, 10)
		if !group {
			chatID = strconv.FormatInt(msg.UserID, 10)
		}
		// #273：通知的原生键必须包含事件标识，否则同一秒内的两次撤回/戳一戳
		// 会得到相同 receipt，被 WAL/outbox 去重当成重投丢弃。相同载荷重投
		// 仍产生同一键，保证去重稳定。
		native := fmt.Sprintf("notice/%s/%s/%d/%d/%d/%d/%d/%d",
			msg.NoticeType, msg.SubType, msg.Time, msg.GroupID, msg.UserID,
			msg.MessageID, msg.TargetID, msg.OperatorID)
		return inbound{kind: kind, chatID: chatID, nativeID: native, group: group}, nil
	case "request":
		group := msg.GroupID != 0
		chatID := strconv.FormatInt(msg.GroupID, 10)
		if !group {
			chatID = strconv.FormatInt(msg.UserID, 10)
		}
		native := fmt.Sprintf("request/%s/%s/%d/%d/%s", msg.RequestType, msg.SubType, msg.Time, msg.UserID, msg.Flag)
		return inbound{kind: event.KindRequest, chatID: chatID, nativeID: native, group: group}, nil
	default:
		return inbound{}, fmt.Errorf("onebot: unsupported post type %q", msg.PostType)
	}
}

// Decode 实现 transport.Codec。
func (a *Adapter) Decode(d transport.Delivery) (event.Event, error) {
	var msg wsMessage
	if err := jsonx.Unmarshal(d.Raw.Payload, &msg); err != nil {
		return event.Event{}, err
	}
	info, err := a.classify(msg)
	if err != nil {
		return event.Event{}, err
	}
	a.rememberChatScope(info.chatID, info.group)
	dedup := string(d.Receipt)
	if dedup == "" {
		dedup = event.MakeDedupKey(a.cfg.Account.Tenant, "onebot", a.cfg.Account.Account, info.chatID, info.nativeID)
	}
	occurred := time.Unix(msg.Time, 0)
	if msg.Time == 0 {
		occurred = time.Now()
	}
	userID := msg.Sender.UserID
	if userID == 0 {
		userID = msg.UserID
	}
	// #273：通知（撤回/禁言/管理等）的 user_id 往往是被操作对象（如被撤回消息的
	// 作者），动作发起者是 operator_id；Sender 必须表示操作者，否则审计/风控认错人。
	if msg.PostType == "notice" && msg.OperatorID != 0 {
		userID = msg.OperatorID
	}
	segments, mentions, directed := parseSegments(msg.Message, msg.RawMessage, msg.SelfID)
	if msg.PostType != "message" {
		segments = nil
		if msg.Comment != "" {
			segments = []event.Segment{{Type: event.SegmentText, Text: msg.Comment}}
		}
	} else if a.cfg.EnrichQuote {
		segments = a.enrichQuoted(segments)
	}
	return event.Event{
		Schema:     event.SchemaVersion,
		ID:         "onebot:" + info.chatID + ":" + info.nativeID,
		DedupKey:   dedup,
		NativeID:   info.nativeID,
		Tenant:     a.cfg.Account.Tenant,
		Platform:   "onebot",
		Account:    a.cfg.Account.Account,
		Kind:       info.kind,
		OccurredAt: occurred,
		ReceivedAt: time.Now(),
		Seq:        d.Seq,
		Chat: event.Chat{
			ID:      info.chatID,
			IsGroup: info.group,
			IsDM:    !info.group,
		},
		Sender: event.User{
			ID:          strconv.FormatInt(userID, 10),
			DisplayName: firstNonEmpty(msg.Sender.Card, msg.Sender.Nickname),
			GroupRole:   role(msg.Sender.Role),
		},
		Segments: segments,
		Caps: event.Caps{
			MentionAware:  msg.PostType == "message",
			DirectedAtBot: directed,
			Mentions:      mentions,
		},
	}, nil
}

// Encode 实现 transport.Codec。
func (a *Adapter) Encode(e effect.Effect) (transport.RawCommand, error) {
	var action string
	params := map[string]any{}
	switch e.Action {
	case effect.ActionSend:
		action = "send_private_msg"
		if e.Chat.IsGroup {
			action = "send_group_msg"
			params["group_id"] = e.Chat.ID
		} else {
			params["user_id"] = e.Chat.ID
		}
		if len(e.Message.Forward) > 0 {
			// 合并转发优先于普通消息段：OneBot 用独立的 *_forward_msg action。
			action = "send_private_forward_msg"
			if e.Chat.IsGroup {
				action = "send_group_forward_msg"
			}
			nodes, err := encodeForwardNodes(e.Message.Forward)
			if err != nil {
				return transport.RawCommand{}, err
			}
			params["messages"] = nodes
			break
		}
		msg, err := encodeSegments(withEmbeds(e.Message))
		if err != nil {
			return transport.RawCommand{}, err
		}
		params["message"] = msg
	case effect.ActionDelete:
		if e.Message.MessageID == "" {
			return transport.RawCommand{}, errors.New("onebot: delete requires message id")
		}
		action = "delete_msg"
		params["message_id"] = e.Message.MessageID
	case effect.ActionMute:
		if !e.Chat.IsGroup || e.Target == "" {
			return transport.RawCommand{}, errors.New("onebot: mute requires group chat and target")
		}
		action = "set_group_ban"
		params["group_id"] = e.Chat.ID
		params["user_id"] = e.Target
		params["duration"] = int(e.Message.Duration.Seconds())
	case effect.ActionKick:
		if !e.Chat.IsGroup || e.Target == "" {
			return transport.RawCommand{}, errors.New("onebot: kick requires group chat and target")
		}
		// #169：OneBot 没有封禁 API；Message.Ban 退化为普通踢出（set_group_kick）。
		action = "set_group_kick"
		params["group_id"] = e.Chat.ID
		params["user_id"] = e.Target
		params["reject_add_request"] = false
	default:
		return transport.RawCommand{}, fmt.Errorf("%w: onebot: unsupported action %s", transport.ErrNotSupported, e.Action)
	}
	obj := map[string]any{"action": action, "params": params}
	payload, err := jsonx.Marshal(obj)
	if err != nil {
		return transport.RawCommand{}, err
	}
	return transport.RawCommand{Account: a.cfg.Account, ChatID: e.Chat.ID, Payload: payload}, nil
}

// Send 实现 transport.Sink。
func (a *Adapter) Send(ctx context.Context, cmd transport.RawCommand) (transport.Receipt, error) {
	if a.cfg.Mode == "http_post" {
		return a.sendHTTP(ctx, cmd)
	}
	a.mu.Lock()
	var c *wsConn
	if a.forward != nil {
		c = a.forward
	}
	if c == nil {
		for conn := range a.conns {
			c = conn
			break
		}
	}
	a.mu.Unlock()
	if c == nil {
		return "", errors.New("onebot: no active connection")
	}
	echo, resp, err := a.wsRequest(ctx, c, cmd.Payload)
	if err != nil {
		return "", err
	}
	if resp.Retcode != 0 {
		return "", fmt.Errorf("onebot: api retcode %d", resp.Retcode)
	}
	return transport.Receipt(echo), nil
}

func (a *Adapter) sendHTTP(ctx context.Context, cmd transport.RawCommand) (transport.Receipt, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	timeout := a.cfg.APITimeout
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	echo := strconv.FormatUint(a.echo.Add(1), 10)
	payload, err := injectEcho(cmd.Payload, echo)
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, a.cfg.APIURL, bytes.NewReader(payload))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	if a.cfg.AccessToken != "" {
		req.Header.Set("Authorization", "Bearer "+a.cfg.AccessToken)
	}
	resp, err := a.httpClient().Do(req)
	if err != nil {
		// 保留底层错误链（context.DeadlineExceeded/context.Canceled/传输错误），
		// 让 outbox 的 effect.Retryable 与调用方可识别并重试/进入 DLQ。
		return "", fmt.Errorf("onebot: http api request: %w", err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return "", err
	}
	var api apiResponse
	if err := jsonx.Unmarshal(data, &api); err != nil {
		return "", fmt.Errorf("onebot: http api response (status %d): %w", resp.StatusCode, err)
	}
	if api.Retcode != 0 {
		return "", fmt.Errorf("onebot: http api retcode %d", api.Retcode)
	}
	return transport.Receipt(echo), nil
}

func injectEcho(payload []byte, echo string) ([]byte, error) {
	var obj map[string]jsonx.RawMessage
	if err := jsonx.Unmarshal(payload, &obj); err != nil {
		return nil, err
	}
	obj["echo"] = jsonx.RawMessage(strconv.Quote(echo))
	return jsonx.Marshal(obj)
}

func withEmbeds(msg effect.Message) []event.Segment {
	if len(msg.Embeds) == 0 {
		return msg.Segments
	}
	parts := make([]string, 0, len(msg.Embeds))
	for _, e := range msg.Embeds {
		if e.Title != "" {
			parts = append(parts, e.Title)
		}
		if e.Description != "" {
			parts = append(parts, e.Description)
		}
		for _, f := range e.Fields {
			parts = append(parts, f.Name+": "+f.Value)
		}
		if e.FooterText != "" {
			parts = append(parts, e.FooterText)
		}
	}
	if len(parts) == 0 {
		return msg.Segments
	}
	segs := append([]event.Segment(nil), msg.Segments...)
	segs = append(segs, event.Segment{Type: event.SegmentText, Text: strings.Join(parts, "\n")})
	return segs
}

// parseSegments 解析入站消息。
//
// #211：OneBot v11 的 message 既可能是消息段数组，也可能是 CQ 码字符串。
// 旧实现只尝试数组反序列化，字符串格式会静默失败，导致 @、回复和 @ 后的命令全部丢失。
// 现在的顺序是：message 数组 → message 字符串（CQ 码）→ raw_message（CQ 码/纯文本）。
func parseSegments(raw jsonx.RawMessage, rawMessage string, selfID int64) ([]event.Segment, []event.User, bool) {
	var segs []segment
	arrayForm := false
	if len(raw) > 0 {
		if err := jsonx.Unmarshal(raw, &segs); err == nil {
			arrayForm = true
		}
	}
	if arrayForm {
		out, mentions, directed := convertSegments(segs, selfID)
		if len(out) > 0 || rawMessage == "" {
			return out, mentions, directed
		}
		// 数组没有可用段（空数组或未知类型）时仍回退 raw_message，但按 CQ 码解析，
		// 避免 raw_message 中的 at/reply 再次丢失。
		return convertSegments(parseCQCode(rawMessage), selfID)
	}
	text := ""
	if len(raw) > 0 {
		var s string
		if err := jsonx.Unmarshal(raw, &s); err == nil {
			text = s
		}
	}
	if text == "" {
		text = rawMessage
	}
	if text == "" {
		return nil, nil, false
	}
	return convertSegments(parseCQCode(text), selfID)
}

// convertSegments 把 OneBot 消息段模型转换为 v2 事件段，并收集 mention/定向信息。
func convertSegments(segs []segment, selfID int64) ([]event.Segment, []event.User, bool) {
	var out []event.Segment
	var mentions []event.User
	directed := false
	for _, s := range segs {
		switch s.Type {
		case "text":
			out = append(out, event.Segment{Type: event.SegmentText, Text: s.Data.Text})
		case "at":
			qq := s.Data.QQ
			if qq == "" {
				continue
			}
			if qq == "all" || qq == "everyone" {
				out = append(out, event.Segment{Type: event.SegmentMentionAll})
				continue
			}
			out = append(out, event.Segment{Type: event.SegmentMention, UserID: qq})
			isSelf := qq == strconv.FormatInt(selfID, 10)
			mentions = append(mentions, event.User{ID: qq, IsSelf: isSelf})
			if isSelf {
				directed = true
			}
		case "face":
			out = append(out, event.Segment{Type: event.SegmentFace, FaceID: s.Data.ID})
		case "image":
			out = append(out, event.Segment{Type: event.SegmentImage, URL: firstNonEmpty(s.Data.URL, s.Data.File)})
		case "reply":
			out = append(out, event.Segment{Type: event.SegmentReply, ReplyToID: s.Data.ID})
		case "record":
			out = append(out, event.Segment{Type: event.SegmentAudio, URL: firstNonEmpty(s.Data.URL, s.Data.File)})
		case "video":
			out = append(out, event.Segment{Type: event.SegmentVideo, URL: firstNonEmpty(s.Data.URL, s.Data.File)})
		case "file":
			out = append(out, event.Segment{Type: event.SegmentFile, URL: firstNonEmpty(s.Data.URL, s.Data.File), Name: s.Data.Name})
		case "forward":
			seg := event.Segment{Type: event.SegmentForward, Name: s.Data.Name}
			if s.Data.ID != "" {
				seg.Extra = map[string]jsonx.RawMessage{"forward_id": jsonx.RawMessage(strconv.Quote(s.Data.ID))}
			}
			out = append(out, seg)
		}
	}
	return out, mentions, directed
}

// parseCQCode 把 CQ 码字符串解析成消息段模型。
//
// #211：字符串格式的 message/raw_message 使用 [CQ:type,key=value] 语法；
// CQ 码的文本与属性值还会做 &#91;、&#93;、&#44;、&amp; 实体转义，需要先反转义再落段。
func parseCQCode(text string) []segment {
	var out []segment
	for len(text) > 0 {
		start := strings.Index(text, "[CQ:")
		if start < 0 {
			return appendCQText(out, text)
		}
		if start > 0 {
			out = appendCQText(out, text[:start])
		}
		rest := text[start+len("[CQ:"):]
		before, after, ok := strings.Cut(rest, "]")
		if !ok {
			// 缺少右括号时按普通文本处理，避免吞掉后续内容。
			return appendCQText(out, text[start:])
		}
		body := before
		text = after
		typ, attrs := parseCQBody(body)
		switch strings.ToLower(typ) {
		case "text":
			out = appendCQText(out, attrs["text"])
		case "at":
			if attrs["qq"] != "" {
				out = append(out, segment{Type: "at", Data: segmentData{QQ: attrs["qq"]}})
			}
		case "reply":
			out = append(out, segment{Type: "reply", Data: segmentData{ID: attrs["id"]}})
		case "image":
			out = append(out, segment{Type: "image", Data: segmentData{URL: attrs["url"], File: attrs["file"]}})
		case "face":
			out = append(out, segment{Type: "face", Data: segmentData{ID: attrs["id"]}})
		case "record":
			out = append(out, segment{Type: "record", Data: segmentData{URL: attrs["url"], File: attrs["file"]}})
		case "video":
			out = append(out, segment{Type: "video", Data: segmentData{URL: attrs["url"], File: attrs["file"]}})
		case "file":
			out = append(out, segment{Type: "file", Data: segmentData{URL: attrs["url"], File: attrs["file"], Name: attrs["name"]}})
		case "forward":
			out = append(out, segment{Type: "forward", Data: segmentData{ID: attrs["id"], Name: attrs["name"]}})
		}
	}
	return out
}

var cqEscaper = strings.NewReplacer(
	"&amp;", "&",
	"&#91;", "[",
	"&#93;", "]",
	"&#44;", ",",
)

func cqUnescape(s string) string { return cqEscaper.Replace(s) }

func appendCQText(out []segment, text string) []segment {
	text = cqUnescape(text)
	if text == "" {
		return out
	}
	return append(out, segment{Type: "text", Data: segmentData{Text: text}})
}

func parseCQBody(body string) (string, map[string]string) {
	typ, params, _ := strings.Cut(body, ",")
	attrs := make(map[string]string)
	for params != "" {
		var pair string
		pair, params, _ = strings.Cut(params, ",")
		if pair == "" {
			continue
		}
		key, value, ok := strings.Cut(pair, "=")
		if !ok {
			continue
		}
		attrs[strings.ToLower(key)] = cqUnescape(value)
	}
	return typ, attrs
}

// encodeForwardNodes 把平台无关的转发节点转换为 OneBot node 消息段。
//
// OneBot v11 的 node 段形如 {"type":"node","data":{"user_id":"...","nickname":"...",
// "content":[...]}}；content 是消息段数组，不能塞进 map[string]string，因此这里
// 直接构造嵌套 map。节点没有 Segments 时用 Name 作为单条文本兜底。
func encodeForwardNodes(nodes []effect.ForwardNode) ([]map[string]any, error) {
	out := make([]map[string]any, 0, len(nodes))
	for _, node := range nodes {
		segs := node.Segments
		if len(segs) == 0 {
			segs = []event.Segment{{Type: event.SegmentText, Text: node.Name}}
		}
		content, err := encodeSegments(segs)
		if err != nil {
			return nil, err
		}
		data := map[string]any{"content": content}
		if node.UserID != "" {
			data["user_id"] = node.UserID
		}
		if node.Name != "" {
			data["nickname"] = node.Name
		}
		out = append(out, map[string]any{"type": "node", "data": data})
	}
	if len(out) == 0 {
		return nil, errors.New("onebot: empty forward")
	}
	return out, nil
}

func encodeSegments(segs []event.Segment) ([]map[string]any, error) {
	if len(segs) == 0 {
		return nil, errors.New("onebot: empty message")
	}
	out := make([]map[string]any, 0, len(segs))
	for _, s := range segs {
		switch s.Type {
		case event.SegmentText:
			out = append(out, map[string]any{"type": "text", "data": map[string]any{"text": s.Text}})
		case event.SegmentImage:
			file := s.URL
			if file == "" {
				file = event.SegmentFilePath(s)
			}
			out = append(out, map[string]any{"type": "image", "data": map[string]any{"file": file}})
		case event.SegmentAudio:
			file := s.URL
			if file == "" {
				file = event.SegmentFilePath(s)
			}
			out = append(out, map[string]any{"type": "record", "data": map[string]any{"file": file}})
		case event.SegmentVideo:
			file := s.URL
			if file == "" {
				file = event.SegmentFilePath(s)
			}
			out = append(out, map[string]any{"type": "video", "data": map[string]any{"file": file}})
		case event.SegmentReply:
			out = append(out, map[string]any{"type": "reply", "data": map[string]any{"id": s.ReplyToID}})
		case event.SegmentMention:
			out = append(out, map[string]any{"type": "at", "data": map[string]any{"qq": s.UserID}})
		case event.SegmentMentionAll:
			out = append(out, map[string]any{"type": "at", "data": map[string]any{"qq": "all"}})
		case event.SegmentFace:
			out = append(out, map[string]any{"type": "face", "data": map[string]any{"id": s.FaceID}})
		case event.SegmentFile:
			file := s.URL
			if file == "" {
				file = event.SegmentFilePath(s)
			}
			out = append(out, map[string]any{"type": "file", "data": map[string]any{"file": file, "name": s.Name}})
		default:
			return nil, fmt.Errorf("%w: onebot: unsupported segment %s", transport.ErrNotSupported, s.Type)
		}
	}
	return out, nil
}

func rawString(raw jsonx.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if jsonx.Unmarshal(raw, &s) == nil {
		return s
	}
	var n int64
	if jsonx.Unmarshal(raw, &n) == nil {
		return strconv.FormatInt(n, 10)
	}
	return strings.Trim(string(raw), `"`)
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

func role(s string) event.GroupRole {
	switch s {
	case "owner":
		return event.GroupRoleOwner
	case "admin":
		return event.GroupRoleAdmin
	case "member":
		return event.GroupRoleMember
	default:
		return event.GroupRoleUnknown
	}
}

// Capabilities 实现 transport.CapabilityReporter。
func (a *Adapter) Capabilities() transport.Capabilities {
	return transport.Capabilities{
		// #278：Encode 实际实现发送/撤回/禁言/踢人，声明必须与之一致；
		// 图片/音频/视频/文件段都经 file 字段编码，属于媒体发送能力。
		Actions:      transport.CapSend | transport.CapDelete | transport.CapMute | transport.CapKick,
		MaxTextBytes: 4500,
		MediaUpload:  true,
		// #182：Encode 支持合并转发（*_forward_msg），ResolveForward 用
		// get_forward_msg 展开；群文件与 OCR 由可选接口实现。
		Forward:       true,
		QuoteEnrich:   a.cfg.EnrichQuote,
		GroupFiles:    true,
		OCR:           true,
		MediaDownload: true,
	}
}
