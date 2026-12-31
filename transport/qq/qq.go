// Package qq 是 v2 的 QQ 官方机器人适配器（webhook / WebSocket gateway）。
//
// 入站：Ed25519 签名校验、op=13 回调地址验证、op=0 Dispatch；
// 出站：群/单聊/频道文本与 Markdown 消息，群与单聊按 passive ticket 带
// msg_id/msg_seq，窗口过期返回 effect.ErrReplyWindowExpired，交给 outbox 的
// reply_policy 处理。群/单聊 Markdown 使用 msg_type=2，ARK 使用 msg_type=3；
// 频道消息没有 msg_type，Markdown/ARK 由对应字段表达。频道消息可用
// ActionReact 发表或移除表情表态。
//
// 本地媒体 ≤5MB 走 /files base64 直传，更大文件走 upload_prepare 分片上传
// （≤200MB），再以 msg_type=7 富媒体消息发送。素材库（material.go）用于把
// Markdown 图片预上传为 qqbot-media:// 引用。
package qq

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/inboundhttp"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/internal/webhooktime"
	"github.com/KomeiDiSanXian/remilia/v2/internal/wskeep"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

const (
	defaultBaseURL  = "https://api.bot.qq.com"
	defaultTokenURL = "https://api.bot.qq.com/app/getAppAccessToken"
	headerSignature = "X-Signature-Ed25519"
	headerTimestamp = "X-Signature-Timestamp"
	// passiveTTL 是频道/频道私信及事件回复的被动窗口（官方 5 分钟）。
	// 单聊/群聊消息按官方 20261117 变更记录为 60 分钟，见 groupC2CPassiveTTL。
	passiveTTL         = 5 * time.Minute
	groupC2CPassiveTTL = 60 * time.Minute
	// chunkedUploadThreshold 以上的本地文件走 upload_prepare 分片上传，
	// 避免 base64 请求体膨胀（官方 /files 直传适合小文件）。
	chunkedUploadThreshold = 5 << 20
	// maxMediaBytes 是分片上传允许的单文件上限（官方富媒体硬限制 200MB）。
	maxMediaBytes = 200 << 20
	// maxSeqEntries 是 passive 回复序号缓存的上限（#275）。正常被动回复窗口内
	// 需要保留每个 msg_id 的已用序号；超过上限时按过期时间淘汰最早的条目，
	// 避免长期运行后 map 无界增长。
	maxSeqEntries = 4096
	// maxSeqAssignmentsPerMsg 限制单个 msg_id 在被动回复窗口内缓存的效果身份
	// 到序号映射数量（#592），避免同一消息大量唯一效果使单条目无界增长。
	// QQ 平台单个 msg_id 最多允许 5 条被动回复，64 留有充足余量。
	maxSeqAssignmentsPerMsg = 64
	// maxMarkdownBytes 是 QQ 群/单聊正文的字节上限（官方文本与 Markdown
	// 消息共用 4000 字节）。超过时降级为纯文本并截断，避免整条消息被拒绝。
	maxMarkdownBytes = 4000
)

// Config 是 QQ 官方机器人配置。
type Config struct {
	Account identity.AccountRef
	AppID   string
	// AppSecret 同时用于 access token 与 webhook Ed25519 校验。
	AppSecret string
	// Mode 为 webhook（默认）或 ws。
	Mode string
	// BaseURL 默认 https://api.bot.qq.com；沙箱可覆盖。
	BaseURL string
	// TokenURL 默认 https://api.bot.qq.com/app/getAppAccessToken。
	TokenURL string
	// ListenAddr 是 webhook 监听地址，如 127.0.0.1:8081。
	ListenAddr string
	// Path 默认 /qq/webhook。
	Path string
	// Intents 是 WebSocket gateway 订阅的事件位掩码（#219）。
	// 0 表示使用安全默认值：不含需要平台特批的特权 intent（1<<9、1<<10、
	// 1<<12、1<<26–1<<29），避免缺少权限的机器人被 gateway 以 4014 关闭。
	// 显式设置时按位原样使用，例如 1<<25|1<<30 只订阅群/C2C 与公域消息。
	Intents int
	// ShardID / ShardCount 是 WebSocket gateway 分片配置（#853）。
	// ShardCount 为 0 时按 1（不分片）处理；仅 ws 模式允许分片。
	ShardID    int
	ShardCount int
	// HTTPClient 可选。
	HTTPClient *http.Client
	// ReplayWindow 是 webhook X-Signature-Timestamp 允许的前后偏差；
	// <=0 时使用默认 5 分钟。
	ReplayWindow time.Duration
	// Now 是时间戳新鲜度/票据过期校验使用的时钟（测试可注入）；nil 时使用 time.Now。
	Now func() time.Time
	// EventBufferSize 默认 128。
	EventBufferSize int
	// Spool 是入站持久化队列；非 nil 时 webhook 必须在回 op=12 前完成 Append（#349）。
	Spool spool.Spool
	// TrustedMediaHosts 是入站媒体下载时允许携带 QQBot access token 的主机
	// 白名单补充项（host、host:port 或 *.domain）。默认始终信任 QQ 官方媒体
	// 域名（multimedia.nt.qq.com.cn 等）；不在白名单的任意 Segment.URL
	// （包括转发记录解析出的 URL）不会收到凭据（#902）。
	TrustedMediaHosts []string
	// ReadHeaderTimeout/ReadTimeout/IdleTimeout 控制 webhook HTTP 服务器超时；
	// 零值使用 10s/30s/120s。
	ReadHeaderTimeout time.Duration
	ReadTimeout       time.Duration
	IdleTimeout       time.Duration
}

// Adapter 同时实现 transport.Source、Codec、Sink。
type Adapter struct {
	cfg       Config
	client    *http.Client
	key       ed25519.PrivateKey
	publicKey ed25519.PublicKey

	mu      sync.Mutex
	server  *http.Server
	ln      net.Listener
	events  chan transport.Delivery
	closed  bool
	tickets map[string]*ticket
	// ticketSerial 为 ticket 分配递增序号，用于选择会话最新的被动 ticket（#845）。
	ticketSerial uint64
	seqs         map[string]*seqEntry
	// seqTTL 是 seqs 条目的存活时间，默认等于被动回复窗口 passiveTTL；
	// 测试可以注入更短的值（#275）。
	seqTTL time.Duration
	// now 是可替换时钟（测试注入假时钟验证 ticket/seq 过期）；nil 时使用 time.Now。
	now func() time.Time

	wsCancel context.CancelFunc
	wsDone   chan struct{}

	// wsMu 保护 WS gateway 的健康信号（#267）；与 mu 分开，避免健康查询
	// 与票据/序号操作互相阻塞。当前会话/连接也在此保护下供 Ack/CommitCursor/
	// Nack 访问（#537）。
	wsMu      sync.Mutex
	wsErr     error
	wsErrAt   time.Time
	wsHealthy bool
	wsSession *wsSession
	wsConn    wskeep.Conn
	// #903：WS 写超时/心跳 ACK 超时默认值与测试注入点（生产为 nil/0）。
	wsWriteTimeout        time.Duration
	wsHeartbeatAckTimeout time.Duration
	wsGatewayURL          func(context.Context) (string, error)
	wsDial                func(context.Context, string) (wskeep.Conn, error)

	tokenMu     sync.Mutex
	token       string
	tokenExpiry time.Time
	tokenFetch  *tokenFetch

	mediaHostRules []mediaHostRule

	// 重试策略内部钩子（#868）：默认 250ms 指数退避 + 50% 抖动，
	// 测试可注入 retryBase/retryJitter/retrySleep 验证退避序列且不真实等待。
	retryBase   time.Duration
	retryJitter func() float64
	retrySleep  func(context.Context, time.Duration) error

	// ackMu 保护互动事件 ACK 的去重缓存与并发请求合并（#828）。
	ackMu             sync.Mutex
	ackedInteractions map[string]time.Time
	ackPending        map[string]chan struct{}

	// streamMu 保护流式消息逻辑流 → 平台 stream_msg_id 的缓存（#829）。
	streamMu sync.Mutex
	streams  map[string]streamBinding
}

// tokenFetch 表示一次进行中的 access_token 请求；并发调用者共享同一结果，
// 避免请求放大和旧响应覆盖新 token（#823）。
type tokenFetch struct {
	done  chan struct{}
	token string
	err   error
}

// qqTokenError 是 token 端点 HTTP 200 响应体中的业务错误码（#823）。
type qqTokenError struct {
	Code    int64
	Message string
}

func (e *qqTokenError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("qq: token error %d: %s", e.Code, e.Message)
	}
	return fmt.Sprintf("qq: token error %d", e.Code)
}

// qqAPIError 是 QQ OpenAPI 响应体中的业务错误码（err_code / code，#823）。
type qqAPIError struct {
	Code    int64
	Message string
	TraceID string
}

func (e *qqAPIError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("qq: api error %d: %s", e.Code, e.Message)
	}
	return fmt.Sprintf("qq: api error %d", e.Code)
}

type ticket struct {
	msgID   string
	eventID string
	expires time.Time
	// ttl 是出票时的窗口长度，用于让 msg_seq 缓存与 ticket 生命周期对齐（#824）。
	ttl time.Duration
	// chatID/direct/order 供 SendTyping 定位会话最新的 C2C 被动 ticket（#845）。
	chatID string
	direct bool
	order  uint64
}

// seqEntry 是某个 msg_id 已使用的最大 passive 回复序号（#275）。
// expires 与被动回复窗口对齐，过期后可以回收。
// effects 记录同一被动窗口内每个效果身份已分配的序号（#592）：
// outbox/网络重试会重复编码同一个 Effect，必须复用首次分配的 msg_seq，
// 否则 QQ 平台会把重试当作新的被动回复产生重复消息。
type seqEntry struct {
	seq     uint64
	expires time.Time
	effects map[string]uint64
}

// ErrClosed 表示适配器已关闭，或其 WebSocket 会话已关闭（#904）。
var ErrClosed = errors.New("qq: closed")

// New 校验配置并创建适配器。
func New(cfg Config) (*Adapter, error) {
	if err := cfg.Account.Validate(); err != nil {
		return nil, err
	}
	if cfg.AppID == "" || cfg.AppSecret == "" {
		return nil, errors.New("qq: app_id and app_secret are required")
	}
	if cfg.Mode == "" {
		cfg.Mode = "webhook"
	}
	if cfg.Mode != "webhook" && cfg.Mode != "ws" {
		return nil, fmt.Errorf("qq: unsupported mode %q", cfg.Mode)
	}
	if cfg.Mode == "webhook" && cfg.ListenAddr == "" {
		return nil, errors.New("qq: listen is required in webhook mode")
	}
	if cfg.ShardCount < 0 {
		return nil, errors.New("qq: shard_count must be >= 0")
	}
	if cfg.ShardCount == 0 {
		cfg.ShardCount = 1
	}
	if cfg.ShardID < 0 || cfg.ShardID >= cfg.ShardCount {
		return nil, fmt.Errorf("qq: shard_id %d out of range [0,%d)", cfg.ShardID, cfg.ShardCount)
	}
	if cfg.Mode != "ws" && (cfg.ShardID != 0 || cfg.ShardCount > 1) {
		return nil, errors.New("qq: sharding is only supported in ws mode")
	}
	if cfg.Path == "" {
		cfg.Path = "/qq/webhook"
	}
	if cfg.BaseURL == "" {
		cfg.BaseURL = defaultBaseURL
	}
	cfg.BaseURL = strings.TrimRight(cfg.BaseURL, "/")
	if cfg.TokenURL == "" {
		cfg.TokenURL = defaultTokenURL
	}
	if cfg.EventBufferSize <= 0 {
		cfg.EventBufferSize = 128
	}
	if cfg.ReplayWindow < 0 {
		return nil, errors.New("qq: replay_window must be >= 0")
	}
	if cfg.ReplayWindow == 0 {
		cfg.ReplayWindow = webhooktime.DefaultWindow
	}
	timeouts, err := inboundhttp.Timeouts{
		ReadHeaderTimeout: cfg.ReadHeaderTimeout,
		ReadTimeout:       cfg.ReadTimeout,
		IdleTimeout:       cfg.IdleTimeout,
	}.Normalize()
	if err != nil {
		return nil, fmt.Errorf("qq: %w", err)
	}
	cfg.ReadHeaderTimeout = timeouts.ReadHeaderTimeout
	cfg.ReadTimeout = timeouts.ReadTimeout
	cfg.IdleTimeout = timeouts.IdleTimeout
	mediaRules, err := newMediaHostRules(cfg.TrustedMediaHosts)
	if err != nil {
		return nil, fmt.Errorf("qq: trusted_media_hosts: %w", err)
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	seed := []byte(cfg.AppSecret)
	for len(seed) < ed25519.SeedSize {
		seed = append(seed, seed...)
	}
	seed = seed[:ed25519.SeedSize]
	priv := ed25519.NewKeyFromSeed(seed)
	return &Adapter{
		cfg:            cfg,
		client:         client,
		key:            priv,
		publicKey:      priv.Public().(ed25519.PublicKey),
		events:         make(chan transport.Delivery, cfg.EventBufferSize),
		tickets:        make(map[string]*ticket),
		seqs:           make(map[string]*seqEntry),
		seqTTL:         passiveTTL,
		now:            now,
		mediaHostRules: mediaRules,
		wsWriteTimeout: 10 * time.Second,
	}, nil
}

// Identity 实现 transport.Source。
func (a *Adapter) Identity() identity.AccountRef { return a.cfg.Account }

// Connect 启动 webhook server 或 WebSocket gateway。
//
// #267：WS 模式下不能只把 runWS 丢到后台就返回 nil，否则不可达的 gateway
// 或错误的 intents（4014）都会表现为“已连接”。这里同步等待首个会话建立
// （READY/RESUMED）或首个失败，让上层调度可以判断是否真的连上了；
// 失败时会记录 gateway 错误并结束本次后台循环，交由上层重试。
func (a *Adapter) Connect(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return ErrClosed
	}
	if a.server != nil || a.wsCancel != nil {
		a.mu.Unlock()
		return errors.New("qq: already connected")
	}
	if a.cfg.Mode == "ws" {
		wsCtx, cancel := context.WithCancel(context.Background())
		a.wsCancel = cancel
		a.wsDone = make(chan struct{})
		done := a.wsDone
		ready := make(chan error, 1)
		a.mu.Unlock()
		go a.runWS(wsCtx, done, ready)
		timer := time.NewTimer(wsHandshakeTimeout)
		defer timer.Stop()
		select {
		case err := <-ready:
			if err != nil {
				a.failWSConnect(cancel, done)
				return err
			}
			a.mu.Lock()
			closed := a.closed
			a.mu.Unlock()
			if closed {
				a.failWSConnect(cancel, done)
				return ErrClosed
			}
			return nil
		case <-ctx.Done():
			err := fmt.Errorf("qq: ws connect: %w", ctx.Err())
			a.recordGatewayError(err)
			a.failWSConnect(cancel, done)
			return err
		case <-timer.C:
			err := fmt.Errorf("qq: ws connect: gateway handshake timed out after %s", wsHandshakeTimeout)
			a.recordGatewayError(err)
			a.failWSConnect(cancel, done)
			return err
		}
	}
	mux := http.NewServeMux()
	mux.HandleFunc(a.cfg.Path, a.handleWebhook)
	ln, err := net.Listen("tcp", a.cfg.ListenAddr)
	if err != nil {
		a.mu.Unlock()
		return fmt.Errorf("qq: listen: %w", err)
	}
	srv, err := inboundhttp.NewServer(mux, inboundhttp.Timeouts{
		ReadHeaderTimeout: a.cfg.ReadHeaderTimeout,
		ReadTimeout:       a.cfg.ReadTimeout,
		IdleTimeout:       a.cfg.IdleTimeout,
	})
	if err != nil {
		_ = ln.Close()
		a.mu.Unlock()
		return fmt.Errorf("qq: server: %w", err)
	}
	a.server = srv
	a.ln = ln
	a.mu.Unlock()
	go func() { _ = srv.Serve(ln) }()
	return nil
}

// failWSConnect 停止首次握手失败的后台循环，并清理 ws 状态，
// 以便上层重新调用 Connect（#267）。
func (a *Adapter) failWSConnect(cancel context.CancelFunc, done chan struct{}) {
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		// 后台 goroutine 未在 1s 内退出时不阻塞调用方；它仍会在 ctx 取消后退出。
	}
	a.mu.Lock()
	a.wsCancel = nil
	a.wsDone = nil
	a.mu.Unlock()
}

// LastGatewayError 返回 WS gateway 最近一次连接/握手失败的错误（#267）。
// 会话建立成功后会清空，因此非 nil 表示最近一次 gateway 交互失败。
// webhook 模式下恒为 nil（监听失败由 Connect 直接返回）。
func (a *Adapter) LastGatewayError() error { return a.LastError() }

// LastGatewayErrorAt 返回最近一次 gateway 失败的时间（#267）。
func (a *Adapter) LastGatewayErrorAt() time.Time { return a.LastErrorAt() }

// LastError 返回最近一次 gateway 错误，与 telegram 适配器的健康信号同名，
// 便于 readiness 统一消费（#267）。
func (a *Adapter) LastError() error {
	a.wsMu.Lock()
	defer a.wsMu.Unlock()
	return a.wsErr
}

// LastErrorAt 返回最近一次 gateway 失败的时间（#267）。
func (a *Adapter) LastErrorAt() time.Time {
	a.wsMu.Lock()
	defer a.wsMu.Unlock()
	return a.wsErrAt
}

// GatewayHealthy 返回 WS gateway 当前是否可用（#267）：最近一次会话建立
// 成功后为 true，之后的连接失败会置为 false。webhook 模式下恒为 true。
func (a *Adapter) GatewayHealthy() bool {
	if a.cfg.Mode != "ws" {
		return true
	}
	a.wsMu.Lock()
	defer a.wsMu.Unlock()
	return a.wsHealthy
}

func (a *Adapter) recordGatewayError(err error) {
	if err == nil {
		return
	}
	a.wsMu.Lock()
	a.wsErr = err
	a.wsErrAt = time.Now()
	a.wsHealthy = false
	a.wsMu.Unlock()
}

func (a *Adapter) clearGatewayError() {
	a.wsMu.Lock()
	a.wsErr = nil
	a.wsErrAt = time.Time{}
	a.wsHealthy = true
	a.wsMu.Unlock()
}

// Addr 返回实际监听地址。
func (a *Adapter) Addr() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.ln == nil {
		return ""
	}
	return a.ln.Addr().String()
}

// Recv 实现 transport.Source。
func (a *Adapter) Recv(ctx context.Context) ([]transport.Delivery, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case d, ok := <-a.events:
		if !ok {
			return nil, ErrClosed
		}
		return []transport.Delivery{d}, nil
	}
}

// Ack 在 spool durable append 后提交 WS 序号（#537）；webhook 已在入站时
// 完成 Append 并回 op=12（#349），其 receipt 不匹配 WS 前缀，保持 no-op。
func (a *Adapter) Ack(_ context.Context, receipt transport.Receipt) error {
	if sessionID, seq, ok := parseWSReceipt(receipt); ok {
		a.commitWSSeq(sessionID, seq)
	}
	return nil
}

// Nack 在入站 durable append 失败时断开当前 WS 连接，触发恢复循环用 op6
// Resume 从最后已提交序号重放失败事件（#537）；不推进任何序号。
func (a *Adapter) Nack(_ context.Context, receipt transport.Receipt, _ error) error {
	sessionID, _, ok := parseWSReceipt(receipt)
	if !ok {
		return nil
	}
	a.wsMu.Lock()
	session := a.wsSession
	conn := a.wsConn
	a.wsMu.Unlock()
	// 旧 session 的迟到 Nack 不应断开新会话连接。
	if session != nil && session.id() != sessionID {
		return nil
	}
	if conn != nil {
		_ = conn.Close()
	}
	return nil
}

// CommitCursor 在 spool durable append 后推进 QQ WS 会话序号（#537）。
func (a *Adapter) CommitCursor(_ context.Context, cursor transport.Cursor) error {
	if sessionID, seq, ok := parseWSCursor(cursor); ok {
		a.commitWSSeq(sessionID, seq)
	}
	return nil
}

func (a *Adapter) setWSSession(session *wsSession) {
	a.wsMu.Lock()
	a.wsSession = session
	a.wsMu.Unlock()
}

func (a *Adapter) clearWSSession(session *wsSession) {
	a.wsMu.Lock()
	if a.wsSession == session {
		a.wsSession = nil
	}
	a.wsMu.Unlock()
}

func (a *Adapter) setWSConn(conn wskeep.Conn) {
	a.wsMu.Lock()
	a.wsConn = conn
	a.wsMu.Unlock()
}

func (a *Adapter) clearWSConn(conn wskeep.Conn) {
	a.wsMu.Lock()
	if a.wsConn == conn {
		a.wsConn = nil
	}
	a.wsMu.Unlock()
}

func (a *Adapter) commitWSSeq(sessionID string, seq int64) {
	a.wsMu.Lock()
	session := a.wsSession
	a.wsMu.Unlock()
	if session != nil {
		session.commit(sessionID, seq)
	}
}

// Shard 返回 QQ WebSocket gateway 分片配置（#853）。
//
// 未连接或单分片时按契约返回 0/1/false；连接成功且配置多分片时返回
// 配置的 shard_id/shard_count/true。webhook 模式不支持分片。
func (a *Adapter) Shard() (int, int, bool) {
	if a.cfg.Mode != "ws" || a.cfg.ShardCount <= 1 || !a.GatewayHealthy() {
		return 0, 1, false
	}
	return a.cfg.ShardID, a.cfg.ShardCount, true
}

// Limits 返回 QQ 常见配额提示。
func (a *Adapter) Limits() transport.RateLimits { return transport.RateLimits{PerSecond: 5, Burst: 10} }

// Close 关闭 webhook server 或 gateway。
func (a *Adapter) Close(ctx context.Context) error {
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return nil
	}
	a.closed = true
	srv := a.server
	a.server = nil
	a.ln = nil
	cancel := a.wsCancel
	a.wsCancel = nil
	done := a.wsDone
	a.wsDone = nil
	a.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if done != nil {
		select {
		case <-done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if srv == nil {
		return nil
	}
	return srv.Shutdown(ctx)
}

type envelope struct {
	Op int              `json:"op"`
	D  jsonx.RawMessage `json:"d"`
	ID string           `json:"id"`
	T  string           `json:"t"`
	S  int64            `json:"s"`
}

const maxQQWebhookBody = 8 << 20

func (a *Adapter) handleWebhook(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	// #682：在读取/解析 body、spool append 与入队前校验签名时间戳新鲜度，
	// 拒绝缺失、畸形、过旧或未来时间戳的重放请求。
	ts := r.Header.Get(headerTimestamp)
	if err := webhooktime.Check(ts, a.timeNow(), a.cfg.ReplayWindow); err != nil {
		http.Error(w, "invalid signature timestamp", http.StatusUnauthorized)
		return
	}
	// 签名头缺失或格式非法时无需读取 body 即可拒绝（#902）。
	if !validSignatureHeader(r.Header) {
		http.Error(w, "invalid signature", http.StatusUnauthorized)
		return
	}
	body, err := inboundhttp.ReadBody(w, r, maxQQWebhookBody, a.cfg.ReadTimeout)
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
	if !a.verifySignature(r.Header, body) {
		http.Error(w, "invalid signature", http.StatusUnauthorized)
		return
	}
	var env envelope
	if err := jsonx.Unmarshal(body, &env); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	switch env.Op {
	case 13: // HTTP callback validation
		var req struct {
			PlainToken string `json:"plain_token"`
			EventTs    string `json:"event_ts"`
		}
		if err := jsonx.Unmarshal(env.D, &req); err != nil || req.PlainToken == "" || req.EventTs == "" {
			http.Error(w, "bad validation", http.StatusBadRequest)
			return
		}
		msg := append([]byte(req.EventTs), []byte(req.PlainToken)...)
		resp, _ := jsonx.Marshal(map[string]string{
			"plain_token": req.PlainToken,
			"signature":   hex.EncodeToString(ed25519.Sign(a.key, msg)),
		})
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(resp)
		return
	case 1: // heartbeat
		resp, _ := jsonx.Marshal(map[string]any{"op": 11, "d": env.S})
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(resp)
		return
	case 0: // dispatch
		if d, err := a.parseDelivery(env); err == nil {
			// #349：先在 spool durable append，再回 op=12；append 失败返回 503，
			// 让平台重投而不是成功 ACK 后丢事件。
			if a.cfg.Spool != nil {
				if _, err := a.cfg.Spool.Append(r.Context(), d); err != nil {
					http.Error(w, "spool unavailable", http.StatusServiceUnavailable)
					return
				}
			}
			select {
			case a.events <- d:
			default:
				http.Error(w, "busy", http.StatusServiceUnavailable)
				return
			}
		}
		// 平台要求 op=12 ACK；处理失败会让平台重试。
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"op":12,"d":0}`))
		return
	default:
		w.WriteHeader(http.StatusOK)
	}
}

func (a *Adapter) verifySignature(h http.Header, body []byte) bool {
	sig, ok := decodeSignatureHeader(h)
	if !ok {
		return false
	}
	msg := append([]byte(h.Get(headerTimestamp)), body...)
	return ed25519.Verify(a.publicKey, msg, sig)
}

func validSignatureHeader(h http.Header) bool {
	_, ok := decodeSignatureHeader(h)
	return ok
}

func decodeSignatureHeader(h http.Header) ([]byte, bool) {
	sigHex := h.Get(headerSignature)
	if sigHex == "" || h.Get(headerTimestamp) == "" {
		return nil, false
	}
	sig, err := hex.DecodeString(sigHex)
	if err != nil || len(sig) != ed25519.SignatureSize {
		return nil, false
	}
	return sig, true
}

func (a *Adapter) parseDelivery(env envelope) (transport.Delivery, error) {
	chat, native, _, err := a.classify(env)
	if err != nil {
		return transport.Delivery{}, err
	}
	receipt := event.MakeDedupKey(a.cfg.Account.Tenant, "qq", a.cfg.Account.Account, chat, native)
	// #194/#216：payload 只保留内层 d，必须把外层 envelope 的 id 一并带进
	// Delivery，否则 Decode 拿不到事件 ID，被动 event_id 也会退化成 d.id。
	return transport.Delivery{
		Receipt: transport.Receipt(receipt),
		Raw: transport.RawEvent{
			Payload: env.D,
			Headers: map[string]string{"t": env.T, "id": env.ID},
		},
	}, nil
}

func (a *Adapter) classify(env envelope) (chatID, native, kind string, err error) {
	var d struct {
		ID                string `json:"id"`
		GroupOpenID       string `json:"group_openid"`
		GroupMemberOpenID string `json:"group_member_openid"`
		UserOpenID        string `json:"user_openid"`
		MemberOpenID      string `json:"member_openid"`
		OpMemberOpenID    string `json:"op_member_openid"`
		OpenID            string `json:"openid"`
		ChannelID         string `json:"channel_id"`
		GuildID           string `json:"guild_id"`
		Author            struct {
			ID           string `json:"id"`
			UserOpenID   string `json:"user_openid"`
			MemberOpenID string `json:"member_openid"`
		} `json:"author"`
	}
	_ = jsonx.Unmarshal(env.D, &d)
	// #266：非消息事件没有内层 d.id，必须用外层 envelope id 作为稳定
	// native key，否则 webhook 重试会拿到不同 receipt 并被当成新事件。
	native = firstNonEmpty(d.ID, env.ID)
	if native == "" {
		// 连外层 id 都缺失时用 payload 摘要兜底，仍然保持跨重试稳定。
		native = fmt.Sprintf("%s/%s", env.T, qqPayloadDigest(env.D))
	}
	switch env.T {
	case "C2C_MESSAGE_CREATE":
		chatID = firstNonEmpty(d.Author.UserOpenID, d.Author.ID, d.UserOpenID, d.OpenID)
	case "GROUP_AT_MESSAGE_CREATE", "GROUP_MESSAGE_CREATE", "GROUP_ADD_ROBOT", "GROUP_DEL_ROBOT", "GROUP_MEMBER_ADD", "GROUP_MEMBER_REMOVE", "GROUP_MEMBER_ROLE_CHANGE", "GROUP_JOIN_REQUEST", "GROUP_MSG_REJECT", "GROUP_MSG_RECEIVE", "GROUP_BOT_PROACTIVE_MSG_CHANGE", "GROUP_BOT_RECV_SCOPE_CHANGE", "GROUP_BOT_PERMISSION_CHANGE":
		chatID = d.GroupOpenID
	case "GUILD_CREATE", "GUILD_UPDATE", "GUILD_DELETE":
		chatID = d.ID
	case "CHANNEL_CREATE", "CHANNEL_UPDATE", "CHANNEL_DELETE":
		chatID = firstNonEmpty(d.ID, d.ChannelID)
	case "MESSAGE_AUDIT_PASS", "MESSAGE_AUDIT_REJECT":
		chatID = d.ChannelID
	case "AT_MESSAGE_CREATE", "MESSAGE_CREATE", "DIRECT_MESSAGE_CREATE", "MESSAGE_DELETE", "PUBLIC_MESSAGE_DELETE", "DIRECT_MESSAGE_DELETE", "MESSAGE_REACTION_ADD", "MESSAGE_REACTION_REMOVE", "INTERACTION_CREATE":
		// 互动事件把 user_openid 放在顶层，没有 author（#216）。
		chatID = firstNonEmpty(d.ChannelID, d.GroupOpenID, d.UserOpenID, d.OpenID, d.Author.UserOpenID)
	case "FRIEND_ADD", "FRIEND_DEL", "C2C_MSG_REJECT", "C2C_MSG_RECEIVE":
		// 好友/单聊权限事件只有顶层 openid（#266）。
		chatID = firstNonEmpty(d.OpenID, d.Author.UserOpenID, d.Author.ID, d.UserOpenID)
	default:
		chatID = firstNonEmpty(d.ChannelID, d.GroupOpenID, d.OpenID, d.UserOpenID, d.MemberOpenID, d.OpMemberOpenID, d.Author.UserOpenID, d.Author.ID)
	}
	if chatID == "" {
		chatID = "qq/" + env.T
	}
	return chatID, native, env.T, nil
}

// qqPayloadDigest 返回 payload 的稳定摘要，用于既没有 d.id 也没有外层
// envelope id 的事件去重回退（#266）。
func qqPayloadDigest(payload []byte) string {
	digest := sha256.Sum256(payload)
	return hex.EncodeToString(digest[:16])
}

type inboundAttachment struct {
	ContentType  string `json:"content_type"`
	URL          string `json:"url"`
	Filename     string `json:"filename"`
	Width        int    `json:"width"`
	Height       int    `json:"height"`
	Size         int64  `json:"size"`
	VoiceWAVURL  string `json:"voice_wav_url"`
	ASRReferText string `json:"asr_refer_text"`
}

// msgElement 是 msg_elements 中的单条消息元素（#202）。
// 回复消息会同时包含当前消息与被引用消息，msg_idx 用于区分。
type msgElement struct {
	MsgIdx      string              `json:"msg_idx"`
	MessageType int                 `json:"message_type"`
	Content     string              `json:"content"`
	Attachments []inboundAttachment `json:"attachments"`
}

// messageScene 是 message_scene；ext 中的 msg_idx= 指向当前消息元素，
// ref_msg_idx= 指向被引用消息元素。
type messageScene struct {
	Source string   `json:"source"`
	Ext    []string `json:"ext"`
}

// Decode 实现 transport.Codec。
func (a *Adapter) Decode(d transport.Delivery) (event.Event, error) {
	var env envelope
	eventType := d.Raw.Headers["t"]
	// #194/#216：webhook 路径的 payload 只有内层 d，外层 envelope id 由
	// parseDelivery 放在 header 里；WS 路径没有 header，则从完整 envelope 读取。
	outerID := d.Raw.Headers["id"]
	dataRaw := d.Raw.Payload
	if eventType == "" {
		if err := jsonx.Unmarshal(d.Raw.Payload, &env); err != nil {
			return event.Event{}, err
		}
		eventType = env.T
		dataRaw = env.D
		outerID = firstNonEmpty(outerID, env.ID)
	}
	ev := event.Event{
		Schema:     event.SchemaVersion,
		DedupKey:   string(d.Receipt),
		Tenant:     a.cfg.Account.Tenant,
		Platform:   "qq",
		Account:    a.cfg.Account.Account,
		ReceivedAt: time.Now(),
		Seq:        d.Seq,
		OccurredAt: time.Now(),
	}
	var data struct {
		ID                string           `json:"id"`
		Content           string           `json:"content"`
		Timestamp         jsonx.RawMessage `json:"timestamp"`
		GroupOpenID       string           `json:"group_openid"`
		GroupMemberOpenID string           `json:"group_member_openid"`
		UserOpenID        string           `json:"user_openid"`
		MemberOpenID      string           `json:"member_openid"`
		MemberRole        string           `json:"member_role"`
		OpMemberOpenID    string           `json:"op_member_openid"`
		OpenID            string           `json:"openid"`
		UserID            string           `json:"user_id"`
		MessageID         string           `json:"message_id"`
		AuditID           string           `json:"audit_id"`
		EmojiID           string           `json:"emoji_id"`
		EmojiName         string           `json:"emoji_name"`
		Type              int              `json:"type"`
		Emoji             struct {
			ID   string `json:"id"`
			Type int    `json:"type"`
		} `json:"emoji"`
		Target struct {
			ID   string `json:"id"`
			Type int    `json:"type"`
		} `json:"target"`
		ChannelID        string           `json:"channel_id"`
		GuildID          string           `json:"guild_id"`
		ChatType         int              `json:"chat_type"`
		UnionGroupOpenID string           `json:"union_group_openid"`
		UnionOpenID      string           `json:"union_openid"`
		Username         string           `json:"username"`
		Name             string           `json:"name"`
		OwnerID          string           `json:"owner_id"`
		OpUserID         string           `json:"op_user_id"`
		ApplyAt          string           `json:"apply_at"`
		AuthorID         string           `json:"author_id"`
		MessageType      int              `json:"message_type"`
		MessageScene     messageScene     `json:"message_scene"`
		ARKData          jsonx.RawMessage `json:"ark_data"`
		// Nudge 是戳一戳（message_type=104）的原始信息（from/to/action）；仅原样
		// 写入 Refs[qq:nudge]，不生成 typed 段/字段，也不影响 DirectedAtBot。
		Nudge    jsonx.RawMessage `json:"nudge"`
		Mentions []struct {
			ID             string `json:"id"`
			Username       string `json:"username"`
			Bot            bool   `json:"bot"`
			MemberOpenID   string `json:"member_openid"`
			MemberRole     string `json:"member_role"`
			MemberNickname string `json:"member_nickname"`
			IsYou          bool   `json:"is_you"`
			Scope          string `json:"scope"`
		} `json:"mentions"`
		Author struct {
			ID             string `json:"id"`
			UserOpenID     string `json:"user_openid"`
			MemberOpenID   string `json:"member_openid"`
			UnionOpenID    string `json:"union_openid"`
			Username       string `json:"username"`
			MemberNickname string `json:"member_nickname"`
			MemberRole     string `json:"member_role"`
			Avatar         string `json:"avatar"`
			Bot            bool   `json:"bot"`
		} `json:"author"`
		Attachments []inboundAttachment `json:"attachments"`
		MsgElements []msgElement        `json:"msg_elements"`
		// #882：103 引用合并转发时的并行消息视图（msg_nodes 兜底）。
		ParallelMessage parallelMessage `json:"parallel_message"`
		// #235/#855：INTERACTION_CREATE 的回调数据在 data.resolved 中。
		Data struct {
			Type     int                   `json:"type"`
			Resolved qqInteractionResolved `json:"resolved"`
		} `json:"data"`
	}
	if err := jsonx.Unmarshal(dataRaw, &data); err != nil {
		return event.Event{}, err
	}
	// 事件 ID 优先级：外层 envelope id > 内层 d.id > Delivery receipt（#194）。
	ev.ID = "qq:" + firstNonEmpty(outerID, data.ID, string(d.Receipt))
	ev.NativeID = data.ID
	// #266：非消息事件没有 author，身份在顶层 member_openid/openid/
	// op_member_openid；消息事件仍优先使用 author，保持原有轮换。
	ev.Sender.ID = firstNonEmpty(
		data.Author.MemberOpenID, data.Author.UserOpenID, data.Author.ID,
		data.MemberOpenID, data.OpMemberOpenID, data.OpenID, data.UserOpenID, data.GroupMemberOpenID,
		data.AuthorID,
	)
	ev.Sender.DisplayName = firstNonEmpty(data.Author.MemberNickname, data.Author.Username, data.Username)
	ev.Sender.AvatarURL = data.Author.Avatar
	ev.Sender.UnionID = firstNonEmpty(data.Author.UnionOpenID, data.UnionOpenID)
	ev.Sender.IsBot = data.Author.Bot
	ev.Sender.GroupRole = groupRole(firstNonEmpty(data.Author.MemberRole, data.MemberRole))
	ev.Chat.UnionID = data.UnionGroupOpenID
	// #215：消息事件 timestamp 是 RFC3339 字符串，非消息事件是 Unix 整数
	// （秒/毫秒），统一由 parseQQTimestamp 兼容，解析失败时保留当前时间。
	if ts, ok := parseQQTimestamp(data.Timestamp); ok {
		ev.OccurredAt = ts
	}
	switch eventType {
	case "C2C_MESSAGE_CREATE":
		ev.Kind = event.KindPrivateMessage
		ev.Chat.ID = firstNonEmpty(data.Author.UserOpenID, data.Author.ID, data.UserOpenID, data.OpenID)
		ev.Chat.IsDM = true
	case "GROUP_AT_MESSAGE_CREATE", "GROUP_MESSAGE_CREATE":
		ev.Kind = event.KindGroupMessage
		ev.Chat.ID = data.GroupOpenID
		ev.Chat.IsGroup = true
	case "AT_MESSAGE_CREATE", "MESSAGE_CREATE":
		ev.Kind = event.KindGroupMessage
		ev.Chat.ID = data.ChannelID
		ev.Chat.ParentID = data.GuildID
		ev.Chat.IsGroup = true
	case "DIRECT_MESSAGE_CREATE":
		ev.Kind = event.KindPrivateMessage
		ev.Chat.ID = data.ChannelID
		ev.Chat.ParentID = data.GuildID
		ev.Chat.IsDM = true
	case "MESSAGE_DELETE", "PUBLIC_MESSAGE_DELETE", "DIRECT_MESSAGE_DELETE":
		ev.Kind = event.KindMessageDelete
		ev.Chat.ID = data.ChannelID
	case "MESSAGE_REACTION_ADD", "MESSAGE_REACTION_REMOVE":
		// #369：保留回应方向与表情/消息标识，KindReaction 保持不变。
		// #827：官方事件使用 emoji:{id,type} / target:{id,type} 嵌套结构，
		// 同时兼容旧扁平 emoji_id/emoji_name/type/message_id 形态。
		ev.Kind = event.KindReaction
		ev.ReactionRemove = eventType == "MESSAGE_REACTION_REMOVE"
		ev.Chat.ID = data.ChannelID
		ev.Chat.ParentID = data.GuildID
		messageID := firstNonEmpty(data.Target.ID, data.MessageID, data.ID)
		ev.NativeID = firstNonEmpty(messageID, ev.NativeID)
		ev.Sender.ID = firstNonEmpty(data.UserID, ev.Sender.ID)
		emojiID := firstNonEmpty(data.Emoji.ID, data.EmojiID)
		emojiType := data.Emoji.Type
		if emojiType == 0 {
			emojiType = data.Type
		}
		if emojiType == 1 && emojiID != "" {
			ev.Segments = append(ev.Segments, event.Segment{Type: event.SegmentFace, FaceID: emojiID})
		} else if emoji := firstNonEmpty(data.EmojiName, emojiID); emoji != "" {
			ev.Segments = append(ev.Segments, event.Segment{Type: event.SegmentText, Text: emoji})
		}
	case "GROUP_ADD_ROBOT":
		ev.Kind = event.KindBotAdded
		ev.Chat.ID = data.GroupOpenID
		ev.Chat.IsGroup = true
	case "GROUP_DEL_ROBOT":
		ev.Kind = event.KindBotRemoved
		ev.Chat.ID = data.GroupOpenID
		ev.Chat.IsGroup = true
	case "GROUP_MEMBER_ADD":
		ev.Kind = event.KindMemberJoin
		ev.Chat.ID = data.GroupOpenID
		ev.Chat.IsGroup = true
	case "GROUP_MEMBER_REMOVE":
		ev.Kind = event.KindMemberLeave
		ev.Chat.ID = data.GroupOpenID
		ev.Chat.IsGroup = true
	case "GROUP_JOIN_REQUEST":
		ev.Kind = event.KindRequest
		ev.Chat.ID = data.GroupOpenID
		ev.Chat.IsGroup = true
		if data.ApplyAt != "" {
			if ts, err := time.Parse(time.RFC3339, data.ApplyAt); err == nil {
				ev.OccurredAt = ts
			}
		}
	case "FRIEND_ADD":
		ev.Kind = event.KindFriendAdded
		// #266：好友事件没有 author，会话就是顶层 openid（单聊）。
		ev.Chat.ID = firstNonEmpty(data.OpenID, data.Author.UserOpenID, data.Author.ID, data.UserOpenID)
		ev.Chat.IsDM = true
	case "FRIEND_DEL":
		ev.Kind = event.KindFriendRemoved
		ev.Chat.ID = firstNonEmpty(data.OpenID, data.Author.UserOpenID, data.Author.ID, data.UserOpenID)
		ev.Chat.IsDM = true
	case "INTERACTION_CREATE":
		ev.Kind = event.KindInteraction
		// 互动事件的发送者/会话身份在顶层（#216）：群互动的 sender 是
		// group_member_openid，C2C 互动的 sender/chat 是 user_openid。
		ev.Sender.ID = firstNonEmpty(data.GroupMemberOpenID, data.UserOpenID, ev.Sender.ID)
		ev.Chat.ID = firstNonEmpty(data.ChannelID, data.GroupOpenID, data.UserOpenID, data.Author.UserOpenID)
		if data.GroupOpenID != "" || data.ChannelID != "" {
			ev.Chat.IsGroup = true
		} else if ev.Chat.ID != "" {
			ev.Chat.IsDM = true
		}
		// #235/#855：互动回调数据写入文本段与 Extra，供框架按 token 路由；
		// 快捷菜单无 button_data 时回退 feature_id，其它类型字段与原始
		// data JSON 分别写入 Extra 与 Refs，插件无需解析事件外层原始 payload。
		resolved := data.Data.Resolved
		token := firstNonEmpty(resolved.ButtonData, resolved.FeatureID)
		extra := interactionSegmentExtra(data.Type, data.Data.Type, resolved)
		if token != "" {
			ev.Segments = append(ev.Segments, event.Segment{
				Type:  event.SegmentText,
				Text:  token,
				Extra: extra,
			})
		}
		applyInteractionRefs(&ev, data.Type, data.Data.Type, dataRaw)
	case "C2C_MSG_REJECT", "C2C_MSG_RECEIVE":
		ev.Kind = event.KindMsgPermission
		ev.Chat.ID = firstNonEmpty(data.OpenID, data.UserOpenID, data.Author.UserOpenID, data.Author.ID)
		if ev.Chat.ID != "" {
			ev.Chat.IsDM = true
		}
	case "GROUP_MSG_REJECT", "GROUP_MSG_RECEIVE", "GROUP_BOT_PROACTIVE_MSG_CHANGE", "GROUP_BOT_RECV_SCOPE_CHANGE", "GROUP_BOT_PERMISSION_CHANGE":
		ev.Kind = event.KindMsgPermission
		ev.Chat.ID = data.GroupOpenID
		if ev.Chat.ID != "" {
			ev.Chat.IsGroup = true
		}
	case "GROUP_MEMBER_ROLE_CHANGE":
		ev.Kind = event.KindMemberUpdate
		ev.Chat.ID = data.GroupOpenID
		ev.Chat.IsGroup = true
		ev.Sender.ID = firstNonEmpty(data.MemberOpenID, ev.Sender.ID)
		ev.Sender.GroupRole = groupRole(firstNonEmpty(data.MemberRole, data.Author.MemberRole))
	case "GUILD_CREATE", "GUILD_UPDATE", "GUILD_DELETE":
		ev.Kind = event.KindGuildChange
		ev.Chat.ID = data.ID
		ev.Chat.Name = data.Name
		ev.Sender.ID = firstNonEmpty(data.OpUserID, data.OwnerID, ev.Sender.ID)
	case "CHANNEL_CREATE", "CHANNEL_UPDATE", "CHANNEL_DELETE":
		ev.Kind = event.KindChannelChange
		ev.Chat.ID = data.ID
		ev.Chat.ParentID = data.GuildID
		ev.Chat.Name = data.Name
		ev.Sender.ID = firstNonEmpty(data.OpUserID, data.OwnerID, ev.Sender.ID)
	case "MESSAGE_AUDIT_PASS", "MESSAGE_AUDIT_REJECT":
		ev.Kind = event.KindMessageAudit
		ev.Chat.ID = data.ChannelID
		ev.Chat.ParentID = data.GuildID
		ev.NativeID = firstNonEmpty(data.MessageID, data.AuditID, ev.NativeID)
	case "SUBSCRIBE_MESSAGE_STATUS":
		ev.Kind = event.KindNotice
	default:
		ev.Kind = event.KindNotice
	}
	// #266：未覆盖的事件类型也要尽量从顶层字段恢复会话，最后的 qq/<type>
	// 只作为兜底，不再让好友/成员事件落到合成会话。
	if ev.Chat.ID == "" {
		ev.Chat.ID = firstNonEmpty(data.ChannelID, data.GroupOpenID, data.OpenID, data.UserOpenID, data.MemberOpenID, data.OpMemberOpenID, data.Author.UserOpenID, data.Author.ID)
	}
	attachments := data.Attachments
	content := data.Content
	// #882：103 引用 102 时从 msg_elements[0]（可缺 message_type）或
	// parallel_message.msg_nodes 提取被引用的合并转发记录。
	var quotedFwd *event.ForwardRecord
	if isMessageKind(ev.Kind) && data.MessageType == 103 {
		quotedFwd = quotedForwardRecord(data.MsgElements, data.ParallelMessage)
	}
	// #202：只合并当前消息元素的附件，避免把被引用消息的图片/文件算到当前消息；
	// 无法从 message_scene.ext 定位时回退第一个元素，绝不合并全部元素。
	if elem := currentMsgElement(data.MsgElements, data.MessageScene); elem != nil {
		attachments = append(attachments, elem.Attachments...)
		// 103 引用的合并转发记录不能作为回复正文兜底（#882）。
		if content == "" && (data.MessageType != 103 || quotedFwd == nil) {
			content = elem.Content
		}
	}
	// #882：102 合并转发解析为结构化 SegmentForward；解析失败保留原 content
	// 作为普通文本兜底，保证不丢数据。
	var forwardSeg *event.Segment
	if isMessageKind(ev.Kind) && data.MessageType == 102 {
		if seg, ok := forwardSegment(content); ok {
			forwardSeg = &seg
			content = ""
		}
	}
	var seenMedia map[string]bool
	if len(attachments) > 1 {
		seenMedia = make(map[string]bool, len(attachments))
	}
	for _, att := range attachments {
		if seenMedia != nil && att.URL != "" {
			if seenMedia[att.URL] {
				continue
			}
			seenMedia[att.URL] = true
		}
		ct := strings.ToLower(strings.TrimSpace(att.ContentType))
		seg := event.Segment{URL: att.URL, Name: att.Filename, MIME: att.ContentType, Size: att.Size}
		switch {
		case strings.HasPrefix(ct, "image/"):
			seg.Type = event.SegmentImage
		case ct == "voice" || strings.HasPrefix(ct, "audio/"):
			seg.Type = event.SegmentAudio
			if att.VoiceWAVURL != "" || att.ASRReferText != "" {
				seg.Extra = map[string]jsonx.RawMessage{}
				if att.VoiceWAVURL != "" {
					seg.Extra["voice_wav_url"] = jsonx.RawMessage(strconv.Quote(att.VoiceWAVURL))
				}
				if att.ASRReferText != "" {
					seg.Extra["asr_refer_text"] = jsonx.RawMessage(strconv.Quote(att.ASRReferText))
				}
			}
		case strings.HasPrefix(ct, "video/"):
			seg.Type = event.SegmentVideo
		case ct == "file":
			// #881：真实平台把用户视频以 content_type=file + .mp4 文件名下发；
			// 按扩展名识别视频并归一化 MIME，其它普通文件仍保持 SegmentFile。
			if mime := qqVideoMIMEForFilename(att.Filename); mime != "" {
				seg.Type = event.SegmentVideo
				seg.MIME = mime
			} else {
				seg.Type = event.SegmentFile
			}
		default:
			seg.Type = event.SegmentFile
		}
		ev.Segments = append(ev.Segments, seg)
	}
	// #268/#827：官方群消息同时下发 mentions 数组（含 is_you/scope=all/
	// member_role 等），正文也含 <@member_openid>/<@all>；优先使用 mentions
	// 数组，旧 payload 无数组时回退正文解析。
	mentions := parseQQMentions(content)
	mentionAll := false
	for _, m := range mentions {
		if m.userID == "all" {
			mentionAll = true
		}
	}
	if isMessageKind(ev.Kind) {
		ev.Caps.MentionAware = true
		// @机器人事件（群/频道）本身就以机器人为触发对象；GROUP_MESSAGE_CREATE
		// 全量模式通过 mentions[].is_you 判断是否 @ 了机器人。
		//
		// 戳一戳（message_type=104）没有 @ mention，DirectedAtBot 保持 false；
		// 识别/优先处理戳一戳请读取 Refs[qq:message_type]==104 或 Refs[qq:nudge]
		//（群聊可看 nudge.to.is_you）。真实群戳一戳的 author 可能缺少
		// member_role/avatar/bot，因此 Sender.GroupRole 为 unknown、头像为空。
		ev.Caps.DirectedAtBot = eventType == "GROUP_AT_MESSAGE_CREATE" || eventType == "AT_MESSAGE_CREATE"
		if len(data.Mentions) > 0 {
			ev.Caps.Mentions = make([]event.User, 0, len(data.Mentions))
			for _, m := range data.Mentions {
				if m.Scope == "all" {
					mentionAll = true
				}
				id := firstNonEmpty(m.MemberOpenID, m.ID)
				if id == "" && m.Scope == "all" {
					id = "all"
				}
				if id == "" {
					continue
				}
				user := event.User{
					ID:          id,
					DisplayName: firstNonEmpty(m.MemberNickname, m.Username),
					IsBot:       m.Bot,
					GroupRole:   groupRole(m.MemberRole),
				}
				if m.IsYou && m.Scope != "all" {
					user.IsSelf = true
					ev.Caps.DirectedAtBot = true
				}
				ev.Caps.Mentions = append(ev.Caps.Mentions, user)
			}
		} else if len(mentions) > 0 {
			ev.Caps.Mentions = make([]event.User, 0, len(mentions))
			for i, m := range mentions {
				if m.userID == "all" {
					continue
				}
				ev.Caps.Mentions = append(ev.Caps.Mentions, event.User{
					ID:     m.userID,
					IsSelf: ev.Caps.DirectedAtBot && i == 0,
				})
			}
		}
	}
	if contentSegs := qqContentSegments(content, mentions); len(contentSegs) > 0 {
		ev.Segments = append(contentSegs, ev.Segments...)
	}
	if mentionAll && !hasMentionAllSegment(ev.Segments) {
		ev.Segments = append(ev.Segments, event.Segment{Type: event.SegmentMentionAll})
	}
	if forwardSeg != nil {
		// 102 记录内容不作为普通文本段暴露，避免记录内命令误触发 handler。
		ev.Segments = append([]event.Segment{*forwardSeg}, ev.Segments...)
	}
	// #845/#882：message_scene.ext 的 ref_msg_idx 是被引用消息索引，映射为
	// reply 段；被引用消息是 102 合并转发时把结构化记录挂到 reply.Extra。
	if isMessageKind(ev.Kind) {
		ref := sceneRefMsgIdx(data.MessageScene)
		if ref != "" {
			replySeg := event.Segment{Type: event.SegmentReply, ReplyToID: ref}
			if quotedFwd != nil {
				if raw, err := jsonx.Marshal(quotedFwd); err == nil {
					replySeg.Extra = map[string]jsonx.RawMessage{
						event.SegmentExtraQuotedForward: jsonx.RawMessage(raw),
					}
				}
			}
			ev.Segments = append([]event.Segment{replySeg}, ev.Segments...)
		} else if quotedFwd != nil {
			// 防御：无 ref_msg_idx 但被引用元素是合并转发时作为 forward 段保留。
			ev.Segments = append([]event.Segment{forwardRecordSegment(quotedFwd)}, ev.Segments...)
		}
	}
	if ev.Chat.ID == "" {
		ev.Chat.ID = "qq/" + eventType
	}
	// #849/#867：结构化入站字段（ARK/nudge/message_type/message_scene ext/
	// 完整 msg_elements 原始 JSON）写入 Refs。戳一戳（message_type=104）仅在
	// 此处保留原始 message_type/nudge，不生成额外 Segment，也不设置 DirectedAtBot。
	var rawMsgElements jsonx.RawMessage
	if len(data.MsgElements) > 0 {
		var raw struct {
			MsgElements jsonx.RawMessage `json:"msg_elements"`
		}
		if err := jsonx.Unmarshal(dataRaw, &raw); err == nil {
			rawMsgElements = raw.MsgElements
		}
	}
	applyInboundRefs(&ev, data.MessageType, data.ARKData, data.Nudge, rawMsgElements, data.MessageScene)
	// #861/#865：非消息/非互动白名单事件与论坛/开放论坛/语音成员事件保留原始内层 d JSON。
	applyEventDataRef(&ev, eventType, dataRaw)
	// 被动回复 ticket：消息事件用 msg_id，事件回复用外层 envelope event_id（#825）。
	// #824：窗口按场景区分：单聊/群聊 60 分钟，频道/频道私信及其他事件 5 分钟。
	// 频道/频道私信的事件回复支持 GUILD_MEMBER_*、MESSAGE_REACTION_* 等，
	// C2C/群聊支持 C2C_MSG_RECEIVE、FRIEND_ADD、GROUP_ADD_ROBOT 等。
	receiptKey := string(d.Receipt)
	switch ev.Kind {
	case event.KindPrivateMessage, event.KindGroupMessage:
		if data.ID != "" {
			// #845：标记 C2C 会话 ticket，供 TypingNotifier 定位与校验。
			a.putTicketForChat(receiptKey, data.ID, "", ev.Chat.ID, eventType == "C2C_MESSAGE_CREATE", passiveTTLForEvent(eventType))
		}
	default:
		// #216：QQ 被动 event_id 必须使用外层 envelope id，而不是内层 d.id。
		if eventID := firstNonEmpty(outerID, data.ID); eventID != "" {
			a.putTicketForChat(receiptKey, "", eventID, ev.Chat.ID, false, passiveTTL)
		}
	}
	return ev, nil
}

// sceneRefMsgIdx 提取 message_scene.ext 中的 ref_msg_idx=（#845）。
func sceneRefMsgIdx(scene messageScene) string {
	for _, ext := range scene.Ext {
		if v, ok := strings.CutPrefix(strings.TrimSpace(ext), "ref_msg_idx="); ok {
			if id := strings.TrimSpace(v); id != "" {
				return id
			}
		}
	}
	return ""
}

func qqReplySegment(segs []event.Segment) (string, bool) {
	for _, seg := range segs {
		if seg.Type != event.SegmentReply {
			continue
		}
		if id := strings.TrimSpace(seg.ReplyToID); id != "" {
			return id, seg.ReplyIgnoreGetMessageError
		}
	}
	return "", false
}

// qqMessageReference 构造引用回复对象（#845/#867）；仅当显式设置时携带
// ignore_get_message_error。
func qqMessageReference(segs []event.Segment) map[string]any {
	id, ignore := qqReplySegment(segs)
	if id == "" {
		return nil
	}
	ref := map[string]any{"message_id": id}
	if ignore {
		ref["ignore_get_message_error"] = true
	}
	return ref
}

// currentMsgElement 根据 message_scene.ext 中的 msg_idx= 定位当前消息元素（#202）。
// ext 里还可能带 ref_msg_idx=（被引用消息），不能据此合并附件；找不到时回退
// 第一个元素，保证只暴露一条消息的附件。
func currentMsgElement(elems []msgElement, scene messageScene) *msgElement {
	if len(elems) == 0 {
		return nil
	}
	idx := ""
	for _, ext := range scene.Ext {
		if v, ok := strings.CutPrefix(strings.TrimSpace(ext), "msg_idx="); ok {
			idx = strings.TrimSpace(v)
			break
		}
	}
	if idx != "" {
		for i := range elems {
			if elems[i].MsgIdx == idx {
				return &elems[i]
			}
		}
	}
	return &elems[0]
}

// parseQQTimestamp 兼容 QQ 官方两种时间格式（#215）：
// 消息事件是 RFC3339 字符串，非消息事件（成员进出、好友、授权等）是 Unix
// 整数秒/毫秒。解析失败返回 false，由调用方保留默认时间。
func parseQQTimestamp(raw jsonx.RawMessage) (time.Time, bool) {
	if len(raw) == 0 || string(raw) == "null" {
		return time.Time{}, false
	}
	var s string
	if err := jsonx.Unmarshal(raw, &s); err == nil {
		s = strings.TrimSpace(s)
		if s == "" {
			return time.Time{}, false
		}
		for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
			if ts, err := time.Parse(layout, s); err == nil {
				return ts, true
			}
		}
		if n, err := strconv.ParseInt(s, 10, 64); err == nil {
			return unixQQTimestamp(n)
		}
		return time.Time{}, false
	}
	var n int64
	if err := jsonx.Unmarshal(raw, &n); err == nil {
		return unixQQTimestamp(n)
	}
	var f float64
	if err := jsonx.Unmarshal(raw, &f); err == nil {
		return unixQQTimestamp(int64(f))
	}
	return time.Time{}, false
}

// unixQQTimestamp 按数量级区分 13 位毫秒与 10 位秒时间戳。
func unixQQTimestamp(n int64) (time.Time, bool) {
	if n <= 0 {
		return time.Time{}, false
	}
	if n >= 1_000_000_000_000 {
		return time.UnixMilli(n), true
	}
	return time.Unix(n, 0), true
}

func (a *Adapter) timeNow() time.Time {
	if a.now != nil {
		return a.now()
	}
	return time.Now()
}

// passiveTTLForEvent 返回 QQ 官方当前文档规定的消息被动回复窗口（#824）。
func passiveTTLForEvent(eventType string) time.Duration {
	switch eventType {
	case "C2C_MESSAGE_CREATE", "GROUP_AT_MESSAGE_CREATE", "GROUP_MESSAGE_CREATE":
		return groupC2CPassiveTTL
	default:
		return passiveTTL
	}
}

func (a *Adapter) putTicket(key, msgID, eventID string, ttl time.Duration) {
	a.putTicketForChat(key, msgID, eventID, "", false, ttl)
}

// putTicketForChat 记录被动回复 ticket，并附带会话与类型元数据（#845）。
func (a *Adapter) putTicketForChat(key, msgID, eventID, chatID string, direct bool, ttl time.Duration) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if ttl <= 0 {
		ttl = passiveTTL
	}
	now := a.timeNow()
	for k, t := range a.tickets {
		if now.After(t.expires) {
			delete(a.tickets, k)
		}
	}
	a.ticketSerial++
	a.tickets[key] = &ticket{
		msgID: msgID, eventID: eventID, expires: now.Add(ttl), ttl: ttl,
		chatID: chatID, direct: direct, order: a.ticketSerial,
	}
}

func (a *Adapter) ticketLocked(key string, now time.Time) (*ticket, bool) {
	t, ok := a.tickets[key]
	if !ok {
		return nil, false
	}
	if now.After(t.expires) {
		delete(a.tickets, key)
		return nil, false
	}
	return t, true
}

func (a *Adapter) getTicket(key string) (*ticket, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.ticketLocked(key, a.timeNow())
}

// Encode 实现 transport.Codec。
func (a *Adapter) Encode(e effect.Effect) (transport.RawCommand, error) {
	params := map[string]any{}
	var method, path string
	passiveReply := false
	channelPassive := false
	chatID := e.Chat.ID
	if chatID == "" {
		return transport.RawCommand{}, errors.New("qq: chat id is required")
	}
	group := e.Chat.IsGroup && e.Chat.ParentID == ""
	dm := e.Chat.IsDM && e.Chat.ParentID != ""
	guild := e.Chat.ParentID != "" && !dm
	channel := guild || dm
	switch e.Action {
	case effect.ActionSend:
		if e.Message.Stream != nil {
			var err error
			method, path, err = a.encodeStream(e, params, chatID)
			if err != nil {
				return transport.RawCommand{}, err
			}
			if !e.Message.Wakeup {
				passiveReply = true
			}
			break
		}
		text := textOf(e.Message.Segments)
		mediaType, mediaURL, mediaPath, mediaName := mediaOf(e.Message.Segments)
		markdown := qqMarkdown(e.Message)
		markdownTemplate, err := qqMarkdownTemplate(e.Message)
		if err != nil {
			return transport.RawCommand{}, err
		}
		if markdownTemplate != nil && (mediaType != 0 || e.Message.Card != nil || qqARK(e.Message.ARK) != nil) {
			return transport.RawCommand{}, fmt.Errorf("%w: qq markdown template cannot be combined with media/card/ark", transport.ErrNotSupported)
		}
		ark := qqARK(e.Message.ARK)
		// #847：高级按钮解析/校验只做一次，供所有场景复用。
		var keyboard map[string]any
		if len(e.Message.Buttons) > 0 {
			kb, err := qqKeyboard(e.Message.Buttons)
			if err != nil {
				return transport.RawCommand{}, err
			}
			keyboard = kb
		}
		// #876：QQ 仅在 Markdown 消息上渲染消息按钮（text/Markdown 均按
		// msg_type=2 发送）；卡片/富媒体/ARK/流式等非 Markdown 形态不能挂载
		// 按钮，必须在发送前返回 typed ErrNotSupported，不能静默丢弃 keyboard。
		if keyboard != nil {
			switch {
			case e.Message.Card != nil:
				return transport.RawCommand{}, fmt.Errorf("%w: qq buttons require markdown and cannot be combined with card", transport.ErrNotSupported)
			case mediaType != 0:
				return transport.RawCommand{}, fmt.Errorf("%w: qq buttons require markdown and cannot be combined with media", transport.ErrNotSupported)
			case ark != nil:
				return transport.RawCommand{}, fmt.Errorf("%w: qq buttons require markdown and cannot be combined with ark", transport.ErrNotSupported)
			}
		}
		if e.Message.Card != nil {
			if channel {
				return transport.RawCommand{}, fmt.Errorf("%w: qq card messages are only supported in C2C/group chats", transport.ErrNotSupported)
			}
			if mediaType != 0 || strings.TrimSpace(e.Message.Markdown) != "" || ark != nil {
				return transport.RawCommand{}, errors.New("qq: card cannot be combined with media, markdown, or ark")
			}
		}
		var suggestPrompts []any
		if len(e.Message.SuggestPrompts) > 0 {
			if channel || group || !e.Chat.IsDM || mediaType != 0 || e.Message.Card != nil || ark != nil {
				return transport.RawCommand{}, fmt.Errorf("%w: qq suggest_prompt is only supported for C2C text/markdown messages", transport.ErrNotSupported)
			}
			list, err := qqSuggestPrompts(e.Message.SuggestPrompts)
			if err != nil {
				return transport.RawCommand{}, err
			}
			suggestPrompts = list
		}
		if e.Message.Wakeup {
			if channel || group || !e.Chat.IsDM {
				return transport.RawCommand{}, fmt.Errorf("%w: qq is_wakeup is only supported in C2C chats", transport.ErrNotSupported)
			}
			if e.ReplyTo != "" {
				return transport.RawCommand{}, errors.New("qq: is_wakeup cannot be combined with a passive reply")
			}
		}
		if e.Message.ForceVerifyImageResource {
			if channel {
				return transport.RawCommand{}, fmt.Errorf("%w: qq force_verify_image_resource is only supported in C2C/group markdown", transport.ErrNotSupported)
			}
			if (markdown == "" && markdownTemplate == nil) || mediaType != 0 || e.Message.Card != nil || ark != nil {
				return transport.RawCommand{}, errors.New("qq: force_verify_image_resource requires markdown content")
			}
		}
		// #876：带按钮的纯文本消息升级为 Markdown（msg_type=2 / markdown.content）
		// 以匹配平台“仅 Markdown 支持消息按钮”的约束；超长或空白 Markdown 降级
		// 场景不能退回 msg_type=0 静默丢弃 keyboard，直接返回明确错误。
		if keyboard != nil {
			if strings.TrimSpace(e.Message.Markdown) != "" && markdown == "" {
				return transport.RawCommand{}, fmt.Errorf("%w: qq markdown with buttons is empty or exceeds %d bytes", transport.ErrNotSupported, maxMarkdownBytes)
			}
			if markdown == "" && markdownTemplate == nil {
				mdText := withEmbeds(text, e.Message.Embeds)
				if mdText == "" || len(mdText) > maxMarkdownBytes {
					return transport.RawCommand{}, fmt.Errorf("%w: qq buttons require non-empty markdown content within %d bytes", transport.ErrNotSupported, maxMarkdownBytes)
				}
				markdown = mdText
				text = ""
			}
		}
		// Markdown 超长或只含空白时 qqMarkdown 返回空；此时把 Markdown
		// 降级为纯文本，而不是把空正文发给平台。
		if markdown == "" && strings.TrimSpace(e.Message.Markdown) != "" && text == "" && mediaType == 0 && e.Message.Card == nil {
			text = qqPlainTextFallback(e.Message)
		}
		if text == "" && mediaType == 0 && markdown == "" && markdownTemplate == nil && ark == nil && e.Message.Card == nil {
			return transport.RawCommand{}, errors.New("qq: empty content")
		}
		switch {
		case e.Message.Card != nil:
			card, err := qqTuwenCard(e.Message.Card)
			if err != nil {
				return transport.RawCommand{}, err
			}
			if e.ReplyTo != "" {
				passiveReply = true
			}
			basePath := qqBasePath(chatID, group)
			method = http.MethodPost
			path = basePath + "/messages"
			params["card"] = card
			params["msg_type"] = 8
		case mediaType != 0 && !channel:
			// 富媒体消息（msg_type=7）不能同时携带 Markdown/ARK；正文
			// 降级为纯文本，保证图片和说明文字都不丢。
			if e.ReplyTo != "" {
				passiveReply = true
			}
			basePath := qqBasePath(chatID, group)
			method = "send_media"
			path = basePath + "/messages"
			params["upload_path"] = basePath + "/files"
			params["media_type"] = mediaType
			params["media_name"] = mediaName
			params["content"] = qqMediaContent(text, e.Message)
			if mediaURL != "" {
				params["media_url"] = mediaURL
			}
			if mediaPath != "" {
				params["media_path"] = mediaPath
			}
		case channel:
			method = http.MethodPost
			path = qqChannelMessagePath(chatID, e.Chat.ParentID, dm)
			// #825：频道/频道私信文档支持 msg_id/event_id 被动回复；无 ReplyTo
			// 时保持主动消息，不要求 ticket。
			if e.ReplyTo != "" {
				passiveReply = true
				channelPassive = true
			}
			// #371：频道消息接口不做 /files 富媒体上传，图片通过 image URL 字段
			// 由平台转存；不能静默丢掉图片只发正文。频道文件/本地图片当前没有
			// 可用的 JSON 发送通道，必须返回 typed ErrNotSupported。
			if mediaType != 0 {
				if mediaType != 1 || mediaURL == "" {
					return transport.RawCommand{}, fmt.Errorf("%w: qq channel media supports image URLs only", transport.ErrNotSupported)
				}
				if content := qqMediaContent(text, e.Message); content != "" {
					params["content"] = content
				}
				params["image"] = mediaURL
				break
			}
			switch {
			case ark != nil:
				// 频道消息没有 msg_type，ARK 由 ark 字段决定消息形态。
				params["ark"] = ark
			case markdownTemplate != nil:
				params["markdown"] = markdownTemplate
				if keyboard != nil {
					params["keyboard"] = keyboard
				}
			case markdown != "":
				params["markdown"] = map[string]any{"content": markdown}
				if keyboard != nil {
					params["keyboard"] = keyboard
				}
			default:
				params["content"] = withEmbeds(text, e.Message.Embeds)
				params["msg_type"] = 0
			}
		default:
			// #847：群/单聊无 ReplyTo 时为主动消息；有 ReplyTo 时才要求被动 ticket。
			if e.ReplyTo != "" {
				passiveReply = true
			}
			basePath := qqBasePath(chatID, group)
			method = http.MethodPost
			path = basePath + "/messages"
			switch {
			case ark != nil:
				params["ark"] = ark
				params["msg_type"] = 3
			case markdownTemplate != nil:
				if e.Message.ForceVerifyImageResource {
					markdownTemplate["force_verify_image_resource"] = true
				}
				params["markdown"] = markdownTemplate
				params["msg_type"] = 2
				if keyboard != nil {
					params["keyboard"] = keyboard
				}
			case markdown != "":
				md := map[string]any{"content": markdown}
				if e.Message.ForceVerifyImageResource {
					md["force_verify_image_resource"] = true
				}
				params["markdown"] = md
				params["msg_type"] = 2
				if keyboard != nil {
					params["keyboard"] = keyboard
				}
			default:
				params["content"] = withEmbeds(text, e.Message.Embeds)
				params["msg_type"] = 0
			}
		}
		if len(suggestPrompts) > 0 {
			params["suggest_prompt"] = suggestPrompts
		}
		if e.Message.Wakeup {
			params["is_wakeup"] = true
		}
		// #845/#867：群聊/单聊/频道/富媒体消息统一透传引用回复与忽略详情错误标记。
		if ref := qqMessageReference(e.Message.Segments); ref != nil {
			params["message_reference"] = ref
		}
	case effect.ActionReact:
		// QQ 官方只有频道消息支持表情表态；群聊/单聊没有对应接口。
		if !guild {
			return transport.RawCommand{}, fmt.Errorf("%w: qq reactions require a guild channel", transport.ErrNotSupported)
		}
		if e.Message.MessageID == "" {
			return transport.RawCommand{}, errors.New("qq: react requires message id")
		}
		emojiType, emojiID := qqReaction(e.Message.Segments)
		if emojiID == "" {
			return transport.RawCommand{}, errors.New("qq: react requires emoji")
		}
		method = http.MethodPut
		if e.Message.ReactionRemove {
			method = http.MethodDelete
		}
		path = "/channels/" + chatID + "/messages/" + e.Message.MessageID +
			"/reactions/" + strconv.Itoa(emojiType) + "/" + url.PathEscape(emojiID)
	case effect.ActionDelete:
		if e.Message.MessageID == "" {
			return transport.RawCommand{}, errors.New("qq: delete requires message id")
		}
		method = http.MethodDelete
		if group {
			path = "/v2/groups/" + chatID + "/messages/" + e.Message.MessageID
		} else if dm {
			path = "/dms/" + e.Chat.ParentID + "/messages/" + e.Message.MessageID
		} else if !guild {
			path = "/v2/users/" + chatID + "/messages/" + e.Message.MessageID
		} else {
			path = "/channels/" + chatID + "/messages/" + e.Message.MessageID
		}
	default:
		return transport.RawCommand{}, fmt.Errorf("%w: qq: unsupported action %s", transport.ErrNotSupported, e.Action)
	}
	var payload []byte
	var err error
	if passiveReply {
		if channelPassive {
			payload, err = a.marshalChannelPassiveReply(e, params, method, path)
		} else {
			payload, err = a.marshalPassiveReply(e, params, method, path)
		}
	} else {
		payload, err = jsonx.Marshal(map[string]any{"method": method, "path": path, "params": params})
	}
	if err != nil {
		return transport.RawCommand{}, err
	}
	return transport.RawCommand{Account: a.cfg.Account, ChatID: chatID, Payload: payload}, nil
}

func (a *Adapter) seqEntryLocked(msgID string, now time.Time) *seqEntry {
	if a.seqs == nil {
		a.seqs = make(map[string]*seqEntry)
	}
	a.pruneSeqsLocked(now)
	entry, ok := a.seqs[msgID]
	if !ok {
		if len(a.seqs) >= maxSeqEntries {
			a.evictOldestSeqLocked()
		}
		entry = &seqEntry{}
		a.seqs[msgID] = entry
	}
	return entry
}

func (a *Adapter) nextSeq(msgID string) uint64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.timeNow()
	entry := a.seqEntryLocked(msgID, now)
	entry.seq++
	entry.expires = now.Add(a.seqTTLOrDefault())
	return entry.seq
}

// seqForEffectLocked 返回同一被动窗口内某个效果身份对应的 msg_seq。
// 已分配过时复用（created=false），否则分配下一个序号（created=true）。
// 调用方必须持有 a.mu；编码失败时可用 created 回滚本次分配。
func (a *Adapter) seqForEffectLocked(msgID, effectKey string, now, expires time.Time) (seq uint64, created bool) {
	if !expires.After(now) {
		expires = now.Add(a.seqTTLOrDefault())
	}
	entry := a.seqEntryLocked(msgID, now)
	if entry.effects != nil {
		if assigned, ok := entry.effects[effectKey]; ok {
			entry.expires = expires
			return assigned, false
		}
	}
	entry.seq++
	if entry.effects == nil {
		entry.effects = make(map[string]uint64)
	}
	if len(entry.effects) >= maxSeqAssignmentsPerMsg {
		var oldestKey string
		var oldestSeq uint64
		for k, assigned := range entry.effects {
			if oldestKey == "" || assigned < oldestSeq {
				oldestKey, oldestSeq = k, assigned
			}
		}
		if oldestKey != "" {
			delete(entry.effects, oldestKey)
		}
	}
	entry.effects[effectKey] = entry.seq
	entry.expires = expires
	return entry.seq, true
}

// rollbackSeqAssignmentLocked 回滚刚分配但编码失败的序号，避免无效
// Encode 消耗序号或留下空缓存条目。调用方必须持有 a.mu，且编码期间
// 没有其他序号分配（marshalPassiveReply 全程持锁）。
func (a *Adapter) rollbackSeqAssignmentLocked(msgID, effectKey string, seq uint64) {
	entry, ok := a.seqs[msgID]
	if !ok || entry == nil {
		return
	}
	if assigned, ok := entry.effects[effectKey]; !ok || assigned != seq {
		return
	}
	delete(entry.effects, effectKey)
	if entry.seq == seq {
		entry.seq--
	}
	if entry.seq == 0 && len(entry.effects) == 0 {
		delete(a.seqs, msgID)
	}
}

// passiveSeqIdentity 生成效果在被动回复窗口内的稳定身份键（#592）。
// 优先使用效果自身的 DedupKey/ID；两者都为空时退化为效果内容的确定性
// 指纹，保证同一个 Effect 值重复编码仍得到相同 msg_seq。
func passiveSeqIdentity(e effect.Effect) string {
	switch {
	case e.DedupKey != "":
		return "dedup:" + e.DedupKey
	case e.ID != "":
		return "id:" + e.ID
	}
	if raw, err := jsonx.Marshal(e); err == nil {
		sum := sha256.Sum256(raw)
		return "hash:" + hex.EncodeToString(sum[:])
	}
	return "fallback:" + e.ReplyTo + "|" + string(e.Action) + "|" + e.Chat.ID + "|" + strconv.Itoa(e.Ordinal)
}

// SeqCacheSize 返回 passive 回复序号缓存的当前条目数（#275），
// 供指标与诊断确认缓存有界。
func (a *Adapter) SeqCacheSize() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.pruneSeqsLocked(a.timeNow())
	return len(a.seqs)
}

func (a *Adapter) seqTTLOrDefault() time.Duration {
	if a.seqTTL > 0 {
		return a.seqTTL
	}
	return passiveTTL
}

// pruneSeqsLocked 惰性清理超出被动回复窗口的序号条目（#275）。
func (a *Adapter) pruneSeqsLocked(now time.Time) {
	for k, entry := range a.seqs {
		if now.After(entry.expires) {
			delete(a.seqs, k)
		}
	}
}

// evictOldestSeqLocked 在缓存达到上限时淘汰最早过期的条目（#275）。
func (a *Adapter) evictOldestSeqLocked() {
	var oldestKey string
	var oldest time.Time
	for k, entry := range a.seqs {
		if oldestKey == "" || entry.expires.Before(oldest) {
			oldestKey, oldest = k, entry.expires
		}
	}
	if oldestKey != "" {
		delete(a.seqs, oldestKey)
	}
}

// marshalChannelPassiveReply 解析频道/频道私信的被动回复 ticket 并附加
// msg_id 或 event_id（#825）。频道发送接口文档不使用 msg_seq，因此不分配
// 序号；无 ticket 或已过期返回 effect.ErrReplyWindowExpired。
func (a *Adapter) marshalChannelPassiveReply(e effect.Effect, params map[string]any, method, path string) ([]byte, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	t, ok := a.ticketLocked(e.ReplyTo, a.timeNow())
	if !ok {
		return nil, effect.ErrReplyWindowExpired
	}
	if t.msgID != "" {
		params["msg_id"] = t.msgID
	} else if t.eventID != "" {
		params["event_id"] = t.eventID
	} else {
		return nil, effect.ErrReplyWindowExpired
	}
	return jsonx.Marshal(map[string]any{"method": method, "path": path, "params": params})
}

// marshalPassiveReply 在持有 a.mu 的情况下解析被动回复 ticket、为该效果
// 分配/复用 msg_seq 并序列化命令（#592）。校验或编码失败时不会留下已消耗
// 的序号；同一效果重复编码（outbox/网络重试）返回完全一致的 payload。
func (a *Adapter) marshalPassiveReply(e effect.Effect, params map[string]any, method, path string) ([]byte, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.timeNow()
	t, ok := a.ticketLocked(e.ReplyTo, now)
	if !ok {
		return nil, effect.ErrReplyWindowExpired
	}
	var (
		identity string
		seq      uint64
		created  bool
	)
	if t.msgID != "" {
		identity = passiveSeqIdentity(e)
		seq, created = a.seqForEffectLocked(t.msgID, identity, now, t.expires)
		params["msg_id"] = t.msgID
		params["msg_seq"] = seq
	} else if t.eventID != "" {
		params["event_id"] = t.eventID
	}
	payload, err := jsonx.Marshal(map[string]any{"method": method, "path": path, "params": params})
	if err != nil {
		if created {
			a.rollbackSeqAssignmentLocked(t.msgID, identity, seq)
		}
		return nil, err
	}
	return payload, nil
}

func intValue(v any) int {
	switch n := v.(type) {
	case int:
		return n
	case int64:
		return int(n)
	case uint:
		return int(n)
	case uint64:
		return int(n)
	case float64:
		return int(n)
	case string:
		parsed, _ := strconv.Atoi(n)
		return parsed
	default:
		return 0
	}
}

// qqBasePath 返回群/单聊消息与文件接口的基础路径。
func qqBasePath(chatID string, group bool) string {
	if group {
		return "/v2/groups/" + chatID
	}
	return "/v2/users/" + chatID
}

// qqChannelMessagePath 返回频道子频道或频道私信的消息接口路径（#825）。
// 频道私信文档使用 /dms/{guild_id}/messages，普通子频道使用 /channels/{channel_id}/messages。
func qqChannelMessagePath(chatID, guildID string, dm bool) string {
	if dm {
		return "/dms/" + guildID + "/messages"
	}
	return "/channels/" + chatID + "/messages"
}

// qqMarkdownTemplate 校验并编码 QQ Markdown 模板参数（#867）。
func qqMarkdownTemplate(msg effect.Message) (map[string]any, error) {
	tpl := msg.MarkdownTemplate
	if tpl == nil {
		return nil, nil
	}
	if strings.TrimSpace(msg.Markdown) != "" {
		return nil, errors.New("qq: markdown template cannot be combined with markdown content")
	}
	id := strings.TrimSpace(tpl.ID)
	if id == "" {
		return nil, errors.New("qq: markdown template id is required")
	}
	out := map[string]any{"custom_template_id": id}
	if len(tpl.Params) > 0 {
		params := make([]any, 0, len(tpl.Params))
		for i, param := range tpl.Params {
			key := strings.TrimSpace(param.Key)
			if key == "" {
				return nil, fmt.Errorf("qq: markdown template params[%d] key is required", i)
			}
			if len(param.Values) == 0 {
				return nil, fmt.Errorf("qq: markdown template params[%d] values are required", i)
			}
			values := append([]string(nil), param.Values...)
			params = append(params, map[string]any{"key": key, "values": values})
		}
		out["params"] = params
	}
	return out, nil
}

// qqMarkdown 返回可直接发送的 Markdown 正文；超长或为空时返回空串，
// 由调用方降级为纯文本。Embeds 在 Markdown 路径下折叠为尾部纯文本。
func qqMarkdown(msg effect.Message) string {
	md := strings.TrimSpace(msg.Markdown)
	if md == "" {
		return ""
	}
	if len(msg.Embeds) > 0 {
		md = withEmbeds(md, msg.Embeds)
	}
	if len(md) > maxMarkdownBytes {
		return ""
	}
	return md
}

// qqPlainTextFallback 把 Markdown/Embeds 降级为纯文本并截断到 QQ 正文上限。
func qqPlainTextFallback(msg effect.Message) string {
	text := effect.PlainTextFromMarkdown(msg.Markdown)
	return truncateUTF8(withEmbeds(text, msg.Embeds), maxMarkdownBytes)
}

// qqMediaContent 为富媒体消息选择正文：优先已有文本段，其次 Markdown
// 降级文本，最后是 Embeds 的纯文本投影。
func qqMediaContent(text string, msg effect.Message) string {
	if text != "" {
		return withEmbeds(text, msg.Embeds)
	}
	if strings.TrimSpace(msg.Markdown) != "" {
		return qqPlainTextFallback(msg)
	}
	return withEmbeds("", msg.Embeds)
}

// qqARK 把平台无关的 ARKCard 编码为 QQ 的 ark 对象。
//
// 没有模板 ID 且没有字段时返回 nil，让调用方继续按 Markdown/文本降级。
func qqARK(card *effect.ARKCard) map[string]any {
	if card == nil {
		return nil
	}
	if card.TemplateID <= 0 && len(card.Fields) == 0 {
		return nil
	}
	kv := make([]any, 0, len(card.Fields))
	for _, field := range card.Fields {
		if field.Key == "" {
			continue
		}
		entry := map[string]any{"key": field.Key}
		if len(field.Objects) > 0 {
			objects := make([]any, 0, len(field.Objects))
			for _, object := range field.Objects {
				objKV := make([]any, 0, len(object.Fields))
				for _, nested := range object.Fields {
					if nested.Key == "" {
						continue
					}
					objKV = append(objKV, map[string]any{"key": nested.Key, "value": nested.Value})
				}
				objects = append(objects, map[string]any{"obj_kv": objKV})
			}
			entry["obj"] = objects
		} else {
			entry["value"] = field.Value
		}
		kv = append(kv, entry)
	}
	return map[string]any{"template_id": card.TemplateID, "kv": kv}
}

// qqReaction 从消息段中解析频道表情表态。
//
// SegmentFace 是 QQ 系统表情（type=1，FaceID 为表情 ID）；文本段按
// Unicode emoji 处理（type=2）。
func qqReaction(segs []event.Segment) (emojiType int, emojiID string) {
	for _, seg := range segs {
		if seg.Type == event.SegmentFace && seg.FaceID != "" {
			return 1, seg.FaceID
		}
	}
	if text := strings.TrimSpace(textOf(segs)); text != "" {
		return 2, text
	}
	return 0, ""
}

// truncateUTF8 按字节截断且不切断多字节字符。
func truncateUTF8(s string, max int) string {
	if max <= 0 || len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

func withEmbeds(text string, embeds []effect.Embed) string {
	if len(embeds) == 0 {
		return text
	}
	parts := []string{text}
	for _, e := range embeds {
		if e.Title != "" {
			parts = append(parts, e.Title)
		}
		if e.Description != "" {
			parts = append(parts, e.Description)
		}
		for _, f := range e.Fields {
			parts = append(parts, f.Name+": "+f.Value)
		}
	}
	return strings.TrimSpace(strings.Join(parts, "\n"))
}

// qqSuggestPrompts 校验并映射 QQ 自动建议（#847）。
func qqSuggestPrompts(prompts []string) ([]any, error) {
	const maxPrompts, maxRunes = 3, 20
	if len(prompts) > maxPrompts {
		return nil, fmt.Errorf("qq: suggest_prompt supports at most %d prompts", maxPrompts)
	}
	out := make([]any, 0, len(prompts))
	for i, raw := range prompts {
		text := strings.TrimSpace(raw)
		if text == "" {
			return nil, fmt.Errorf("qq: suggest_prompt[%d] is empty", i)
		}
		if utf8.RuneCountInString(text) > maxRunes {
			return nil, fmt.Errorf("qq: suggest_prompt[%d] exceeds %d characters", i, maxRunes)
		}
		out = append(out, map[string]any{"text": text})
	}
	return out, nil
}

// qqTuwenCard 校验并映射 QQ msg_type=8 图文卡片（#847）。
func qqTuwenCard(card *effect.LinkCard) (map[string]any, error) {
	if card == nil {
		return nil, errors.New("qq: card is required")
	}
	title := strings.TrimSpace(card.Title)
	desc := strings.TrimSpace(card.Description)
	if title == "" || utf8.RuneCountInString(title) > 50 {
		return nil, errors.New("qq: card title must be 1..50 characters")
	}
	if desc == "" || utf8.RuneCountInString(desc) > 200 {
		return nil, errors.New("qq: card description must be 1..200 characters")
	}
	if !strings.HasPrefix(card.URL, "https://") || len(card.URL) > 1024 {
		return nil, errors.New("qq: card url must be https:// and at most 1024 bytes")
	}
	if !strings.HasPrefix(card.ImageURL, "https://") || len(card.ImageURL) > 1024 {
		return nil, errors.New("qq: card image_url must be https:// and at most 1024 bytes")
	}
	return map[string]any{
		"type": "tuwen",
		"content": map[string]any{
			"title":       title,
			"description": desc,
			"url":         card.URL,
			"pic_url":     card.ImageURL,
		},
	}, nil
}

// qqKeyboard 映射 QQ 内嵌键盘并校验高级字段（#847）。
func qqKeyboard(buttons []effect.Button) (map[string]any, error) {
	if len(buttons) == 0 {
		return nil, nil
	}
	type row struct {
		key  int
		list []effect.Button
	}
	var rows []row
	index := make(map[int]int)
	auto := 0
	for _, b := range buttons {
		key := b.Row
		if key == 0 {
			auto--
			key = auto
		}
		if _, ok := index[key]; !ok {
			index[key] = len(rows)
			rows = append(rows, row{key: key})
		}
		rows[index[key]].list = append(rows[index[key]].list, b)
	}
	const maxRows, maxPerRow = 5, 5
	if len(rows) > maxRows {
		rows = rows[:maxRows]
	}
	outRows := make([]any, 0, len(rows))
	for _, r := range rows {
		items := r.list
		if len(items) > maxPerRow {
			items = items[:maxPerRow]
		}
		outButtons := make([]any, 0, len(items))
		for _, b := range items {
			style := 0
			switch b.Style {
			case effect.ButtonPrimary:
				style = 1
			case effect.ButtonDanger:
				style = 3
			}
			actionType, data := 1, b.ID
			if b.Style == effect.ButtonLink && b.URL != "" {
				actionType, data = 0, b.URL
			}
			if b.Command != "" {
				actionType, data = 2, b.Command
			}
			if (b.Enter || b.Reply || b.Anchor != 0) && actionType != 2 {
				return nil, fmt.Errorf("qq: button %q enter/reply/anchor are only valid for command buttons", b.ID)
			}
			if b.Anchor < 0 {
				return nil, fmt.Errorf("qq: button %q anchor must be non-negative", b.ID)
			}
			visitedLabel := b.VisitedLabel
			if visitedLabel == "" {
				visitedLabel = b.Label
			}
			action := map[string]any{
				"type":           actionType,
				"data":           data,
				"unsupport_tips": "当前版本不支持此操作",
			}
			permission := map[string]any{"type": 2}
			if b.Permission != nil {
				p := b.Permission
				if p.Type < 0 || p.Type > 3 {
					return nil, fmt.Errorf("qq: button %q permission type %d is out of range 0..3", b.ID, p.Type)
				}
				if p.Type == 0 && len(p.UserIDs) == 0 {
					return nil, fmt.Errorf("qq: button %q permission type 0 requires user_ids", b.ID)
				}
				if p.Type == 3 && len(p.RoleIDs) == 0 {
					return nil, fmt.Errorf("qq: button %q permission type 3 requires role_ids", b.ID)
				}
				permission = map[string]any{"type": p.Type}
				if len(p.UserIDs) > 0 {
					permission["specify_user_ids"] = append([]string(nil), p.UserIDs...)
				}
				if len(p.RoleIDs) > 0 {
					permission["specify_role_ids"] = append([]string(nil), p.RoleIDs...)
				}
			}
			action["permission"] = permission
			if b.GroupID != "" {
				action["group_id"] = b.GroupID
			}
			if actionType == 2 {
				if b.Enter {
					action["enter"] = true
				}
				if b.Reply {
					action["reply"] = true
				}
				if b.Anchor != 0 {
					action["anchor"] = b.Anchor
				}
			}
			if b.Modal != nil {
				modal, err := qqButtonModal(b.ID, b.Modal)
				if err != nil {
					return nil, err
				}
				action["modal"] = modal
			}
			outButtons = append(outButtons, map[string]any{
				"id": b.ID,
				"render_data": map[string]any{
					"label":         b.Label,
					"visited_label": visitedLabel,
					"style":         style,
				},
				"action": action,
			})
		}
		outRows = append(outRows, map[string]any{"buttons": outButtons})
	}
	return map[string]any{"content": map[string]any{"rows": outRows}}, nil
}

// qqButtonModal 校验并映射 QQ 按钮二次确认弹窗（#847）。
func qqButtonModal(buttonID string, modal *effect.ButtonModal) (map[string]any, error) {
	content := strings.TrimSpace(modal.Content)
	if content == "" {
		return nil, fmt.Errorf("qq: button %q modal content is required", buttonID)
	}
	if utf8.RuneCountInString(content) > 40 {
		return nil, fmt.Errorf("qq: button %q modal content exceeds 40 characters", buttonID)
	}
	lower := strings.ToLower(content)
	if strings.Contains(lower, "http://") || strings.Contains(lower, "https://") {
		return nil, fmt.Errorf("qq: button %q modal content must not contain a URL", buttonID)
	}
	if utf8.RuneCountInString(modal.ConfirmText) > 4 {
		return nil, fmt.Errorf("qq: button %q modal confirm_text exceeds 4 characters", buttonID)
	}
	if utf8.RuneCountInString(modal.CancelText) > 4 {
		return nil, fmt.Errorf("qq: button %q modal cancel_text exceeds 4 characters", buttonID)
	}
	out := map[string]any{"content": content}
	if modal.ConfirmText != "" {
		out["confirm_text"] = modal.ConfirmText
	}
	if modal.CancelText != "" {
		out["cancel_text"] = modal.CancelText
	}
	return out, nil
}

func mediaOf(segs []event.Segment) (fileType int, url, path, name string) {
	for _, s := range segs {
		switch s.Type {
		case event.SegmentImage:
			fileType = 1
		case event.SegmentVideo:
			fileType = 2
		case event.SegmentAudio:
			fileType = 3
		case event.SegmentFile:
			fileType = 4
		default:
			continue
		}
		url = s.URL
		path = event.SegmentFilePath(s)
		name = s.Name
		return fileType, url, path, name
	}
	return 0, "", "", ""
}

// qqDuplicatePassiveReply 判断错误是否为同一被动回复 msg_id+msg_seq 的
// 平台去重响应（#878）。仅在命令确实携带 msg_id 与 msg_seq 时把平台
// 业务码 40054005 视为“已投递”（幂等成功），其它错误与主动消息保持原样。
func qqDuplicatePassiveReply(err error, params map[string]any) bool {
	if err == nil || params == nil {
		return false
	}
	if id, ok := params["msg_id"].(string); !ok || strings.TrimSpace(id) == "" {
		return false
	}
	if intValue(params["msg_seq"]) <= 0 {
		return false
	}
	if apiErr, ok := errors.AsType[*qqAPIError](err); ok && apiErr.Code == 40054005 {
		return true
	}
	if statusErr, ok := errors.AsType[*qqAPIStatusError](err); ok {
		if apiErr := parseQQAPIError([]byte(statusErr.body)); apiErr != nil && apiErr.Code == 40054005 {
			return true
		}
	}
	return false
}

// Send 实现 transport.Sink。
func (a *Adapter) Send(ctx context.Context, cmd transport.RawCommand) (transport.Receipt, error) {
	var call struct {
		Method string         `json:"method"`
		Path   string         `json:"path"`
		Params map[string]any `json:"params"`
	}
	if err := jsonx.Unmarshal(cmd.Payload, &call); err != nil {
		return "", err
	}
	if call.Method == "send_media" {
		return a.sendMedia(ctx, call.Path, call.Params)
	}
	if call.Method == "send_stream" {
		return a.sendStream(ctx, cmd.ChatID, call.Params)
	}
	// 空 params 的 PUT/DELETE（频道表情表态、撤回）按平台约定不发送请求体。
	var body []byte
	var err error
	if len(call.Params) > 0 {
		body, err = jsonx.Marshal(call.Params)
		if err != nil {
			return "", err
		}
	}
	raw, err := a.doAPI(ctx, call.Method, call.Path, body)
	if err != nil {
		if qqDuplicatePassiveReply(err, call.Params) {
			// 平台已按同 msg_id+msg_seq 去重（outbox 重试的幂等成功，#878）。
			return transport.Receipt("qq:ok"), nil
		}
		return "", err
	}
	var out struct {
		ID string `json:"id"`
	}
	if len(raw) > 0 {
		_ = jsonx.Unmarshal(raw, &out)
	}
	if out.ID == "" {
		return transport.Receipt("qq:ok"), nil
	}
	return transport.Receipt(out.ID), nil
}

func (a *Adapter) sendMedia(ctx context.Context, messagePath string, params map[string]any) (transport.Receipt, error) {
	uploadPath, _ := params["upload_path"].(string)
	mediaType := intValue(params["media_type"])
	if uploadPath == "" || mediaType == 0 {
		return "", errors.New("qq: invalid media command")
	}
	upload := map[string]any{"file_type": mediaType, "srv_send_msg": false}
	var fileInfo string
	if u, ok := params["media_url"].(string); ok && u != "" {
		upload["url"] = u
	} else if p, ok := params["media_path"].(string); ok && p != "" {
		if info, err := os.Stat(p); err == nil && info.Size() > maxMediaBytes {
			return "", fmt.Errorf("qq: media exceeds 200MB limit")
		}
		raw, err := os.ReadFile(p)
		if err != nil {
			return "", fmt.Errorf("qq: read media: %w", err)
		}
		if len(raw) > maxMediaBytes {
			return "", fmt.Errorf("qq: media exceeds 200MB limit")
		}
		if len(raw) == 0 {
			return "", errors.New("qq: media file is empty")
		}
		name, _ := params["media_name"].(string)
		if name == "" {
			name = filepath.Base(p)
		}
		if len(raw) > chunkedUploadThreshold {
			fileInfo, err = a.uploadChunked(ctx, uploadPath, mediaType, name, raw)
			if err != nil {
				return "", err
			}
		} else {
			upload["file_data"] = base64.StdEncoding.EncodeToString(raw)
			upload["file_name"] = name
		}
	} else {
		return "", errors.New("qq: media requires url or path")
	}
	if fileInfo == "" {
		raw, err := a.doJSON(ctx, http.MethodPost, uploadPath, upload)
		if err != nil {
			return "", err
		}
		var up struct {
			FileInfo string `json:"file_info"`
		}
		if err := jsonx.Unmarshal(raw, &up); err != nil || up.FileInfo == "" {
			return "", fmt.Errorf("qq: media upload returned no file_info")
		}
		fileInfo = up.FileInfo
	}
	msg := map[string]any{
		"content":  params["content"],
		"msg_type": 7,
		"media":    map[string]any{"file_info": fileInfo},
	}
	for _, key := range []string{"msg_id", "msg_seq", "event_id", "message_reference"} {
		if v, ok := params[key]; ok {
			msg[key] = v
		}
	}
	resp, err := a.doJSON(ctx, http.MethodPost, messagePath, msg)
	if err != nil {
		if qqDuplicatePassiveReply(err, params) {
			return transport.Receipt("qq:ok"), nil
		}
		return "", err
	}
	var out struct {
		ID string `json:"id"`
	}
	if len(resp) > 0 {
		_ = jsonx.Unmarshal(resp, &out)
	}
	if out.ID == "" {
		return transport.Receipt("qq:ok"), nil
	}
	return transport.Receipt(out.ID), nil
}

func (a *Adapter) uploadChunked(ctx context.Context, uploadPath string, fileType int, name string, data []byte) (string, error) {
	basePath := strings.TrimSuffix(uploadPath, "/files")
	prepare := map[string]any{
		"file_type": fileType,
		"file_size": strconv.Itoa(len(data)),
		"file_name": name,
		"md5":       md5Hex(data),
		"sha1":      sha1Hex(data),
		"md5_10m":   md5Hex(firstBytes(data, 10_002_432)),
	}
	raw, err := a.doJSON(ctx, http.MethodPost, basePath+"/upload_prepare", prepare)
	if err != nil {
		return "", fmt.Errorf("qq: chunked upload prepare: %w", err)
	}
	var prep struct {
		UploadID  string           `json:"upload_id"`
		BlockSize jsonx.RawMessage `json:"block_size"`
		Parts     []struct {
			Index        int              `json:"index"`
			PresignedURL string           `json:"presigned_url"`
			BlockSize    jsonx.RawMessage `json:"block_size"`
		} `json:"parts"`
	}
	if err := jsonx.Unmarshal(raw, &prep); err != nil {
		return "", fmt.Errorf("qq: decode upload_prepare: %w", err)
	}
	// 文档响应中 block_size / parts[].block_size 为字符串（如 "10485760"），
	// 兼容数字形式与仅 parts[].block_size 提供的情况（#826）。
	blockSize := parseBlockSize(prep.BlockSize)
	if blockSize <= 0 && len(prep.Parts) > 0 {
		blockSize = parseBlockSize(prep.Parts[0].BlockSize)
	}
	if prep.UploadID == "" || blockSize <= 0 || len(prep.Parts) == 0 {
		return "", fmt.Errorf("qq: invalid upload_prepare response: %s", strings.TrimSpace(string(raw)))
	}
	contentType := mediaContentType(fileType, name, data)
	for i, part := range prep.Parts {
		start := i * blockSize
		if start >= len(data) {
			break
		}
		end := min(start+blockSize, len(data))
		chunk := data[start:end]
		if part.PresignedURL == "" {
			return "", fmt.Errorf("qq: upload_prepare part %d has no presigned_url", i)
		}
		if err := a.putChunk(ctx, part.PresignedURL, contentType, chunk); err != nil {
			return "", fmt.Errorf("qq: chunked upload part %d: %w", i, err)
		}
		partIndex := part.Index
		if partIndex == 0 && i > 0 {
			partIndex = i
		}
		partBlockSize := parseBlockSize(part.BlockSize)
		if partBlockSize <= 0 {
			partBlockSize = blockSize
		}
		if _, err := a.doJSON(ctx, http.MethodPost, basePath+"/upload_part_finish", map[string]any{
			"upload_id":  prep.UploadID,
			"part_index": partIndex,
			"block_size": strconv.Itoa(partBlockSize),
			"md5":        md5Hex(chunk),
		}); err != nil {
			return "", fmt.Errorf("qq: upload_part_finish %d: %w", partIndex, err)
		}
	}
	raw, err = a.doJSON(ctx, http.MethodPost, uploadPath, map[string]any{
		"file_type":    fileType,
		"file_name":    name,
		"upload_id":    prep.UploadID,
		"srv_send_msg": false,
	})
	if err != nil {
		return "", fmt.Errorf("qq: chunked upload merge: %w", err)
	}
	var merged struct {
		FileInfo string `json:"file_info"`
	}
	if err := jsonx.Unmarshal(raw, &merged); err != nil || merged.FileInfo == "" {
		return "", fmt.Errorf("qq: chunked upload returned no file_info")
	}
	return merged.FileInfo, nil
}

func (a *Adapter) putChunk(ctx context.Context, url, contentType string, chunk []byte) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, url, bytes.NewReader(chunk))
	if err != nil {
		return err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	if resp.StatusCode >= 300 {
		return fmt.Errorf("status %d", resp.StatusCode)
	}
	return nil
}

func md5Hex(data []byte) string {
	sum := md5.Sum(data)
	return hex.EncodeToString(sum[:])
}

func sha1Hex(data []byte) string {
	sum := sha1.Sum(data)
	return hex.EncodeToString(sum[:])
}

func firstBytes(data []byte, n int) []byte {
	if len(data) <= n {
		return data
	}
	return data[:n]
}

func mediaContentType(fileType int, name string, data []byte) string {
	switch {
	case bytes.HasPrefix(data, []byte{0x89, 'P', 'N', 'G'}):
		return "image/png"
	case bytes.HasPrefix(data, []byte{0xFF, 0xD8, 0xFF}):
		return "image/jpeg"
	case bytes.HasPrefix(data, []byte("GIF87a")), bytes.HasPrefix(data, []byte("GIF89a")):
		return "image/gif"
	case len(data) >= 12 && bytes.Equal(data[0:4], []byte("RIFF")) && bytes.Equal(data[8:12], []byte("WEBP")):
		return "image/webp"
	}
	if ext := strings.ToLower(filepath.Ext(name)); ext != "" {
		if ct := mimeForExt(ext); ct != "application/octet-stream" {
			return ct
		}
	}
	switch fileType {
	case 1:
		return "image/png"
	case 2:
		return "video/mp4"
	case 3:
		return "audio/mpeg"
	}
	return "application/octet-stream"
}

func mimeForExt(ext string) string {
	switch ext {
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".gif":
		return "image/gif"
	case ".webp":
		return "image/webp"
	case ".pdf":
		return "application/pdf"
	case ".mp4":
		return "video/mp4"
	case ".mov":
		return "video/quicktime"
	case ".mp3":
		return "audio/mpeg"
	case ".wav":
		return "audio/wav"
	case ".ogg":
		return "audio/ogg"
	case ".silk":
		return "audio/silk"
	default:
		return "application/octet-stream"
	}
}

// qqVideoMIMEForFilename 按扩展名识别 QQ 通用 file 附件中的视频并归一化 MIME
// （#881）。仅识别明确视频扩展名；未知/空文件名返回空串，保持 SegmentFile。
func qqVideoMIMEForFilename(filename string) string {
	switch strings.ToLower(filepath.Ext(strings.TrimSpace(filename))) {
	case ".mp4", ".m4v":
		return "video/mp4"
	case ".mov":
		return "video/quicktime"
	case ".webm":
		return "video/webm"
	case ".mkv":
		return "video/x-matroska"
	case ".avi":
		return "video/x-msvideo"
	case ".flv":
		return "video/x-flv"
	case ".wmv":
		return "video/x-ms-wmv"
	case ".3gp":
		return "video/3gpp"
	case ".mpeg", ".mpg":
		return "video/mpeg"
	default:
		return ""
	}
}

func (a *Adapter) doJSON(ctx context.Context, method, path string, payload any) ([]byte, error) {
	body, err := jsonx.Marshal(payload)
	if err != nil {
		return nil, err
	}
	return a.doAPI(ctx, method, path, body)
}

const (
	// maxQQRetries 是单次 OpenAPI/token 请求的最大重试次数（总尝试 maxQQRetries+1 次，共享预算）。
	maxQQRetries = 2
	// defaultQQRetryBase 是官方建议的指数退避基数（测试可覆盖）。
	defaultQQRetryBase = 250 * time.Millisecond
	// qqRetryJitterRatio 是 [0, base*ratio] 范围内的随机抖动比例。
	qqRetryJitterRatio = 0.5
)

func isRetryableQQAPICode(code int64) bool {
	return code >= 50000000 && code <= 59999999
}

func isRetryableTokenError(err error) bool {
	if tokenErr, ok := errors.AsType[*qqTokenError](err); ok {
		return tokenErr.Code == 100001
	}
	if statusErr, ok := errors.AsType[*qqHTTPStatusError](err); ok {
		return statusErr.status == http.StatusTooManyRequests
	}
	return false
}

func (a *Adapter) retryBaseDuration() time.Duration {
	if a.retryBase > 0 {
		return a.retryBase
	}
	return defaultQQRetryBase
}

// retryDelay 返回第 attempt 次重试（0-based）的退避时长：base*2^attempt 加抖动。
func (a *Adapter) retryDelay(attempt int) time.Duration {
	if attempt < 0 {
		attempt = 0
	}
	delay := a.retryBaseDuration() << attempt
	jitterFn := a.retryJitter
	if jitterFn == nil {
		jitterFn = rand.Float64
	}
	frac := jitterFn()
	if frac < 0 {
		frac = 0
	} else if frac > 1 {
		frac = 1
	}
	return delay + time.Duration(float64(delay)*qqRetryJitterRatio*frac)
}

func (a *Adapter) retrySleepContext(ctx context.Context, delay time.Duration) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if a.retrySleep != nil {
		if err := a.retrySleep(ctx, delay); err != nil {
			return err
		}
		return ctx.Err()
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

type qqAPIStatusError struct {
	status int
	body   string
}

func (e *qqAPIStatusError) Error() string {
	if e.body != "" {
		return fmt.Sprintf("qq: api status %d: %s", e.status, e.body)
	}
	return fmt.Sprintf("qq: api status %d", e.status)
}

func (e *qqAPIStatusError) HTTPStatus() int { return e.status }

// doAPI 执行需要 QQBot access token 的 OpenAPI 请求（#823）。
//
// 统一处理 HTTP 状态、响应体 err_code/code 业务错误码，以及文档规定的
// 40011027（AccessToken 无效或过期，刷新后最多一次）和 50000000~59999999
// （服务端内部错误，指数退避 + 抖动 + 有界重试）重试策略（#868）。
func (a *Adapter) doAPI(ctx context.Context, method, path string, body []byte) ([]byte, error) {
	refreshed := false
	useBackoff := false
	backoffAttempt := 0
	for attempt := 0; attempt <= maxQQRetries; attempt++ {
		if attempt > 0 && useBackoff {
			if err := a.retrySleepContext(ctx, a.retryDelay(backoffAttempt)); err != nil {
				return nil, err
			}
			backoffAttempt++
		}
		token, err := a.accessToken(ctx)
		if err != nil {
			return nil, err
		}
		raw, err := a.apiRequest(ctx, token, method, path, body)
		if err != nil {
			return nil, err
		}
		if apiErr := parseQQAPIError(raw); apiErr != nil {
			if apiErr.Code == 40011027 && !refreshed {
				refreshed = true
				a.invalidateToken()
				useBackoff = false
				if attempt < maxQQRetries {
					continue
				}
			}
			if isRetryableQQAPICode(apiErr.Code) && attempt < maxQQRetries {
				useBackoff = true
				continue
			}
			apiErr.Message = a.redactQQMediaText(apiErr.Message)
			return nil, apiErr
		}
		return raw, nil
	}
	return nil, errors.New("qq: api request retry exhausted")
}

func (a *Adapter) apiRequest(ctx context.Context, token, method, path string, body []byte) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, a.cfg.BaseURL+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "QQBot "+token)
	resp, err := a.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusUnauthorized {
		a.invalidateToken()
		return nil, errors.New("qq: unauthorized")
	}
	if resp.StatusCode >= 300 {
		msg := a.redactQQMediaText(strings.TrimSpace(string(raw)))
		return nil, &qqAPIStatusError{status: resp.StatusCode, body: msg}
	}
	return raw, nil
}

// parseQQAPIError 解析 OpenAPI 成功 HTTP 响应体中的业务错误码（#823）。
// 官方统一字段为 err_code；兼容旧频道接口的 code 字段。成功响应（0/缺失）返回 nil。
func parseQQAPIError(raw []byte) *qqAPIError {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil
	}
	var env struct {
		ErrCode jsonx.RawMessage `json:"err_code"`
		Code    jsonx.RawMessage `json:"code"`
		Message string           `json:"message"`
		TraceID string           `json:"trace_id"`
	}
	if err := jsonx.Unmarshal(trimmed, &env); err != nil {
		return nil
	}
	code := parseSeconds(env.ErrCode)
	if code == 0 {
		code = parseSeconds(env.Code)
	}
	if code == 0 {
		return nil
	}
	return &qqAPIError{Code: code, Message: env.Message, TraceID: env.TraceID}
}

type qqHTTPStatusError struct {
	status int
	body   string
}

func (e *qqHTTPStatusError) Error() string {
	if e.body != "" {
		return fmt.Sprintf("qq: token HTTP status %d: %s", e.status, e.body)
	}
	return fmt.Sprintf("qq: token HTTP status %d", e.status)
}

func (e *qqHTTPStatusError) HTTPStatus() int { return e.status }

// accessToken 返回有效 access token；并发调用共享同一次进行中的请求（#823）。
func (a *Adapter) accessToken(ctx context.Context) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	a.tokenMu.Lock()
	if a.token != "" && a.timeNow().Before(a.tokenExpiry) {
		tok := a.token
		a.tokenMu.Unlock()
		return tok, nil
	}
	if w := a.tokenFetch; w != nil {
		a.tokenMu.Unlock()
		select {
		case <-w.done:
			return w.token, w.err
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	w := &tokenFetch{done: make(chan struct{})}
	a.tokenFetch = w
	a.tokenMu.Unlock()

	token, expiry, err := a.fetchAccessToken(ctx)
	a.tokenMu.Lock()
	if err == nil {
		a.token = token
		a.tokenExpiry = expiry
	}
	w.token, w.err = token, err
	if a.tokenFetch == w {
		a.tokenFetch = nil
	}
	close(w.done)
	a.tokenMu.Unlock()
	return token, err
}

func (a *Adapter) fetchAccessToken(ctx context.Context) (string, time.Time, error) {
	for attempt := 0; attempt <= maxQQRetries; attempt++ {
		if attempt > 0 {
			if err := a.retrySleepContext(ctx, a.retryDelay(attempt-1)); err != nil {
				return "", time.Time{}, err
			}
		}
		token, expiry, err := a.fetchAccessTokenOnce(ctx)
		if err == nil {
			return token, expiry, nil
		}
		if !isRetryableTokenError(err) || attempt == maxQQRetries {
			return "", time.Time{}, err
		}
	}
	return "", time.Time{}, errors.New("qq: token request retry exhausted")
}

func (a *Adapter) fetchAccessTokenOnce(ctx context.Context) (string, time.Time, error) {
	body, _ := jsonx.Marshal(map[string]string{"appId": a.cfg.AppID, "clientSecret": a.cfg.AppSecret})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.cfg.TokenURL, bytes.NewReader(body))
	if err != nil {
		return "", time.Time{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := a.client.Do(req)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("qq: token: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", time.Time{}, err
	}
	if resp.StatusCode >= 300 {
		return "", time.Time{}, &qqHTTPStatusError{
			status: resp.StatusCode,
			body:   a.redactQQMediaText(strings.TrimSpace(string(raw))),
		}
	}
	var out struct {
		AccessToken string           `json:"access_token"`
		ExpiresIn   jsonx.RawMessage `json:"expires_in"`
		Code        jsonx.RawMessage `json:"code"`
		Message     string           `json:"message"`
	}
	if err := jsonx.Unmarshal(raw, &out); err != nil {
		return "", time.Time{}, errors.New("qq: token response is not valid JSON")
	}
	if code := parseSeconds(out.Code); code != 0 {
		return "", time.Time{}, &qqTokenError{
			Code:    code,
			Message: a.redactQQMediaText(strings.TrimSpace(out.Message)),
		}
	}
	if out.AccessToken == "" {
		return "", time.Time{}, errors.New("qq: token response missing access_token")
	}
	expires := 60 * time.Minute
	if n := parseSeconds(out.ExpiresIn); n > 0 {
		expires = time.Duration(n) * time.Second
	}
	if expires > time.Minute {
		expires -= time.Minute
	}
	return out.AccessToken, a.timeNow().Add(expires), nil
}

func (a *Adapter) invalidateToken() {
	a.tokenMu.Lock()
	a.token = ""
	a.tokenExpiry = time.Time{}
	a.tokenMu.Unlock()
}

// maxParsedBlockSize 是 upload_prepare block_size 的合理上限（1 GiB）。
const maxParsedBlockSize = 1 << 30

// parseBlockSize 解析 JSON 数字/数字字符串并限制到 [1,1GiB]，避免窄化转换溢出。
func parseBlockSize(raw jsonx.RawMessage) int {
	n := parseSeconds(raw)
	if n <= 0 || n > maxParsedBlockSize {
		return 0
	}
	return int(n)
}

func parseSeconds(raw jsonx.RawMessage) int64 {
	if len(raw) == 0 {
		return 0
	}
	var n int64
	if err := jsonx.Unmarshal(raw, &n); err == nil {
		return n
	}
	var s string
	if err := jsonx.Unmarshal(raw, &s); err == nil {
		n, _ = strconv.ParseInt(strings.TrimSpace(s), 10, 64)
		return n
	}
	return 0
}

func textOf(segs []event.Segment) string {
	var b strings.Builder
	for _, s := range segs {
		switch s.Type {
		case event.SegmentText:
			b.WriteString(s.Text)
		case event.SegmentMention:
			// 文档 text-chain：#827 使用 <qqbot-at-user id="" /> 新格式
			// （旧 <@userid> 即将弃用）。
			b.WriteString(`<qqbot-at-user id="` + s.UserID + `" />`)
		case event.SegmentMentionAll:
			b.WriteString("<qqbot-at-everyone />")
		}
	}
	return strings.TrimSpace(b.String())
}

// isMessageKind 判断事件是否为可携带 @ 的文本消息（#268）。
func isMessageKind(kind event.Kind) bool {
	return kind == event.KindPrivateMessage || kind == event.KindGroupMessage
}

// qqMentionToken 是正文中一个 <@!openid>/<@openid> 片段的位置（#268）。
type qqMentionToken struct {
	userID     string
	start, end int
}

// parseQQMentions 解析 QQ 正文中的 @ 片段（#268）。
//
// QQ 官方只在 content 里内联 <@!openid>（也兼容 <@openid>），不会像 Telegram
// 那样下发 entities；因此 mention 目标只能从正文恢复，不能直接丢弃。
func parseQQMentions(content string) []qqMentionToken {
	var out []qqMentionToken
	for i := 0; i < len(content); {
		rel := strings.Index(content[i:], "<@")
		if rel < 0 {
			break
		}
		start := i + rel
		j := start + 2
		if j < len(content) && content[j] == '!' {
			j++
		}
		rel = strings.IndexByte(content[j:], '>')
		if rel < 0 {
			break
		}
		end := j + rel
		id := content[j:end]
		if id != "" && !strings.ContainsAny(id, " \t\r\n<@") {
			out = append(out, qqMentionToken{userID: id, start: start, end: end + 1})
		}
		i = end + 1
	}
	return out
}

// qqInlineFaceRe 匹配 QQ 文本链内联系统表情标记：
// `<faceType=1,faceId="178",ext="...">`（#879，与 v1 报文核验一致）。
// 只接受完整闭合标签；畸形/未闭合标记保留为普通文本，不丢弃上下文。
var qqInlineFaceRe = regexp.MustCompile(`<faceType=\d+,\s*faceId="([^"]*)",\s*ext="([^"]*)"\s*>`)

// qqFaceToken 是正文中的一个 face 内联标记位置与解析结果。
type qqFaceToken struct {
	faceID     string
	text       string
	start, end int
}

// parseQQFaceTokens 解析正文中的 QQ 系统表情内联标记（#879）。
func parseQQFaceTokens(content string) []qqFaceToken {
	locs := qqInlineFaceRe.FindAllStringSubmatchIndex(content, -1)
	if len(locs) == 0 {
		return nil
	}
	out := make([]qqFaceToken, 0, len(locs))
	for _, loc := range locs {
		out = append(out, qqFaceToken{
			faceID: content[loc[2]:loc[3]],
			text:   decodeQQFaceExt(content[loc[4]:loc[5]]),
			start:  loc[0],
			end:    loc[1],
		})
	}
	return out
}

// decodeQQFaceExt 解码 face 标记 ext（base64 的 {"text":"显示文本"}）。
// 空/非法 base64 或非 JSON 返回空串，不泄漏元数据也不 panic。
func decodeQQFaceExt(ext string) string {
	if ext == "" {
		return ""
	}
	raw, err := base64.StdEncoding.DecodeString(ext)
	if err != nil {
		// 兼容缺少 padding 的 base64。
		raw, err = base64.RawStdEncoding.DecodeString(ext)
		if err != nil {
			raw, err = base64.URLEncoding.DecodeString(ext)
			if err != nil {
				return ""
			}
		}
	}
	var payload struct {
		Text string `json:"text"`
	}
	if err := jsonx.Unmarshal(raw, &payload); err != nil {
		return ""
	}
	return payload.Text
}

// qqContentSegments 按 mention/face 内联标记位置把正文切成
// text/mention/mention_all/face 段（#268/#827/#879）。
//
// 首段只裁掉左侧空白、末段只裁掉右侧空白，段内空格原样保留，
// 这样 event.Content 拼接后仍与 stripMentions 的结果一致，命令解析不受影响。
func qqContentSegments(content string, mentions []qqMentionToken) []event.Segment {
	faces := parseQQFaceTokens(content)
	if len(mentions) == 0 && len(faces) == 0 {
		if content = strings.TrimSpace(content); content != "" {
			return []event.Segment{{Type: event.SegmentText, Text: content}}
		}
		return nil
	}
	type inlineToken struct {
		start, end int
		seg        event.Segment
	}
	tokens := make([]inlineToken, 0, len(mentions)+len(faces))
	for _, m := range mentions {
		seg := event.Segment{Type: event.SegmentMention, UserID: m.userID}
		if m.userID == "all" {
			seg = event.Segment{Type: event.SegmentMentionAll}
		}
		tokens = append(tokens, inlineToken{start: m.start, end: m.end, seg: seg})
	}
	for _, f := range faces {
		tokens = append(tokens, inlineToken{
			start: f.start,
			end:   f.end,
			seg:   event.Segment{Type: event.SegmentFace, FaceID: f.faceID, Text: f.text},
		})
	}
	sort.SliceStable(tokens, func(i, j int) bool { return tokens[i].start < tokens[j].start })
	segs := make([]event.Segment, 0, len(tokens)*2+1)
	last := 0
	for i, tok := range tokens {
		if tok.start < last {
			continue
		}
		text := content[last:tok.start]
		if i == 0 {
			text = strings.TrimLeftFunc(text, unicode.IsSpace)
		}
		if text != "" {
			segs = append(segs, event.Segment{Type: event.SegmentText, Text: text})
		}
		segs = append(segs, tok.seg)
		last = tok.end
	}
	if text := strings.TrimRightFunc(content[last:], unicode.IsSpace); text != "" {
		segs = append(segs, event.Segment{Type: event.SegmentText, Text: text})
	}
	// 正文以 mention 开头时（例如 “@bot /ping”），紧跟其后的文本段才是
	// 正文起点，需要裁掉左空白；段内空白保持原样，避免把相邻单词粘连。
	if len(segs) > 0 && (segs[0].Type == event.SegmentMention || segs[0].Type == event.SegmentMentionAll) {
		for i := 1; i < len(segs); i++ {
			if segs[i].Type == event.SegmentMention || segs[i].Type == event.SegmentMentionAll {
				continue
			}
			segs[i].Text = strings.TrimLeftFunc(segs[i].Text, unicode.IsSpace)
			if segs[i].Text == "" {
				segs = append(segs[:i], segs[i+1:]...)
			}
			break
		}
	}
	return segs
}

func hasMentionAllSegment(segs []event.Segment) bool {
	for _, seg := range segs {
		if seg.Type == event.SegmentMentionAll {
			return true
		}
	}
	return false
}

func groupRole(s string) event.GroupRole {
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

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// Capabilities 实现 transport.CapabilityReporter。
func (a *Adapter) Capabilities() transport.Capabilities {
	return transport.Capabilities{
		// CapReact 对应频道消息；群聊/单聊没有表情表态接口，调用方可用
		// ChannelReactions 判断这一限制。
		// #845：单聊支持 input_notify（msg_type=6），通过 TypingNotifier 暴露。
		Actions:          transport.CapSend | transport.CapDelete | transport.CapReact | transport.CapTyping,
		MaxTextBytes:     maxMarkdownBytes,
		MaxMediaBytes:    maxMediaBytes,
		MediaDownload:    true,
		MediaUpload:      true,
		Markdown:         true,
		ARK:              true,
		Materials:        true,
		ChannelReactions: true,
		// #853：ws 模式支持 /gateway/bot 与 Identify shard 配置；webhook 不涉及分片。
		Shardable: a.cfg.Mode == "ws",
		Buttons:   true,
		// #824：QQ 单聊/群聊被动窗口为 60 分钟（频道/私信仍为 5 分钟），
		// 能力字段报告平台最大窗口；场景差异见 conformance Unverified 说明。
		Passive: transport.PassiveLimits{MaxAge: groupC2CPassiveTTL},
		// #828：QQ 消息按钮/快捷菜单互动事件需在 3 秒内 PUT /interactions/{id}。
		AckDeadline: 3 * time.Second,
		// #829：文档支持单聊流式消息；群聊/频道不支持。
		Stream: true,
	}
}
