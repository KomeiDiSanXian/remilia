// Package satori 是 v2 的 Satori 协议适配器（WS 事件 + HTTP API）。
//
// 支持 message-created/updated/deleted、guild/member/reaction/interaction 事件；
// 出站支持 send/edit/delete/react。内容使用 Satori 的元素文本格式。
//
// 可选能力：群/成员/用户查询、历史消息、主动推送，以及高级 API——角色管理
// （guild.role.* / guild.member.role.*）、资源代理（proxy）、元信息（meta）与
// 原生 API 透传（internal），见 advanced.go；SDK 没有对应路由时返回
// transport.ErrNotSupported。
package satori

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"html"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/inboundhttp"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/internal/wskeep"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

// Config 是 Satori 适配器配置。
type Config struct {
	Account identity.AccountRef
	// ServerURL 是 Satori SDK 地址（HTTP API 与 WS 都用它），如 http://127.0.0.1:5140。
	ServerURL string
	Token     string
	// Mode 为 ws（默认）或 webhook。webhook 模式下由 SDK 主动 POST 事件。
	Mode string
	// ListenAddr 是 webhook 监听地址，如 127.0.0.1:5141。
	ListenAddr string
	// Path 默认 /satori/webhook。
	Path string
	// Version 默认 "v1"。
	Version string
	// Platform/UserID 是原生 internal 调用所需的 Satori-Platform /
	// Satori-User-ID 请求头。Platform 是 SDK 背后的平台名（如 discord），
	// 不是适配器名 "satori"；留空表示不发送该头。
	Platform string
	UserID   string
	// HTTPClient 可选。
	HTTPClient   *http.Client
	ReconnectMin time.Duration
	ReconnectMax time.Duration
	// MediaCache 可选（#238）；非 nil 时 UploadMedia 按
	// (platform, account, sha256) 复用上传结果，重复图片不再请求 upload.create。
	MediaCache transport.MediaUploadCache
	// Spool 是入站持久化队列；非 nil 时 webhook 模式必须在返回 2xx 前完成
	// Append（#537）。为 nil 时保持旧行为（仅入内存队列），供不接 spool 的
	// 测试/独立适配器参考路径使用。
	Spool spool.Spool
	// ReadHeaderTimeout/ReadTimeout/IdleTimeout 控制 webhook HTTP 服务器超时；
	// 零值使用 10s/30s/120s。
	ReadHeaderTimeout time.Duration
	ReadTimeout       time.Duration
	IdleTimeout       time.Duration
}

// Adapter 同时实现 transport.Source、Codec、Sink。
type Adapter struct {
	cfg    Config
	client *http.Client

	mu           sync.Mutex
	conn         *wsConn
	server       *http.Server
	ln           net.Listener
	events       chan transport.Delivery
	ctx          context.Context
	cancel       context.CancelFunc
	wg           sync.WaitGroup
	closed       bool
	connecting   bool
	reconnecting bool
	lastSN       int64
	// #903：WS 保活/deadline 默认值；仅包内测试可覆盖。
	heartbeatInterval time.Duration
	heartbeatTimeout  time.Duration
	writeTimeout      time.Duration
	dialFn            func() (*wsConn, error)
	afterReadLoop     func()
	// #901：pending 是 lastSN 之后已收到但尚未确认的 SN（升序）；只有连续
	// 已 Ack/CommitCursor 的前缀才推进 lastSN，Nack/失败 SN 保留 gap 等待重连重放。
	pending    []int64
	pendingSet map[int64]bool
	acked      map[int64]bool
}

// maxSatoriPendingSNs 限制已收到但尚未 durable 提交的 SN 数，避免持续失败时
// pending 无界增长；达到上限后读循环断开连接，重连从 lastSN 重放（#901）。
const maxSatoriPendingSNs = 4096

// ErrNotConnected 表示在 Connect 成功建立连接之前调用 Recv（#904）。
var ErrNotConnected = errors.New("satori: not connected")

// ErrClosed 表示适配器已关闭或连接上下文已结束（#904）。
var ErrClosed = errors.New("satori: closed")

// New 校验配置并创建适配器。
func New(cfg Config) (*Adapter, error) {
	if err := cfg.Account.Validate(); err != nil {
		return nil, err
	}
	if cfg.ServerURL == "" {
		return nil, errors.New("satori: server url is required")
	}
	cfg.ServerURL = strings.TrimRight(cfg.ServerURL, "/")
	if cfg.Mode == "" {
		cfg.Mode = "ws"
	}
	if cfg.Mode != "ws" && cfg.Mode != "webhook" {
		return nil, fmt.Errorf("satori: unsupported mode %q", cfg.Mode)
	}
	if cfg.Mode == "webhook" && cfg.ListenAddr == "" {
		return nil, errors.New("satori: listen is required in webhook mode")
	}
	if cfg.Path == "" {
		cfg.Path = "/satori/webhook"
	}
	if cfg.Version == "" {
		cfg.Version = "v1"
	}
	if cfg.ReconnectMin <= 0 {
		cfg.ReconnectMin = 3 * time.Second
	}
	if cfg.ReconnectMax <= 0 {
		cfg.ReconnectMax = time.Minute
	}
	timeouts, err := inboundhttp.Timeouts{
		ReadHeaderTimeout: cfg.ReadHeaderTimeout,
		ReadTimeout:       cfg.ReadTimeout,
		IdleTimeout:       cfg.IdleTimeout,
	}.Normalize()
	if err != nil {
		return nil, fmt.Errorf("satori: %w", err)
	}
	cfg.ReadHeaderTimeout = timeouts.ReadHeaderTimeout
	cfg.ReadTimeout = timeouts.ReadTimeout
	cfg.IdleTimeout = timeouts.IdleTimeout
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	return &Adapter{
		cfg:               cfg,
		client:            client,
		events:            make(chan transport.Delivery, 128),
		heartbeatInterval: wskeep.DefaultPingInterval,
		heartbeatTimeout:  wskeep.DefaultReadTimeout,
		writeTimeout:      wskeep.DefaultWriteTimeout,
	}, nil
}

type wsConn struct {
	conn wskeep.Conn
	mu   sync.Mutex
}

// Identity 实现 transport.Source。
func (a *Adapter) Identity() identity.AccountRef { return a.cfg.Account }

// Connect 建立 WS 连接或启动 webhook server。
func (a *Adapter) Connect(parent context.Context) error {
	if parent == nil {
		parent = context.Background()
	}
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return ErrClosed
	}
	if a.conn != nil || a.server != nil || a.connecting {
		a.mu.Unlock()
		return errors.New("satori: already connected")
	}
	a.connecting = true
	runCtx, cancel := context.WithCancel(parent)
	a.ctx, a.cancel = runCtx, cancel
	mode := a.cfg.Mode
	a.mu.Unlock()
	fail := func(err error) error {
		cancel()
		a.mu.Lock()
		if a.ctx == runCtx {
			a.ctx = nil
			a.cancel = nil
			a.connecting = false
		}
		a.mu.Unlock()
		return err
	}
	if mode == "webhook" {
		if err := a.connectWebhook(runCtx); err != nil {
			return fail(err)
		}
		a.mu.Lock()
		closed := a.closed
		a.mu.Unlock()
		if closed {
			return ErrClosed
		}
		return nil
	}
	conn, err := a.dial()
	if err != nil {
		return fail(err)
	}
	a.mu.Lock()
	if a.closed || a.ctx != runCtx {
		a.mu.Unlock()
		_ = conn.conn.Close()
		return fail(ErrClosed)
	}
	a.conn = conn
	a.connecting = false
	a.wg.Add(1)
	a.mu.Unlock()
	go a.readLoop(conn)
	return nil
}

func (a *Adapter) connectWebhook(runCtx context.Context) error {
	mux := http.NewServeMux()
	mux.HandleFunc(a.cfg.Path, a.handleWebhook)
	ln, err := net.Listen("tcp", a.cfg.ListenAddr)
	if err != nil {
		return fmt.Errorf("satori: listen: %w", err)
	}
	srv, err := inboundhttp.NewServer(mux, inboundhttp.Timeouts{
		ReadHeaderTimeout: a.cfg.ReadHeaderTimeout,
		ReadTimeout:       a.cfg.ReadTimeout,
		IdleTimeout:       a.cfg.IdleTimeout,
	})
	if err != nil {
		_ = ln.Close()
		return fmt.Errorf("satori: server: %w", err)
	}
	a.mu.Lock()
	if a.closed || a.ctx != runCtx {
		a.mu.Unlock()
		_ = ln.Close()
		_ = srv.Close()
		return ErrClosed
	}
	a.server = srv
	a.ln = ln
	a.connecting = false
	a.wg.Add(1)
	a.mu.Unlock()
	go func() {
		defer a.wg.Done()
		_ = srv.Serve(ln)
	}()
	return nil
}

// Addr 返回 webhook 实际监听地址。
func (a *Adapter) Addr() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.ln == nil {
		return ""
	}
	return a.ln.Addr().String()
}

func (a *Adapter) wsURL() string {
	base := strings.Replace(a.cfg.ServerURL, "https://", "wss://", 1)
	base = strings.Replace(base, "http://", "ws://", 1)
	return base + "/" + a.cfg.Version + "/events"
}

func (a *Adapter) dial() (*wsConn, error) {
	if a.dialFn != nil {
		return a.dialFn()
	}
	dialer := websocket.Dialer{HandshakeTimeout: 10 * time.Second}
	ctx, cancel := context.WithTimeout(a.ctx, 10*time.Second)
	defer cancel()
	raw, _, err := dialer.DialContext(ctx, a.wsURL(), nil)
	if err != nil {
		return nil, fmt.Errorf("satori: dial: %w", err)
	}
	conn := &wsConn{conn: raw}
	body := map[string]any{}
	if a.cfg.Token != "" {
		body["token"] = a.cfg.Token
	}
	a.mu.Lock()
	sn := a.lastSN
	a.mu.Unlock()
	if sn > 0 {
		body["sn"] = sn
	}
	payload, err := jsonx.Marshal(map[string]any{"op": 3, "body": body})
	if err != nil {
		_ = conn.conn.Close()
		return nil, fmt.Errorf("satori: identify: %w", err)
	}
	if err := a.writeWS(a.ctx, conn, websocket.TextMessage, payload); err != nil {
		_ = conn.conn.Close()
		return nil, fmt.Errorf("satori: identify: %w", err)
	}
	return conn, nil
}

func (a *Adapter) writeWS(ctx context.Context, conn *wsConn, messageType int, data []byte) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	timeout := a.writeTimeout
	if timeout <= 0 {
		timeout = wskeep.DefaultWriteTimeout
	}
	if err := wskeep.Write(conn.conn, &conn.mu, ctx, messageType, data, timeout); err != nil {
		_ = conn.conn.Close()
		return err
	}
	return nil
}

func (a *Adapter) readLoop(conn *wsConn) {
	defer a.wg.Done()
	baseCtx := a.ctx
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	hbCtx, cancelHB := context.WithCancel(baseCtx)
	var hbDone chan struct{}
	defer func() {
		cancelHB()
		_ = conn.conn.Close()
		if hbDone != nil {
			<-hbDone
		}
		a.mu.Lock()
		if a.conn == conn {
			a.conn = nil
		}
		closed := a.closed
		a.mu.Unlock()
		if !closed {
			a.scheduleReconnect()
		}
	}()
	timeout := a.heartbeatTimeout
	if timeout <= 0 {
		timeout = wskeep.DefaultReadTimeout
	}
	if err := wskeep.ArmReadDeadline(conn.conn, timeout, time.Now); err != nil {
		return
	}
	hbDone = make(chan struct{})
	go func() {
		defer close(hbDone)
		wskeep.RunPing(hbCtx, a.heartbeatInterval, func() error {
			return a.writeWS(hbCtx, conn, websocket.PingMessage, []byte(wskeep.PingPayload))
		}, func(error) {
			_ = conn.conn.Close()
		})
	}()
	for {
		_, data, err := conn.conn.ReadMessage()
		if err != nil {
			return
		}
		if err := wskeep.RefreshReadDeadline(conn.conn, timeout, time.Now); err != nil {
			return
		}
		var frame struct {
			Op   int              `json:"op"`
			Body jsonx.RawMessage `json:"body"`
		}
		if err := jsonx.Unmarshal(data, &frame); err != nil {
			continue
		}
		switch frame.Op {
		case 1: // PING
			payload, err := jsonx.Marshal(map[string]any{"op": 2, "body": nil})
			if err != nil {
				continue
			}
			if err := a.writeWS(baseCtx, conn, websocket.TextMessage, payload); err != nil {
				return
			}
		case 0: // EVENT
			var ev struct {
				SN int64 `json:"sn"`
			}
			if err := jsonx.Unmarshal(frame.Body, &ev); err != nil {
				// #899：SN 类型损坏的事件不能按伪造的 SN=0 成功投递。
				continue
			}
			if ev.SN > 0 && !a.registerSN(ev.SN) {
				// pending 达到上限：断开当前连接，重连后从 lastSN 重放 gap。
				return
			}
			receipt := satoriReceipt(ev.SN, frame.Body)
			d := transport.Delivery{
				Receipt: transport.Receipt(receipt),
				Raw:     transport.RawEvent{Payload: frame.Body},
			}
			if ev.SN > 0 {
				cursor := transport.Cursor(receipt)
				d.Cursor = &cursor
			}
			select {
			case <-baseCtx.Done():
				return
			case a.events <- d:
			}
		}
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
		defer func() {
			a.mu.Lock()
			a.reconnecting = false
			a.mu.Unlock()
		}()
		delay := a.cfg.ReconnectMin
		for {
			select {
			case <-a.ctx.Done():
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
				a.mu.Unlock()
				_ = conn.conn.Close()
				return
			}
			a.conn = conn
			hook := a.afterReadLoop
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

// Recv 实现 transport.Source。
func (a *Adapter) Recv(ctx context.Context) ([]transport.Delivery, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	// #904：Connect 之前 a.ctx 为 nil，不能直接 select Done；返回 typed 错误。
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return nil, ErrClosed
	}
	runCtx := a.ctx
	a.mu.Unlock()
	if runCtx == nil {
		return nil, ErrNotConnected
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-runCtx.Done():
		a.mu.Lock()
		closed := a.closed
		current := a.ctx
		a.mu.Unlock()
		if closed {
			return nil, ErrClosed
		}
		if current == nil {
			return nil, ErrNotConnected
		}
		if current != runCtx {
			return a.Recv(ctx)
		}
		return nil, ErrClosed
	case d, ok := <-a.events:
		if !ok {
			return nil, ErrClosed
		}
		return []transport.Delivery{d}, nil
	}
}

// Ack 在 spool 持久化后确认 SN，只推进连续已确认前缀的 lastSN（#901）。
func (a *Adapter) Ack(_ context.Context, receipt transport.Receipt) error {
	if sn, ok := parseSatoriSN(string(receipt)); ok {
		a.commitSN(sn)
	}
	return nil
}

// CommitCursor 在 spool 持久化后确认 SN；不能越过更早的未确认 gap（#901）。
func (a *Adapter) CommitCursor(_ context.Context, cursor transport.Cursor) error {
	if sn, ok := parseSatoriSN(string(cursor)); ok {
		a.commitSN(sn)
	}
	return nil
}

// Nack 保留失败 SN 的 gap，不推进 lastSN；WS 模式下断开当前连接，让重连
// 从最后连续已确认的 SN 重放失败事件（#901）。
func (a *Adapter) Nack(_ context.Context, receipt transport.Receipt, _ error) error {
	sn, ok := parseSatoriSN(string(receipt))
	if !ok {
		return nil
	}
	a.nackSN(sn)
	return nil
}

func parseSatoriSN(s string) (int64, bool) {
	if !strings.HasPrefix(s, "satori:") || strings.HasPrefix(s, "satori:hash:") {
		return 0, false
	}
	sn, err := strconv.ParseInt(strings.TrimPrefix(s, "satori:"), 10, 64)
	if err != nil || sn <= 0 {
		return 0, false
	}
	return sn, true
}

// registerSN 登记已收到但尚未 durable 确认的 SN（#901）。
// 返回 false 表示 pending 达到上限，调用方应断开连接触发重放。
func (a *Adapter) registerSN(sn int64) bool {
	if sn <= 0 {
		return true
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if sn <= a.lastSN {
		return true
	}
	return a.addPendingSNLocked(sn)
}

func (a *Adapter) addPendingSNLocked(sn int64) bool {
	if a.pendingSet == nil {
		a.pendingSet = make(map[int64]bool)
		a.acked = make(map[int64]bool)
	}
	if a.pendingSet[sn] {
		return true
	}
	if len(a.pending) >= maxSatoriPendingSNs {
		return false
	}
	i := len(a.pending)
	for i > 0 && a.pending[i-1] > sn {
		i--
	}
	a.pending = append(a.pending, 0)
	copy(a.pending[i+1:], a.pending[i:])
	a.pending[i] = sn
	a.pendingSet[sn] = true
	return true
}

// commitSN 标记 SN 已 durable，并只推进连续已确认前缀的 lastSN（#901）。
func (a *Adapter) commitSN(sn int64) {
	if sn <= 0 {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if sn <= a.lastSN {
		return
	}
	if len(a.pending) == 0 {
		a.lastSN = sn
		return
	}
	if sn < a.pending[0] {
		// 未触及最早未确认事件，推进基线不会跳过它。
		a.lastSN = sn
		return
	}
	if !a.pendingSet[sn] {
		return
	}
	a.acked[sn] = true
	for len(a.pending) > 0 && a.acked[a.pending[0]] {
		next := a.pending[0]
		delete(a.acked, next)
		delete(a.pendingSet, next)
		a.pending = a.pending[1:]
		a.lastSN = next
	}
	if len(a.pending) == 0 {
		a.pending = nil
		a.pendingSet = nil
		a.acked = nil
	}
}

// nackSN 将失败 SN 保留为未确认 gap，并在 WS 模式下断开当前连接触发
// 从 lastSN 重放（#901）。已 durable 确认的 SN 不会被回退。
func (a *Adapter) nackSN(sn int64) {
	if sn <= 0 {
		return
	}
	a.mu.Lock()
	if sn <= a.lastSN || a.acked[sn] {
		a.mu.Unlock()
		return
	}
	if !a.pendingSet[sn] {
		_ = a.addPendingSNLocked(sn)
	}
	var conn *wsConn
	if a.cfg.Mode == "ws" {
		conn = a.conn
	}
	a.mu.Unlock()
	if conn != nil {
		_ = conn.conn.Close()
	}
}

// Shard 表示 Satori 无分片。
func (a *Adapter) Shard() (int, int, bool) { return 0, 1, false }

// Limits 返回默认配额提示。
func (a *Adapter) Limits() transport.RateLimits { return transport.RateLimits{} }

// Close 关闭连接或 webhook server。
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
	conn := a.conn
	a.conn = nil
	srv := a.server
	a.server = nil
	a.ln = nil
	a.mu.Unlock()
	if conn != nil {
		_ = conn.conn.Close()
	}
	if srv != nil {
		_ = srv.Shutdown(ctx)
	}
	done := make(chan struct{})
	go func() {
		a.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

type satoriEvent struct {
	SN        int64            `json:"sn"`
	Type      string           `json:"type"`
	Timestamp int64            `json:"timestamp"`
	Login     *satoriLogin     `json:"login"`
	Button    *satoriButton    `json:"button"`
	Channel   *satoriChannel   `json:"channel"`
	Guild     *satoriGuild     `json:"guild"`
	Member    *satoriMember    `json:"member"`
	Message   *satoriMessage   `json:"message"`
	User      *satoriUser      `json:"user"`
	Operator  *satoriUser      `json:"operator"`
	Emoji     *satoriEmoji     `json:"emoji"`
	Referrer  jsonx.RawMessage `json:"referrer"`
}

// satoriButton 是 interaction/button 事件中的 button 资源。
type satoriButton struct {
	ID string `json:"id"`
}

type satoriLogin struct {
	User *satoriUser `json:"user"`
}

type satoriChannel struct {
	ID       string `json:"id"`
	Type     int    `json:"type"`
	Name     string `json:"name"`
	ParentID string `json:"parent_id"`
}

type satoriGuild struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type satoriMember struct {
	User *satoriUser `json:"user"`
	Nick string      `json:"nick"`
}

type satoriUser struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Nick  string `json:"nick"`
	IsBot bool   `json:"is_bot"`
}

func (u *satoriUser) display() string {
	if u == nil {
		return ""
	}
	if u.Nick != "" {
		return u.Nick
	}
	return u.Name
}

type satoriMessage struct {
	ID      string         `json:"id"`
	Content string         `json:"content"`
	Channel *satoriChannel `json:"channel"`
	Guild   *satoriGuild   `json:"guild"`
	Member  *satoriMember  `json:"member"`
	User    *satoriUser    `json:"user"`
	// CreatedAt / UpdatedAt 是平台消息时间（#545）。Satori 文档为数字时间戳，
	// 不同实现可能使用秒或毫秒；解析时按量级归一化，缺失/非正时回退。
	CreatedAt int64 `json:"created_at,omitempty"`
	UpdatedAt int64 `json:"updated_at,omitempty"`
}

// satoriUnixTime 把 Satori 时间戳归一化为 time.Time；兼容秒/毫秒/微秒。
func satoriUnixTime(v int64) (time.Time, bool) {
	if v <= 0 {
		return time.Time{}, false
	}
	switch {
	case v >= 1_000_000_000_000_000:
		return time.UnixMicro(v), true
	case v >= 1_000_000_000_000:
		return time.UnixMilli(v), true
	default:
		return time.Unix(v, 0), true
	}
}

// satoriMessageTime 优先取 created_at，其次 updated_at；都没有时返回 false。
func satoriMessageTime(msg *satoriMessage) (time.Time, bool) {
	if msg == nil {
		return time.Time{}, false
	}
	if t, ok := satoriUnixTime(msg.CreatedAt); ok {
		return t, true
	}
	if t, ok := satoriUnixTime(msg.UpdatedAt); ok {
		return t, true
	}
	return time.Time{}, false
}

type satoriEmoji struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// Decode 实现 transport.Codec。
func (a *Adapter) Decode(d transport.Delivery) (event.Event, error) {
	var raw satoriEvent
	if err := jsonx.Unmarshal(d.Raw.Payload, &raw); err != nil {
		return event.Event{}, err
	}
	now := time.Now()
	receipt := string(d.Receipt)
	if receipt == "" {
		receipt = satoriReceipt(raw.SN, d.Raw.Payload)
	}
	// #899：SN 缺失/非正时事件没有协议序号，必须用 delivery receipt（或按负载
	// 重新计算的 SHA-256 receipt）作为稳定唯一 ID，不能全部折叠为 satori:0。
	id := fmt.Sprintf("satori:%d", raw.SN)
	if raw.SN <= 0 {
		id = receipt
	}
	ev := event.Event{
		Schema:     event.SchemaVersion,
		ID:         id,
		DedupKey:   receipt,
		Tenant:     a.cfg.Account.Tenant,
		Platform:   "satori",
		Account:    a.cfg.Account.Account,
		ReceivedAt: now,
		Seq:        d.Seq,
	}
	if raw.Timestamp > 0 {
		if ts, ok := satoriUnixTime(raw.Timestamp); ok {
			ev.OccurredAt = ts
		} else {
			ev.OccurredAt = now
		}
	} else {
		ev.OccurredAt = now
	}
	if len(raw.Referrer) > 0 && string(raw.Referrer) != "null" {
		ev.Refs = map[string]jsonx.RawMessage{"satori:referrer": raw.Referrer}
	}
	channel := raw.Channel
	var msg *satoriMessage
	if raw.Message != nil {
		msg = raw.Message
		if msg.Channel != nil {
			channel = msg.Channel
		}
	}
	if channel != nil {
		ev.Chat.ID = channel.ID
		ev.Chat.Name = channel.Name
		ev.Chat.IsDM = channel.Type == 1
		ev.Chat.IsGroup = channel.Type != 1
	}
	if raw.Guild != nil {
		ev.Chat.ParentID = raw.Guild.ID
		if ev.Chat.Name == "" {
			ev.Chat.Name = raw.Guild.Name
		}
	}
	sender := raw.User
	if sender == nil && raw.Message != nil {
		sender = raw.Message.User
	}
	if sender == nil && raw.Member != nil {
		sender = raw.Member.User
	}
	if sender == nil && raw.Operator != nil {
		sender = raw.Operator
	}
	if sender != nil {
		ev.Sender.ID = sender.ID
		ev.Sender.DisplayName = sender.display()
		ev.Sender.IsBot = sender.IsBot
	}
	if msg != nil {
		ev.NativeID = msg.ID
		ev.Segments = parseContent(msg.Content)
		if raw.Timestamp <= 0 {
			if ts, ok := satoriMessageTime(msg); ok {
				ev.OccurredAt = ts
			}
		}
		if msg.Guild != nil {
			ev.Chat.ParentID = msg.Guild.ID
			if ev.Chat.Name == "" {
				ev.Chat.Name = msg.Guild.Name
			}
		}
		// #268：<at> 段必须回填 Caps.Mentions/MentionAware，moderation 的
		// `/mute @user 15m` 依赖它解析目标；机器人 ID 取事件 login，退回配置账号。
		selfID := a.cfg.Account.Account
		if raw.Login != nil && raw.Login.User != nil && raw.Login.User.ID != "" {
			selfID = raw.Login.User.ID
		}
		ev.Caps.MentionAware = true
		fillMentionCaps(&ev.Caps, ev.Segments, selfID)
	}
	switch raw.Type {
	case "message-created":
		if ev.Chat.IsDM {
			ev.Kind = event.KindPrivateMessage
		} else {
			ev.Kind = event.KindGroupMessage
		}
	case "message-updated":
		ev.Kind = event.KindMessageUpdate
		ev.Caps.Edited = true
	case "message-deleted":
		ev.Kind = event.KindMessageDelete
	case "guild-added":
		ev.Kind = event.KindBotAdded
	case "guild-removed":
		ev.Kind = event.KindBotRemoved
	case "guild-member-added":
		ev.Kind = event.KindMemberJoin
	case "guild-member-removed":
		ev.Kind = event.KindMemberLeave
	case "guild-member-updated":
		ev.Kind = event.KindMemberUpdate
	case "friend-request":
		ev.Kind = event.KindRequest
	case "reaction-added", "reaction-removed":
		// #369：保留回应方向，KindReaction 保持不变以兼容既有消费者。
		ev.Kind = event.KindReaction
		ev.ReactionRemove = raw.Type == "reaction-removed"
	case "interaction/button", "interaction/command":
		ev.Kind = event.KindInteraction
		// #235：Satori 的点击目标在事件顶层 button.id；把它作为回调段放在
		// 最前面，插件/框架不需要解析消息正文里的 <button> 标记。
		if raw.Type == "interaction/button" && raw.Button != nil && raw.Button.ID != "" {
			ev.Segments = append([]event.Segment{{
				Type: event.SegmentText,
				Text: raw.Button.ID,
				Extra: map[string]jsonx.RawMessage{
					"button_id": jsonx.RawMessage(strconv.Quote(raw.Button.ID)),
				},
			}}, ev.Segments...)
		}
	case "channel-added", "channel-updated", "channel-removed":
		ev.Kind = event.KindChannelChange
	case "guild-updated":
		ev.Kind = event.KindGuildChange
	case "login-added", "login-removed", "login-updated":
		ev.Kind = event.KindSystem
	default:
		ev.Kind = event.KindNotice
	}
	if ev.Chat.ID == "" {
		if ev.Chat.ParentID != "" {
			// #899：无频道的 guild/member 事件必须使用稳定的 guild 会话身份，
			// 保留 ParentID=guild_id 与 IsGroup=true，避免所有 guild 折叠到
			// "satori/<type>" 共享 Chat.ID。
			ev.Chat.ID = ev.Chat.ParentID
			ev.Chat.IsGroup = true
			ev.Chat.IsDM = false
		} else {
			ev.Chat.ID = "satori/" + raw.Type
		}
	}
	ev.Caps.CanEdit = true
	ev.Caps.CanDelete = true
	return ev, nil
}

var (
	// #212：同时匹配开始标签（含自闭合）与结束标签；结束标签必须单独消费，
	// 否则 </b>、</i>、</a> 等会作为普通文本泄漏到正文。
	tagRe  = regexp.MustCompile(`<(/?)([a-zA-Z_][a-zA-Z0-9_-]*)([^>]*)>`)
	attrRe = regexp.MustCompile(`([a-zA-Z_][a-zA-Z0-9_-]*)="([^"]*)"`)
)

// fillMentionCaps 从已解析的段回填 @ 能力（#268）：Caps.Mentions 驱动
// moderation 的目标解析，DirectedAtBot 判断是否 @ 了机器人。selfID 为空时仍
// 填充 Mentions，但无法判定 directed。
func fillMentionCaps(caps *event.Caps, segments []event.Segment, selfID string) {
	var mentions []event.User
	for _, seg := range segments {
		if seg.Type != event.SegmentMention || seg.UserID == "" {
			continue
		}
		mention := event.User{ID: seg.UserID, DisplayName: seg.Name}
		if selfID != "" && seg.UserID == selfID {
			mention.IsSelf = true
			caps.DirectedAtBot = true
		}
		mentions = append(mentions, mention)
	}
	caps.Mentions = mentions
}

func parseContent(content string) []event.Segment {
	var out []event.Segment
	for len(content) > 0 {
		loc := tagRe.FindStringSubmatchIndex(content)
		if loc == nil {
			out = appendText(out, content)
			break
		}
		if loc[0] > 0 {
			out = appendText(out, content[:loc[0]])
		}
		whole := content[loc[0]:loc[1]]
		closing := loc[2] != loc[3]
		tag := strings.ToLower(content[loc[4]:loc[5]])
		attrsRaw := content[loc[6]:loc[7]]
		content = content[loc[1]:]
		if closing {
			// #212：结束标签只负责闭合，直接消费，不能留进正文。
			continue
		}
		attrs := make(map[string]string)
		for _, m := range attrRe.FindAllStringSubmatch(attrsRaw, -1) {
			attrs[m[1]] = html.UnescapeString(m[2])
		}
		selfClosing := strings.HasSuffix(strings.TrimSpace(whole), "/>")
		switch tag {
		case "at":
			id := attrs["id"]
			if id == "all" || id == "here" || attrs["type"] == "all" {
				out = append(out, event.Segment{Type: event.SegmentMentionAll})
				continue
			}
			out = append(out, event.Segment{Type: event.SegmentMention, UserID: id, Name: attrs["name"]})
		case "quote":
			out = append(out, event.Segment{Type: event.SegmentReply, ReplyToID: attrs["id"]})
		case "img":
			out = append(out, event.Segment{Type: event.SegmentImage, URL: attrs["src"]})
		case "audio":
			out = append(out, event.Segment{Type: event.SegmentAudio, URL: attrs["src"]})
		case "video":
			out = append(out, event.Segment{Type: event.SegmentVideo, URL: attrs["src"]})
		case "file":
			out = append(out, event.Segment{Type: event.SegmentFile, URL: attrs["src"], Name: attrs["name"]})
		case "emoji", "face":
			out = append(out, event.Segment{Type: event.SegmentFace, FaceID: firstNonEmpty(attrs["id"], attrs["name"])})
		case "link", "a":
			if selfClosing {
				// 自闭合链接没有内层文本，退化为 href/name。
				out = appendText(out, firstNonEmpty(attrs["name"], attrs["href"]))
				continue
			}
			inner, rest := splitElement(content, tag)
			innerSegments := parseContent(inner)
			if len(innerSegments) == 0 {
				// 空链接元素同样用 href 兜底，避免整段内容消失。
				out = appendText(out, firstNonEmpty(attrs["name"], attrs["href"]))
			} else {
				out = append(out, innerSegments...)
			}
			content = rest
		case "sharp":
			out = appendText(out, "#"+attrs["name"])
		case "br":
			out = appendText(out, "\n")
		default:
			// #212：b/i/u/s/code/p 等格式标签不进入正文；开标签在此消费，
			// 配对的结束标签由循环顶部的 closing 分支统一跳过。
		}
	}
	return out
}

// splitElement 返回 name 元素的内层内容与闭合标签之后的内容。
//
// #212：<a href="...">内层文本</a> 必须按内层文本落段，不能输出 href+正文+</a>。
func splitElement(content, name string) (inner, rest string) {
	depth := 0
	for pos := 0; pos < len(content); {
		loc := tagRe.FindStringSubmatchIndex(content[pos:])
		if loc == nil {
			break
		}
		start := pos + loc[0]
		end := pos + loc[1]
		closing := loc[2] != loc[3]
		tag := strings.ToLower(content[pos+loc[4] : pos+loc[5]])
		selfClosing := strings.HasSuffix(strings.TrimSpace(content[start:end]), "/>")
		if tag == name && !selfClosing {
			if closing {
				if depth == 0 {
					return content[:start], content[end:]
				}
				depth--
			} else {
				depth++
			}
		}
		pos = end
	}
	return content, ""
}

func appendText(out []event.Segment, text string) []event.Segment {
	text = html.UnescapeString(text)
	if text == "" {
		return out
	}
	return append(out, event.Segment{Type: event.SegmentText, Text: text})
}

// Encode 实现 transport.Codec。
func (a *Adapter) Encode(e effect.Effect) (transport.RawCommand, error) {
	params := map[string]any{"channel_id": e.Chat.ID}
	var method string
	switch e.Action {
	case effect.ActionSend:
		method = "message.create"
		content := encodeContent(e.Message.Segments) + encodeButtons(e.Message.Buttons) + encodeEmbeds(e.Message.Embeds)
		if content == "" {
			return transport.RawCommand{}, errors.New("satori: empty message")
		}
		params["content"] = content
	case effect.ActionEdit:
		if e.Message.MessageID == "" {
			return transport.RawCommand{}, errors.New("satori: edit requires message id")
		}
		method = "message.update"
		params["message_id"] = e.Message.MessageID
		params["content"] = encodeContent(e.Message.Segments) + encodeButtons(e.Message.Buttons) + encodeEmbeds(e.Message.Embeds)
	case effect.ActionDelete:
		if e.Message.MessageID == "" {
			return transport.RawCommand{}, errors.New("satori: delete requires message id")
		}
		method = "message.delete"
		params["message_id"] = e.Message.MessageID
	case effect.ActionReact:
		if e.Message.MessageID == "" {
			return transport.RawCommand{}, errors.New("satori: react requires message id")
		}
		method = "reaction.create"
		if e.Message.ReactionRemove {
			// #369：取消回应必须走 reaction.delete，不能复用创建接口。
			method = "reaction.delete"
		}
		params["message_id"] = e.Message.MessageID
		var emoji strings.Builder
		for _, s := range e.Message.Segments {
			if s.Type == event.SegmentText {
				emoji.WriteString(s.Text)
			}
		}
		emojiID := strings.TrimSpace(emoji.String())
		if emojiID == "" {
			return transport.RawCommand{}, errors.New("satori: react requires emoji")
		}
		params["emoji_id"] = emojiID
	default:
		return transport.RawCommand{}, fmt.Errorf("%w: satori: unsupported action %s", transport.ErrNotSupported, e.Action)
	}
	payload, err := jsonx.Marshal(map[string]any{"method": method, "params": params})
	if err != nil {
		return transport.RawCommand{}, err
	}
	return transport.RawCommand{Account: a.cfg.Account, ChatID: e.Chat.ID, Payload: payload}, nil
}

func encodeContent(segs []event.Segment) string {
	var b strings.Builder
	for _, s := range segs {
		switch s.Type {
		case event.SegmentText:
			b.WriteString(html.EscapeString(s.Text))
		case event.SegmentMention:
			fmt.Fprintf(&b, `<at id="%s"/>`, html.EscapeString(s.UserID))
		case event.SegmentMentionAll:
			b.WriteString(`<at type="all"/>`)
		case event.SegmentFace:
			if s.FaceID != "" {
				fmt.Fprintf(&b, `<emoji id="%s"/>`, html.EscapeString(s.FaceID))
			}
		case event.SegmentReply:
			fmt.Fprintf(&b, `<quote id="%s"/>`, html.EscapeString(s.ReplyToID))
		case event.SegmentImage:
			fmt.Fprintf(&b, `<img src="%s"/>`, html.EscapeString(s.URL))
		case event.SegmentAudio:
			fmt.Fprintf(&b, `<audio src="%s"/>`, html.EscapeString(s.URL))
		case event.SegmentVideo:
			fmt.Fprintf(&b, `<video src="%s"/>`, html.EscapeString(s.URL))
		case event.SegmentFile:
			fmt.Fprintf(&b, `<file src="%s" name="%s"/>`, html.EscapeString(s.URL), html.EscapeString(s.Name))
		}
	}
	return b.String()
}

func encodeButtons(buttons []effect.Button) string {
	var b strings.Builder
	for _, btn := range buttons {
		label := html.EscapeString(btn.Label)
		if btn.Style == effect.ButtonLink && btn.URL != "" {
			fmt.Fprintf(&b, `<button type="link" href="%s">%s</button>`, html.EscapeString(btn.URL), label)
			continue
		}
		if btn.ID == "" {
			fmt.Fprintf(&b, `<button type="action">%s</button>`, label)
			continue
		}
		fmt.Fprintf(&b, `<button type="action" id="%s">%s</button>`, html.EscapeString(btn.ID), label)
	}
	return b.String()
}

func encodeEmbeds(embeds []effect.Embed) string {
	if len(embeds) == 0 {
		return ""
	}
	var b strings.Builder
	for _, e := range embeds {
		if e.Title != "" {
			b.WriteString("<b>" + html.EscapeString(e.Title) + "</b>")
		}
		if e.Description != "" {
			b.WriteString(html.EscapeString(e.Description))
		}
		for _, f := range e.Fields {
			b.WriteString("<br/>" + html.EscapeString(f.Name) + ": " + html.EscapeString(f.Value))
		}
	}
	return b.String()
}

// Send 实现 transport.Sink。
func (a *Adapter) Send(ctx context.Context, cmd transport.RawCommand) (transport.Receipt, error) {
	var call struct {
		Method string         `json:"method"`
		Params map[string]any `json:"params"`
	}
	if err := jsonx.Unmarshal(cmd.Payload, &call); err != nil {
		return "", err
	}
	switch call.Method {
	case "message.create":
		// #899：Satori 的 message.create 返回 Message[]（可能为空、null 或
		// 空响应体）；取首条有效消息 ID 作为 receipt，缺失时返回稳定 ok。
		var result []*satoriMessage
		if err := a.call(ctx, call.Method, call.Params, &result); err != nil {
			return "", err
		}
		for _, msg := range result {
			if msg != nil && msg.ID != "" {
				return transport.Receipt(msg.ID), nil
			}
		}
		return transport.Receipt("satori:ok"), nil
	default:
		// message.update/delete、reaction.create/delete 的协议结果为 void；
		// 不解析响应体，统一返回稳定 receipt。
		if err := a.call(ctx, call.Method, call.Params, nil); err != nil {
			return "", err
		}
		return transport.Receipt("satori:ok"), nil
	}
}

func (a *Adapter) call(ctx context.Context, method string, params any, out any) error {
	body, err := jsonx.Marshal(params)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.cfg.ServerURL+"/"+a.cfg.Version+"/"+method, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if a.cfg.Token != "" {
		req.Header.Set("Authorization", "Bearer "+a.cfg.Token)
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode >= 300 {
		return &callError{method: method, status: resp.StatusCode, body: shortBody(raw)}
	}
	if out != nil && len(bytes.TrimSpace(raw)) > 0 {
		if err := jsonx.Unmarshal(raw, out); err != nil {
			return fmt.Errorf("satori: decode result: %w", err)
		}
	}
	return nil
}

// callError 是 Satori HTTP API 的失败响应。
//
// 当服务端没有该路由（HTTP 404/501，或正文明确说未实现）时，Unwrap 返回
// transport.ErrNotSupported：不同 SDK 版本/适配器暴露的高级 API 不同，调用方
// 用 errors.Is 做能力降级，而不是当成致命错误。
type callError struct {
	method string
	status int
	body   string
}

func (e *callError) Error() string {
	if e.body != "" {
		return fmt.Sprintf("satori: %s: status %d: %s", e.method, e.status, e.body)
	}
	return fmt.Sprintf("satori: %s: status %d", e.method, e.status)
}

// Unwrap 对“服务端没有该 API”的错误返回 transport.ErrNotSupported。
func (e *callError) Unwrap() error {
	if e.status == http.StatusNotFound || e.status == http.StatusNotImplemented {
		return transport.ErrNotSupported
	}
	lower := strings.ToLower(e.body)
	for _, needle := range []string{"unsupported", "not implemented", "no such api"} {
		if strings.Contains(lower, needle) {
			return transport.ErrNotSupported
		}
	}
	for _, needle := range []string{"不支持", "未实现"} {
		if strings.Contains(e.body, needle) {
			return transport.ErrNotSupported
		}
	}
	return nil
}

// shortBody 把错误正文截断到可读长度。
func shortBody(raw []byte) string {
	s := strings.TrimSpace(string(raw))
	if len(s) > 200 {
		return s[:200] + "…"
	}
	return s
}

// satoriReceipt 生成事件 receipt：SN>0 时使用协议序号，缺失或非正 SN 时
// 使用负载的 SHA-256 摘要；WS 与 webhook 共用，保证同一负载跨模式 receipt 一致
// 且不会因 32 位哈希或 satori:0 发生碰撞（#899）。
func satoriReceipt(sn int64, raw []byte) string {
	if sn > 0 {
		return "satori:" + strconv.FormatInt(sn, 10)
	}
	sum := sha256.Sum256(raw)
	return "satori:hash:" + hex.EncodeToString(sum[:])
}

// UploadMedia 实现 transport.MediaUploader：上传二进制素材并返回平台 URL。
// URL 素材无需上传，直接返回。
//
// 配置 MediaCache 时，相同 (platform, account, sha256) 会命中上传缓存，
// 不会重复请求 upload.create；缓存为 nil 时行为与旧版一致。
func (a *Adapter) UploadMedia(ctx context.Context, media transport.Media) (string, error) {
	if media.URL != "" {
		return media.URL, nil
	}
	if len(media.Data) == 0 {
		return "", errors.New("satori: upload requires data or url")
	}
	if !transport.MediaUploadCacheAvailable(a.cfg.MediaCache) {
		return a.uploadMedia(ctx, media)
	}
	return a.cfg.MediaCache.UploadCached(ctx, a.cfg.Account.Platform, a.cfg.Account.Account, media, "", "", "", transport.MediaUploaderFunc(func(ctx context.Context, m transport.Media) (string, error) {
		return a.uploadMedia(ctx, m)
	}))
}

// uploadMedia 执行实际的 upload.create 请求；不查询缓存，供包装器回调。
func (a *Adapter) uploadMedia(ctx context.Context, media transport.Media) (string, error) {
	if len(media.Data) == 0 {
		return "", errors.New("satori: upload requires data or url")
	}
	name := media.Name
	if name == "" {
		name = "file"
	}
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	part, err := mw.CreateFormFile("file", name)
	if err != nil {
		return "", err
	}
	if _, err := part.Write(media.Data); err != nil {
		return "", err
	}
	if err := mw.Close(); err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.cfg.ServerURL+"/"+a.cfg.Version+"/upload.create", &buf)
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	if a.cfg.Token != "" {
		req.Header.Set("Authorization", "Bearer "+a.cfg.Token)
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("satori: upload.create HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var out map[string]string
	if err := jsonx.Unmarshal(raw, &out); err != nil {
		return "", err
	}
	if u := out["file"]; u != "" {
		return u, nil
	}
	for _, u := range out {
		if u != "" {
			return u, nil
		}
	}
	return "", errors.New("satori: upload.create returned no url")
}

// Capabilities 实现 transport.CapabilityReporter。
func (a *Adapter) Capabilities() transport.Capabilities {
	return transport.Capabilities{
		Actions:       transport.CapSend | transport.CapEdit | transport.CapDelete | transport.CapReact,
		MaxTextBytes:  4000,
		MaxMediaBytes: 30 << 20,
		MediaUpload:   true,
		MediaDownload: true,
		Buttons:       true,
		// 高级 API 见 advanced.go；Satori 无合并转发/群文件语义。
		GuildRoles:  true,
		ProxyFetch:  true,
		MetaAPI:     true,
		InternalAPI: true,
	}
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}
