// Package milky 是 v2 的 Milky（QQ）适配器：WS 事件 + HTTP API。
//
// 可选能力：群/成员/用户管理、历史消息、群文件目录（含文件夹与文件移动/
// 重命名）、合并转发发送与展开（get_forwarded_messages）；服务端没有对应
// action 时返回 transport.ErrNotSupported，见 files.go 与 forward.go。
package milky

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/internal/ttlmap"
	"github.com/KomeiDiSanXian/remilia/v2/internal/wskeep"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

const (
	// chatSceneTTL 与 maxChatScenes 限定历史查询学到的 chatID -> message_scene
	// 路由缓存（#908）。过期或容量淘汰后的裸 chatID 回落到默认 group 路由；
	// 显式 private:/group: 前缀仍然优先，不受缓存影响。
	chatSceneTTL  = 24 * time.Hour
	maxChatScenes = 4096
)

// Config 是 Milky 适配器配置。
type Config struct {
	Account identity.AccountRef
	// BaseURL 是 Milky HTTP 地址，如 http://127.0.0.1:3000。
	BaseURL string
	// AccessToken 可选。
	AccessToken string
	// HTTPClient 可选。
	HTTPClient *http.Client
	// ReconnectMin/Max 控制 WS 重连退避。
	ReconnectMin time.Duration
	ReconnectMax time.Duration
}

// Adapter 同时实现 transport.Source、Codec、Sink。
type Adapter struct {
	cfg    Config
	client *http.Client

	// #904：Recv/Connect/Close 的生命周期错误为 typed error：
	// ErrNotConnected（Connect 前）与 ErrClosed（已关闭/上下文结束）。
	mu           sync.Mutex
	conn         *wsConn
	events       chan transport.Delivery
	ctx          context.Context
	cancel       context.CancelFunc
	wg           sync.WaitGroup
	closed       bool
	connecting   bool
	reconnecting bool
	// #903：WS 保活/deadline 默认值；仅包内测试可覆盖。
	heartbeatInterval time.Duration
	heartbeatTimeout  time.Duration
	writeTimeout      time.Duration
	dialFn            func() (*wsConn, error)
	afterReadLoop     func()
	// selfID 是 get_login_info 返回的登录账号（#268），作为事件信封 self_id
	// 缺失时的兜底；两者都未知时无法判定 @ 机器人。
	selfID int64
	// chatScenes 记录从入站事件/历史响应学到的 chatID -> message_scene（#545）。
	// 裸 chatID 无法从数字本身区分群/好友，因此 GetMessage/GetHistory 对
	// 已知会话复用学到的 scene；未知会话默认 group 保持兼容。缓存有 TTL
	// 与容量上限（#908），长期运行不会随聊天数量无界增长。
	chatScenes *ttlmap.Cache
	// now 可在测试注入时钟以验证缓存过期；nil 时使用 time.Now（#908）。
	now func() time.Time
}

// ErrNotConnected 表示在 Connect 成功建立连接之前调用 Recv（#904）。
var ErrNotConnected = errors.New("milky: not connected")

// ErrClosed 表示适配器已关闭或连接上下文已结束（#904）。
var ErrClosed = errors.New("milky: closed")

// New 校验配置并创建适配器。
func New(cfg Config) (*Adapter, error) {
	if err := cfg.Account.Validate(); err != nil {
		return nil, err
	}
	if cfg.BaseURL == "" {
		cfg.BaseURL = "http://127.0.0.1:3000"
	}
	cfg.BaseURL = strings.TrimRight(cfg.BaseURL, "/")
	if cfg.ReconnectMin <= 0 {
		cfg.ReconnectMin = 3 * time.Second
	}
	if cfg.ReconnectMax <= 0 {
		cfg.ReconnectMax = time.Minute
	}
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	a := &Adapter{
		cfg:               cfg,
		client:            client,
		events:            make(chan transport.Delivery, 128),
		heartbeatInterval: wskeep.DefaultPingInterval,
		heartbeatTimeout:  wskeep.DefaultReadTimeout,
		writeTimeout:      wskeep.DefaultWriteTimeout,
	}
	a.chatScenes = ttlmap.New(chatSceneTTL, maxChatScenes, a.timeNow)
	return a, nil
}

func (a *Adapter) timeNow() time.Time {
	if a.now != nil {
		return a.now()
	}
	return time.Now()
}

type wsConn struct {
	conn wskeep.Conn
	mu   sync.Mutex
}

// Identity 实现 transport.Source。
func (a *Adapter) Identity() identity.AccountRef { return a.cfg.Account }

// Connect 校验 API 并连接 WS。
func (a *Adapter) Connect(parent context.Context) error {
	if parent == nil {
		parent = context.Background()
	}
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return ErrClosed
	}
	if a.conn != nil || a.connecting {
		a.mu.Unlock()
		return errors.New("milky: already connected")
	}
	// #904：Connect 串行化并先把生命周期上下文挂到适配器上；setup 调用
	// （get_login_info / dial）必须使用该上下文，而不是 context.Background()。
	a.connecting = true
	runCtx, cancel := context.WithCancel(parent)
	a.ctx, a.cancel = runCtx, cancel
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
	if err := runCtx.Err(); err != nil {
		return fail(fmt.Errorf("milky: get_login_info: %w", err))
	}
	var info struct {
		UserID int64 `json:"user_id"`
	}
	if err := a.call(runCtx, "get_login_info", nil, &info); err != nil {
		return fail(fmt.Errorf("milky: get_login_info: %w", err))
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
	a.selfID = info.UserID
	a.conn = conn
	a.connecting = false
	a.wg.Add(1)
	a.mu.Unlock()
	go a.readLoop(conn)
	return nil
}

func (a *Adapter) wsURL() string {
	base := a.cfg.BaseURL
	base = strings.Replace(base, "https://", "wss://", 1)
	base = strings.Replace(base, "http://", "ws://", 1)
	u := base + "/event"
	if a.cfg.AccessToken != "" {
		u += "?access_token=" + a.cfg.AccessToken
	}
	return u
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
		return nil, fmt.Errorf("milky: dial: %w", err)
	}
	return &wsConn{conn: raw}, nil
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
	// #904：Connect 之前 a.ctx 为 nil，直接 select a.ctx.Done() 会 panic；
	// 这里先在同一把锁下读取连接上下文和关闭状态，返回 typed 错误。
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

// Ack 是 no-op。
func (a *Adapter) Ack(context.Context, transport.Receipt) error { return nil }

// Nack 是 no-op。
func (a *Adapter) Nack(context.Context, transport.Receipt, error) error { return nil }

// Shard 表示 Milky 无分片。
func (a *Adapter) Shard() (int, int, bool) { return 0, 1, false }

// Limits 返回默认配额提示。
func (a *Adapter) Limits() transport.RateLimits { return transport.RateLimits{} }

// Close 关闭连接。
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
	a.mu.Unlock()
	if conn != nil {
		_ = conn.conn.Close()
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

type envelope struct {
	EventType string `json:"event_type"`
	Time      int64  `json:"time"`
	// SelfID 是接收事件的机器人账号 ID（#268）。判断 @ 是否指向机器人必须用它；
	// 旧实现拿 peer_id（群号）或昵称 "bot" 猜测，会把群号相同/昵称为 bot 的
	// 普通用户误判成机器人。
	SelfID int64            `json:"self_id"`
	Data   jsonx.RawMessage `json:"data"`
}

type incomingMessage struct {
	MessageScene string            `json:"message_scene"`
	PeerID       int64             `json:"peer_id"`
	MessageSeq   int64             `json:"message_seq"`
	SenderID     int64             `json:"sender_id"`
	Time         int64             `json:"time"`
	Segments     []incomingSegment `json:"segments"`
	Group        *struct {
		GroupName string `json:"group_name"`
	} `json:"group"`
	GroupMember *struct {
		Nickname string `json:"nickname"`
		Card     string `json:"card"`
		Role     string `json:"role"`
	} `json:"group_member"`
}

type incomingSegment struct {
	Type string `json:"type"`
	Data struct {
		Text       string `json:"text"`
		UserID     int64  `json:"user_id"`
		Name       string `json:"name"`
		MessageSeq int64  `json:"message_seq"`
		ResourceID string `json:"resource_id"`
		TempURL    string `json:"temp_url"`
		FaceID     string `json:"face_id"`
		EmojiID    string `json:"emoji_id"`
		FileName   string `json:"file_name"`
		FileSize   int64  `json:"file_size"`
	} `json:"data"`
}

// eventIdentity 是 Milky 非消息事件可携带的标识字段（#273）。不同事件类型的
// data 结构不同，按字段名宽松解析即可：缺失字段为 0，重复投递仍然稳定。
type eventIdentity struct {
	PeerID     int64  `json:"peer_id"`
	GroupID    int64  `json:"group_id"`
	UserID     int64  `json:"user_id"`
	SenderID   int64  `json:"sender_id"`
	OperatorID int64  `json:"operator_id"`
	MessageSeq int64  `json:"message_seq"`
	RequestID  string `json:"request_id"`
	Flag       string `json:"flag"`
}

// nativeID 返回事件的原生键（#273）：message_receive 用 message_seq；
// 其余事件用 event_type + time + 事件标识字段组合，避免同一秒内的两次撤回
// （message_seq 不同）或不同成员变动的 receipt 碰撞。相同载荷重投得到同一键。
func nativeID(env envelope) string {
	if env.EventType == "message_receive" {
		var msg incomingMessage
		if jsonx.Unmarshal(env.Data, &msg) == nil && msg.MessageSeq != 0 {
			return strconv.FormatInt(msg.MessageSeq, 10)
		}
	}
	var id eventIdentity
	_ = jsonx.Unmarshal(env.Data, &id)
	if id.PeerID != 0 || id.GroupID != 0 || id.UserID != 0 || id.SenderID != 0 ||
		id.OperatorID != 0 || id.MessageSeq != 0 || id.RequestID != "" || id.Flag != "" {
		return fmt.Sprintf("%s/%d/%d/%d/%d/%d/%d/%d/%s/%s", env.EventType, env.Time,
			id.PeerID, id.GroupID, id.UserID, id.SenderID, id.OperatorID, id.MessageSeq,
			id.RequestID, id.Flag)
	}
	return fmt.Sprintf("%s/%d", env.EventType, env.Time)
}

func (a *Adapter) parseDelivery(data []byte) (transport.Delivery, error) {
	var env envelope
	if err := jsonx.Unmarshal(data, &env); err != nil {
		return transport.Delivery{}, err
	}
	native := nativeID(env)
	if native == "" {
		return transport.Delivery{}, errors.New("milky: missing native id")
	}
	receipt := event.MakeDedupKey(a.cfg.Account.Tenant, "milky", a.cfg.Account.Account, a.chatFor(env), native)
	return transport.Delivery{
		Receipt: transport.Receipt(receipt),
		Raw:     transport.RawEvent{Payload: data},
	}, nil
}

func (a *Adapter) chatFor(env envelope) string {
	if env.EventType == "message_receive" {
		var msg incomingMessage
		if jsonx.Unmarshal(env.Data, &msg) == nil {
			return strconv.FormatInt(msg.PeerID, 10)
		}
	}
	var msg incomingMessage
	_ = jsonx.Unmarshal(env.Data, &msg)
	if msg.PeerID != 0 {
		return strconv.FormatInt(msg.PeerID, 10)
	}
	return "milky/" + env.EventType
}

// Decode 实现 transport.Codec。
func (a *Adapter) Decode(d transport.Delivery) (event.Event, error) {
	var env envelope
	if err := jsonx.Unmarshal(d.Raw.Payload, &env); err != nil {
		return event.Event{}, err
	}
	now := time.Now()
	native := nativeID(env)
	ev := event.Event{
		Schema:     event.SchemaVersion,
		ID:         "milky:" + native,
		DedupKey:   string(d.Receipt),
		NativeID:   native,
		Tenant:     a.cfg.Account.Tenant,
		Platform:   "milky",
		Account:    a.cfg.Account.Account,
		ReceivedAt: now,
		Seq:        d.Seq,
	}
	if ev.DedupKey == "" {
		ev.DedupKey = event.MakeDedupKey(a.cfg.Account.Tenant, "milky", a.cfg.Account.Account, a.chatFor(env), native)
	}
	occurred := time.Unix(env.Time, 0)
	if env.Time == 0 {
		occurred = now
	}
	ev.OccurredAt = occurred

	switch env.EventType {
	case "message_receive":
		var msg incomingMessage
		if err := jsonx.Unmarshal(env.Data, &msg); err != nil {
			return event.Event{}, err
		}
		ev.NativeID = strconv.FormatInt(msg.MessageSeq, 10)
		// #201：同一秒内到达的多条消息仅用 event_type+time 会得到相同事件 ID，
		// 导致效果 ID、消息日志和审计链路互相覆盖。message_receive 改用
		// peer_id + message_seq 作为稳定且唯一的事件 ID；NativeID 仍保留 message_seq。
		ev.ID = fmt.Sprintf("milky:%s:%d:%s", env.EventType, msg.PeerID, ev.NativeID)
		ev.Chat.ID = strconv.FormatInt(msg.PeerID, 10)
		ev.Chat.IsGroup = msg.MessageScene == "group"
		ev.Chat.IsDM = msg.MessageScene == "friend" || msg.MessageScene == "temp"
		a.rememberChatScene(ev.Chat.ID, ev.Chat.IsGroup, msg.MessageScene)
		if ev.Chat.IsGroup {
			ev.Kind = event.KindGroupMessage
		} else {
			ev.Kind = event.KindPrivateMessage
		}
		if msg.Group != nil {
			ev.Chat.Name = msg.Group.GroupName
		}
		ev.Sender.ID = strconv.FormatInt(msg.SenderID, 10)
		if msg.GroupMember != nil {
			ev.Sender.DisplayName = firstNonEmpty(msg.GroupMember.Card, msg.GroupMember.Nickname)
			ev.Sender.GroupRole = role(msg.GroupMember.Role)
		}
		if !ev.Chat.IsGroup {
			ev.Caps.DirectedAtBot = true
		}
		// #268：mention 段必须回填 Caps.Mentions/MentionAware，moderation 的
		// `/mute @user 15m` 依赖它解析目标；DirectedAtBot 只认 self_id。
		selfID := a.selfIDFor(env.SelfID)
		ev.Caps.MentionAware = true
		for _, seg := range msg.Segments {
			switch seg.Type {
			case "text":
				ev.Segments = append(ev.Segments, event.Segment{Type: event.SegmentText, Text: seg.Data.Text})
			case "mention":
				id := strconv.FormatInt(seg.Data.UserID, 10)
				ev.Segments = append(ev.Segments, event.Segment{Type: event.SegmentMention, UserID: id, Name: seg.Data.Name})
				mention := event.User{ID: id, DisplayName: seg.Data.Name}
				if selfID != 0 && seg.Data.UserID == selfID {
					mention.IsSelf = true
					ev.Caps.DirectedAtBot = true
				}
				ev.Caps.Mentions = append(ev.Caps.Mentions, mention)
			case "mention_all":
				ev.Segments = append(ev.Segments, event.Segment{Type: event.SegmentMentionAll})
			case "face":
				ev.Segments = append(ev.Segments, event.Segment{Type: event.SegmentFace, FaceID: seg.Data.FaceID})
			case "market_face":
				ev.Segments = append(ev.Segments, event.Segment{Type: event.SegmentFace, FaceID: firstNonEmpty(seg.Data.EmojiID, seg.Data.FaceID)})
			case "reply":
				ev.Segments = append(ev.Segments, event.Segment{Type: event.SegmentReply, ReplyToID: strconv.FormatInt(seg.Data.MessageSeq, 10)})
			case "image":
				ev.Segments = append(ev.Segments, event.Segment{Type: event.SegmentImage, URL: firstNonEmpty(seg.Data.TempURL, seg.Data.ResourceID)})
			case "record":
				ev.Segments = append(ev.Segments, event.Segment{Type: event.SegmentAudio, URL: firstNonEmpty(seg.Data.TempURL, seg.Data.ResourceID)})
			case "video":
				ev.Segments = append(ev.Segments, event.Segment{Type: event.SegmentVideo, URL: firstNonEmpty(seg.Data.TempURL, seg.Data.ResourceID)})
			case "file":
				ev.Segments = append(ev.Segments, event.Segment{Type: event.SegmentFile, Name: firstNonEmpty(seg.Data.FileName, seg.Data.Name), Size: seg.Data.FileSize, URL: firstNonEmpty(seg.Data.TempURL, seg.Data.ResourceID)})
			}
		}
	case "message_recall":
		ev.Kind = event.KindMessageDelete
	case "group_member_increase":
		ev.Kind = event.KindMemberJoin
	case "group_member_decrease":
		ev.Kind = event.KindMemberLeave
	case "group_admin_change", "group_mute", "group_whole_mute":
		ev.Kind = event.KindMemberUpdate
	case "friend_request", "group_join_request", "group_invitation", "group_invited_join_request":
		ev.Kind = event.KindRequest
	case "bot_offline":
		ev.Kind = event.KindSystem
	default:
		ev.Kind = event.KindNotice
	}
	var raw incomingMessage
	if jsonx.Unmarshal(env.Data, &raw) == nil && raw.PeerID != 0 {
		ev.Chat.ID = strconv.FormatInt(raw.PeerID, 10)
		ev.Chat.IsGroup = raw.MessageScene == "group"
		ev.Chat.IsDM = raw.MessageScene == "friend" || raw.MessageScene == "temp"
	}
	// #374：群通知（成员进出/管理变更/禁言/撤回）没有 message_receive 的
	// peer_id，但 data 携带 group_id 与 user_id/sender_id/operator_id。不能
	// 退回合成会话，否则 IsGroup 永远为 false 且插件无法区分目标群/成员。
	if env.EventType != "message_receive" {
		var id eventIdentity
		if jsonx.Unmarshal(env.Data, &id) == nil {
			if id.GroupID != 0 {
				ev.Chat.ID = strconv.FormatInt(id.GroupID, 10)
				ev.Chat.IsGroup = true
				ev.Chat.IsDM = false
			}
			if ev.Chat.ID == "" && id.PeerID != 0 {
				ev.Chat.ID = strconv.FormatInt(id.PeerID, 10)
			}
			if strings.HasPrefix(env.EventType, "group_") && ev.Chat.ID != "" {
				ev.Chat.IsGroup = true
				ev.Chat.IsDM = false
			}
			if ev.Chat.ID != "" && ev.Chat.IsGroup {
				ev.Chat.IsDM = false
			}
			// 优先直接发送者，其次成员 user_id，最后操作者 operator_id。
			actor := id.SenderID
			if actor == 0 {
				actor = id.UserID
			}
			if actor == 0 {
				actor = id.OperatorID
			}
			if actor != 0 {
				ev.Sender.ID = strconv.FormatInt(actor, 10)
			}
		}
	}
	if ev.Chat.ID == "" {
		ev.Chat.ID = "milky/" + env.EventType
	}
	return ev, nil
}

// Encode 实现 transport.Codec。
func (a *Adapter) Encode(e effect.Effect) (transport.RawCommand, error) {
	params := map[string]any{}
	var method string
	switch e.Action {
	case effect.ActionSend:
		files := fileSegments(e.Message.Segments)
		var msg []map[string]any
		if len(e.Message.Forward) > 0 {
			// 合并转发优先：Milky 用 forward 消息段承载，不再发普通文本。
			forward, err := encodeForwardSegment(e.Message.Forward)
			if err != nil {
				return transport.RawCommand{}, err
			}
			msg = []map[string]any{forward}
		} else {
			var err error
			msg, err = encodeSegments(withEmbeds(e.Message))
			if err != nil {
				return transport.RawCommand{}, err
			}
		}
		if len(msg) == 0 && len(files) == 0 {
			return transport.RawCommand{}, errors.New("milky: empty message")
		}
		if e.Chat.IsGroup {
			method = "send_group_message"
			params["group_id"] = e.Chat.ID
		} else {
			method = "send_private_message"
			params["user_id"] = e.Chat.ID
		}
		if len(msg) > 0 {
			params["message"] = msg
		}
		if len(files) > 0 {
			if len(msg) == 0 {
				method = "send_files"
			}
			params["files"] = files
		}
	case effect.ActionDelete:
		if e.Message.MessageID == "" {
			return transport.RawCommand{}, errors.New("milky: delete requires message id")
		}
		if e.Chat.IsGroup {
			method = "recall_group_message"
			params["group_id"] = e.Chat.ID
		} else {
			method = "recall_private_message"
			params["user_id"] = e.Chat.ID
		}
		params["message_seq"] = e.Message.MessageID
	case effect.ActionReact:
		if !e.Chat.IsGroup || e.Message.MessageID == "" {
			return transport.RawCommand{}, errors.New("milky: react requires group chat and message id")
		}
		method = "send_group_message_reaction"
		params["group_id"] = e.Chat.ID
		params["message_seq"] = e.Message.MessageID
		reaction, kind := reactionOf(e.Message.Segments)
		if reaction == "" {
			return transport.RawCommand{}, errors.New("milky: react requires emoji")
		}
		params["reaction"] = reaction
		params["reaction_type"] = kind
		// #369：ReactionRemove 必须编码为移除，不能静默变成添加。
		params["is_add"] = !e.Message.ReactionRemove
	default:
		return transport.RawCommand{}, fmt.Errorf("%w: milky: unsupported action %s", transport.ErrNotSupported, e.Action)
	}
	payload, err := jsonx.Marshal(map[string]any{"method": method, "params": params})
	if err != nil {
		return transport.RawCommand{}, err
	}
	return transport.RawCommand{Account: a.cfg.Account, ChatID: e.Chat.ID, Payload: payload}, nil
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
	}
	if len(parts) == 0 {
		return msg.Segments
	}
	segs := append([]event.Segment(nil), msg.Segments...)
	segs = append(segs, event.Segment{Type: event.SegmentText, Text: strings.Join(parts, "\n")})
	return segs
}

func fileSegments(segs []event.Segment) []map[string]string {
	var out []map[string]string
	for _, s := range segs {
		if s.Type != event.SegmentFile {
			continue
		}
		f := map[string]string{"name": s.Name}
		if s.URL != "" {
			f["url"] = s.URL
		} else if path := event.SegmentFilePath(s); path != "" {
			f["path"] = path
		} else {
			continue
		}
		out = append(out, f)
	}
	return out
}

func reactionOf(segs []event.Segment) (string, string) {
	for _, s := range segs {
		if s.Type == event.SegmentText {
			text := strings.TrimSpace(s.Text)
			if text == "" {
				continue
			}
			if isDigits(text) {
				return text, "face"
			}
			return text, "emoji"
		}
		if s.Type == event.SegmentFace {
			return firstNonEmpty(s.FaceID, s.Name), "face"
		}
	}
	return "", "emoji"
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func encodeSegments(segs []event.Segment) ([]map[string]any, error) {
	out := make([]map[string]any, 0, len(segs))
	for _, s := range segs {
		switch s.Type {
		case event.SegmentText:
			out = append(out, map[string]any{"type": "text", "data": map[string]any{"text": s.Text}})
		case event.SegmentMention:
			out = append(out, map[string]any{"type": "mention", "data": map[string]any{"user_id": s.UserID}})
		case event.SegmentMentionAll:
			out = append(out, map[string]any{"type": "mention_all", "data": map[string]any{}})
		case event.SegmentFace:
			out = append(out, map[string]any{"type": "face", "data": map[string]any{"face_id": s.FaceID}})
		case event.SegmentImage, event.SegmentAudio, event.SegmentVideo:
			// #593：Milky 发送消息段的图片/语音/视频使用 uri（支持 http(s)://、
			// file://、base64://），没有 resource_id 字段。本地 file_path 必须
			// 在编码阶段读取并转成 base64://；缺失/不可读/超限直接报错，不能
			// 静默生成空字段。
			uri, err := mediaSegmentURI(s)
			if err != nil {
				return nil, err
			}
			segType := "image"
			switch s.Type {
			case event.SegmentAudio:
				segType = "record"
			case event.SegmentVideo:
				segType = "video"
			}
			out = append(out, map[string]any{"type": segType, "data": map[string]any{"uri": uri}})
		case event.SegmentReply:
			out = append(out, map[string]any{"type": "reply", "data": map[string]any{"message_seq": s.ReplyToID}})
		case event.SegmentFile:
			// 文件必须走 upload_*_file，不能放进消息段。
		default:
			// #908：未支持的段（如 forward）必须显式失败，不能返回空切片导致
			// Encode 静默丢弃已编码的文本/文件或以空消息错误掩盖。
			return nil, fmt.Errorf("%w: milky: unsupported segment %s", transport.ErrNotSupported, s.Type)
		}
	}
	return out, nil
}

const milkyMaxMediaBytes int64 = 100 << 20

// mediaSegmentURI 把图片/语音/视频段解析为 Milky uri。
//
// 本地 file_path 优先于 URL（与共享媒体约定一致），读取时按 MaxMediaBytes
// 有界读取并拒绝目录/空文件/畸形路径；错误必须在 Encode 阶段暴露，避免空 uri
// 被写入 outbox 后反复重试失败。
func mediaSegmentURI(s event.Segment) (string, error) {
	path, hasPath, err := segmentLocalFilePath(s)
	if err != nil {
		return "", err
	}
	if hasPath {
		raw, err := readLocalMedia(path, s.Type, milkyMaxMediaBytes)
		if err != nil {
			return "", err
		}
		return milkyBase64Prefix + base64.StdEncoding.EncodeToString(raw), nil
	}
	if strings.TrimSpace(s.URL) != "" {
		return s.URL, nil
	}
	return "", fmt.Errorf("milky: %s segment requires url or file_path", s.Type)
}

// segmentLocalFilePath 严格解析 Segment.Extra["file_path"]：区分未声明与
// 声明了但为空/非法，后者必须返回错误而不是当作无本地文件（#593）。
func segmentLocalFilePath(s event.Segment) (string, bool, error) {
	raw, ok := s.Extra["file_path"]
	if !ok {
		return "", false, nil
	}
	var path string
	if err := jsonx.Unmarshal(raw, &path); err != nil {
		return "", true, fmt.Errorf("milky: invalid file_path in %s segment: %w", s.Type, err)
	}
	if strings.TrimSpace(path) == "" {
		return "", true, fmt.Errorf("milky: %s segment has empty file_path", s.Type)
	}
	if event.SegmentFilePath(s) == "" {
		return "", true, fmt.Errorf("milky: invalid file_path in %s segment", s.Type)
	}
	return path, true, nil
}

func readLocalMedia(path string, kind event.SegmentType, maxBytes int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("milky: open local %s file %q: %w", kind, path, err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("milky: stat local %s file %q: %w", kind, path, err)
	}
	if info.IsDir() {
		return nil, fmt.Errorf("milky: local %s path %q is a directory", kind, path)
	}
	if info.Mode().IsRegular() && info.Size() > maxBytes {
		return nil, fmt.Errorf("milky: local %s file %q exceeds %d bytes", kind, path, maxBytes)
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("milky: read local %s file %q: %w", kind, path, err)
	}
	if len(raw) == 0 {
		return nil, fmt.Errorf("milky: local %s file %q is empty", kind, path)
	}
	if int64(len(raw)) > maxBytes {
		return nil, fmt.Errorf("milky: local %s file %q exceeds %d bytes", kind, path, maxBytes)
	}
	return raw, nil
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
	if files, ok := call.Params["files"].([]any); ok && len(files) > 0 {
		delete(call.Params, "files")
		if err := a.uploadFiles(ctx, call.Method, call.Params, files); err != nil {
			return "", err
		}
	}
	if call.Method == "send_files" {
		return transport.Receipt("milky:ok"), nil
	}
	var out struct {
		MessageSeq int64 `json:"message_seq"`
	}
	if err := a.call(ctx, call.Method, call.Params, &out); err != nil {
		return "", err
	}
	if out.MessageSeq != 0 {
		return transport.Receipt(strconv.FormatInt(out.MessageSeq, 10)), nil
	}
	return transport.Receipt("milky:ok"), nil
}

func (a *Adapter) uploadFiles(ctx context.Context, method string, params map[string]any, files []any) error {
	groupID, _ := params["group_id"].(string)
	userID, _ := params["user_id"].(string)
	for _, item := range files {
		file, ok := item.(map[string]any)
		if !ok {
			continue
		}
		name, _ := file["name"].(string)
		if name == "" {
			name = "file"
		}
		uri, _ := file["url"].(string)
		if uri == "" {
			if path, _ := file["path"].(string); path != "" {
				raw, err := os.ReadFile(path)
				if err != nil {
					return fmt.Errorf("milky: read file: %w", err)
				}
				uri = "base64://" + base64.StdEncoding.EncodeToString(raw)
			}
		}
		if uri == "" {
			return errors.New("milky: file requires url or file_path")
		}
		payload := map[string]any{"file_uri": uri, "file_name": name}
		endpoint := "upload_private_file"
		if groupID != "" {
			endpoint = "upload_group_file"
			payload["group_id"] = groupID
		} else {
			payload["user_id"] = userID
		}
		if err := a.call(ctx, endpoint, payload, nil); err != nil {
			return err
		}
	}
	return nil
}

func (a *Adapter) call(ctx context.Context, endpoint string, input, output any) error {
	body := []byte("{}")
	if input != nil {
		raw, err := jsonx.Marshal(input)
		if err != nil {
			return err
		}
		body = raw
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.cfg.BaseURL+"/api/"+endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if a.cfg.AccessToken != "" {
		req.Header.Set("Authorization", "Bearer "+a.cfg.AccessToken)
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
	var apiResp struct {
		Status  string           `json:"status"`
		Retcode int              `json:"retcode"`
		Message string           `json:"message"`
		Data    jsonx.RawMessage `json:"data"`
	}
	if resp.StatusCode >= 300 {
		// 服务端不认识该 action 时常以 404/501 返回非 JSON 正文；保留状态码
		// 让 apiError 判定为 ErrNotSupported。
		_ = jsonx.Unmarshal(raw, &apiResp)
		return &apiError{
			endpoint: endpoint,
			status:   resp.StatusCode,
			retcode:  apiResp.Retcode,
			message:  firstNonEmpty(apiResp.Message, shortBody(raw)),
		}
	}
	if err := jsonx.Unmarshal(raw, &apiResp); err != nil {
		return fmt.Errorf("milky: decode response: %w", err)
	}
	if apiResp.Status != "ok" || apiResp.Retcode != 0 {
		return &apiError{endpoint: endpoint, retcode: apiResp.Retcode, message: apiResp.Message}
	}
	if output != nil && len(apiResp.Data) > 0 {
		if err := jsonx.Unmarshal(apiResp.Data, output); err != nil {
			return fmt.Errorf("milky: decode data: %w", err)
		}
	}
	return nil
}

// apiError 是 Milky HTTP API 的失败响应。
//
// 当错误表示“服务端不认识这个 action”（HTTP 404/501，或 retcode/文案明确说
// 不支持）时，Unwrap 返回 transport.ErrNotSupported，调用方用 errors.Is 做
// 能力降级；这与 OneBot 适配器的错误语义一致。
type apiError struct {
	endpoint string
	status   int
	retcode  int
	message  string
}

func (e *apiError) Error() string {
	switch {
	case e.status != 0 && e.message != "":
		return fmt.Sprintf("milky: %s: http %d: %s", e.endpoint, e.status, e.message)
	case e.status != 0:
		return fmt.Sprintf("milky: %s: http %d", e.endpoint, e.status)
	case e.message != "":
		return fmt.Sprintf("milky: %s: %d %s", e.endpoint, e.retcode, e.message)
	default:
		return fmt.Sprintf("milky: %s: %d", e.endpoint, e.retcode)
	}
}

// Unwrap 对“不支持该 action”的错误返回 transport.ErrNotSupported。
func (e *apiError) Unwrap() error {
	if e.status == http.StatusNotFound || e.status == http.StatusNotImplemented {
		return transport.ErrNotSupported
	}
	if isUnsupportedAPI(e.retcode, e.message) {
		return transport.ErrNotSupported
	}
	return nil
}

// isUnsupportedAPI 判断 retcode/文案是否表示服务端没有实现该 API。
func isUnsupportedAPI(retcode int, message string) bool {
	if retcode == 1404 || retcode == 404 {
		return true
	}
	lower := strings.ToLower(message)
	for _, needle := range []string{"unsupported", "not implemented", "no such action", "unknown action"} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	for _, needle := range []string{"不支持", "未实现", "未知动作"} {
		if strings.Contains(message, needle) {
			return true
		}
	}
	return false
}

// shortBody 把非 JSON 错误正文截断到可读长度。
func shortBody(raw []byte) string {
	s := strings.TrimSpace(string(raw))
	if len(s) > 200 {
		return s[:200] + "…"
	}
	return s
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

// selfIDFor 返回机器人自身账号 ID（#268）：事件信封的 self_id 优先，
// 缺失时退回 Connect 时 get_login_info 的结果；都未知返回 0。
func (a *Adapter) selfIDFor(envelopeSelfID int64) int64 {
	if envelopeSelfID != 0 {
		return envelopeSelfID
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.selfID
}

// Capabilities 实现 transport.CapabilityReporter。
func (a *Adapter) Capabilities() transport.Capabilities {
	return transport.Capabilities{
		Actions:       transport.CapSend | transport.CapDelete | transport.CapReact,
		MaxTextBytes:  4500,
		MaxMediaBytes: milkyMaxMediaBytes,
		MediaUpload:   true,
		MediaDownload: true,
		// Milky 用 forward 消息段发送合并转发，没有独立 action。
		Forward: true,
		// 群文件/文件夹/移动重命名见 files.go。
		GroupFiles:   true,
		GroupFolders: true,
	}
}
