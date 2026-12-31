// Package wechat 是 v2 的企业微信智能机器人适配器。
//
// 入站：
//   - 长连接（默认）：WebSocket + aibot_subscribe，30s 心跳，断线指数退避；
//   - URL 回调：企业微信 AES-256-CBC 回调（msg_signature 校验 + 解密）。
//
// 出站：长连接用回调帧的 req_id 回复，支持 512KB 分片素材上传换 media_id；
// URL 回调用 response_url 被动回复（一次一小时内有效）。窗口过期返回
// effect.ErrReplyWindowExpired，交给 outbox 的 reply_policy 处理。
//
// #542：平台每条被动回复凭据只接受一条普通消息，因此一次被动 Send 至多
// 发送一帧 aibot_respond_msg；媒体与文本/按钮无法在单条消息内同时表达时，
// Encode/Send 在发送前返回包装 transport.ErrNotSupported 的错误，而不是先
// 发媒体再发文本造成部分投递和重试重复。流式回复仍按既有协议更新同一气泡。
package wechat

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha1"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/inboundhttp"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/internal/webhooktime"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

const (
	wecomPadBlockSize = 32
	randomPrefixLen   = 16
	msgLenFieldLen    = 4
	passiveTTL        = time.Hour
	// maxTextBytes 是企业微信单条消息正文上限；流式快照也受同一限制。
	maxTextBytes = 20480
	// ModeWS 长连接：适配器主动连接企业微信，支持素材上传与主动推送。
	ModeWS = "ws"
	// ModeWebhook URL 回调：需要公网地址与回调加解密，不支持素材上传。
	ModeWebhook = "webhook"
)

// Config 是 WeChat 智能机器人配置。
type Config struct {
	Account identity.AccountRef
	BotID   string
	// Mode 为 "ws" 或 "webhook"；留空时按凭证推断：配置 Secret 用 ws，
	// 否则用 webhook。
	Mode string
	// Secret 是长连接专用密钥（ws 模式必填）。
	Secret string
	// Token / EncodingAESKey 只用于 webhook 模式。
	Token          string
	EncodingAESKey string
	// Endpoint 是长连接地址，默认 wss://openws.work.weixin.qq.com。
	Endpoint string
	// ListenAddr 是 webhook 监听地址，如 127.0.0.1:8081。
	ListenAddr string
	// Path 默认 /wechat/webhook。
	Path string
	// HTTPClient 可选（response_url 回复、媒体下载）。
	HTTPClient *http.Client
	// ReplayWindow 是 webhook POST query timestamp 允许的前后偏差；
	// <=0 时使用默认 5 分钟。GET URL 校验不检查新鲜度（无持久化副作用）。
	ReplayWindow time.Duration
	// Now 是时间戳新鲜度与被动 ticket 过期校验使用的时钟（测试可注入）；
	// nil 时使用 time.Now。
	Now func() time.Time
	// EventBufferSize 默认 128。
	EventBufferSize int
	// ReconnectDelay 是长连接初始重连退避，默认 3s。
	ReconnectDelay time.Duration
	// MaxReconnect 是连续重连次数上限，0 表示无限。
	MaxReconnect int
	// DialTimeout 默认 10s。
	DialTimeout time.Duration
	// RequestTimeout 是单次信令等待回执的超时，默认 15s。
	RequestTimeout time.Duration
	// PingInterval 是长连接心跳间隔，默认 30s；测试可缩短以覆盖心跳失败路径。
	PingInterval time.Duration
	// MediaCache 可选（#238）；非 nil 时 UploadMedia 与发送路径按
	// (platform, account, sha256) 复用素材上传结果，相同图片只上传一次。
	MediaCache transport.MediaUploadCache
	// Spool 是入站持久化队列；webhook 模式非 nil 时必须在回 200 前 Append（#349）。
	Spool spool.Spool
	// ReadHeaderTimeout/ReadTimeout/IdleTimeout 控制 webhook HTTP 服务器超时；
	// 零值使用 10s/30s/120s。
	ReadHeaderTimeout time.Duration
	ReadTimeout       time.Duration
	IdleTimeout       time.Duration
}

// ResolveMode 返回实际接入方式。
func (c Config) ResolveMode() string {
	switch c.Mode {
	case ModeWS, ModeWebhook:
		return c.Mode
	}
	if c.Secret != "" {
		return ModeWS
	}
	return ModeWebhook
}

// Adapter 同时实现 transport.Source、Codec、Sink。
type Adapter struct {
	cfg    Config
	crypt  *wxCrypt
	client *http.Client
	mode   string

	mu        sync.Mutex
	server    *http.Server
	ln        net.Listener
	events    chan transport.Delivery
	closed    bool
	connected bool
	// connecting 串行化 Connect，防止 Close 与 setup 交错泄漏监听器/运行循环（#904）。
	connecting bool
	ws         *wsClient
	runCancel  context.CancelFunc
	kicked     bool
	// kickErr/kickCh 向 Recv 与健康访问器暴露 disconnected_event 踢下线（#375）。
	kickErr   error
	kickErrAt time.Time
	kickCh    chan struct{}
	done      chan struct{}
	tickets   map[string]*replyTicket
	// now 是可替换时钟（测试注入假时钟验证 ticket 过期）；nil 时使用 time.Now。
	now func() time.Time

	// streams 是流式分片的乱序缓冲与去重状态（#184），零值可用。
	streams streamRegistry
}

type replyTicket struct {
	url     string
	reqID   string
	expires time.Time
}

// New 校验配置并创建适配器。
func New(cfg Config) (*Adapter, error) {
	if err := cfg.Account.Validate(); err != nil {
		return nil, err
	}
	if cfg.BotID == "" {
		return nil, errors.New("wechat: bot_id is required")
	}
	cfg.Mode = cfg.ResolveMode()
	var crypt *wxCrypt
	if cfg.Mode == ModeWebhook {
		if cfg.Token == "" || cfg.EncodingAESKey == "" {
			return nil, errors.New("wechat: token and encoding_aes_key are required in webhook mode")
		}
		if cfg.ListenAddr == "" {
			return nil, errors.New("wechat: listen is required in webhook mode")
		}
		var err error
		crypt, err = newWXCrypt(cfg.Token, cfg.EncodingAESKey)
		if err != nil {
			return nil, err
		}
	} else if cfg.Secret == "" {
		return nil, errors.New("wechat: secret is required in ws mode")
	}
	if cfg.Path == "" {
		cfg.Path = "/wechat/webhook"
	}
	if cfg.Endpoint == "" {
		cfg.Endpoint = defaultWSEndpoint
	}
	if cfg.ReconnectDelay <= 0 {
		cfg.ReconnectDelay = 3 * time.Second
	}
	if cfg.DialTimeout <= 0 {
		cfg.DialTimeout = defaultDial
	}
	if cfg.RequestTimeout <= 0 {
		cfg.RequestTimeout = defaultRequest
	}
	if cfg.PingInterval <= 0 {
		cfg.PingInterval = pingInterval
	}
	if cfg.EventBufferSize <= 0 {
		cfg.EventBufferSize = 128
	}
	if cfg.ReplayWindow < 0 {
		return nil, errors.New("wechat: replay_window must be >= 0")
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
		return nil, fmt.Errorf("wechat: %w", err)
	}
	cfg.ReadHeaderTimeout = timeouts.ReadHeaderTimeout
	cfg.ReadTimeout = timeouts.ReadTimeout
	cfg.IdleTimeout = timeouts.IdleTimeout
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	return &Adapter{
		cfg: cfg, crypt: crypt, client: client, mode: cfg.Mode,
		events:  make(chan transport.Delivery, cfg.EventBufferSize),
		kickCh:  make(chan struct{}),
		tickets: make(map[string]*replyTicket),
		done:    make(chan struct{}),
		now:     now,
	}, nil
}

// ErrKicked 表示企业微信通知同一 BotID 在另一进程订阅，当前连接被踢下线（#375）。
var ErrKicked = errors.New("wechat: kicked by another connection (disconnected_event)")

// ErrClosed 表示适配器已关闭（#904）。
var ErrClosed = errors.New("wechat: closed")

// Identity 实现 transport.Source。
func (a *Adapter) Identity() identity.AccountRef { return a.cfg.Account }

// Connect 启动长连接或 webhook server。
func (a *Adapter) Connect(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return ErrClosed
	}
	if a.connected || a.connecting {
		a.mu.Unlock()
		return errors.New("wechat: already connected")
	}
	// #375：被踢下线后允许重新连接；为新的连接周期重置健康错误与唤醒通道。
	if a.kicked || a.kickErr != nil || a.kickCh == nil {
		a.kickCh = make(chan struct{})
	}
	a.kicked = false
	a.kickErr = nil
	a.kickErrAt = time.Time{}
	a.connected = true
	a.connecting = true
	mode := a.mode
	a.mu.Unlock()
	fail := func() {
		a.mu.Lock()
		a.connected = false
		a.connecting = false
		a.runCancel = nil
		a.mu.Unlock()
	}

	if mode == ModeWS {
		runCtx, cancel := context.WithCancel(context.Background())
		a.mu.Lock()
		if a.closed {
			a.connected = false
			a.connecting = false
			a.mu.Unlock()
			cancel()
			return ErrClosed
		}
		a.runCancel = cancel
		a.mu.Unlock()
		ready := make(chan error, 1)
		go a.runWS(runCtx, ready)
		select {
		case err := <-ready:
			if err != nil {
				cancel()
				fail()
				return err
			}
			a.mu.Lock()
			if a.closed {
				a.connected = false
				a.connecting = false
				a.runCancel = nil
				a.mu.Unlock()
				cancel()
				return ErrClosed
			}
			a.connecting = false
			a.mu.Unlock()
			return nil
		case <-ctx.Done():
			cancel()
			fail()
			return ctx.Err()
		}
	}

	mux := http.NewServeMux()
	mux.HandleFunc(a.cfg.Path, a.handleWebhook)
	ln, err := net.Listen("tcp", a.cfg.ListenAddr)
	if err != nil {
		fail()
		return fmt.Errorf("wechat: listen: %w", err)
	}
	srv, err := inboundhttp.NewServer(mux, inboundhttp.Timeouts{
		ReadHeaderTimeout: a.cfg.ReadHeaderTimeout,
		ReadTimeout:       a.cfg.ReadTimeout,
		IdleTimeout:       a.cfg.IdleTimeout,
	})
	if err != nil {
		_ = ln.Close()
		fail()
		return fmt.Errorf("wechat: server: %w", err)
	}
	a.mu.Lock()
	if a.closed {
		a.connected = false
		a.connecting = false
		a.mu.Unlock()
		_ = ln.Close()
		_ = srv.Close()
		return ErrClosed
	}
	a.server = srv
	a.ln = ln
	a.connecting = false
	a.mu.Unlock()
	go func() { _ = srv.Serve(ln) }()
	return nil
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
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return nil, ErrClosed
	}
	// #904：踢下线与重连耗尽都通过 kickErr 对外暴露为 source 健康错误；
	// 已记录终态错误时 Recv 必须立即返回错误而不是永久阻塞。
	if a.kickErr != nil {
		err := a.kickErr
		a.mu.Unlock()
		return nil, err
	}
	kickCh := a.kickCh
	a.mu.Unlock()
	select {
	case <-ctx.Done():
		// #375：被踢下线的健康错误优先于 context 超时，runtime 必须能观察到。
		if err := a.kickError(); err != nil {
			return nil, err
		}
		return nil, ctx.Err()
	case <-a.done:
		return nil, ErrClosed
	case <-kickCh:
		if err := a.kickError(); err != nil {
			return nil, err
		}
		return nil, ErrKicked
	case d, ok := <-a.events:
		if !ok {
			return nil, ErrClosed
		}
		return []transport.Delivery{d}, nil
	}
}

// kickError 返回当前连接周期的终态健康错误；未处于不健康状态时返回 nil。
func (a *Adapter) kickError() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.kickErr
}

// LastError 返回最近一次导致连接不健康的错误（#375，与 telegram/qq 同名）。
func (a *Adapter) LastError() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.kickErr
}

// LastErrorAt 返回最近一次健康错误的时间。
func (a *Adapter) LastErrorAt() time.Time {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.kickErrAt
}

// Kicked 报告当前连接是否已被 disconnected_event 踢下线。
func (a *Adapter) Kicked() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.kicked
}

// Ack 是 no-op：webhook 已在入站时完成 spool append 并返回 200（#349）。
func (a *Adapter) Ack(context.Context, transport.Receipt) error { return nil }

// AckInteraction 实现 transport.InteractionAcker（#235）。
//
// 企业微信要求在 5 秒内响应回调；webhook 路径在入站时立即返回 HTTP 200，
// 长连接路径在 receive 阶段已经回帧，因此这里不需要再次 ACK。runtime 调用
// 该方法是幂等的，只用于把“平台 ACK”与异步业务处理分开。
func (a *Adapter) AckInteraction(context.Context, event.Event) error { return nil }

// Nack 是 no-op。
func (a *Adapter) Nack(context.Context, transport.Receipt, error) error { return nil }

// Shard 表示企业微信无分片。
func (a *Adapter) Shard() (int, int, bool) { return 0, 1, false }

// Limits 返回企业微信常见配额提示。
func (a *Adapter) Limits() transport.RateLimits {
	return transport.RateLimits{PerSecond: 20, Burst: 20}
}

// Capabilities 实现 transport.CapabilityReporter。
func (a *Adapter) Capabilities() transport.Capabilities {
	caps := transport.Capabilities{
		Actions:       transport.CapSend,
		MaxTextBytes:  maxTextBytes,
		Buttons:       true,
		MediaDownload: true,
		// #542：一次被动 Send 至多发送一帧 aibot_respond_msg（组合媒体+文本/
		// 按钮在发送前返回 typed ErrNotSupported），与 MaxReplies=1 保持一致。
		Passive: transport.PassiveLimits{MaxAge: passiveTTL, MaxReplies: 1},
		// #235：企业微信回调要求 5 秒内响应；webhook 入站已返回 200，
		// 这里声明截止时间供 runtime/运维诊断。
		AckDeadline: 5 * time.Second,
	}
	if a.mode == ModeWS {
		caps.MaxMediaBytes = 20 << 20
		caps.MediaUpload = true
		// 流式消息只能通过 aibot_respond_msg 主动刷新，webhook 模式没有该通道，
		// 因此只有长连接声明 Stream；webhook 走 Final-only 降级（#184）。
		caps.Stream = true
	}
	return caps
}

// ResolveMode 返回实际接入方式。
func (a *Adapter) ResolveMode() string { return a.mode }

// Close 关闭长连接或 webhook server。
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
	cancel := a.runCancel
	a.runCancel = nil
	ws := a.ws
	a.ws = nil
	a.connected = false
	a.connecting = false
	a.mu.Unlock()
	close(a.done)
	if cancel != nil {
		cancel()
	}
	if ws != nil {
		_ = ws.close()
	}
	if srv == nil {
		return nil
	}
	if err := srv.Shutdown(ctx); err != nil && !errors.Is(err, net.ErrClosed) {
		return err
	}
	return nil
}

type callback struct {
	MsgID      string `json:"msgid"`
	AIBotID    string `json:"aibotid"`
	CreateTime int64  `json:"create_time"`
	ChatID     string `json:"chatid"`
	ChatType   string `json:"chattype"`
	From       struct {
		UserID string `json:"userid"`
		CorpID string `json:"corpid"`
	} `json:"from"`
	ResponseURL string `json:"response_url"`
	MsgType     string `json:"msgtype"`
	Text        *struct {
		Content string `json:"content"`
	} `json:"text"`
	Image *struct {
		URL    string `json:"url"`
		AesKey string `json:"aeskey"`
	} `json:"image"`
	Voice *struct {
		Content string `json:"content"`
		AesKey  string `json:"aeskey"`
	} `json:"voice"`
	Video *struct {
		URL         string `json:"url"`
		AesKey      string `json:"aeskey"`
		Title       string `json:"title"`
		Description string `json:"description"`
		Size        int    `json:"size"`
	} `json:"video"`
	File *struct {
		URL    string `json:"url"`
		AesKey string `json:"aeskey"`
		Name   string `json:"name"`
		Size   int    `json:"size"`
	} `json:"file"`
	Quote *struct {
		MsgType string `json:"msgtype"`
		Text    *struct {
			Content string `json:"content"`
		} `json:"text"`
		Image *struct {
			URL    string `json:"url"`
			AesKey string `json:"aeskey"`
		} `json:"image"`
		File *struct {
			URL  string `json:"url"`
			Name string `json:"name"`
		} `json:"file"`
	} `json:"quote"`
	Mixed *struct {
		Items []struct {
			MsgType string `json:"msgtype"`
			Text    *struct {
				Content string `json:"content"`
			} `json:"text"`
			Image *struct {
				URL    string `json:"url"`
				AesKey string `json:"aeskey"`
			} `json:"image"`
		} `json:"msg_item"`
	} `json:"mixed"`
	Event *struct {
		EventType string `json:"event_type"`
		EventKey  string `json:"event_key"`
	} `json:"event"`
}

func (a *Adapter) handleWebhook(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	msgSig := q.Get("msg_signature")
	ts := q.Get("timestamp")
	nonce := q.Get("nonce")
	if r.Method == http.MethodGet {
		// GET 仅做幂等的 URL 校验并返回 echostr，不 append/入队，因此保留签名校验
		// 但不强制时间戳新鲜度；POST 回调必须同时校验新鲜度（#682）。
		plain, err := a.crypt.VerifyURL(msgSig, ts, nonce, q.Get("echostr"))
		if err != nil {
			http.Error(w, "invalid signature", http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = io.WriteString(w, plain)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	// #682：在读取/解析 body、解密、spool append 与入队前拒绝缺失、畸形或
	// 超出重放窗口的 query timestamp。
	if err := webhooktime.Check(ts, a.timeNow(), a.cfg.ReplayWindow); err != nil {
		http.Error(w, "invalid signature timestamp", http.StatusForbidden)
		return
	}
	// 缺少签名/nonce 不可能通过后续 DecryptMessage，先于 body 读取拒绝。
	if strings.TrimSpace(msgSig) == "" || strings.TrimSpace(nonce) == "" {
		http.Error(w, "invalid signature", http.StatusForbidden)
		return
	}
	body, err := inboundhttp.ReadBody(w, r, 4<<20, a.cfg.ReadTimeout)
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
	var env struct {
		Encrypt string `json:"encrypt"`
	}
	if err := jsonx.Unmarshal(body, &env); err != nil || env.Encrypt == "" {
		http.Error(w, "bad body", http.StatusBadRequest)
		return
	}
	plain, err := a.crypt.DecryptMessage(msgSig, ts, nonce, env.Encrypt)
	if err != nil {
		http.Error(w, "invalid signature", http.StatusForbidden)
		return
	}
	var cb callback
	if err := jsonx.Unmarshal([]byte(plain), &cb); err != nil {
		http.Error(w, "bad payload", http.StatusBadRequest)
		return
	}
	if cb.MsgID != "" {
		chat := cb.ChatID
		if chat == "" {
			chat = cb.From.UserID
		}
		receipt := event.MakeDedupKey(a.cfg.Account.Tenant, "wechat", a.cfg.Account.Account, chat, cb.MsgID)
		d := transport.Delivery{Receipt: transport.Receipt(receipt), Raw: transport.RawEvent{Payload: []byte(plain)}}
		// #349：先持久化再回 200，失败返回 503 让企业微信重投。
		if a.cfg.Spool != nil {
			if _, err := a.cfg.Spool.Append(r.Context(), d); err != nil {
				http.Error(w, "spool unavailable", http.StatusServiceUnavailable)
				return
			}
		}
		if cb.ResponseURL != "" {
			a.putTicket(receipt, cb.ResponseURL)
		}
		select {
		case a.events <- d:
		default:
			http.Error(w, "busy", http.StatusServiceUnavailable)
			return
		}
	}
	w.WriteHeader(http.StatusOK)
}

func (a *Adapter) putTicket(key, url string) {
	a.putReplyTicket(key, &replyTicket{url: url})
}

func (a *Adapter) putWSTicket(key, reqID string) {
	a.putReplyTicket(key, &replyTicket{reqID: reqID})
}

func (a *Adapter) timeNow() time.Time {
	if a.now != nil {
		return a.now()
	}
	return time.Now()
}

func (a *Adapter) putReplyTicket(key string, t *replyTicket) {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.timeNow()
	for k, cur := range a.tickets {
		if now.After(cur.expires) {
			delete(a.tickets, k)
		}
	}
	t.expires = now.Add(passiveTTL)
	a.tickets[key] = t
}

func (a *Adapter) getTicket(key string) (url, reqID string, ok bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	t, ok := a.tickets[key]
	if !ok {
		return "", "", false
	}
	if a.timeNow().After(t.expires) {
		delete(a.tickets, key)
		return "", "", false
	}
	return t.url, t.reqID, true
}

// Decode 实现 transport.Codec。
func (a *Adapter) Decode(d transport.Delivery) (event.Event, error) {
	var cb callback
	if err := jsonx.Unmarshal(d.Raw.Payload, &cb); err != nil {
		return event.Event{}, err
	}
	now := time.Now()
	ev := event.Event{
		Schema:     event.SchemaVersion,
		ID:         "wechat:" + cb.MsgID,
		DedupKey:   string(d.Receipt),
		NativeID:   cb.MsgID,
		Tenant:     a.cfg.Account.Tenant,
		Platform:   "wechat",
		Account:    a.cfg.Account.Account,
		ReceivedAt: now,
		OccurredAt: now,
		Seq:        d.Seq,
	}
	if cb.CreateTime > 0 {
		ev.OccurredAt = time.Unix(cb.CreateTime, 0)
	}
	chat := cb.ChatID
	if chat == "" {
		chat = cb.From.UserID
	}
	ev.Chat.ID = chat
	ev.Chat.IsGroup = cb.ChatType == "group"
	ev.Chat.IsDM = !ev.Chat.IsGroup
	ev.Sender.ID = cb.From.UserID
	if ev.Chat.IsGroup {
		ev.Kind = event.KindGroupMessage
	} else {
		ev.Kind = event.KindPrivateMessage
	}
	addText := func(text string) {
		if text != "" {
			ev.Segments = append(ev.Segments, event.Segment{Type: event.SegmentText, Text: text})
		}
	}
	if cb.Quote != nil {
		q := event.Segment{Type: event.SegmentReply}
		if cb.Quote.Text != nil {
			q.Text = cb.Quote.Text.Content
		}
		if cb.Quote.Image != nil && cb.Quote.Image.URL != "" {
			q.Extra = map[string]jsonx.RawMessage{
				"quote_image_url":    jsonx.RawMessage(strconv.Quote(cb.Quote.Image.URL)),
				"quote_image_aeskey": jsonx.RawMessage(strconv.Quote(cb.Quote.Image.AesKey)),
			}
		}
		ev.Segments = append(ev.Segments, q)
	}
	switch cb.MsgType {
	case "text":
		if cb.Text != nil {
			addText(cb.Text.Content)
		}
	case "voice":
		if cb.Voice != nil {
			addText(cb.Voice.Content)
		}
	case "image":
		if cb.Image != nil && cb.Image.URL != "" {
			ev.Segments = append(ev.Segments, mediaSegment(event.SegmentImage, cb.Image.URL, cb.Image.AesKey, "", 0))
		}
	case "video":
		if cb.Video != nil && cb.Video.URL != "" {
			ev.Segments = append(ev.Segments, mediaSegment(event.SegmentVideo, cb.Video.URL, cb.Video.AesKey, cb.Video.Title, int64(cb.Video.Size)))
		}
	case "file":
		if cb.File != nil {
			ev.Segments = append(ev.Segments, mediaSegment(event.SegmentFile, cb.File.URL, cb.File.AesKey, cb.File.Name, int64(cb.File.Size)))
		}
	case "mixed":
		if cb.Mixed != nil {
			for _, item := range cb.Mixed.Items {
				if item.Text != nil {
					addText(item.Text.Content)
				}
				if item.Image != nil && item.Image.URL != "" {
					ev.Segments = append(ev.Segments, mediaSegment(event.SegmentImage, item.Image.URL, item.Image.AesKey, "", 0))
				}
			}
		}
	case "event":
		ev.Kind = event.KindNotice
		if cb.Event != nil && cb.Event.EventType == "template_card_event" {
			ev.Kind = event.KindInteraction
			if cb.Event.EventKey != "" {
				addText(cb.Event.EventKey)
			}
		}
	}
	return ev, nil
}

func mediaSegment(kind event.SegmentType, url, aesKey, name string, size int64) event.Segment {
	seg := event.Segment{Type: kind, URL: url, Name: name, Size: size}
	if aesKey != "" {
		seg.Extra = map[string]jsonx.RawMessage{"aeskey": jsonx.RawMessage(strconv.Quote(aesKey))}
	}
	return seg
}

// Encode 实现 transport.Codec。
func (a *Adapter) Encode(e effect.Effect) (transport.RawCommand, error) {
	if e.Action != effect.ActionSend {
		return transport.RawCommand{}, fmt.Errorf("%w: wechat: unsupported action %s", transport.ErrNotSupported, e.Action)
	}
	url, reqID, ok := a.getTicket(e.ReplyTo)
	active := false
	if !ok {
		if e.ReplyTo != "" || a.mode != ModeWS {
			return transport.RawCommand{}, effect.ErrReplyWindowExpired
		}
		active = true
	}
	if e.Message.Stream != nil {
		return a.encodeStream(e, url, reqID, active)
	}
	return a.encodeMessage(e, url, reqID, active)
}

// encodeMessage 编码普通（非流式）发送。
//
// #542：单条成功编码最多对应一帧被动回复；媒体与文本/按钮无法在同一帧
// 内表达，必须在编码阶段拒绝（typed ErrNotSupported），避免先发一帧再发
// 第二帧导致平台丢弃、部分投递和重试重复。
func (a *Adapter) encodeMessage(e effect.Effect, url, reqID string, active bool) (transport.RawCommand, error) {
	text := textOf(e.Message.Segments)
	media, hasMedia := mediaOf(e.Message.Segments)
	hasButtons := len(e.Message.Buttons) > 0
	if text == "" && !hasMedia && !hasButtons {
		return transport.RawCommand{}, errors.New("wechat: empty content")
	}
	if a.mode != ModeWS && hasMedia {
		return transport.RawCommand{}, fmt.Errorf("%w: wechat: media requires ws mode", transport.ErrNotSupported)
	}
	headers := map[string]string{}
	if url != "" {
		headers["response_url"] = url
	}
	if reqID != "" {
		headers["reply_req_id"] = reqID
	}
	if active {
		if hasMedia {
			return transport.RawCommand{}, fmt.Errorf("%w: wechat: active push does not support media", transport.ErrNotSupported)
		}
		headers["active"] = "1"
		if e.Chat.IsGroup {
			headers["chat_type"] = "group"
		} else {
			headers["chat_type"] = "user"
		}
	}
	if hasMedia && (text != "" || hasButtons) {
		return transport.RawCommand{}, fmt.Errorf("%w: wechat: passive reply cannot combine media with text or buttons in one message", transport.ErrNotSupported)
	}
	if hasMedia {
		headers["media_type"] = media.kind
		headers["media_name"] = media.name
		if media.url != "" {
			headers["media_url"] = media.url
		}
		if media.path != "" {
			headers["media_path"] = media.path
		}
		// #224: 入站媒体把 per-message aeskey 存在 Segment.Extra，出站必须一并携带，
		// 否则 Send 会把企业微信返回的加密字节原样上传，收件人看到损坏文件。
		if media.aesKey != "" {
			headers["media_aeskey"] = media.aesKey
		}
	}
	var payload []byte
	if text != "" || len(e.Message.Buttons) > 0 {
		var body any
		if len(e.Message.Buttons) > 0 {
			body = templateCardBody(text, e.Message.Buttons, e.ID)
		} else {
			body = map[string]any{
				"msgtype":  "markdown",
				"markdown": map[string]string{"content": withEmbeds(text, e.Message.Embeds)},
			}
		}
		var err error
		payload, err = jsonx.Marshal(body)
		if err != nil {
			return transport.RawCommand{}, err
		}
	}
	return transport.RawCommand{Account: a.cfg.Account, ChatID: e.Chat.ID, Payload: payload, Headers: headers}, nil
}

type mediaRef struct {
	kind   string
	url    string
	path   string
	name   string
	aesKey string
}

// mediaOf 提取首个媒体段，并携带入站消息的 aeskey（#224）。
// aeskey 来自 mediaSegment 写入的 Segment.Extra["aeskey"]，用于出站前解密。
func mediaOf(segs []event.Segment) (mediaRef, bool) {
	for _, s := range segs {
		var kind string
		switch s.Type {
		case event.SegmentImage:
			kind = "image"
		case event.SegmentAudio:
			kind = "voice"
		case event.SegmentVideo:
			kind = "video"
		case event.SegmentFile:
			kind = "file"
		default:
			continue
		}
		ref := mediaRef{kind: kind, url: s.URL, path: event.SegmentFilePath(s), name: s.Name}
		if raw, ok := s.Extra["aeskey"]; ok {
			var key string
			if jsonx.Unmarshal(raw, &key) == nil {
				ref.aesKey = key
			}
		}
		return ref, true
	}
	return mediaRef{}, false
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

func templateCardBody(text string, buttons []effect.Button, taskID string) map[string]any {
	const maxButtons = 6
	if len(buttons) > maxButtons {
		buttons = buttons[:maxButtons]
	}
	list := make([]map[string]any, 0, len(buttons))
	for _, b := range buttons {
		label := b.Label
		if label == "" {
			label = b.ID
		}
		item := map[string]any{"text": label, "type": 0, "key": b.ID}
		if b.URL != "" || b.Style == effect.ButtonLink {
			item["type"] = 1
			item["url"] = b.URL
			item["key"] = ""
		}
		list = append(list, item)
	}
	title := firstLine(text)
	if title == "" {
		title = "消息"
	}
	return map[string]any{
		"msgtype": "template_card",
		"template_card": map[string]any{
			"card_type":      "button_interaction",
			"main_title":     map[string]string{"title": title},
			"sub_title_text": bodyAfterFirstLine(text),
			"button_list":    list,
			"task_id":        taskID,
		},
	}
}

func firstLine(text string) string {
	if before, _, ok := strings.Cut(text, "\n"); ok {
		return strings.TrimSpace(before)
	}
	return strings.TrimSpace(text)
}

func bodyAfterFirstLine(text string) string {
	if _, after, ok := strings.Cut(text, "\n"); ok {
		return strings.TrimSpace(after)
	}
	return ""
}

func textOf(segs []event.Segment) string {
	var b strings.Builder
	for _, s := range segs {
		switch s.Type {
		case event.SegmentText:
			b.WriteString(s.Text)
		case event.SegmentMention:
			b.WriteString("<@" + s.UserID + ">")
		}
	}
	return strings.TrimSpace(b.String())
}

// Send 实现 transport.Sink。
func (a *Adapter) Send(ctx context.Context, cmd transport.RawCommand) (transport.Receipt, error) {
	if cmd.Headers[headerStreamDrop] == "1" {
		// 非流式模式下的非 Final 分片：按成功丢弃，不重试、不进 DLQ。
		return transport.Receipt("wechat:ok"), nil
	}
	if cmd.Headers[headerStreamID] != "" {
		return a.sendStream(ctx, cmd)
	}
	if url := cmd.Headers["response_url"]; url != "" {
		if len(cmd.Payload) == 0 {
			return "", errors.New("wechat: empty payload")
		}
		return a.sendWebhook(ctx, url, cmd.Payload)
	}
	if cmd.Headers["active"] == "1" {
		return a.sendActive(ctx, cmd)
	}
	// 只有被动回复 tickets 会产生 aibot_respond_msg；组合媒体+文本/按钮若
	// 绕过 Encode 直接送入 Send，也必须在上传/发送前拒绝，保证单 ticket 单帧
	// 且失败重试不产生部分投递（#542）。
	reqID := cmd.Headers["reply_req_id"]
	if reqID == "" {
		return "", errors.New("wechat: missing reply ticket")
	}
	mediaType := cmd.Headers["media_type"]
	if mediaType != "" && len(cmd.Payload) > 0 {
		return "", fmt.Errorf("%w: wechat: passive reply cannot combine media with text or buttons in one message", transport.ErrNotSupported)
	}
	client := a.currentWS()
	if client == nil {
		return "", errors.New("wechat: long connection is not ready")
	}
	if mediaType != "" {
		data, err := a.loadMedia(ctx, cmd.Headers)
		if err != nil {
			return "", err
		}
		name := cmd.Headers["media_name"]
		mediaID, err := a.uploadMediaCached(ctx, mediaType, name, data)
		if err != nil {
			return "", err
		}
		if err := a.replyWS(ctx, client, reqID, mediaMessage(mediaType, mediaID)); err != nil {
			return "", err
		}
		return transport.Receipt("wechat:ok"), nil
	}
	if len(cmd.Payload) > 0 {
		var body any
		if err := jsonx.Unmarshal(cmd.Payload, &body); err != nil {
			return "", err
		}
		if err := a.replyWS(ctx, client, reqID, body); err != nil {
			return "", err
		}
	}
	return transport.Receipt("wechat:ok"), nil
}

func (a *Adapter) loadMedia(ctx context.Context, headers map[string]string) ([]byte, error) {
	aesKey := headers["media_aeskey"]
	if path := headers["media_path"]; path != "" {
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("wechat: read media: %w", err)
		}
		// 本地文件通常是插件生成的明文；只有显式携带 aeskey 时按入站加密媒体解密（#224）。
		return DecryptMedia(data, aesKey)
	}
	if url := headers["media_url"]; url != "" {
		// #224/#433: 企业微信媒体 URL 返回 AES 加密字节，必须用消息自带 aeskey 解密后再上传。
		res, err := a.DownloadInboundMedia(ctx, transport.MediaDownloadRequest{URL: url, AESKey: aesKey})
		if err != nil {
			return nil, err
		}
		return res.Data, nil
	}
	return nil, errors.New("wechat: media requires url or file_path")
}

func (a *Adapter) replyWS(ctx context.Context, client *wsClient, reqID string, body any) error {
	replyCtx, cancel := context.WithTimeout(ctx, a.cfg.RequestTimeout)
	defer cancel()
	return client.reply(replyCtx, reqID, cmdRespondMsg, body)
}

func mediaMessage(kind, mediaID string) map[string]any {
	switch kind {
	case "image":
		return map[string]any{"msgtype": "image", "image": map[string]string{"media_id": mediaID}}
	case "voice":
		return map[string]any{"msgtype": "voice", "voice": map[string]string{"media_id": mediaID}}
	case "video":
		return map[string]any{"msgtype": "video", "video": map[string]string{"media_id": mediaID}}
	default:
		return map[string]any{"msgtype": "file", "file": map[string]string{"media_id": mediaID}}
	}
}

func (a *Adapter) sendActive(ctx context.Context, cmd transport.RawCommand) (transport.Receipt, error) {
	if a.mode != ModeWS {
		return "", errors.New("wechat: active push requires ws mode")
	}
	client := a.currentWS()
	if client == nil {
		return "", errors.New("wechat: long connection is not ready")
	}
	var body map[string]any
	if err := jsonx.Unmarshal(cmd.Payload, &body); err != nil {
		return "", err
	}
	body["chatid"] = cmd.ChatID
	if cmd.Headers["chat_type"] == "group" {
		body["chat_type"] = 2
	} else {
		body["chat_type"] = 1
	}
	sendCtx, cancel := context.WithTimeout(ctx, a.cfg.RequestTimeout)
	defer cancel()
	frame, err := client.request(sendCtx, cmdSendMsg, body)
	if err != nil {
		return "", err
	}
	if !frame.ok() {
		return "", &frameError{cmd: cmdSendMsg, code: frame.errorCode(), msg: frame.ErrMsg}
	}
	return transport.Receipt("wechat:ok"), nil
}

func (a *Adapter) sendWebhook(ctx context.Context, url string, payload []byte) (transport.Receipt, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := a.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("wechat: response_url status %d", resp.StatusCode)
	}
	return transport.Receipt("wechat:ok"), nil
}

// wxCrypt 实现企业微信回调签名与 AES 解密。
type wxCrypt struct {
	token string
	key   []byte
}

func newWXCrypt(token, encodingAESKey string) (*wxCrypt, error) {
	s := strings.TrimSpace(encodingAESKey)
	if s == "" {
		return nil, errors.New("wechat: encoding_aes_key is empty")
	}
	if pad := len(s) % 4; pad != 0 {
		s += strings.Repeat("=", 4-pad)
	}
	key, err := base64.StdEncoding.DecodeString(s)
	if err != nil || len(key) != 32 {
		return nil, errors.New("wechat: encoding_aes_key must decode to 32 bytes")
	}
	return &wxCrypt{token: token, key: key}, nil
}

func (c *wxCrypt) signature(ts, nonce, encrypt string) string {
	parts := []string{c.token, ts, nonce, encrypt}
	sort.Strings(parts)
	sum := sha1.Sum([]byte(strings.Join(parts, "")))
	return hex.EncodeToString(sum[:])
}

func (c *wxCrypt) verify(sig, ts, nonce, encrypt string) error {
	want := c.signature(ts, nonce, encrypt)
	if subtle.ConstantTimeCompare([]byte(strings.ToLower(sig)), []byte(want)) != 1 {
		return errors.New("wechat: signature mismatch")
	}
	return nil
}

// VerifyURL 校验 GET echostr 并返回明文。
func (c *wxCrypt) VerifyURL(sig, ts, nonce, echo string) (string, error) {
	if err := c.verify(sig, ts, nonce, echo); err != nil {
		return "", err
	}
	return c.decrypt(echo)
}

// DecryptMessage 校验并解密 POST 报文。
func (c *wxCrypt) DecryptMessage(sig, ts, nonce, encrypt string) (string, error) {
	if err := c.verify(sig, ts, nonce, encrypt); err != nil {
		return "", err
	}
	return c.decrypt(encrypt)
}

func (c *wxCrypt) decrypt(encrypt string) (string, error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(encrypt))
	if err != nil || len(raw) == 0 || len(raw)%aes.BlockSize != 0 {
		return "", errors.New("wechat: invalid ciphertext")
	}
	block, err := aes.NewCipher(c.key)
	if err != nil {
		return "", err
	}
	plain := make([]byte, len(raw))
	cipher.NewCBCDecrypter(block, c.key[:aes.BlockSize]).CryptBlocks(plain, raw)
	plain, err = unpad(plain, wecomPadBlockSize)
	if err != nil {
		return "", err
	}
	if len(plain) < randomPrefixLen+msgLenFieldLen {
		return "", errors.New("wechat: plaintext too short")
	}
	body := plain[randomPrefixLen:]
	n := int(binary.BigEndian.Uint32(body[:msgLenFieldLen]))
	body = body[msgLenFieldLen:]
	if n < 0 || n > len(body) {
		return "", errors.New("wechat: invalid msg length")
	}
	return string(body[:n]), nil
}

// Encrypt 供测试/自建应用使用：按企业微信结构加密。
func (c *wxCrypt) Encrypt(msg string) (string, error) {
	plain := make([]byte, 0, randomPrefixLen+msgLenFieldLen+len(msg)+wecomPadBlockSize)
	prefix := make([]byte, randomPrefixLen)
	if _, err := rand.Read(prefix); err != nil {
		return "", err
	}
	plain = append(plain, prefix...)
	var n [msgLenFieldLen]byte
	binary.BigEndian.PutUint32(n[:], uint32(len(msg)))
	plain = append(plain, n[:]...)
	plain = append(plain, msg...)
	plain = pad(plain, wecomPadBlockSize)
	block, err := aes.NewCipher(c.key)
	if err != nil {
		return "", err
	}
	out := make([]byte, len(plain))
	cipher.NewCBCEncrypter(block, c.key[:aes.BlockSize]).CryptBlocks(out, plain)
	return base64.StdEncoding.EncodeToString(out), nil
}

// Signature 返回回调签名，供测试/自建应用使用。
func (c *wxCrypt) Signature(ts, nonce, encrypt string) string { return c.signature(ts, nonce, encrypt) }

func pad(data []byte, blockSize int) []byte {
	n := blockSize - len(data)%blockSize
	return append(data, bytes.Repeat([]byte{byte(n)}, n)...)
}

func unpad(data []byte, blockSize int) ([]byte, error) {
	if len(data) == 0 {
		return nil, errors.New("wechat: empty plaintext")
	}
	n := int(data[len(data)-1])
	if n <= 0 || n > blockSize || n > len(data) {
		return nil, errors.New("wechat: invalid padding")
	}
	for _, b := range data[len(data)-n:] {
		if int(b) != n {
			return nil, errors.New("wechat: invalid padding")
		}
	}
	return data[:len(data)-n], nil
}
