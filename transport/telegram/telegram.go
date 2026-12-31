// Package telegram 是 v2 的 Telegram Bot 适配器（long polling）。
//
// 实现 Source/Codec/Sink：消息/编辑/回调/成员事件入站，发送/编辑/撤回/回应出站。
// getUpdates 的 offset 只在连续已 Ack（spool 持久化成功）的更新前缀上推进，
// 失败/Nack 的更新保留 gap，崩溃或瞬时失败时最多重复投递（#901）。
package telegram

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf16"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/inboundhttp"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/internal/ttlmap"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

// Config 是 Telegram 适配器配置。
type Config struct {
	Account identity.AccountRef
	// Token 是 BotFather 颁发的 token。
	Token string
	// BaseURL 默认 https://api.telegram.org（测试可指向 httptest）。
	BaseURL string
	// Mode 为 polling（默认）或 webhook。
	Mode string
	// ListenAddr 是 webhook 监听地址，如 127.0.0.1:8443。
	ListenAddr string
	// Path 默认 /telegram/webhook。
	Path string
	// WebhookSecret 非空时校验 X-Telegram-Bot-Api-Secret-Token。
	WebhookSecret string
	// PollTimeout 是 getUpdates 的长轮询秒数，默认 30。
	PollTimeout time.Duration
	// HTTPClient 可选。
	HTTPClient *http.Client
	// AllowedUpdates 可选；默认 ["message","edited_message","callback_query","my_chat_member"]。
	AllowedUpdates []string
	// Spool 是入站持久化队列；webhook 模式非 nil 时必须在回 200 前 Append（#349）。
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

	mu     sync.Mutex
	offset int64
	// pending 记录已从 getUpdates 收到但尚未确认的 update_id 状态（#901）：
	// true 表示已 Ack/CommitCursor（durable），false 表示未确认或 Nack。
	// offset 只推进到最早未确认 gap 之前，禁止后续成功更新跳过失败更新。
	pending     map[int64]bool
	connected   bool
	closed      bool
	server      *http.Server
	ln          net.Listener
	events      chan transport.Delivery
	botID       int64
	botUsername string
	// tickets 保存 callback_query 票据，带 TTL 与容量上限（#275）。
	tickets *ttlmap.Cache
	// 轮询退避与最近一次错误（#218）：getUpdates 瞬时失败时在 Recv 内重试，
	// 并把最后错误暴露给健康检查，避免轮询静默退出后 /readyz 仍然为真。
	retryBase time.Duration
	retryMax  time.Duration
	lastErr   error
	lastErrAt time.Time
	// now 是包内测试可替换时钟；生产为 nil 时使用 time.Now。
	// #402：until_date 编码依赖固定时钟验证，生产语义不变。
	now func() time.Time
}

// New 校验配置并创建适配器。
func New(cfg Config) (*Adapter, error) {
	if err := cfg.Account.Validate(); err != nil {
		return nil, err
	}
	if cfg.Token == "" {
		return nil, errors.New("telegram: token is required")
	}
	if cfg.BaseURL == "" {
		cfg.BaseURL = "https://api.telegram.org"
	}
	cfg.BaseURL = strings.TrimRight(cfg.BaseURL, "/")
	if cfg.Mode == "" {
		cfg.Mode = "polling"
	}
	if cfg.Mode != "polling" && cfg.Mode != "webhook" {
		return nil, fmt.Errorf("telegram: unsupported mode %q", cfg.Mode)
	}
	if cfg.Mode == "webhook" && cfg.ListenAddr == "" {
		return nil, errors.New("telegram: listen is required in webhook mode")
	}
	if cfg.Path == "" {
		cfg.Path = "/telegram/webhook"
	}
	if cfg.PollTimeout <= 0 {
		cfg.PollTimeout = 30 * time.Second
	}
	if len(cfg.AllowedUpdates) == 0 {
		cfg.AllowedUpdates = []string{"message", "edited_message", "callback_query", "my_chat_member"}
	}
	timeouts, err := inboundhttp.Timeouts{
		ReadHeaderTimeout: cfg.ReadHeaderTimeout,
		ReadTimeout:       cfg.ReadTimeout,
		IdleTimeout:       cfg.IdleTimeout,
	}.Normalize()
	if err != nil {
		return nil, fmt.Errorf("telegram: %w", err)
	}
	cfg.ReadHeaderTimeout = timeouts.ReadHeaderTimeout
	cfg.ReadTimeout = timeouts.ReadTimeout
	cfg.IdleTimeout = timeouts.IdleTimeout
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: cfg.PollTimeout + 15*time.Second}
	}
	return &Adapter{
		cfg: cfg, client: client, events: make(chan transport.Delivery, 128),
		tickets:   ttlmap.New(callbackTicketTTL, maxCallbackTickets, nil),
		retryBase: time.Second, retryMax: 30 * time.Second,
	}, nil
}

// Identity 实现 transport.Source。
func (a *Adapter) Identity() identity.AccountRef { return a.cfg.Account }

// Connect 校验 token 并标记连接。
func (a *Adapter) Connect(ctx context.Context) error {
	a.mu.Lock()
	if a.connected {
		a.mu.Unlock()
		return errors.New("telegram: already connected")
	}
	a.mu.Unlock()
	var me struct {
		ID       int64  `json:"id"`
		Username string `json:"username"`
	}
	if err := a.call(ctx, "getMe", nil, &me); err != nil {
		// #267：401/403/400 等不可重试的鉴权/请求错误必须暴露给健康检查，
		// 让 Connect 失败在 LastError/LastErrorAt 中可见。
		if !transientPollError(err) {
			a.recordPollError(err)
		}
		return fmt.Errorf("telegram: getMe: %w", err)
	}
	a.clearPollError()
	a.mu.Lock()
	a.connected = true
	a.botID = me.ID
	a.botUsername = me.Username
	if a.offset == 0 {
		a.offset = 1
	}
	a.mu.Unlock()
	if a.cfg.Mode == "webhook" {
		return a.startWebhook()
	}
	return nil
}

func (a *Adapter) startWebhook() error {
	mux := http.NewServeMux()
	mux.HandleFunc(a.cfg.Path, a.handleWebhook)
	ln, err := net.Listen("tcp", a.cfg.ListenAddr)
	if err != nil {
		a.mu.Lock()
		a.connected = false
		a.mu.Unlock()
		return fmt.Errorf("telegram: listen: %w", err)
	}
	srv, err := inboundhttp.NewServer(mux, inboundhttp.Timeouts{
		ReadHeaderTimeout: a.cfg.ReadHeaderTimeout,
		ReadTimeout:       a.cfg.ReadTimeout,
		IdleTimeout:       a.cfg.IdleTimeout,
	})
	if err != nil {
		_ = ln.Close()
		a.mu.Lock()
		a.connected = false
		a.mu.Unlock()
		return fmt.Errorf("telegram: server: %w", err)
	}
	a.mu.Lock()
	a.server = srv
	a.ln = ln
	a.mu.Unlock()
	go func() { _ = srv.Serve(ln) }()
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

// Recv 实现 transport.Source：长轮询 getUpdates 或 webhook 事件通道。
func (a *Adapter) Recv(ctx context.Context) ([]transport.Delivery, error) {
	a.mu.Lock()
	if !a.connected || a.closed {
		a.mu.Unlock()
		return nil, errors.New("telegram: not connected")
	}
	offset := a.offset
	mode := a.cfg.Mode
	a.mu.Unlock()

	if mode == "webhook" {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case d, ok := <-a.events:
			if !ok {
				return nil, errors.New("telegram: closed")
			}
			return []transport.Delivery{d}, nil
		}
	}

	params := map[string]any{
		"offset":          offset,
		"timeout":         int(a.cfg.PollTimeout.Seconds()),
		"allowed_updates": a.cfg.AllowedUpdates,
	}
	// #218: getUpdates 瞬时失败（429/409/5xx/网络）不能直接返回，否则 runtime
	// 会结束 source goroutine 且 Ready() 仍为 true，造成静默断流。这里按指数退避
	// 在 Recv 内重试，直到成功、ctx 取消或遇到不可重试的请求错误。
	var updates []update
	delay := a.retryBase
	if delay <= 0 {
		delay = time.Second
	}
	maxDelay := a.retryMax
	if maxDelay < delay {
		maxDelay = 30 * time.Second
	}
	for {
		updates = nil
		err := a.call(ctx, "getUpdates", params, &updates)
		if err == nil {
			a.clearPollError()
			break
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if !transientPollError(err) {
			a.recordPollError(err)
			return nil, fmt.Errorf("telegram: getUpdates: %w", err)
		}
		a.recordPollError(err)
		wait := delay
		var limited *transport.RateLimitedError
		if errors.As(err, &limited) && limited.After > wait {
			// 429 的 retry_after 优先于本地退避。
			wait = limited.After
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
		delay *= 2
		if delay > maxDelay {
			delay = maxDelay
		}
	}
	out := make([]transport.Delivery, 0, len(updates))
	observed := make([]int64, 0, len(updates))
	for _, u := range updates {
		raw, err := jsonx.Marshal(u)
		if err != nil {
			continue
		}
		observed = append(observed, u.UpdateID)
		cursor := transport.Cursor(fmt.Sprintf("tg:%d", u.UpdateID))
		out = append(out, transport.Delivery{
			Receipt: transport.Receipt(fmt.Sprintf("tg:%d", u.UpdateID)),
			Raw:     transport.RawEvent{Payload: raw},
			Cursor:  &cursor,
		})
	}
	// #901：先登记整批未确认更新，随后乱序到达的 Ack/CommitCursor 才能看到
	// 更早的 gap，避免 offset 直接跳到批内最大 update_id+1。
	a.mu.Lock()
	for _, id := range observed {
		a.observeUpdateLocked(id)
	}
	a.mu.Unlock()
	return out, nil
}

// LastError 返回最近一次 getUpdates 错误；拉取成功后清空（#218）。
// 这是适配器自身的健康信号，不改变 transport.Source 共享接口。
func (a *Adapter) LastError() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.lastErr
}

// LastErrorAt 返回最近一次 getUpdates 失败的时间（#218）。
// 仅在 LastError 非空时有意义。
func (a *Adapter) LastErrorAt() time.Time {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.lastErrAt
}

func (a *Adapter) recordPollError(err error) {
	a.mu.Lock()
	a.lastErr = err
	a.lastErrAt = time.Now()
	a.mu.Unlock()
}

func (a *Adapter) clearPollError() {
	a.mu.Lock()
	a.lastErr = nil
	a.lastErrAt = time.Time{}
	a.mu.Unlock()
}

// Ack 在 spool 持久化后确认该 update，并只推进连续已确认前缀的 offset（#901）。
func (a *Adapter) Ack(_ context.Context, receipt transport.Receipt) error {
	id, ok := parseReceipt(receipt)
	if !ok {
		return nil
	}
	a.mu.Lock()
	a.ackUpdateLocked(id)
	a.mu.Unlock()
	return nil
}

// Nack 保留失败 update 的未确认 gap，不推进 offset；后续 Ack/CommitCursor
// 不得跳过该 gap，下轮 getUpdates 会从 gap 重新拉取（#901）。
func (a *Adapter) Nack(_ context.Context, receipt transport.Receipt, _ error) error {
	id, ok := parseReceipt(receipt)
	if !ok {
		return nil
	}
	a.mu.Lock()
	if id >= a.offset {
		if a.pending == nil {
			a.pending = make(map[int64]bool)
		}
		if _, exists := a.pending[id]; !exists {
			a.pending[id] = false
		}
		a.advanceOffsetLocked()
	}
	a.mu.Unlock()
	return nil
}

// CommitCursor 在 spool 持久化后确认游标对应 update，同样受未确认 gap 约束（#901）。
func (a *Adapter) CommitCursor(_ context.Context, cursor transport.Cursor) error {
	id, ok := parseReceipt(transport.Receipt(cursor))
	if !ok {
		return nil
	}
	a.mu.Lock()
	a.ackUpdateLocked(id)
	a.mu.Unlock()
	return nil
}

// observeUpdateLocked 把 getUpdates 返回的 update 登记为未确认（#901）。
// 已确认（id < offset）或已在跟踪中的更新保持原状态，避免重投把已 Ack 状态回退。
func (a *Adapter) observeUpdateLocked(id int64) {
	if id < a.offset {
		return
	}
	if a.pending == nil {
		a.pending = make(map[int64]bool)
	}
	if _, ok := a.pending[id]; !ok {
		a.pending[id] = false
	}
}

// ackUpdateLocked 标记 update 已 durable，并按最早未确认 gap 推进 offset（#901）。
func (a *Adapter) ackUpdateLocked(id int64) {
	if id < a.offset {
		return
	}
	if a.pending == nil {
		a.pending = make(map[int64]bool)
	}
	a.pending[id] = true
	a.advanceOffsetLocked()
}

// advanceOffsetLocked 计算连续已确认前缀之后的 offset（#901）：
// 若仍有未确认的已观察更新，offset 最多推进到最小的未确认 update_id；
// 否则推进到已确认最大 update_id+1。越过 offset 的已确认记录会被清理。
func (a *Adapter) advanceOffsetLocked() {
	if len(a.pending) == 0 {
		return
	}
	var (
		minUnacked int64
		maxAcked   int64
		hasUnacked bool
		hasAcked   bool
	)
	for id, acked := range a.pending {
		if id < a.offset {
			continue
		}
		if acked {
			if !hasAcked || id > maxAcked {
				maxAcked, hasAcked = id, true
			}
			continue
		}
		if !hasUnacked || id < minUnacked {
			minUnacked, hasUnacked = id, true
		}
	}
	switch {
	case hasUnacked:
		if minUnacked > a.offset {
			a.offset = minUnacked
		}
	case hasAcked:
		if maxAcked+1 > a.offset {
			a.offset = maxAcked + 1
		}
	}
	for id := range a.pending {
		if id < a.offset {
			delete(a.pending, id)
		}
	}
}

// Shard 表示 Telegram 无分片。
func (a *Adapter) Shard() (int, int, bool) { return 0, 1, false }

// Limits 返回 Telegram 的常见发送配额提示。
func (a *Adapter) Limits() transport.RateLimits {
	return transport.RateLimits{PerSecond: 30, Burst: 30}
}

// Close 关闭 webhook server 并标记关闭。
func (a *Adapter) Close(ctx context.Context) error {
	a.mu.Lock()
	a.closed = true
	a.connected = false
	srv := a.server
	a.server = nil
	a.ln = nil
	a.mu.Unlock()
	if srv != nil {
		return srv.Shutdown(ctx)
	}
	return nil
}

func parseReceipt(r transport.Receipt) (int64, bool) {
	s := string(r)
	if !strings.HasPrefix(s, "tg:") {
		return 0, false
	}
	id, err := strconv.ParseInt(strings.TrimPrefix(s, "tg:"), 10, 64)
	return id, err == nil
}

type update struct {
	UpdateID      int64              `json:"update_id"`
	Message       *message           `json:"message"`
	EditedMessage *message           `json:"edited_message"`
	CallbackQuery *callbackQuery     `json:"callback_query"`
	MyChatMember  *chatMemberUpdated `json:"my_chat_member"`
}

type user struct {
	ID        int64  `json:"id"`
	FirstName string `json:"first_name"`
	LastName  string `json:"last_name"`
	Username  string `json:"username"`
	IsBot     bool   `json:"is_bot"`
}

func (u *user) display() string {
	if u == nil {
		return ""
	}
	if u.Username != "" {
		return u.Username
	}
	return strings.TrimSpace(u.FirstName + " " + u.LastName)
}

type chat struct {
	ID       int64  `json:"id"`
	Type     string `json:"type"`
	Title    string `json:"title"`
	Username string `json:"username"`
}

type photoSize struct {
	FileID   string `json:"file_id"`
	Width    int    `json:"width"`
	Height   int    `json:"height"`
	FileSize int64  `json:"file_size"`
}

type document struct {
	FileID   string `json:"file_id"`
	FileName string `json:"file_name"`
	MimeType string `json:"mime_type"`
	FileSize int64  `json:"file_size"`
}

type media struct {
	FileID   string `json:"file_id"`
	FileName string `json:"file_name"`
	MimeType string `json:"mime_type"`
	FileSize int64  `json:"file_size"`
	Duration int    `json:"duration"`
	Width    int    `json:"width"`
	Height   int    `json:"height"`
	Emoji    string `json:"emoji"`
}

type entity struct {
	Type   string `json:"type"`
	Offset int    `json:"offset"`
	Length int    `json:"length"`
	User   *user  `json:"user"`
}

type message struct {
	MessageID       int64       `json:"message_id"`
	Date            int64       `json:"date"`
	Chat            chat        `json:"chat"`
	From            *user       `json:"from"`
	Text            string      `json:"text"`
	Caption         string      `json:"caption"`
	Entities        []entity    `json:"entities"`
	CaptionEntities []entity    `json:"caption_entities"`
	Photo           []photoSize `json:"photo"`
	Document        *document   `json:"document"`
	Audio           *media      `json:"audio"`
	Voice           *media      `json:"voice"`
	Video           *media      `json:"video"`
	Animation       *media      `json:"animation"`
	Sticker         *media      `json:"sticker"`
	ReplyToMessage  *message    `json:"reply_to_message"`
	NewChatMembers  []user      `json:"new_chat_members"`
	LeftChatMember  *user       `json:"left_chat_member"`
}

type callbackQuery struct {
	ID      string   `json:"id"`
	From    *user    `json:"from"`
	Message *message `json:"message"`
	Data    string   `json:"data"`
}

type chatMemberUpdated struct {
	Chat          chat       `json:"chat"`
	From          *user      `json:"from"`
	NewChatMember chatMember `json:"new_chat_member"`
}

type chatMember struct {
	User   *user  `json:"user"`
	Status string `json:"status"`
}

// Decode 实现 transport.Codec。
func (a *Adapter) Decode(d transport.Delivery) (event.Event, error) {
	var u update
	if err := jsonx.Unmarshal(d.Raw.Payload, &u); err != nil {
		return event.Event{}, err
	}
	now := time.Now()
	ev := event.Event{
		Schema:     event.SchemaVersion,
		ID:         fmt.Sprintf("telegram:%d", u.UpdateID),
		DedupKey:   string(d.Receipt),
		Tenant:     a.cfg.Account.Tenant,
		Platform:   "telegram",
		Account:    a.cfg.Account.Account,
		ReceivedAt: now,
		Seq:        d.Seq,
	}
	if ev.DedupKey == "" {
		ev.DedupKey = event.MakeDedupKey(a.cfg.Account.Tenant, "telegram", a.cfg.Account.Account, "update", strconv.FormatInt(u.UpdateID, 10))
	}
	a.mu.Lock()
	botID := a.botID
	botUsername := a.botUsername
	a.mu.Unlock()
	switch {
	case u.Message != nil:
		fillMessage(&ev, u.Message, false, botID, botUsername)
	case u.EditedMessage != nil:
		fillMessage(&ev, u.EditedMessage, true, botID, botUsername)
	case u.CallbackQuery != nil:
		ev.Kind = event.KindInteraction
		if u.CallbackQuery.Message != nil {
			fillChat(&ev, u.CallbackQuery.Message.Chat)
			ev.NativeID = strconv.FormatInt(u.CallbackQuery.Message.MessageID, 10)
		}
		if u.CallbackQuery.From != nil {
			fillSender(&ev, *u.CallbackQuery.From)
		}
		if u.CallbackQuery.Data != "" {
			ev.Segments = []event.Segment{{Type: event.SegmentText, Text: u.CallbackQuery.Data}}
		}
		if u.CallbackQuery.ID != "" {
			a.putTicket(string(d.Receipt), u.CallbackQuery.ID)
		}
	case u.MyChatMember != nil:
		fillChat(&ev, u.MyChatMember.Chat)
		if u.MyChatMember.From != nil {
			fillSender(&ev, *u.MyChatMember.From)
		}
		if u.MyChatMember.NewChatMember.Status == "member" || u.MyChatMember.NewChatMember.Status == "administrator" {
			ev.Kind = event.KindBotAdded
		} else {
			ev.Kind = event.KindBotRemoved
		}
	default:
		return event.Event{}, errors.New("telegram: unsupported update")
	}
	if ev.OccurredAt.IsZero() {
		ev.OccurredAt = now
	}
	return ev, nil
}

func fillMessage(ev *event.Event, m *message, edited bool, botID int64, botUsername string) {
	fillChat(ev, m.Chat)
	if m.From != nil {
		fillSender(ev, *m.From)
	}
	ev.NativeID = strconv.FormatInt(m.MessageID, 10)
	ev.OccurredAt = time.Unix(m.Date, 0)
	text := m.Text
	entities := m.Entities
	if text == "" {
		text = m.Caption
		entities = m.CaptionEntities
	}
	originalText := text
	text = stripBotCommand(text, botUsername)
	switch {
	case edited:
		ev.Kind = event.KindMessageUpdate
		ev.Caps.Edited = true
	case len(m.NewChatMembers) > 0:
		ev.Kind = event.KindMemberJoin
		fillSender(ev, m.NewChatMembers[0])
	case m.LeftChatMember != nil:
		ev.Kind = event.KindMemberLeave
	case m.Chat.Type == "private":
		ev.Kind = event.KindPrivateMessage
	case m.Chat.Type == "channel":
		ev.Kind = event.KindGuildMessage
	default:
		ev.Kind = event.KindGroupMessage
	}
	if m.ReplyToMessage != nil {
		ev.Segments = append(ev.Segments, event.Segment{
			Type:      event.SegmentReply,
			ReplyToID: strconv.FormatInt(m.ReplyToMessage.MessageID, 10),
		})
	}
	if text != "" {
		ev.Caps.MentionAware = true
		ev.Caps.Mentions = parseMentions(originalText, entities, botID, botUsername)
		for _, mention := range ev.Caps.Mentions {
			if mention.IsSelf {
				ev.Caps.DirectedAtBot = true
			}
		}
		if ev.Kind == event.KindPrivateMessage {
			ev.Caps.DirectedAtBot = true
		}
		ev.Segments = append(ev.Segments, event.Segment{Type: event.SegmentText, Text: text})
	}
	if len(m.Photo) > 0 {
		largest := m.Photo[len(m.Photo)-1]
		ev.Segments = append(ev.Segments, event.Segment{
			Type: event.SegmentImage,
			Extra: map[string]jsonx.RawMessage{
				"telegram_file_id": jsonx.RawMessage(strconv.Quote(largest.FileID)),
			},
		})
	}
	if m.Document != nil {
		ev.Segments = append(ev.Segments, event.Segment{
			Type: event.SegmentFile,
			Name: m.Document.FileName,
			Size: m.Document.FileSize,
			MIME: m.Document.MimeType,
			Extra: map[string]jsonx.RawMessage{
				"telegram_file_id": jsonx.RawMessage(strconv.Quote(m.Document.FileID)),
			},
		})
	}
	if m.Audio != nil {
		ev.Segments = append(ev.Segments, mediaSegment(event.SegmentAudio, m.Audio))
	}
	if m.Voice != nil {
		ev.Segments = append(ev.Segments, mediaSegment(event.SegmentAudio, m.Voice))
	}
	if m.Video != nil {
		ev.Segments = append(ev.Segments, mediaSegment(event.SegmentVideo, m.Video))
	}
	if m.Animation != nil {
		ev.Segments = append(ev.Segments, mediaSegment(event.SegmentVideo, m.Animation))
	}
	if m.Sticker != nil {
		ev.Segments = append(ev.Segments, mediaSegment(event.SegmentImage, m.Sticker))
	}
	if edited {
		ev.Caps.CanEdit = true
	}
	ev.Caps.CanDelete = true
}

// stripBotCommand 只移除首个命令 token 上匹配的 @username 后缀，
// 其余参数（含换行、制表符与连续空白）按原始字节保留（#900）。
func stripBotCommand(text, username string) string {
	if username == "" || !strings.HasPrefix(text, "/") {
		return text
	}
	end := strings.IndexFunc(text, unicode.IsSpace)
	if end < 0 {
		end = len(text)
	}
	token := text[:end]
	suffix := "@" + username
	if len(token) <= len(suffix) || !strings.EqualFold(token[len(token)-len(suffix):], suffix) {
		return text
	}
	return token[:len(token)-len(suffix)] + text[end:]
}

func parseMentions(text string, entities []entity, botID int64, botUsername string) []event.User {
	var out []event.User
	for _, ent := range entities {
		switch ent.Type {
		case "mention":
			raw := utf16Slice(text, ent.Offset, ent.Length)
			if raw == "" {
				continue
			}
			isSelf := botUsername != "" && strings.EqualFold(raw, "@"+botUsername)
			// #373：Telegram 的 mention 实体只有 @username 文本，没有数值用户 ID。
			// 不能把 @username 冒充 event.User.ID，否则 /mute 等调用会拼出非法 user_id；
			// 保留 DisplayName 供展示，ID 留给 text_mention 或显式解析结果。
			out = append(out, event.User{DisplayName: raw, IsSelf: isSelf})
		case "text_mention":
			if ent.User == nil {
				continue
			}
			isSelf := ent.User.ID == botID || (botUsername != "" && strings.EqualFold(ent.User.Username, botUsername))
			out = append(out, event.User{ID: strconv.FormatInt(ent.User.ID, 10), DisplayName: ent.User.display(), IsSelf: isSelf})
		}
	}
	return out
}

func utf16Slice(text string, offset, length int) string {
	if offset < 0 || length <= 0 {
		return ""
	}
	units := utf16.Encode([]rune(text))
	if offset >= len(units) {
		return ""
	}
	// Clamp before adding offset+length so malicious or corrupt entity ranges
	// cannot overflow int and panic on slicing (#403).
	if length > len(units)-offset {
		length = len(units) - offset
	}
	return string(utf16.Decode(units[offset : offset+length]))
}

func mediaSegment(kind event.SegmentType, m *media) event.Segment {
	extra := map[string]jsonx.RawMessage{
		"telegram_file_id": jsonx.RawMessage(strconv.Quote(m.FileID)),
	}
	if m.MimeType != "" {
		extra["mime"] = jsonx.RawMessage(strconv.Quote(m.MimeType))
	}
	return event.Segment{
		Type:  kind,
		Name:  m.FileName,
		Size:  m.FileSize,
		MIME:  m.MimeType,
		Extra: extra,
	}
}

// ErrInvalidTarget 表示 Telegram 管制动作用户目标不是数值用户 ID（#373）。
var ErrInvalidTarget = errors.New("telegram: target must be a positive numeric user id")

func validateTelegramUserID(target string) error {
	id, err := strconv.ParseInt(strings.TrimSpace(target), 10, 64)
	if err != nil || id <= 0 {
		return fmt.Errorf("%w: %q", ErrInvalidTarget, target)
	}
	return nil
}

func fillChat(ev *event.Event, c chat) {
	ev.Chat.ID = strconv.FormatInt(c.ID, 10)
	ev.Chat.Name = c.Title
	if ev.Chat.Name == "" {
		ev.Chat.Name = c.Username
	}
	ev.Chat.IsGroup = c.Type == "group" || c.Type == "supergroup"
	ev.Chat.IsDM = c.Type == "private"
}

func fillSender(ev *event.Event, u user) {
	ev.Sender.ID = strconv.FormatInt(u.ID, 10)
	ev.Sender.DisplayName = u.display()
	ev.Sender.IsBot = u.IsBot
}

// Encode 实现 transport.Codec。
func (a *Adapter) Encode(e effect.Effect) (transport.RawCommand, error) {
	chatID := e.Chat.ID
	if chatID == "" {
		return transport.RawCommand{}, errors.New("telegram: chat id is required")
	}
	params := map[string]any{"chat_id": chatID}
	var method string
	switch e.Action {
	case effect.ActionSend:
		text := withEmbeds(textOf(e.Message.Segments), e.Message.Embeds)
		media, hasMedia := mediaOf(e.Message.Segments)
		if text == "" && !hasMedia {
			return transport.RawCommand{}, errors.New("telegram: empty message")
		}
		if hasMedia {
			field, methodName := mediaMethod(media.kind)
			if media.path != "" {
				method = methodName + "File"
				params[field+"_file"] = media.path
			} else {
				method = methodName
				params[field] = media.ref
			}
			if text != "" {
				params["caption"] = text
			}
		} else {
			method = "sendMessage"
			params["text"] = text
		}
		if reply := replyOf(e.Message.Segments); reply != "" {
			if id, err := strconv.ParseInt(reply, 10, 64); err == nil {
				params["reply_to_message_id"] = id
			} else {
				params["reply_to_message_id"] = reply
			}
		}
		if markup := inlineKeyboard(e.Message.Buttons); markup != nil {
			params["reply_markup"] = markup
		}
		if id := a.ticket(e.ReplyTo); id != "" {
			params["callback_query_id"] = id
		}
	case effect.ActionEdit:
		if e.Message.MessageID == "" {
			return transport.RawCommand{}, errors.New("telegram: edit requires message id")
		}
		method = "editMessageText"
		params["message_id"] = e.Message.MessageID
		params["text"] = textOf(e.Message.Segments)
	case effect.ActionDelete:
		if e.Message.MessageID == "" {
			return transport.RawCommand{}, errors.New("telegram: delete requires message id")
		}
		method = "deleteMessage"
		params["message_id"] = e.Message.MessageID
	case effect.ActionReact:
		if e.Message.MessageID == "" {
			return transport.RawCommand{}, errors.New("telegram: react requires message id")
		}
		method = "setMessageReaction"
		params["message_id"] = e.Message.MessageID
		if e.Message.ReactionRemove {
			// #369：Telegram 用空 reaction 数组移除机器人已有的回应。
			params["reaction"] = []map[string]any{}
		} else {
			emoji := strings.TrimSpace(textOf(e.Message.Segments))
			if emoji == "" {
				return transport.RawCommand{}, errors.New("telegram: react requires emoji")
			}
			params["reaction"] = []map[string]any{{"type": "emoji", "emoji": emoji}}
		}
	case effect.ActionMute:
		if !e.Chat.IsGroup {
			return transport.RawCommand{}, errors.New("telegram: mute requires group chat")
		}
		if e.Target == "" {
			return transport.RawCommand{}, errors.New("telegram: mute requires target")
		}
		// #373：Telegram user_id 必须是数值 ID；@username 不能直接进入
		// restrictChatMember/banChatMember，必须在编码阶段显式拒绝。
		if err := validateTelegramUserID(e.Target); err != nil {
			return transport.RawCommand{}, err
		}
		method = "restrictChatMember"
		params["user_id"] = strings.TrimSpace(e.Target)
		params["permissions"] = map[string]any{"can_send_messages": false}
		if e.Message.Duration > 0 {
			params["until_date"] = a.timeNow().Add(e.Message.Duration).Unix()
		}
	case effect.ActionKick:
		if !e.Chat.IsGroup {
			return transport.RawCommand{}, errors.New("telegram: kick requires group chat")
		}
		if e.Target == "" {
			return transport.RawCommand{}, errors.New("telegram: kick requires target")
		}
		if err := validateTelegramUserID(e.Target); err != nil {
			return transport.RawCommand{}, err
		}
		method = "banChatMember"
		params["user_id"] = strings.TrimSpace(e.Target)
		// #220: Telegram 把不带 until_date 的 banChatMember 视为永久封禁。
		// 用短时临时封禁模拟 kick：到期自动解封，用户可重新加入。
		// #169: --ban（Message.Ban）要求真正的封禁；没有时长时保持永久封禁。
		duration := e.Message.Duration
		switch {
		case e.Message.Ban && duration <= 0:
			// 永久封禁：不设置 until_date。
		case duration <= 0:
			params["until_date"] = a.timeNow().Add(time.Minute).Unix()
		default:
			params["until_date"] = a.timeNow().Add(duration).Unix()
		}
	default:
		return transport.RawCommand{}, fmt.Errorf("%w: telegram: unsupported action %s", transport.ErrNotSupported, e.Action)
	}
	payload, err := jsonx.Marshal(map[string]any{"method": method, "params": params})
	if err != nil {
		return transport.RawCommand{}, err
	}
	return transport.RawCommand{Account: a.cfg.Account, ChatID: chatID, Payload: payload}, nil
}

func textOf(segs []event.Segment) string {
	var b strings.Builder
	for _, s := range segs {
		switch s.Type {
		case event.SegmentText:
			b.WriteString(s.Text)
		case event.SegmentMention:
			if s.UserID != "" {
				b.WriteString("@" + s.UserID)
			}
		case event.SegmentMentionAll:
			b.WriteString("@all")
		}
	}
	return strings.TrimSpace(b.String())
}

type mediaRef struct {
	kind event.SegmentType
	ref  string
	path string
}

func mediaOf(segs []event.Segment) (mediaRef, bool) {
	for _, s := range segs {
		switch s.Type {
		case event.SegmentImage, event.SegmentAudio, event.SegmentVideo, event.SegmentFile:
		default:
			continue
		}
		m := mediaRef{kind: s.Type, ref: s.URL, path: event.SegmentFilePath(s)}
		if m.ref == "" {
			if raw, ok := s.Extra["telegram_file_id"]; ok {
				var id string
				if jsonx.Unmarshal(raw, &id) == nil {
					m.ref = id
				}
			}
		}
		if m.ref == "" && m.path == "" {
			continue
		}
		return m, true
	}
	return mediaRef{}, false
}

func mediaMethod(kind event.SegmentType) (field, method string) {
	switch kind {
	case event.SegmentImage:
		return "photo", "sendPhoto"
	case event.SegmentAudio:
		return "audio", "sendAudio"
	case event.SegmentVideo:
		return "video", "sendVideo"
	default:
		return "document", "sendDocument"
	}
}

func replyOf(segs []event.Segment) string {
	for _, s := range segs {
		if s.Type == event.SegmentReply {
			return s.ReplyToID
		}
	}
	return ""
}

func withEmbeds(text string, embeds []effect.Embed) string {
	if len(embeds) == 0 {
		return text
	}
	parts := []string{text}
	for _, e := range embeds {
		if e.Title != "" {
			parts = append(parts, "*"+e.Title+"*")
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
	return strings.TrimSpace(strings.Join(parts, "\n"))
}

func inlineKeyboard(buttons []effect.Button) map[string]any {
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
	keyboard := make([][]map[string]string, 0, len(rows))
	for _, r := range rows {
		items := make([]map[string]string, 0, len(r.list))
		for _, b := range r.list {
			label := b.Label
			if label == "" {
				label = b.ID
			}
			item := map[string]string{"text": label}
			if b.URL != "" {
				item["url"] = b.URL
			} else {
				item["callback_data"] = truncateBytes(b.ID, 64)
			}
			items = append(items, item)
		}
		keyboard = append(keyboard, items)
	}
	return map[string]any{"inline_keyboard": keyboard}
}

func truncateBytes(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max]
}

// Send 实现 transport.Sink。
func (a *Adapter) Send(ctx context.Context, cmd transport.RawCommand) (transport.Receipt, error) {
	var call struct {
		Method string         `json:"method"`
		Params map[string]any `json:"params"`
	}
	if err := jsonx.Unmarshal(cmd.Payload, &call); err != nil {
		return "", fmt.Errorf("telegram: decode command: %w", err)
	}
	if id, _ := call.Params["callback_query_id"].(string); id != "" {
		delete(call.Params, "callback_query_id")
		_ = a.call(ctx, "answerCallbackQuery", map[string]any{"callback_query_id": id}, nil)
	}
	if strings.HasSuffix(call.Method, "File") {
		return a.sendFile(ctx, call.Method, call.Params)
	}
	var result jsonx.RawMessage
	if err := a.call(ctx, call.Method, call.Params, &result); err != nil {
		return "", err
	}
	var msg struct {
		MessageID int64 `json:"message_id"`
	}
	if len(result) > 0 && result[0] == '{' {
		if err := jsonx.Unmarshal(result, &msg); err == nil && msg.MessageID != 0 {
			return transport.Receipt(strconv.FormatInt(msg.MessageID, 10)), nil
		}
	}
	return transport.Receipt("tg:ok"), nil
}

type apiResponse struct {
	OK          bool             `json:"ok"`
	Result      jsonx.RawMessage `json:"result"`
	ErrorCode   int              `json:"error_code"`
	Description string           `json:"description"`
	Parameters  struct {
		RetryAfter int `json:"retry_after"`
	} `json:"parameters"`
}

// apiError 保留 Telegram 业务错误码，供 #218 判断是否值得重试。
type apiError struct {
	Code        int
	Description string
}

// Error 实现 error。
func (e *apiError) Error() string {
	return fmt.Sprintf("telegram: api error %d: %s", e.Code, e.Description)
}

// transientPollError 判断 getUpdates 错误是否为瞬时故障（#218）。
// 401/403/400 等请求错误重试无意义；409（双轮询冲突）、429（限流）、
// 5xx 与网络/解码错误按瞬时故障处理。
func transientPollError(err error) bool {
	if _, ok := errors.AsType[*transport.RateLimitedError](err); ok {
		return true
	}
	if api, ok := errors.AsType[*apiError](err); ok {
		switch {
		case api.Code == http.StatusConflict,
			api.Code == http.StatusTooManyRequests,
			api.Code >= http.StatusInternalServerError:
			return true
		default:
			return false
		}
	}
	return true
}

// callbackTicketTTL 与 maxCallbackTickets 限定回调票据的生命周期与总量（#275）：
// 票据只在 callback_query 的短回复窗口内有用，过期或超限后由缓存淘汰，
// 避免长跑机器人在大量内联键盘交互后无界增长。
const (
	callbackTicketTTL  = 15 * time.Minute
	maxCallbackTickets = 1024
)

func (a *Adapter) putTicket(key, callbackID string) {
	a.tickets.Put(key, callbackID)
}

func (a *Adapter) ticket(key string) string {
	return a.tickets.Get(key)
}

// maxTelegramResponseBytes 是 Bot API 响应体读取上限。
const maxTelegramResponseBytes = 8 << 20

// redactedError 在保留底层错误链（便于 errors.Is/As）的同时，只暴露脱敏文本。
// Error() 不会再次格式化底层 *url.Error 中的完整 Bot API URL（#900）。
type redactedError struct {
	msg   string
	cause error
}

// Error 实现 error。
func (e *redactedError) Error() string { return e.msg }

// Unwrap 返回脱敏后的底层错误。
func (e *redactedError) Unwrap() error { return e.cause }

// redactTelegramText 抹掉 bot token、请求 endpoint 与 BaseURL，避免错误文本、
// 日志、健康状态与 DLQ 记录泄漏凭据（#900）。
func (a *Adapter) redactTelegramText(text string, extras ...string) string {
	if text == "" {
		return text
	}
	// 先替换完整 URL（可能包含 token），再兜底替换 token，避免残留 URL 片段。
	for _, secret := range extras {
		if secret != "" {
			text = strings.ReplaceAll(text, secret, "[REDACTED]")
		}
	}
	if a.cfg.BaseURL != "" {
		text = strings.ReplaceAll(text, a.cfg.BaseURL, "[REDACTED]")
	}
	if a.cfg.Token != "" {
		// 连同 Bot API 路径前缀一起替换，避免残留 /bot[REDACTED]/... 片段。
		text = strings.ReplaceAll(text, "/file/bot"+a.cfg.Token, "[REDACTED]")
		text = strings.ReplaceAll(text, "/bot"+a.cfg.Token, "[REDACTED]")
		text = strings.ReplaceAll(text, a.cfg.Token, "[REDACTED]")
	}
	return text
}

// redactError 在错误文本包含敏感信息时返回脱敏错误，否则原样返回以保留错误类型。
func (a *Adapter) redactError(err error, extras ...string) error {
	if err == nil {
		return nil
	}
	raw := err.Error()
	safe := a.redactTelegramText(raw, extras...)
	if safe == raw {
		return err
	}
	return &redactedError{msg: safe, cause: errors.New(safe)}
}

func (a *Adapter) endpoint(method string) string {
	return a.cfg.BaseURL + "/bot" + a.cfg.Token + "/" + method
}

// sanitizeRequestError 把请求执行错误转成脱敏错误：剥离 *url.Error 外壳，避免
// 其 URL 字段通过 Error()/errors.As 暴露，同时保留 context 取消/超时错误链。
func (a *Adapter) sanitizeRequestError(method, endpoint string, err error) error {
	if err == nil {
		return nil
	}
	cause := err
	if urlErr, ok := errors.AsType[*url.Error](err); ok {
		if urlErr.Err != nil {
			cause = urlErr.Err
		} else {
			cause = nil
		}
	}
	text := "request failed"
	if cause != nil {
		raw := cause.Error()
		text = a.redactTelegramText(raw, endpoint)
		if text != raw {
			// 底层文本也含敏感信息时替换为脱敏错误，避免 Unwrap 后再次泄漏。
			cause = errors.New(text)
		}
	}
	return &redactedError{
		msg:   fmt.Sprintf("telegram: %s request failed: %s", a.redactTelegramText(method, endpoint), text),
		cause: cause,
	}
}

// executeRequest 集中构造并执行 Telegram Bot API 请求，统一处理响应读取与
// 错误脱敏/分类（#900）。
func (a *Adapter) executeRequest(ctx context.Context, method, contentType string, body io.Reader) (*apiResponse, error) {
	endpoint := a.endpoint(method)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, body)
	if err != nil {
		return nil, a.sanitizeRequestError(method, endpoint, err)
	}
	req.Header.Set("Content-Type", contentType)
	resp, err := a.client.Do(req)
	if err != nil {
		return nil, a.sanitizeRequestError(method, endpoint, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxTelegramResponseBytes))
	if err != nil {
		return nil, a.sanitizeRequestError(method, endpoint, err)
	}
	return a.classifyAPIResponse(endpoint, resp.StatusCode, raw)
}

// classifyAPIResponse 是 call/sendFile 共用的 API 响应/错误分类器（#900）：
// 429 + retry_after 映射为 *transport.RateLimitedError，其余非 ok 响应保留
// Telegram error_code/description（非 JSON 错误也保留 HTTP 状态），并对描述脱敏。
func (a *Adapter) classifyAPIResponse(endpoint string, status int, raw []byte) (*apiResponse, error) {
	var api apiResponse
	if err := jsonx.Unmarshal(raw, &api); err != nil {
		// #267：非 JSON 的 4xx/5xx 响应也要保留 HTTP 错误码，避免永久鉴权失败
		// 被当成可重试的解码/网络错误。
		if status >= http.StatusBadRequest {
			description := strings.TrimSpace(string(raw))
			if description == "" {
				description = http.StatusText(status)
			}
			return nil, &apiError{Code: status, Description: a.redactTelegramText(description, endpoint)}
		}
		return nil, fmt.Errorf("telegram: decode response (status %d): %w", status, a.redactError(err, endpoint))
	}
	if !api.OK {
		code := api.ErrorCode
		if code == 0 {
			code = status
		}
		description := a.redactTelegramText(api.Description, endpoint)
		if code == http.StatusTooManyRequests && api.Parameters.RetryAfter > 0 {
			return nil, &transport.RateLimitedError{
				After:   time.Duration(api.Parameters.RetryAfter) * time.Second,
				Message: description,
			}
		}
		return nil, &apiError{Code: code, Description: description}
	}
	return &api, nil
}

func (a *Adapter) sendFile(ctx context.Context, method string, params map[string]any) (transport.Receipt, error) {
	field := strings.TrimSuffix(method, "File")
	field = strings.ToLower(strings.TrimPrefix(field, "send"))
	path, _ := params[field+"_file"].(string)
	if path == "" {
		return "", errors.New("telegram: missing file path")
	}
	delete(params, field+"_file")
	file, err := os.Open(path)
	if err != nil {
		return "", a.redactError(fmt.Errorf("telegram: open media: %w", err))
	}
	defer func() { _ = file.Close() }()
	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)
	if chatID, ok := params["chat_id"].(string); ok {
		_ = writer.WriteField("chat_id", chatID)
	}
	if caption, ok := params["caption"].(string); ok && caption != "" {
		_ = writer.WriteField("caption", caption)
	}
	if reply, ok := params["reply_to_message_id"]; ok {
		if s := fmt.Sprint(reply); s != "" && s != "<nil>" {
			_ = writer.WriteField("reply_to_message_id", s)
		}
	}
	if markup, ok := params["reply_markup"]; ok {
		if raw, err := jsonx.Marshal(markup); err == nil {
			_ = writer.WriteField("reply_markup", string(raw))
		}
	}
	part, err := writer.CreateFormFile(field, filepath.Base(path))
	if err != nil {
		return "", a.redactError(err)
	}
	if _, err := io.Copy(part, file); err != nil {
		return "", a.redactError(err)
	}
	if err := writer.Close(); err != nil {
		return "", a.redactError(err)
	}
	api, err := a.executeRequest(ctx, method, writer.FormDataContentType(), &buf)
	if err != nil {
		return "", err
	}
	var msg struct {
		MessageID int64 `json:"message_id"`
	}
	if len(api.Result) > 0 {
		_ = jsonx.Unmarshal(api.Result, &msg)
	}
	if msg.MessageID != 0 {
		return transport.Receipt(strconv.FormatInt(msg.MessageID, 10)), nil
	}
	return transport.Receipt("tg:ok"), nil
}

func (a *Adapter) call(ctx context.Context, method string, params any, out any) error {
	body := []byte("{}")
	if params != nil {
		raw, err := jsonx.Marshal(params)
		if err != nil {
			return a.redactError(err)
		}
		body = raw
	}
	api, err := a.executeRequest(ctx, method, "application/json", bytes.NewReader(body))
	if err != nil {
		return err
	}
	if out != nil && len(api.Result) > 0 {
		if err := jsonx.Unmarshal(api.Result, out); err != nil {
			return fmt.Errorf("telegram: decode result: %w", a.redactError(err, a.endpoint(method)))
		}
	}
	return nil
}

// APIURL 返回 getUpdates 的完整 URL，便于诊断。
func (a *Adapter) APIURL(method string) string {
	return a.cfg.BaseURL + "/bot<token>/" + url.PathEscape(method)
}

// ResolveMedia 通过 getFile 把 Telegram file_id 换成可下载 URL。
func (a *Adapter) ResolveMedia(ctx context.Context, fileID string) (string, error) {
	if fileID == "" {
		return "", errors.New("telegram: file id is required")
	}
	var out struct {
		FilePath string `json:"file_path"`
	}
	if err := a.call(ctx, "getFile", map[string]any{"file_id": fileID}, &out); err != nil {
		return "", err
	}
	if out.FilePath == "" {
		return "", errors.New("telegram: getFile returned no file_path")
	}
	return a.cfg.BaseURL + "/file/bot" + a.cfg.Token + "/" + out.FilePath, nil
}

// Capabilities 实现 transport.CapabilityReporter。
func (a *Adapter) Capabilities() transport.Capabilities {
	return transport.Capabilities{
		Actions:       transport.CapSend | transport.CapEdit | transport.CapDelete | transport.CapReact,
		MaxTextBytes:  4096,
		MaxMediaBytes: 50 << 20,
		MediaUpload:   true,
		MediaDownload: true,
		MultiMedia:    false,
		Buttons:       true,
	}
}

func (a *Adapter) timeNow() time.Time {
	if a.now != nil {
		return a.now()
	}
	return time.Now()
}
