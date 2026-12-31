// Package discord 是 v2 的 Discord gateway 适配器。
package discord

import (
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bwmarrin/discordgo"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/inboundhttp"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/internal/ttlmap"
	"github.com/KomeiDiSanXian/remilia/v2/internal/webhooktime"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

// Config 是 Discord 适配器配置。
type Config struct {
	Account identity.AccountRef
	Token   string
	// Mode 为 gateway（默认）或 interactions。
	Mode string
	// ListenAddr / Path / PublicKey 只在 interactions 模式使用。
	ListenAddr string
	Path       string
	// PublicKey 是 Discord 应用公钥（32 字节 hex）。
	PublicKey string
	// Intents 覆盖默认 intents（默认 guilds/messages/dm/members/reactions + message content）。
	Intents discordgo.Intent
	// EventBufferSize 默认 128。gateway 模式队列满时阻塞背压而不是丢弃（#905）；
	// interactions 模式队列满时保持立即返回可重试的 503（#376）。
	EventBufferSize int
	// HTTPClient 可选；非 nil 时替代 discordgo 默认 HTTP 客户端（测试可注入本地 mock）。
	HTTPClient *http.Client
	// ReplayWindow 是 interactions 模式 X-Signature-Timestamp 允许的前后偏差；
	// <=0 时使用默认 5 分钟。关闭时间戳新鲜度校验会导致捕获请求可无限重放。
	ReplayWindow time.Duration
	// Now 是时间戳新鲜度校验使用的时钟（测试可注入）；nil 时使用 time.Now。
	Now func() time.Time
	// Spool 是入站持久化队列；interactions 模式非 nil 时必须在回 type=5 前 Append（#349）；
	// gateway 模式非 nil 时交互事件在 ACK 前 Append（#905），与 runtime 的去重 receipt 一致。
	Spool spool.Spool
	// BotUserID 是可选已知机器人用户 ID（#596），用于 @ 提及 IsSelf/DirectedAtBot
	// 判定。gateway 模式会从 READY/会话状态学习并刷新；interactions 模式可在
	// 未连接 gateway 时通过该字段提供，缺失时保持 mention-aware 但不标 IsSelf。
	BotUserID string
	// ReadHeaderTimeout/ReadTimeout/IdleTimeout 控制 interactions HTTP 服务器超时；
	// 零值使用 10s/30s/120s。
	ReadHeaderTimeout time.Duration
	ReadTimeout       time.Duration
	IdleTimeout       time.Duration
}

// Adapter 同时实现 transport.Source、Codec、Sink。
type Adapter struct {
	cfg    Config
	pubKey ed25519.PublicKey

	mu      sync.Mutex
	session *discordgo.Session
	server  *http.Server
	ln      net.Listener
	events  chan transport.Delivery
	closed  bool
	// connecting 串行化 Connect，防止并发 Connect 创建多个 session/listener（#904）。
	connecting bool
	// beforeSessionInit 仅包内测试用于确定性停在 Connect 的会话创建之前；
	// 生产为 nil，不改变生命周期语义（#904）。
	beforeSessionInit func()
	// ctx 在 Close 时取消，用于解除 gateway 背压阻塞（#905）。
	ctx    context.Context
	cancel context.CancelFunc
	// done 在 Close 时关闭，通知阻塞在 gateway enqueue 的处理器退出（#905）。
	done  chan struct{}
	appID string
	// selfID 是机器人用户 ID（#596），用于把 Mentions 中指向机器人的项标记
	// IsSelf 并设置 DirectedAtBot；来自配置、gateway READY/State 或 /users/@me。
	selfID string
	// tickets 保存 interaction token，带 TTL 与容量上限（#275）。
	tickets *ttlmap.Cache
	// lastErr/lastErrAt 保存最近一次 gateway 入站错误，供 runtime health 观测（#905）。
	lastErr   error
	lastErrAt time.Time
}

var (
	errDiscordClosed    = errors.New("discord: closed")
	errDiscordQueueFull = errors.New("discord: event queue full")
)

// New 校验配置并创建适配器。
func New(cfg Config) (*Adapter, error) {
	if err := cfg.Account.Validate(); err != nil {
		return nil, err
	}
	if cfg.Token == "" {
		return nil, errors.New("discord: token is required")
	}
	if cfg.EventBufferSize <= 0 {
		cfg.EventBufferSize = 128
	}
	if cfg.Mode == "" {
		cfg.Mode = "gateway"
	}
	if cfg.Mode != "gateway" && cfg.Mode != "interactions" {
		return nil, fmt.Errorf("discord: unsupported mode %q", cfg.Mode)
	}
	if cfg.Intents == 0 {
		cfg.Intents = discordgo.IntentsGuilds |
			discordgo.IntentsGuildMessages |
			discordgo.IntentsDirectMessages |
			discordgo.IntentsMessageContent |
			discordgo.IntentsGuildMembers |
			discordgo.IntentsGuildMessageReactions
	}
	if cfg.ReplayWindow < 0 {
		return nil, errors.New("discord: replay_window must be >= 0")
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
		return nil, fmt.Errorf("discord: %w", err)
	}
	cfg.ReadHeaderTimeout = timeouts.ReadHeaderTimeout
	cfg.ReadTimeout = timeouts.ReadTimeout
	cfg.IdleTimeout = timeouts.IdleTimeout
	ctx, cancel := context.WithCancel(context.Background())
	a := &Adapter{
		cfg:     cfg,
		events:  make(chan transport.Delivery, cfg.EventBufferSize),
		ctx:     ctx,
		cancel:  cancel,
		done:    make(chan struct{}),
		tickets: ttlmap.New(callbackTicketTTL, maxCallbackTickets, nil),
		selfID:  strings.TrimSpace(cfg.BotUserID),
	}
	if cfg.Mode == "interactions" {
		if cfg.ListenAddr == "" {
			cancel()
			return nil, errors.New("discord: listen is required in interactions mode")
		}
		if cfg.Path == "" {
			cfg.Path = "/discord/interactions"
			a.cfg.Path = cfg.Path
		}
		key, err := hex.DecodeString(cfg.PublicKey)
		if err != nil || len(key) != ed25519.PublicKeySize {
			cancel()
			return nil, errors.New("discord: public_key must be a 32-byte hex Ed25519 key")
		}
		a.pubKey = ed25519.PublicKey(key)
	}
	return a, nil
}

// Identity 实现 transport.Source。
func (a *Adapter) Identity() identity.AccountRef { return a.cfg.Account }

func (a *Adapter) timeNow() time.Time {
	if a.cfg.Now != nil {
		return a.cfg.Now()
	}
	return time.Now()
}

// Connect 打开 gateway。
func (a *Adapter) Connect(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	// #904：Connect 必须拒绝已关闭适配器；connecting 标记把并发 Connect
	// 串行化，保证只有一个 session/listener 被创建并被 Close 追踪。
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return errDiscordClosed
	}
	if a.session != nil || a.connecting {
		a.mu.Unlock()
		return errors.New("discord: already connected")
	}
	a.connecting = true
	hook := a.beforeSessionInit
	a.mu.Unlock()
	failConnect := func() {
		a.mu.Lock()
		a.connecting = false
		a.mu.Unlock()
	}
	if hook != nil {
		hook()
	}
	s, err := discordgo.New("Bot " + a.cfg.Token)
	if err != nil {
		failConnect()
		return fmt.Errorf("discord: new session: %w", err)
	}
	if a.cfg.HTTPClient != nil {
		s.Client = a.cfg.HTTPClient
	}
	// #905：同步分发 gateway 事件，让事件处理器的背压直接作用到 websocket 读取，
	// 避免队列满时无界堆积等价的异步 handler goroutine。
	s.SyncEvents = true
	s.Identify.Intents = a.cfg.Intents
	a.registerHandlers(s)
	a.mu.Lock()
	if a.closed {
		a.connecting = false
		a.mu.Unlock()
		_ = s.Close()
		return errDiscordClosed
	}
	a.session = s
	a.mu.Unlock()
	failSession := func(err error) error {
		a.mu.Lock()
		if a.session == s {
			a.session = nil
		}
		a.connecting = false
		a.mu.Unlock()
		return err
	}
	if a.cfg.Mode == "interactions" {
		if err := a.startInteractions(); err != nil {
			return failSession(err)
		}
		a.mu.Lock()
		if a.closed {
			if a.session == s {
				a.session = nil
			}
			a.connecting = false
			a.mu.Unlock()
			_ = s.Close()
			return errDiscordClosed
		}
		a.connecting = false
		a.mu.Unlock()
		return nil
	}
	done := make(chan error, 1)
	go func() { done <- s.Open() }()
	select {
	case err := <-done:
		if err != nil {
			return failSession(fmt.Errorf("discord: open: %w", err))
		}
		a.mu.Lock()
		if a.closed {
			if a.session == s {
				a.session = nil
			}
			a.connecting = false
			a.mu.Unlock()
			_ = s.Close()
			return errDiscordClosed
		}
		a.connecting = false
		a.mu.Unlock()
		// Open 返回前已处理 READY/RESUMED；同步一次会话状态中的机器人 ID，
		// 避免依赖事件 handler 与 Decode 的纯调度顺序（#596）。
		a.setSelfID(sessionSelfID(s))
		return nil
	case <-a.done:
		a.mu.Lock()
		if a.session == s {
			a.session = nil
		}
		a.connecting = false
		a.mu.Unlock()
		go func() {
			if err := <-done; err == nil {
				_ = s.Close()
			}
		}()
		return errDiscordClosed
	case <-ctx.Done():
		// 取消时立即解除 a.session，避免 Open 仍在后台时后续 Connect 永远报 already connected；
		// 后台 Open 若最终成功则关闭它，防止泄漏连接。
		a.mu.Lock()
		if a.session == s {
			a.session = nil
		}
		if a.cfg.BotUserID == "" {
			a.selfID = ""
		}
		a.connecting = false
		a.mu.Unlock()
		go func() {
			if err := <-done; err == nil {
				_ = s.Close()
			}
		}()
		return ctx.Err()
	}
}

func sessionSelfID(s *discordgo.Session) string {
	if s == nil || s.State == nil {
		return ""
	}
	s.State.RLock()
	defer s.State.RUnlock()
	if s.State.User == nil {
		return ""
	}
	return s.State.User.ID
}

func (a *Adapter) setSelfID(id string) {
	id = strings.TrimSpace(id)
	if id == "" {
		return
	}
	a.mu.Lock()
	a.selfID = id
	a.mu.Unlock()
}

func (a *Adapter) currentSelfID() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.selfID
}

// onReady 在 gateway READY 事件到达/重连后刷新机器人用户 ID（#596）。
func (a *Adapter) onReady(_ *discordgo.Session, r *discordgo.Ready) {
	if r != nil && r.User != nil {
		a.setSelfID(r.User.ID)
	}
}

// registerHandlers 注册 gateway 入站处理器（#277）。
//
// gateway 模式必须注册 InteractionCreate，否则默认模式下按钮/Modal/斜杠命令
// 永远到不了 Decode；interactions 模式的交互由 webhook 处理器接收，无需重复注册。
// 取消回应（MessageReactionRemove）在两种模式下都要交付，reaction-role 类插件
// 依赖它撤销角色。
func (a *Adapter) registerHandlers(s *discordgo.Session) {
	s.AddHandler(a.onReady)
	s.AddHandler(a.onMessageCreate)
	s.AddHandler(a.onMessageUpdate)
	s.AddHandler(a.onMessageDelete)
	s.AddHandler(a.onGuildCreate)
	s.AddHandler(a.onGuildDelete)
	s.AddHandler(a.onMemberAdd)
	s.AddHandler(a.onMemberRemove)
	s.AddHandler(a.onReactionAdd)
	s.AddHandler(a.onReactionRemove)
	if a.cfg.Mode == "gateway" {
		s.AddHandler(a.onInteractionCreate)
	}
}

// Addr 返回 interactions webhook 实际监听地址。
func (a *Adapter) Addr() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.ln == nil {
		return ""
	}
	return a.ln.Addr().String()
}

func (a *Adapter) startInteractions() error {
	mux := http.NewServeMux()
	mux.HandleFunc(a.cfg.Path, a.handleInteraction)
	ln, err := net.Listen("tcp", a.cfg.ListenAddr)
	if err != nil {
		return fmt.Errorf("discord: listen: %w", err)
	}
	srv, err := inboundhttp.NewServer(mux, inboundhttp.Timeouts{
		ReadHeaderTimeout: a.cfg.ReadHeaderTimeout,
		ReadTimeout:       a.cfg.ReadTimeout,
		IdleTimeout:       a.cfg.IdleTimeout,
	})
	if err != nil {
		_ = ln.Close()
		return fmt.Errorf("discord: server: %w", err)
	}
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		_ = ln.Close()
		_ = srv.Close()
		return errDiscordClosed
	}
	a.server = srv
	a.ln = ln
	a.mu.Unlock()
	go func() { _ = srv.Serve(ln) }()
	return nil
}

// Recv 实现 transport.Source。
func (a *Adapter) Recv(ctx context.Context) ([]transport.Delivery, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-a.done:
		return nil, errDiscordClosed
	case d, ok := <-a.events:
		if !ok {
			return nil, errDiscordClosed
		}
		return []transport.Delivery{d}, nil
	}
}

// Ack 是 no-op：gateway 在事件交付时已确认，interactions 在入站时完成 append（#349）。
func (a *Adapter) Ack(context.Context, transport.Receipt) error { return nil }

// Nack 是 no-op。
func (a *Adapter) Nack(context.Context, transport.Receipt, error) error { return nil }

// Shard 返回 gateway shard。
func (a *Adapter) Shard() (int, int, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.session == nil || a.session.ShardCount < 1 {
		// #278：未连接或 total 未知时报告 0/1，不能把手里的 total=0 当成合法分片。
		return 0, 1, false
	}
	if a.session.ShardID < 0 || a.session.ShardID >= a.session.ShardCount {
		return 0, 1, false
	}
	return a.session.ShardID, a.session.ShardCount, a.session.ShardCount > 1
}

// Limits 返回默认配额提示。
func (a *Adapter) Limits() transport.RateLimits { return transport.RateLimits{PerSecond: 5, Burst: 5} }

// Close 关闭 gateway 或 interactions server。
func (a *Adapter) Close(ctx context.Context) error {
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return nil
	}
	a.closed = true
	s := a.session
	a.session = nil
	srv := a.server
	a.server = nil
	a.ln = nil
	if a.cancel != nil {
		a.cancel()
	}
	if a.done != nil {
		close(a.done)
	}
	a.mu.Unlock()
	if srv != nil {
		_ = srv.Shutdown(ctx)
	}
	if s != nil {
		return s.Close()
	}
	return nil
}

type wireEvent struct {
	Type        string                 `json:"type"`
	Message     *discordgo.Message     `json:"message,omitempty"`
	Member      *discordgo.Member      `json:"member,omitempty"`
	Guild       *discordgo.Guild       `json:"guild,omitempty"`
	Interaction *discordgo.Interaction `json:"interaction,omitempty"`
	MessageID   string                 `json:"message_id,omitempty"`
	ChannelID   string                 `json:"channel_id,omitempty"`
	GuildID     string                 `json:"guild_id,omitempty"`
	UserID      string                 `json:"user_id,omitempty"`
	Emoji       *discordgo.Emoji       `json:"emoji,omitempty"`
	OccurredAt  time.Time              `json:"occurred_at"`
}

// makeDelivery 把 wireEvent 编码成统一的 Delivery；不触碰事件队列。
//
// webhook 路径需要在写平台 ACK 之前先完成持久化再入队，因此把构造与入队拆开。
func (a *Adapter) makeDelivery(w wireEvent) (transport.Delivery, error) {
	if w.OccurredAt.IsZero() {
		w.OccurredAt = time.Now()
	}
	raw, err := jsonx.Marshal(w)
	if err != nil {
		return transport.Delivery{}, err
	}
	native := nativeKey(w)
	chat := w.ChannelID
	if chat == "" {
		chat = w.GuildID
	}
	receipt := event.MakeDedupKey(a.cfg.Account.Tenant, "discord", a.cfg.Account.Account, chat, native)
	return transport.Delivery{
		Receipt: transport.Receipt(receipt),
		Raw:     transport.RawEvent{Payload: raw},
	}, nil
}

// enqueue 在适配器未关闭时尝试把 Delivery 放进事件通道。
//
// 队列满或已关闭返回错误，由调用方决定平台错误响应；webhook 交互路径绝不能
// ACK 成功后再静默丢弃（#376）。gateway 路径使用 enqueueWait 阻塞背压（#905）。
func (a *Adapter) enqueue(d transport.Delivery) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return errDiscordClosed
	}
	select {
	case a.events <- d:
		return nil
	default:
		return errDiscordQueueFull
	}
}

// enqueueWait 把 gateway Delivery 放进事件通道；队列满时阻塞等待消费，
// 直到入队成功、适配器关闭或 ctx 取消（#905）。它绝不静默丢弃事件。
func (a *Adapter) enqueueWait(ctx context.Context, d transport.Delivery) error {
	if ctx == nil {
		ctx = context.Background()
	}
	for {
		a.mu.Lock()
		if a.closed {
			a.mu.Unlock()
			return errDiscordClosed
		}
		// 优先在锁内尝试非阻塞入队，确保关闭检查与发送之间没有 enqueue-after-close 窗口。
		select {
		case a.events <- d:
			a.mu.Unlock()
			return nil
		default:
		}
		done := a.done
		a.mu.Unlock()

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-done:
			return errDiscordClosed
		case a.events <- d:
			// Close 与消费者释放空间并发时 select 可能同时看到两个就绪分支；
			// 入队后再次检查关闭状态，避免已关闭适配器报告成功或继续发送 ACK。
			if a.isClosed() {
				return errDiscordClosed
			}
			return nil
		}
	}
}

// emit 把 gateway 事件交给事件通道；队列满时按 #905 阻塞背压而不是丢弃。
func (a *Adapter) emit(w wireEvent) error {
	return a.emitContext(a.ctx, w)
}

func (a *Adapter) emitContext(ctx context.Context, w wireEvent) error {
	d, err := a.makeDelivery(w)
	if err != nil {
		return err
	}
	if err := a.enqueueWait(ctx, d); err != nil {
		if a.isClosed() {
			return errDiscordClosed
		}
		return err
	}
	a.clearGatewayError()
	return nil
}

// emitGateway 在 gateway 处理器中交付事件并显式传播入队错误（#905）。
func (a *Adapter) emitGateway(w wireEvent) {
	if err := a.emit(w); err != nil {
		a.recordGatewayError(fmt.Errorf("discord: gateway %s: %w", w.Type, err))
	}
}

func (a *Adapter) isClosed() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.closed
}

// recordGatewayError 记录最近一次 gateway 入站错误（#905），供 runtime health 观测。
func (a *Adapter) recordGatewayError(err error) {
	if err == nil {
		return
	}
	a.mu.Lock()
	a.lastErr = err
	a.lastErrAt = a.timeNow()
	a.mu.Unlock()
}

func (a *Adapter) clearGatewayError() {
	a.mu.Lock()
	a.lastErr = nil
	a.lastErrAt = time.Time{}
	a.mu.Unlock()
}

// LastError 返回最近一次 gateway 入站错误；成功后清零（#905）。
func (a *Adapter) LastError() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.lastErr
}

// LastErrorAt 返回最近一次 gateway 入站错误的时间（#905）。
func (a *Adapter) LastErrorAt() time.Time {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.lastErrAt
}

// nativeKey 构造去重用的原生键（#221）。键必须区分同一对象的不同发生次，
// 同时对 gateway 的重复投递保持稳定：
//   - message_update 带编辑时间，避免同一消息的后续编辑被首个编辑的 receipt 吞掉；
//   - reaction 带 message+user+emoji，避免同一消息上的其他用户/表情被忽略；
//   - member_add/member_remove 带用户 ID，避免用 time.Now 造成重投无法去重。
func nativeKey(w wireEvent) string {
	switch w.Type {
	case "message_update":
		key := w.Type
		if w.Message != nil {
			key += ":" + w.Message.ID
		}
		// 编辑时间是 Discord 提供的发生次标识；缺失时退回发生时间（emit 已补 time.Now）。
		return key + ":" + strconv.FormatInt(w.OccurredAt.UnixNano(), 10)
	case "reaction_add", "reaction_remove":
		key := w.Type + ":" + w.MessageID + ":" + w.UserID
		if w.Emoji != nil {
			if w.Emoji.ID != "" {
				key += ":" + w.Emoji.ID
			} else {
				key += ":" + w.Emoji.Name
			}
		}
		return key
	case "member_add", "member_remove":
		if w.UserID == "" {
			return w.Type + ":" + strconv.FormatInt(w.OccurredAt.UnixNano(), 10)
		}
		key := w.Type
		if w.GuildID != "" {
			key += ":" + w.GuildID
		}
		return key + ":" + w.UserID
	}
	switch {
	case w.Message != nil:
		return w.Type + ":" + w.Message.ID
	case w.Interaction != nil:
		return w.Type + ":" + w.Interaction.ID
	case w.MessageID != "":
		return w.Type + ":" + w.MessageID
	case w.Emoji != nil:
		return w.Type + ":" + w.Emoji.ID
	default:
		return w.Type + ":" + strconv.FormatInt(w.OccurredAt.UnixNano(), 10)
	}
}

func (a *Adapter) onMessageCreate(_ *discordgo.Session, m *discordgo.MessageCreate) {
	if m == nil || m.Message == nil {
		return
	}
	a.emitGateway(wireEvent{Type: "message_create", Message: m.Message, ChannelID: m.ChannelID, GuildID: m.GuildID, OccurredAt: m.Timestamp})
}

func (a *Adapter) onMessageUpdate(_ *discordgo.Session, m *discordgo.MessageUpdate) {
	if m == nil || m.Message == nil {
		return
	}
	var ts time.Time
	if m.EditedTimestamp != nil {
		ts = *m.EditedTimestamp
	}
	a.emitGateway(wireEvent{Type: "message_update", Message: m.Message, ChannelID: m.ChannelID, GuildID: m.GuildID, OccurredAt: ts})
}

func (a *Adapter) onMessageDelete(_ *discordgo.Session, m *discordgo.MessageDelete) {
	if m == nil {
		return
	}
	a.emitGateway(wireEvent{Type: "message_delete", MessageID: m.ID, ChannelID: m.ChannelID, GuildID: m.GuildID})
}

func (a *Adapter) onGuildCreate(_ *discordgo.Session, g *discordgo.GuildCreate) {
	if g == nil || g.Guild == nil {
		return
	}
	a.emitGateway(wireEvent{Type: "guild_create", Guild: g.Guild, GuildID: g.ID})
}

func (a *Adapter) onGuildDelete(_ *discordgo.Session, g *discordgo.GuildDelete) {
	if g == nil {
		return
	}
	a.emitGateway(wireEvent{Type: "guild_delete", GuildID: g.ID})
}

func (a *Adapter) onMemberAdd(_ *discordgo.Session, m *discordgo.GuildMemberAdd) {
	if m == nil {
		return
	}
	a.emitGateway(wireEvent{Type: "member_add", Member: m.Member, GuildID: m.GuildID, UserID: userID(m.Member)})
}

func (a *Adapter) onMemberRemove(_ *discordgo.Session, m *discordgo.GuildMemberRemove) {
	if m == nil {
		return
	}
	a.emitGateway(wireEvent{Type: "member_remove", Member: m.Member, GuildID: m.GuildID, UserID: userID(m.Member)})
}

func (a *Adapter) onReactionAdd(_ *discordgo.Session, m *discordgo.MessageReactionAdd) {
	if m == nil || m.MessageReaction == nil {
		return
	}
	emoji := m.Emoji
	a.emitGateway(wireEvent{Type: "reaction_add", MessageID: m.MessageID, ChannelID: m.ChannelID, GuildID: m.GuildID, UserID: m.UserID, Emoji: &emoji})
}

// onReactionRemove 交付取消回应（#277）。nativeKey/Decode 早已支持 reaction_remove，
// 缺少的只是 gateway 处理器。
func (a *Adapter) onReactionRemove(_ *discordgo.Session, m *discordgo.MessageReactionRemove) {
	if m == nil || m.MessageReaction == nil {
		return
	}
	emoji := m.Emoji
	a.emitGateway(wireEvent{Type: "reaction_remove", MessageID: m.MessageID, ChannelID: m.ChannelID, GuildID: m.GuildID, UserID: m.UserID, Emoji: &emoji})
}

// onInteractionCreate 交付 gateway 模式的交互（按钮/Modal/斜杠命令，#277/#905）。
//
// Discord 要求 3 秒内 ACK，否则客户端显示"交互失败"；但 ACK 必须发生在事件被
// 事件队列接收（配置 Spool 时先 durable Append）之后，队列满时阻塞背压而不是
// ACK 后静默丢弃。入队失败时不发送 deferred ACK 并记录错误；ACK 失败不影响已入队
// 事件交付，插件仍可尝试 followup。
func (a *Adapter) onInteractionCreate(s *discordgo.Session, i *discordgo.InteractionCreate) {
	if i == nil || i.Interaction == nil {
		return
	}
	if err := a.emitInteraction(i.Interaction); err != nil {
		a.recordGatewayError(fmt.Errorf("discord: gateway interaction_create: %w", err))
		return
	}
	if s != nil {
		if err := s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
			Type: deferredInteractionResponse(i.Type),
		}); err != nil {
			a.recordGatewayError(fmt.Errorf("discord: gateway interaction ack: %w", err))
		}
	}
}

func deferredInteractionResponse(t discordgo.InteractionType) discordgo.InteractionResponseType {
	switch t {
	case discordgo.InteractionMessageComponent, discordgo.InteractionModalSubmit:
		return discordgo.InteractionResponseDeferredMessageUpdate
	case discordgo.InteractionApplicationCommandAutocomplete:
		return discordgo.InteractionApplicationCommandAutocompleteResult
	default:
		return discordgo.InteractionResponseDeferredChannelMessageWithSource
	}
}

// interactionDelivery 构造交互事件的 Delivery；webhook 与 gateway 共用（#277）。
func (a *Adapter) interactionDelivery(inter *discordgo.Interaction) (transport.Delivery, error) {
	if inter == nil {
		return transport.Delivery{}, errors.New("discord: nil interaction")
	}
	return a.makeDelivery(wireEvent{Type: "interaction_create", Interaction: inter, ChannelID: inter.ChannelID, GuildID: inter.GuildID})
}

// emitInteraction 把 gateway 交互交给统一的事件通道（#277）；队列满时阻塞背压（#905）。
// webhook 路径仍使用 interactionDelivery + 非阻塞 enqueue，保持队列满立即 503 的语义。
func (a *Adapter) emitInteraction(inter *discordgo.Interaction) error {
	return a.emitInteractionContext(a.ctx, inter)
}

func (a *Adapter) emitInteractionContext(ctx context.Context, inter *discordgo.Interaction) error {
	d, err := a.interactionDelivery(inter)
	if err != nil {
		return err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	// #905：gateway 交互 ACK 前先 durable Append（配置 Spool 时），再阻塞入队；
	// 任一步失败都返回错误，由 onInteractionCreate 放弃 ACK 并记录。
	if a.cfg.Spool != nil {
		if _, err := a.cfg.Spool.Append(ctx, d); err != nil {
			return fmt.Errorf("discord: spool append interaction: %w", err)
		}
	}
	if err := a.enqueueWait(ctx, d); err != nil {
		if a.isClosed() {
			return errDiscordClosed
		}
		return err
	}
	a.clearGatewayError()
	return nil
}

func userID(m *discordgo.Member) string {
	if m == nil || m.User == nil {
		return ""
	}
	return m.User.ID
}

// Decode 实现 transport.Codec。
func (a *Adapter) Decode(d transport.Delivery) (event.Event, error) {
	var w wireEvent
	if err := jsonx.Unmarshal(d.Raw.Payload, &w); err != nil {
		return event.Event{}, err
	}
	now := time.Now()
	ev := event.Event{
		Schema:     event.SchemaVersion,
		ID:         "discord:" + string(d.Receipt),
		DedupKey:   string(d.Receipt),
		Tenant:     a.cfg.Account.Tenant,
		Platform:   "discord",
		Account:    a.cfg.Account.Account,
		ReceivedAt: now,
		OccurredAt: w.OccurredAt,
		Seq:        d.Seq,
	}
	if ev.OccurredAt.IsZero() {
		ev.OccurredAt = now
	}
	ev.Chat.ID = w.ChannelID
	if ev.Chat.ID == "" {
		ev.Chat.ID = w.GuildID
	}
	ev.Chat.ParentID = w.GuildID
	ev.Chat.IsGroup = w.GuildID != ""
	ev.Chat.IsDM = w.GuildID == "" && w.ChannelID != ""

	switch w.Type {
	case "message_create", "message_update":
		m := w.Message
		if m == nil {
			return event.Event{}, errors.New("discord: message missing")
		}
		ev.NativeID = m.ID
		if w.Type == "message_update" {
			ev.Kind = event.KindMessageUpdate
			ev.Caps.Edited = true
		} else if w.GuildID == "" {
			ev.Kind = event.KindPrivateMessage
		} else {
			ev.Kind = event.KindGroupMessage
		}
		if m.Author != nil {
			ev.Sender.ID = m.Author.ID
			ev.Sender.DisplayName = m.Author.Username
			ev.Sender.IsBot = m.Author.Bot
		}
		if m.Content != "" {
			ev.Segments = append(ev.Segments, event.Segment{Type: event.SegmentText, Text: m.Content})
		}
		for _, att := range m.Attachments {
			segType := event.SegmentFile
			switch {
			case strings.HasPrefix(att.ContentType, "image/"):
				segType = event.SegmentImage
			case strings.HasPrefix(att.ContentType, "audio/"):
				segType = event.SegmentAudio
			case strings.HasPrefix(att.ContentType, "video/"):
				segType = event.SegmentVideo
			}
			ev.Segments = append(ev.Segments, event.Segment{Type: segType, URL: att.URL, Name: att.Filename, MIME: att.ContentType, Size: int64(att.Size)})
		}
		if m.MentionEveryone {
			ev.Segments = append(ev.Segments, event.Segment{Type: event.SegmentMentionAll})
		}
		if m.ReferencedMessage != nil {
			ev.Segments = append(ev.Segments, event.Segment{Type: event.SegmentReply, ReplyToID: m.ReferencedMessage.ID})
		}
		// #596：Discord 提供 Mentions 列表；MentionAware 必须置位，并按机器人
		// 用户 ID 标记 IsSelf/DirectedAtBot，moderation 才能跳过 bot mention
		// 选中真正被处罚的目标。self ID 未知时仍保留 Mentions 顺序与内容。
		ev.Caps.MentionAware = true
		selfID := a.currentSelfID()
		for _, u := range m.Mentions {
			if u == nil {
				continue
			}
			mention := event.User{ID: u.ID, DisplayName: u.Username, IsBot: u.Bot}
			if selfID != "" && u.ID == selfID {
				mention.IsSelf = true
				ev.Caps.DirectedAtBot = true
			}
			ev.Caps.Mentions = append(ev.Caps.Mentions, mention)
		}
	case "message_delete":
		ev.Kind = event.KindMessageDelete
		ev.NativeID = w.MessageID
	case "guild_create":
		ev.Kind = event.KindBotAdded
		if w.Guild != nil {
			ev.Chat.Name = w.Guild.Name
		}
	case "guild_delete":
		ev.Kind = event.KindBotRemoved
	case "member_add":
		ev.Kind = event.KindMemberJoin
		ev.Sender.ID = w.UserID
	case "member_remove":
		ev.Kind = event.KindMemberLeave
		ev.Sender.ID = w.UserID
	case "reaction_add", "reaction_remove":
		// #277/#369：取消回应与添加回应共用 KindReaction，用 ReactionRemove
		// 保留 wire 方向，避免调用方无法区分两种语义。
		ev.Kind = event.KindReaction
		ev.ReactionRemove = w.Type == "reaction_remove"
		ev.Sender.ID = w.UserID
		ev.NativeID = w.MessageID
		if w.Emoji != nil {
			ev.Segments = append(ev.Segments, event.Segment{Type: event.SegmentText, Text: w.Emoji.Name})
		}
	case "interaction_create":
		inter := w.Interaction
		if inter == nil {
			return event.Event{}, errors.New("discord: interaction missing")
		}
		ev.Kind = event.KindInteraction
		ev.NativeID = inter.ID
		ev.Chat.ID = inter.ChannelID
		ev.Chat.ParentID = inter.GuildID
		ev.Chat.IsGroup = inter.GuildID != ""
		ev.Chat.IsDM = inter.GuildID == ""
		if inter.Member != nil && inter.Member.User != nil {
			ev.Sender.ID = inter.Member.User.ID
			ev.Sender.DisplayName = inter.Member.User.Username
			ev.Sender.IsBot = inter.Member.User.Bot
		} else if inter.User != nil {
			ev.Sender.ID = inter.User.ID
			ev.Sender.DisplayName = inter.User.Username
			ev.Sender.IsBot = inter.User.Bot
		}
		if text := interactionText(inter.Data); text != "" {
			ev.Segments = append(ev.Segments, event.Segment{Type: event.SegmentText, Text: text})
		}
		if inter.Token != "" {
			a.putTicket(string(d.Receipt), inter.Token)
		}
		if ev.Chat.ID == "" {
			ev.Chat.ID = "discord/interaction"
		}
	default:
		ev.Kind = event.KindNotice
	}
	ev.Caps.CanEdit = true
	ev.Caps.CanDelete = true
	ev.Caps.CanReact = true
	return ev, nil
}

// callbackTicketTTL 与 maxCallbackTickets 限定交互 token 的生命周期与总量（#275）：
// token 只在交互的短回复窗口（Discord 官方 15 分钟）内有效，过期或超限后由缓存
// 淘汰，避免按钮/Modal 长期使用后 tickets map 无界增长。
const (
	callbackTicketTTL  = 15 * time.Minute
	maxCallbackTickets = 1024
)

func (a *Adapter) putTicket(key, token string) {
	a.tickets.Put(key, token)
}

func (a *Adapter) ticket(key string) string {
	return a.tickets.Get(key)
}

func (a *Adapter) applicationID(s *discordgo.Session) (string, error) {
	a.mu.Lock()
	appID := a.appID
	a.mu.Unlock()
	if appID != "" {
		return appID, nil
	}
	u, err := s.User("@me")
	if err != nil {
		return "", fmt.Errorf("discord: get application id: %w", err)
	}
	a.mu.Lock()
	a.appID = u.ID
	// Discord 机器人应用 ID 与机器人用户 ID 相同；顺带学习 self ID（#596）。
	if u.ID != "" {
		a.selfID = u.ID
	}
	a.mu.Unlock()
	return u.ID, nil
}

// Encode 实现 transport.Codec。
func (a *Adapter) Encode(e effect.Effect) (transport.RawCommand, error) {
	params := map[string]any{"channel_id": e.Chat.ID}
	followupToken := ""
	// #277：gateway 模式现在也接收交互，票据不再按模式限制；只有真正存过
	// interaction token 的 ReplyTo 才会走 followup。
	if e.ReplyTo != "" {
		followupToken = a.ticket(e.ReplyTo)
	}
	var method string
	switch e.Action {
	case effect.ActionSend:
		method = "send"
		parts, err := buildSendParts(e.Message)
		if err != nil {
			return transport.RawCommand{}, err
		}
		content := parts.content
		params["content"] = content
		if len(parts.files) > 0 {
			method = "send_file"
			// #543：file_path 保留为首个路径兼容旧命令；file_paths 是完整附件列表，
			// Encode/Send 都必须发送全部本地文件，不能静默丢弃第二个及之后的附件。
			params["file_path"] = parts.files[0]
			params["file_paths"] = parts.files
		}
		if !parts.hasMedia && strings.TrimSpace(content) == "" && len(e.Message.Embeds) == 0 && len(e.Message.Buttons) == 0 {
			return transport.RawCommand{}, errors.New("discord: empty message")
		}
	case effect.ActionEdit:
		if e.Message.MessageID == "" {
			return transport.RawCommand{}, errors.New("discord: edit requires message id")
		}
		method = "edit"
		params["message_id"] = e.Message.MessageID
		params["content"] = textOf(e.Message.Segments)
	case effect.ActionDelete:
		if e.Message.MessageID == "" {
			return transport.RawCommand{}, errors.New("discord: delete requires message id")
		}
		method = "delete"
		params["message_id"] = e.Message.MessageID
	case effect.ActionReact:
		if e.Message.MessageID == "" {
			return transport.RawCommand{}, errors.New("discord: react requires message id")
		}
		method = "react"
		if e.Message.ReactionRemove {
			// #369：取消回应走独立的 unreact 方法，Send 调用
			// discordgo.MessageReactionRemove，不能再误调添加接口。
			method = "unreact"
			params["remove"] = true
		}
		params["message_id"] = e.Message.MessageID
		emoji := strings.TrimSpace(textOf(e.Message.Segments))
		if emoji == "" {
			return transport.RawCommand{}, errors.New("discord: react requires emoji")
		}
		params["emoji"] = emoji
	case effect.ActionMute:
		if e.Target == "" || e.Chat.ParentID == "" {
			return transport.RawCommand{}, errors.New("discord: timeout requires guild and target")
		}
		method = "timeout"
		params["guild_id"] = e.Chat.ParentID
		params["user_id"] = e.Target
		params["until"] = time.Now().Add(e.Message.Duration).UTC().Format(time.RFC3339)
	case effect.ActionKick:
		if e.Target == "" || e.Chat.ParentID == "" {
			return transport.RawCommand{}, errors.New("discord: kick requires guild and target")
		}
		method = "kick"
		if e.Message.Ban {
			// #169：--ban 语义为封禁（ban），普通 kick 仍是移出服务器。
			method = "ban"
		}
		params["guild_id"] = e.Chat.ParentID
		params["user_id"] = e.Target
	default:
		return transport.RawCommand{}, fmt.Errorf("%w: discord: unsupported action %s", transport.ErrNotSupported, e.Action)
	}
	if followupToken != "" && (method == "send" || method == "send_file") {
		method = "followup"
		params["token"] = followupToken
		delete(params, "channel_id")
	}
	payload, err := jsonx.Marshal(map[string]any{"method": method, "params": params, "message": e.Message})
	if err != nil {
		return transport.RawCommand{}, err
	}
	return transport.RawCommand{Account: a.cfg.Account, ChatID: e.Chat.ID, Payload: payload}, nil
}

// maxLocalFilesPerMessage 是 Discord 单条消息允许的本地附件上限。
// 超过上限必须在 Encode/Send 发出请求前返回 typed ErrNotSupported（#543）。
const maxLocalFilesPerMessage = 10

type sendParts struct {
	content  string
	files    []string
	hasMedia bool
}

// buildSendParts 统一 ActionSend 的文本、URL 媒体与本地文件编码语义（#543）：
//   - 文本/提及片段合并为 content；URL 媒体段按顺序追加为换行分隔的 URL；
//   - file_path 媒体段进入附件列表，按片段顺序全部上传；
//   - 同一媒体段同时有 file_path 与 URL 时以本地文件为准，避免重复发送；
//   - 空/畸形 file_path 或既无 URL 又无 file_path 的媒体段直接报错，不能静默丢弃。
func buildSendParts(msg effect.Message) (sendParts, error) {
	parts := sendParts{content: textOf(msg.Segments)}
	var urls []string
	for _, s := range msg.Segments {
		switch s.Type {
		case event.SegmentImage, event.SegmentAudio, event.SegmentVideo, event.SegmentFile:
		default:
			continue
		}
		path, hasPath, err := segmentLocalFilePath(s)
		if err != nil {
			return sendParts{}, err
		}
		if hasPath {
			parts.files = append(parts.files, path)
			parts.hasMedia = true
			continue
		}
		if s.URL != "" {
			urls = append(urls, s.URL)
			parts.hasMedia = true
			continue
		}
		return sendParts{}, fmt.Errorf("discord: %s segment requires url or file_path", s.Type)
	}
	if len(urls) > 0 {
		if parts.content == "" {
			parts.content = strings.Join(urls, "\n")
		} else {
			parts.content += "\n" + strings.Join(urls, "\n")
		}
	}
	if len(parts.files) > maxLocalFilesPerMessage {
		return sendParts{}, fmt.Errorf("%w: discord: message supports at most %d local files, got %d",
			transport.ErrNotSupported, maxLocalFilesPerMessage, len(parts.files))
	}
	return parts, nil
}

// segmentLocalFilePath 区分“没有 file_path 扩展”与“声明了但为空/非法”，
// 后者必须报错而不是当作无媒体处理（#543）。
func segmentLocalFilePath(s event.Segment) (string, bool, error) {
	raw, ok := s.Extra["file_path"]
	if !ok {
		return "", false, nil
	}
	var path string
	if err := jsonx.Unmarshal(raw, &path); err != nil {
		return "", true, fmt.Errorf("discord: invalid file_path in %s segment: %w", s.Type, err)
	}
	if strings.TrimSpace(path) == "" {
		return "", true, fmt.Errorf("discord: %s segment has empty file_path", s.Type)
	}
	return path, true, nil
}

// commandFilePaths 从 RawCommand.params 提取本次发送的全部本地附件路径。
// 优先使用 #543 的 file_paths 完整列表，兼容旧命令里的单 file_path。
func commandFilePaths(params map[string]any) ([]string, error) {
	var paths []string
	if raw, ok := params["file_paths"]; ok && raw != nil {
		switch list := raw.(type) {
		case []any:
			for i, item := range list {
				path, ok := item.(string)
				if !ok {
					return nil, fmt.Errorf("discord: file_paths[%d] is not a string", i)
				}
				if strings.TrimSpace(path) == "" {
					return nil, fmt.Errorf("discord: file_paths[%d] is empty", i)
				}
				paths = append(paths, path)
			}
		case []string:
			for i, path := range list {
				if strings.TrimSpace(path) == "" {
					return nil, fmt.Errorf("discord: file_paths[%d] is empty", i)
				}
				paths = append(paths, path)
			}
		default:
			return nil, errors.New("discord: file_paths must be a string array")
		}
	}
	if len(paths) == 0 {
		if path, _ := params["file_path"].(string); strings.TrimSpace(path) != "" {
			paths = []string{path}
		}
	}
	if len(paths) > maxLocalFilesPerMessage {
		return nil, fmt.Errorf("%w: discord: message supports at most %d local files, got %d",
			transport.ErrNotSupported, maxLocalFilesPerMessage, len(paths))
	}
	return paths, nil
}

// openLocalFiles 在发起网络请求前一次性打开全部附件；任一文件打不开就关闭已打开
// 的句柄并返回错误，保证不会部分上传或声称成功（#543）。
func openLocalFiles(paths []string) ([]*discordgo.File, func(), error) {
	if len(paths) == 0 {
		return nil, func() {}, nil
	}
	files := make([]*discordgo.File, 0, len(paths))
	opened := make([]*os.File, 0, len(paths))
	closeAll := func() {
		for _, f := range opened {
			_ = f.Close()
		}
	}
	for _, path := range paths {
		f, err := os.Open(path)
		if err != nil {
			closeAll()
			return nil, nil, fmt.Errorf("discord: open local file %q: %w", path, err)
		}
		opened = append(opened, f)
		files = append(files, &discordgo.File{Name: filepath.Base(path), Reader: f})
	}
	return files, closeAll, nil
}

func textOf(segs []event.Segment) string {
	var b strings.Builder
	for _, s := range segs {
		switch s.Type {
		case event.SegmentText:
			b.WriteString(s.Text)
		case event.SegmentMention:
			b.WriteString("<@" + s.UserID + ">")
		case event.SegmentMentionAll:
			b.WriteString("@everyone")
		}
	}
	return strings.TrimSpace(b.String())
}

// Send 实现 transport.Sink。
func (a *Adapter) Send(ctx context.Context, cmd transport.RawCommand) (transport.Receipt, error) {
	a.mu.Lock()
	s := a.session
	a.mu.Unlock()
	if s == nil {
		return "", errors.New("discord: not connected")
	}
	var call struct {
		Method  string         `json:"method"`
		Params  map[string]any `json:"params"`
		Message effect.Message `json:"message"`
	}
	if err := jsonx.Unmarshal(cmd.Payload, &call); err != nil {
		return "", err
	}
	channelID, _ := call.Params["channel_id"].(string)
	switch call.Method {
	case "followup":
		token, _ := call.Params["token"].(string)
		content, _ := call.Params["content"].(string)
		paths, err := commandFilePaths(call.Params)
		if err != nil {
			return "", err
		}
		files, closeFiles, err := openLocalFiles(paths)
		if err != nil {
			return "", err
		}
		defer closeFiles()
		appID, err := a.applicationID(s)
		if err != nil {
			return "", err
		}
		data := &discordgo.WebhookParams{
			Content:    content,
			Embeds:     discordEmbeds(call.Message.Embeds),
			Components: discordComponents(call.Message.Buttons),
			Files:      files,
		}
		if call.Message.Ephemeral {
			data.Flags = discordgo.MessageFlagsEphemeral
		}
		msg, err := s.WebhookExecute(appID, token, true, data, discordgo.WithContext(ctx))
		if err != nil {
			return "", err
		}
		if msg != nil && msg.ID != "" {
			return transport.Receipt(msg.ID), nil
		}
		return transport.Receipt("discord:ok"), nil
	case "send":
		content, _ := call.Params["content"].(string)
		msg, err := s.ChannelMessageSendComplex(channelID, &discordgo.MessageSend{
			Content:    content,
			Embeds:     discordEmbeds(call.Message.Embeds),
			Components: discordComponents(call.Message.Buttons),
		}, discordgo.WithContext(ctx))
		if err != nil {
			return "", err
		}
		return transport.Receipt(msg.ID), nil
	case "send_file":
		content, _ := call.Params["content"].(string)
		paths, err := commandFilePaths(call.Params)
		if err != nil {
			return "", err
		}
		if len(paths) == 0 {
			return "", errors.New("discord: send_file requires at least one local file path")
		}
		files, closeFiles, err := openLocalFiles(paths)
		if err != nil {
			return "", err
		}
		defer closeFiles()
		msg, err := s.ChannelMessageSendComplex(channelID, &discordgo.MessageSend{
			Content:    content,
			Embeds:     discordEmbeds(call.Message.Embeds),
			Components: discordComponents(call.Message.Buttons),
			Files:      files,
		}, discordgo.WithContext(ctx))
		if err != nil {
			return "", err
		}
		return transport.Receipt(msg.ID), nil
	case "edit":
		messageID, _ := call.Params["message_id"].(string)
		content, _ := call.Params["content"].(string)
		msg, err := s.ChannelMessageEdit(channelID, messageID, content)
		if err != nil {
			return "", err
		}
		return transport.Receipt(msg.ID), nil
	case "delete":
		messageID, _ := call.Params["message_id"].(string)
		return "", s.ChannelMessageDelete(channelID, messageID)
	case "react":
		messageID, _ := call.Params["message_id"].(string)
		emoji, _ := call.Params["emoji"].(string)
		return "", s.MessageReactionAdd(channelID, messageID, emoji)
	case "unreact":
		messageID, _ := call.Params["message_id"].(string)
		emoji, _ := call.Params["emoji"].(string)
		return "", s.MessageReactionRemove(channelID, messageID, emoji, "@me")
	case "timeout":
		guildID, _ := call.Params["guild_id"].(string)
		userID, _ := call.Params["user_id"].(string)
		var until time.Time
		if raw, ok := call.Params["until"].(string); ok {
			until, _ = time.Parse(time.RFC3339, raw)
		}
		return "", s.GuildMemberTimeout(guildID, userID, &until)
	case "kick":
		guildID, _ := call.Params["guild_id"].(string)
		userID, _ := call.Params["user_id"].(string)
		return "", s.GuildMemberDelete(guildID, userID)
	case "ban":
		guildID, _ := call.Params["guild_id"].(string)
		userID, _ := call.Params["user_id"].(string)
		return "", s.GuildBanCreate(guildID, userID, 0)
	default:
		return "", fmt.Errorf("%w: discord: unsupported method %q", transport.ErrNotSupported, call.Method)
	}
}

func discordEmbeds(embeds []effect.Embed) []*discordgo.MessageEmbed {
	if len(embeds) == 0 {
		return nil
	}
	out := make([]*discordgo.MessageEmbed, 0, len(embeds))
	for _, e := range embeds {
		embed := &discordgo.MessageEmbed{
			Title:       e.Title,
			Description: e.Description,
			URL:         e.URL,
			Color:       int(e.Color),
			Image:       &discordgo.MessageEmbedImage{URL: e.ImageURL},
			Thumbnail:   &discordgo.MessageEmbedThumbnail{URL: e.ThumbnailURL},
			Footer:      &discordgo.MessageEmbedFooter{Text: e.FooterText},
		}
		if e.ImageURL == "" {
			embed.Image = nil
		}
		if e.ThumbnailURL == "" {
			embed.Thumbnail = nil
		}
		if e.FooterText == "" {
			embed.Footer = nil
		}
		if !e.Timestamp.IsZero() {
			embed.Timestamp = e.Timestamp.Format(time.RFC3339)
		}
		for _, f := range e.Fields {
			embed.Fields = append(embed.Fields, &discordgo.MessageEmbedField{Name: f.Name, Value: f.Value, Inline: f.Inline})
		}
		out = append(out, embed)
	}
	return out
}

func discordComponents(buttons []effect.Button) []discordgo.MessageComponent {
	if len(buttons) == 0 {
		return nil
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
	out := make([]discordgo.MessageComponent, 0, len(rows))
	for _, r := range rows {
		items := r.list
		if len(items) > maxPerRow {
			items = items[:maxPerRow]
		}
		actions := make([]discordgo.MessageComponent, 0, len(items))
		for _, b := range items {
			style := discordgo.PrimaryButton
			switch b.Style {
			case effect.ButtonSecondary:
				style = discordgo.SecondaryButton
			case effect.ButtonDanger:
				style = discordgo.DangerButton
			case effect.ButtonLink:
				style = discordgo.LinkButton
			}
			button := discordgo.Button{
				Label:    b.Label,
				Style:    style,
				Disabled: b.Disabled,
				CustomID: b.ID,
			}
			if style == discordgo.LinkButton {
				button.URL = b.URL
				button.CustomID = ""
			}
			if b.Emoji != "" {
				button.Emoji = &discordgo.ComponentEmoji{Name: b.Emoji}
			}
			actions = append(actions, button)
		}
		out = append(out, discordgo.ActionsRow{Components: actions})
	}
	return out
}

// inboundInteractions 报告当前模式是否有交互入站生产者（#277）：
// gateway 注册 InteractionCreate，interactions 模式由 webhook 接收。能力声明
// 必须与之一致——不能出现声明 Buttons/Ephemeral 却收不到组件事件，或反之。
func (a *Adapter) inboundInteractions() bool {
	return a.cfg.Mode == "gateway" || a.cfg.Mode == "interactions"
}

// Capabilities 实现 transport.CapabilityReporter。
func (a *Adapter) Capabilities() transport.Capabilities {
	interactions := a.inboundInteractions()
	return transport.Capabilities{
		// #278：Encode 实现发送/编辑/撤回/回应/禁言/踢人，声明必须与之一致。
		Actions:       transport.CapSend | transport.CapEdit | transport.CapDelete | transport.CapReact | transport.CapMute | transport.CapKick,
		MaxTextBytes:  2000,
		MaxMediaBytes: 8 << 20,
		MediaUpload:   true,
		MultiMedia:    true,
		MediaDownload: true,
		Buttons:       interactions,
		Embeds:        true,
		Ephemeral:     interactions,
		// #235：Discord 要求交互在 3 秒内 ACK；入站路径已发送 deferred 响应，
		// 这里声明截止时间，供 runtime/运维诊断。
		AckDeadline: 3 * time.Second,
		// #278：只有 gateway 支持分片；interactions（webhook）模式没有 shard。
		Shardable: a.cfg.Mode == "gateway",
	}
}
