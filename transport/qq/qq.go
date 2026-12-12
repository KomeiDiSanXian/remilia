// Package qq 是 v2 的 QQ 官方机器人适配器（webhook 模式）。
//
// 入站：Ed25519 签名校验、op=13 回调地址验证、op=0 Dispatch；
// 出站：群/单聊/频道文本消息，群与单聊按 passive ticket 带 msg_id/msg_seq，
// 窗口过期返回 effect.ErrReplyWindowExpired，交给 outbox 的 reply_policy 处理。
// 本地媒体 ≤5MB 走 /files base64 直传，更大文件走 upload_prepare 分片上传
// （≤100MB），再以 msg_type=7 富媒体消息发送。
package qq

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/md5"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

const (
	defaultBaseURL  = "https://api.bot.qq.com"
	defaultTokenURL = "https://bots.qq.com/app/getAppAccessToken"
	headerSignature = "X-Signature-Ed25519"
	headerTimestamp = "X-Signature-Timestamp"
	passiveTTL      = 5 * time.Minute
	// chunkedUploadThreshold 以上的本地文件走 upload_prepare 分片上传，
	// 避免 base64 请求体膨胀（官方 /files 直传适合小文件）。
	chunkedUploadThreshold = 5 << 20
	// maxMediaBytes 是分片上传允许的单文件上限（官方 100MB）。
	maxMediaBytes = 100 << 20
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
	// TokenURL 默认 https://bots.qq.com/app/getAppAccessToken。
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
	// HTTPClient 可选。
	HTTPClient *http.Client
	// EventBufferSize 默认 128。
	EventBufferSize int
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
	seqs    map[string]uint64

	wsCancel context.CancelFunc
	wsDone   chan struct{}

	tokenMu     sync.Mutex
	token       string
	tokenExpiry time.Time
}

type ticket struct {
	msgID   string
	eventID string
	expires time.Time
}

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
		cfg:       cfg,
		client:    client,
		key:       priv,
		publicKey: priv.Public().(ed25519.PublicKey),
		events:    make(chan transport.Delivery, cfg.EventBufferSize),
		tickets:   make(map[string]*ticket),
		seqs:      make(map[string]uint64),
	}, nil
}

// Identity 实现 transport.Source。
func (a *Adapter) Identity() identity.AccountRef { return a.cfg.Account }

// Connect 启动 webhook server 或 WebSocket gateway。
func (a *Adapter) Connect(context.Context) error {
	a.mu.Lock()
	if a.server != nil || a.wsCancel != nil {
		a.mu.Unlock()
		return errors.New("qq: already connected")
	}
	if a.cfg.Mode == "ws" {
		ctx, cancel := context.WithCancel(context.Background())
		a.wsCancel = cancel
		a.wsDone = make(chan struct{})
		done := a.wsDone
		a.mu.Unlock()
		go a.runWS(ctx, done)
		return nil
	}
	mux := http.NewServeMux()
	mux.HandleFunc(a.cfg.Path, a.handleWebhook)
	ln, err := net.Listen("tcp", a.cfg.ListenAddr)
	if err != nil {
		a.mu.Unlock()
		return fmt.Errorf("qq: listen: %w", err)
	}
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	a.server = srv
	a.ln = ln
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
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case d, ok := <-a.events:
		if !ok {
			return nil, errors.New("qq: closed")
		}
		return []transport.Delivery{d}, nil
	}
}

// Ack 是 no-op：webhook 已在入站时回复 ACK。
func (a *Adapter) Ack(context.Context, transport.Receipt) error { return nil }

// Nack 是 no-op。
func (a *Adapter) Nack(context.Context, transport.Receipt, error) error { return nil }

// Shard 表示 QQ 官方无分片。
func (a *Adapter) Shard() (int, int, bool) { return 0, 1, false }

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

func (a *Adapter) handleWebhook(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 8<<20))
	if err != nil {
		http.Error(w, "read", http.StatusBadRequest)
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
	sigHex := h.Get(headerSignature)
	ts := h.Get(headerTimestamp)
	if sigHex == "" || ts == "" {
		return false
	}
	sig, err := hex.DecodeString(sigHex)
	if err != nil || len(sig) != ed25519.SignatureSize {
		return false
	}
	msg := append([]byte(ts), body...)
	return ed25519.Verify(a.publicKey, msg, sig)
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
		ID          string `json:"id"`
		GroupOpenID string `json:"group_openid"`
		UserOpenID  string `json:"user_openid"`
		ChannelID   string `json:"channel_id"`
		GuildID     string `json:"guild_id"`
		Author      struct {
			ID           string `json:"id"`
			UserOpenID   string `json:"user_openid"`
			MemberOpenID string `json:"member_openid"`
		} `json:"author"`
	}
	_ = jsonx.Unmarshal(env.D, &d)
	native = d.ID
	if native == "" {
		native = fmt.Sprintf("%s/%d", env.T, time.Now().UnixNano())
	}
	switch env.T {
	case "C2C_MESSAGE_CREATE":
		chatID = firstNonEmpty(d.Author.UserOpenID, d.Author.ID)
	case "GROUP_AT_MESSAGE_CREATE", "GROUP_MESSAGE_CREATE", "GROUP_ADD_ROBOT", "GROUP_DEL_ROBOT", "GROUP_MEMBER_ADD", "GROUP_MEMBER_REMOVE", "GROUP_JOIN_REQUEST":
		chatID = d.GroupOpenID
	case "AT_MESSAGE_CREATE", "MESSAGE_CREATE", "DIRECT_MESSAGE_CREATE", "MESSAGE_DELETE", "PUBLIC_MESSAGE_DELETE", "DIRECT_MESSAGE_DELETE", "MESSAGE_REACTION_ADD", "MESSAGE_REACTION_REMOVE", "INTERACTION_CREATE":
		// 互动事件把 user_openid 放在顶层，没有 author（#216）。
		chatID = firstNonEmpty(d.ChannelID, d.GroupOpenID, d.UserOpenID, d.Author.UserOpenID)
	case "FRIEND_ADD", "FRIEND_DEL":
		chatID = firstNonEmpty(d.Author.UserOpenID, d.Author.ID)
	default:
		chatID = firstNonEmpty(d.ChannelID, d.GroupOpenID, d.Author.UserOpenID, d.Author.ID)
	}
	if chatID == "" {
		chatID = "qq/" + env.T
	}
	return chatID, native, env.T, nil
}

type inboundAttachment struct {
	ContentType string `json:"content_type"`
	URL         string `json:"url"`
	Filename    string `json:"filename"`
}

// msgElement 是 msg_elements 中的单条消息元素（#202）。
// 回复消息会同时包含当前消息与被引用消息，msg_idx 用于区分。
type msgElement struct {
	MsgIdx      string              `json:"msg_idx"`
	Content     string              `json:"content"`
	Attachments []inboundAttachment `json:"attachments"`
}

// messageScene 是 message_scene；ext 中的 msg_idx= 指向当前消息元素，
// ref_msg_idx= 指向被引用消息元素。
type messageScene struct {
	Ext []string `json:"ext"`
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
		ChannelID         string           `json:"channel_id"`
		GuildID           string           `json:"guild_id"`
		ChatType          int              `json:"chat_type"`
		MessageScene      messageScene     `json:"message_scene"`
		Author            struct {
			ID             string `json:"id"`
			UserOpenID     string `json:"user_openid"`
			MemberOpenID   string `json:"member_openid"`
			Username       string `json:"username"`
			MemberNickname string `json:"member_nickname"`
			MemberRole     string `json:"member_role"`
			Bot            bool   `json:"bot"`
		} `json:"author"`
		Attachments []inboundAttachment `json:"attachments"`
		MsgElements []msgElement        `json:"msg_elements"`
	}
	if err := jsonx.Unmarshal(dataRaw, &data); err != nil {
		return event.Event{}, err
	}
	// 事件 ID 优先级：外层 envelope id > 内层 d.id > Delivery receipt（#194）。
	ev.ID = "qq:" + firstNonEmpty(outerID, data.ID, string(d.Receipt))
	ev.NativeID = data.ID
	ev.Sender.ID = firstNonEmpty(data.Author.MemberOpenID, data.Author.UserOpenID, data.Author.ID)
	ev.Sender.DisplayName = firstNonEmpty(data.Author.MemberNickname, data.Author.Username)
	ev.Sender.IsBot = data.Author.Bot
	ev.Sender.GroupRole = groupRole(data.Author.MemberRole)
	// #215：消息事件 timestamp 是 RFC3339 字符串，非消息事件是 Unix 整数
	// （秒/毫秒），统一由 parseQQTimestamp 兼容，解析失败时保留当前时间。
	if ts, ok := parseQQTimestamp(data.Timestamp); ok {
		ev.OccurredAt = ts
	}
	switch eventType {
	case "C2C_MESSAGE_CREATE":
		ev.Kind = event.KindPrivateMessage
		ev.Chat.ID = firstNonEmpty(data.Author.UserOpenID, data.Author.ID)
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
		ev.Kind = event.KindReaction
		ev.Chat.ID = data.ChannelID
	case "GROUP_ADD_ROBOT":
		ev.Kind = event.KindBotAdded
		ev.Chat.ID = data.GroupOpenID
	case "GROUP_DEL_ROBOT":
		ev.Kind = event.KindBotRemoved
		ev.Chat.ID = data.GroupOpenID
	case "GROUP_MEMBER_ADD":
		ev.Kind = event.KindMemberJoin
		ev.Chat.ID = data.GroupOpenID
	case "GROUP_MEMBER_REMOVE":
		ev.Kind = event.KindMemberLeave
		ev.Chat.ID = data.GroupOpenID
	case "GROUP_JOIN_REQUEST":
		ev.Kind = event.KindRequest
		ev.Chat.ID = data.GroupOpenID
	case "FRIEND_ADD":
		ev.Kind = event.KindFriendAdded
	case "FRIEND_DEL":
		ev.Kind = event.KindFriendRemoved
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
	case "C2C_MSG_REJECT", "GROUP_MSG_REJECT":
		ev.Kind = event.KindMsgPermission
	case "SUBSCRIBE_MESSAGE_STATUS":
		ev.Kind = event.KindNotice
	default:
		ev.Kind = event.KindNotice
	}
	attachments := data.Attachments
	content := data.Content
	// #202：只合并当前消息元素的附件，避免把被引用消息的图片/文件算到当前消息；
	// 无法从 message_scene.ext 定位时回退第一个元素，绝不合并全部元素。
	if elem := currentMsgElement(data.MsgElements, data.MessageScene); elem != nil {
		attachments = append(attachments, elem.Attachments...)
		if content == "" {
			content = elem.Content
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
		segType := event.SegmentFile
		if strings.HasPrefix(att.ContentType, "image/") {
			segType = event.SegmentImage
		}
		ev.Segments = append(ev.Segments, event.Segment{Type: segType, URL: att.URL, Name: att.Filename})
	}
	content = stripMentions(content)
	if content != "" {
		ev.Segments = append([]event.Segment{{Type: event.SegmentText, Text: content}}, ev.Segments...)
	}
	if ev.Chat.ID == "" {
		ev.Chat.ID = "qq/" + eventType
	}
	// 被动回复 ticket：消息事件用 msg_id，互动事件用 event_id。
	switch ev.Kind {
	case event.KindPrivateMessage, event.KindGroupMessage:
		if data.ID != "" {
			a.putTicket(string(d.Receipt), data.ID, "", passiveTTL)
		}
	case event.KindInteraction:
		// #216：QQ 被动 event_id 必须使用外层 envelope id，而不是内层 d.id。
		if eventID := firstNonEmpty(outerID, data.ID); eventID != "" {
			a.putTicket(string(d.Receipt), "", eventID, passiveTTL)
		}
	}
	return ev, nil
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

func (a *Adapter) putTicket(key, msgID, eventID string, ttl time.Duration) {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := time.Now()
	for k, t := range a.tickets {
		if now.After(t.expires) {
			delete(a.tickets, k)
		}
	}
	a.tickets[key] = &ticket{msgID: msgID, eventID: eventID, expires: now.Add(ttl)}
}

func (a *Adapter) getTicket(key string) (*ticket, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	t, ok := a.tickets[key]
	if !ok {
		return nil, false
	}
	if time.Now().After(t.expires) {
		delete(a.tickets, key)
		return nil, false
	}
	return t, true
}

// Encode 实现 transport.Codec。
func (a *Adapter) Encode(e effect.Effect) (transport.RawCommand, error) {
	params := map[string]any{}
	var method, path string
	chatID := e.Chat.ID
	if chatID == "" {
		return transport.RawCommand{}, errors.New("qq: chat id is required")
	}
	group := e.Chat.IsGroup && e.Chat.ParentID == ""
	guild := e.Chat.ParentID != ""
	switch e.Action {
	case effect.ActionSend:
		text := textOf(e.Message.Segments)
		mediaType, mediaURL, mediaPath, mediaName := mediaOf(e.Message.Segments)
		if text == "" && mediaType == 0 {
			return transport.RawCommand{}, errors.New("qq: empty content")
		}
		if guild {
			method = http.MethodPost
			path = "/channels/" + chatID + "/messages"
			params["content"] = withEmbeds(text, e.Message.Embeds)
			params["msg_type"] = 0
			if kb := qqKeyboard(e.Message.Buttons); kb != nil {
				params["keyboard"] = kb
			}
		} else {
			if err := a.applyTicket(params, e.ReplyTo); err != nil {
				return transport.RawCommand{}, err
			}
			params["content"] = withEmbeds(text, e.Message.Embeds)
			params["msg_type"] = 0
			basePath := "/v2/users/" + chatID
			if group {
				basePath = "/v2/groups/" + chatID
			}
			if mediaType != 0 {
				method = "send_media"
				path = basePath + "/messages"
				params["upload_path"] = basePath + "/files"
				params["media_type"] = mediaType
				params["media_name"] = mediaName
				if mediaURL != "" {
					params["media_url"] = mediaURL
				}
				if mediaPath != "" {
					params["media_path"] = mediaPath
				}
			} else {
				method = http.MethodPost
				path = basePath + "/messages"
				if kb := qqKeyboard(e.Message.Buttons); kb != nil {
					params["keyboard"] = kb
				}
			}
		}
	case effect.ActionDelete:
		if e.Message.MessageID == "" {
			return transport.RawCommand{}, errors.New("qq: delete requires message id")
		}
		method = http.MethodDelete
		if group {
			path = "/v2/groups/" + chatID + "/messages/" + e.Message.MessageID
		} else if !guild {
			path = "/v2/users/" + chatID + "/messages/" + e.Message.MessageID
		} else {
			path = "/channels/" + chatID + "/messages/" + e.Message.MessageID
		}
	default:
		return transport.RawCommand{}, fmt.Errorf("qq: unsupported action %s", e.Action)
	}
	payload, err := jsonx.Marshal(map[string]any{"method": method, "path": path, "params": params})
	if err != nil {
		return transport.RawCommand{}, err
	}
	return transport.RawCommand{Account: a.cfg.Account, ChatID: chatID, Payload: payload}, nil
}

func (a *Adapter) nextSeq(msgID string) uint64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.seqs[msgID]++
	return a.seqs[msgID]
}

func (a *Adapter) applyTicket(params map[string]any, replyTo string) error {
	t, ok := a.getTicket(replyTo)
	if !ok {
		return effect.ErrReplyWindowExpired
	}
	if t.msgID != "" {
		params["msg_id"] = t.msgID
		params["msg_seq"] = a.nextSeq(t.msgID)
	} else if t.eventID != "" {
		params["event_id"] = t.eventID
	}
	return nil
}

func intValue(v any) int {
	switch n := v.(type) {
	case int:
		return n
	case int64:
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

func qqKeyboard(buttons []effect.Button) map[string]any {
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
	outRows := make([]any, 0, len(rows))
	for _, r := range rows {
		items := r.list
		if len(items) > maxPerRow {
			items = items[:maxPerRow]
		}
		outButtons := make([]any, 0, len(items))
		for _, b := range items {
			style := 0
			if b.Style == effect.ButtonPrimary {
				style = 1
			}
			actionType, data := 1, b.ID
			if b.Style == effect.ButtonLink && b.URL != "" {
				actionType, data = 0, b.URL
			}
			if b.Command != "" {
				actionType, data = 2, b.Command
			}
			outButtons = append(outButtons, map[string]any{
				"id": b.ID,
				"render_data": map[string]any{
					"label":         b.Label,
					"visited_label": b.Label,
					"style":         style,
				},
				"action": map[string]any{
					"type":           actionType,
					"data":           data,
					"permission":     map[string]any{"type": 2},
					"unsupport_tips": "当前版本不支持此操作",
				},
			})
		}
		outRows = append(outRows, map[string]any{"buttons": outButtons})
	}
	return map[string]any{"content": map[string]any{"rows": outRows}}
}

func mediaOf(segs []event.Segment) (fileType int, url, path, name string) {
	for _, s := range segs {
		switch s.Type {
		case event.SegmentImage:
			fileType = 1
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
	token, err := a.accessToken(ctx)
	if err != nil {
		return "", err
	}
	if call.Method == "send_media" {
		return a.sendMedia(ctx, token, call.Path, call.Params)
	}
	body := []byte("{}")
	if len(call.Params) > 0 {
		body, err = jsonx.Marshal(call.Params)
		if err != nil {
			return "", err
		}
	}
	req, err := http.NewRequestWithContext(ctx, call.Method, a.cfg.BaseURL+call.Path, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "QQBot "+token)
	resp, err := a.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return "", err
	}
	if resp.StatusCode == http.StatusUnauthorized {
		a.invalidateToken()
		return "", fmt.Errorf("qq: unauthorized")
	}
	if resp.StatusCode >= 300 {
		return "", fmt.Errorf("qq: api status %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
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

func (a *Adapter) sendMedia(ctx context.Context, token, messagePath string, params map[string]any) (transport.Receipt, error) {
	uploadPath, _ := params["upload_path"].(string)
	mediaType := intValue(params["media_type"])
	if uploadPath == "" || mediaType == 0 {
		return "", errors.New("qq: invalid media command")
	}
	upload := map[string]any{"file_type": mediaType}
	var fileInfo string
	if u, ok := params["media_url"].(string); ok && u != "" {
		upload["url"] = u
	} else if p, ok := params["media_path"].(string); ok && p != "" {
		raw, err := os.ReadFile(p)
		if err != nil {
			return "", fmt.Errorf("qq: read media: %w", err)
		}
		if len(raw) > maxMediaBytes {
			return "", fmt.Errorf("qq: media exceeds 100MB limit")
		}
		if len(raw) == 0 {
			return "", errors.New("qq: media file is empty")
		}
		name, _ := params["media_name"].(string)
		if name == "" {
			name = filepath.Base(p)
		}
		if len(raw) > chunkedUploadThreshold {
			fileInfo, err = a.uploadChunked(ctx, token, uploadPath, mediaType, name, raw)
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
		raw, err := a.doJSON(ctx, token, http.MethodPost, uploadPath, upload)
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
	for _, key := range []string{"msg_id", "msg_seq", "event_id"} {
		if v, ok := params[key]; ok {
			msg[key] = v
		}
	}
	resp, err := a.doJSON(ctx, token, http.MethodPost, messagePath, msg)
	if err != nil {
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

func (a *Adapter) uploadChunked(ctx context.Context, token, uploadPath string, fileType int, name string, data []byte) (string, error) {
	basePath := strings.TrimSuffix(uploadPath, "/files")
	prepare := map[string]any{
		"file_type": fileType,
		"file_size": strconv.Itoa(len(data)),
		"file_name": name,
		"md5":       md5Hex(data),
		"sha1":      sha1Hex(data),
		"md5_10m":   md5Hex(firstBytes(data, 10_002_432)),
	}
	raw, err := a.doJSON(ctx, token, http.MethodPost, basePath+"/upload_prepare", prepare)
	if err != nil {
		return "", fmt.Errorf("qq: chunked upload prepare: %w", err)
	}
	var prep struct {
		UploadID  string `json:"upload_id"`
		BlockSize int    `json:"block_size"`
		Parts     []struct {
			Index        int    `json:"index"`
			PresignedURL string `json:"presigned_url"`
		} `json:"parts"`
	}
	if err := jsonx.Unmarshal(raw, &prep); err != nil {
		return "", fmt.Errorf("qq: decode upload_prepare: %w", err)
	}
	if prep.UploadID == "" || prep.BlockSize <= 0 || len(prep.Parts) == 0 {
		return "", fmt.Errorf("qq: invalid upload_prepare response: %s", strings.TrimSpace(string(raw)))
	}
	contentType := mediaContentType(fileType, name, data)
	for i, part := range prep.Parts {
		start := i * prep.BlockSize
		if start >= len(data) {
			break
		}
		end := min(start+prep.BlockSize, len(data))
		if part.PresignedURL == "" {
			return "", fmt.Errorf("qq: upload_prepare part %d has no presigned_url", i)
		}
		if err := a.putChunk(ctx, part.PresignedURL, contentType, data[start:end]); err != nil {
			return "", fmt.Errorf("qq: chunked upload part %d: %w", i, err)
		}
		partIndex := part.Index
		if partIndex == 0 && i > 0 {
			partIndex = i
		}
		if _, err := a.doJSON(ctx, token, http.MethodPost, basePath+"/upload_part_finish", map[string]any{
			"upload_id":  prep.UploadID,
			"part_index": partIndex,
		}); err != nil {
			return "", fmt.Errorf("qq: upload_part_finish %d: %w", partIndex, err)
		}
	}
	raw, err = a.doJSON(ctx, token, http.MethodPost, uploadPath, map[string]any{
		"file_type":    fileType,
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
	if fileType == 1 {
		return "image/png"
	}
	if ext := strings.ToLower(filepath.Ext(name)); ext != "" {
		if ct := mimeForExt(ext); ct != "" {
			return ct
		}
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
	case ".mp3":
		return "audio/mpeg"
	default:
		return "application/octet-stream"
	}
}

func (a *Adapter) doJSON(ctx context.Context, token, method, path string, payload any) ([]byte, error) {
	body, err := jsonx.Marshal(payload)
	if err != nil {
		return nil, err
	}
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
		return nil, fmt.Errorf("qq: unauthorized")
	}
	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("qq: api status %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	return raw, nil
}

func (a *Adapter) accessToken(ctx context.Context) (string, error) {
	a.tokenMu.Lock()
	if a.token != "" && time.Now().Before(a.tokenExpiry) {
		tok := a.token
		a.tokenMu.Unlock()
		return tok, nil
	}
	a.tokenMu.Unlock()

	body, _ := jsonx.Marshal(map[string]string{"appId": a.cfg.AppID, "clientSecret": a.cfg.AppSecret})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.cfg.TokenURL, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := a.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("qq: token: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", err
	}
	var out struct {
		AccessToken string           `json:"access_token"`
		ExpiresIn   jsonx.RawMessage `json:"expires_in"`
	}
	if err := jsonx.Unmarshal(raw, &out); err != nil || out.AccessToken == "" {
		return "", fmt.Errorf("qq: token response: %s", strings.TrimSpace(string(raw)))
	}
	expires := 60 * time.Minute
	if n := parseSeconds(out.ExpiresIn); n > 0 {
		expires = time.Duration(n) * time.Second
	}
	if expires > time.Minute {
		expires -= time.Minute
	}
	a.tokenMu.Lock()
	a.token = out.AccessToken
	a.tokenExpiry = time.Now().Add(expires)
	a.tokenMu.Unlock()
	return out.AccessToken, nil
}

func (a *Adapter) invalidateToken() {
	a.tokenMu.Lock()
	a.token = ""
	a.tokenExpiry = time.Time{}
	a.tokenMu.Unlock()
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
			b.WriteString("<@!" + s.UserID + ">")
		}
	}
	return strings.TrimSpace(b.String())
}

func stripMentions(s string) string {
	for {
		start := strings.Index(s, "<@")
		if start < 0 {
			break
		}
		end := strings.Index(s[start:], ">")
		if end < 0 {
			break
		}
		s = s[:start] + s[start+end+1:]
	}
	return strings.TrimSpace(s)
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
		Actions:       transport.CapSend | transport.CapDelete,
		MaxTextBytes:  4000,
		MaxMediaBytes: maxMediaBytes,
		MediaUpload:   true,
		// #278：Shard() 始终返回 (0,1,false)，ws Identify 也固定 shard [0,1]，
		// 因此不能按模式声明可分片；真正实现分片前必须报告不可分片。
		Shardable: false,
		Buttons:   true,
		Passive:   transport.PassiveLimits{MaxAge: passiveTTL},
	}
}
