package wechat

// ws.go 实现企业微信智能机器人的长连接传输。
//
// 协议是一根 WebSocket 上跑 JSON 帧：{cmd, headers:{req_id}, body}。服务端推送
// aibot_msg_callback / aibot_event_callback，开发者用同一结构发请求，并靠
// headers.req_id 关联回执——回执帧的 cmd 可能为空，因此只能按 req_id 匹配。
//
// 两条硬约束：
//  1. 同一 BotID 只允许一条长连接，新连接订阅成功会踢掉旧连接；
//  2. 服务端要求 30s 心跳，心跳失败必须主动关闭连接，否则读循环会一直阻塞。

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

const (
	cmdSubscribe      = "aibot_subscribe"
	cmdPing           = "ping"
	cmdRespondMsg     = "aibot_respond_msg"
	cmdSendMsg        = "aibot_send_msg"
	cmdUploadInit     = "aibot_upload_media_init"
	cmdUploadChunk    = "aibot_upload_media_chunk"
	cmdUploadFinish   = "aibot_upload_media_finish"
	cmdCallback       = "aibot_msg_callback"
	cmdEventCallback  = "aibot_event_callback"
	pingInterval      = 30 * time.Second
	heartbeatTimeout  = 75 * time.Second
	maxFrameBytes     = 16 << 20
	subscribeTimeout  = 15 * time.Second
	defaultWSEndpoint = "wss://openws.work.weixin.qq.com"
	defaultDial       = 10 * time.Second
	defaultRequest    = 15 * time.Second
	healthyConn       = 60 * time.Second
	maxReconnectDelay = 60 * time.Second
)

// Frame 是长连接的基础帧，上下行共用。
type Frame struct {
	Cmd     string           `json:"cmd,omitempty"`
	Headers FrameHeaders     `json:"headers"`
	Body    jsonx.RawMessage `json:"body,omitempty"`
	ErrCode *int             `json:"errcode,omitempty"`
	ErrMsg  string           `json:"errmsg,omitempty"`
}

// FrameHeaders 携带请求关联键与消息标识。
type FrameHeaders struct {
	ReqID  string `json:"req_id,omitempty"`
	ChatID string `json:"chat_id,omitempty"`
	MsgID  string `json:"msg_id,omitempty"`
}

func (f *Frame) ok() bool { return f.ErrCode == nil || *f.ErrCode == 0 }

func (f *Frame) errorCode() int {
	if f.ErrCode == nil {
		return 0
	}
	return *f.ErrCode
}

type frameError struct {
	cmd  string
	code int
	msg  string
}

func (e *frameError) Error() string {
	return fmt.Sprintf("wechat: %s rejected: errcode=%d errmsg=%s", e.cmd, e.code, e.msg)
}

type wsClient struct {
	cfg     Config
	conn    *websocket.Conn
	writeMu sync.Mutex

	mu      sync.Mutex
	pending map[string]chan *Frame
	// #904：同一 req_id 的请求（尤其是并发被动回复/流式刷新）必须串行等待
	// 平台回执，否则后注册的 waiter 会覆盖先注册的 waiter，造成超时/错配。
	pendingKeys map[string]*pendingKey
	// onReplyWait 仅供包内测试在 waiter 进入串行队列时同步；生产为 nil。
	onReplyWait func(reqID string)

	onEvent func(reqID string, body jsonx.RawMessage)

	closed chan struct{}
	once   sync.Once
}

// pendingKey 是同一 req_id 的引用计数串行闸门：token 容量 1，refs 保护在
// wsClient.mu 下；最后一个等待者退出后删除 map 项，避免长期运行无界增长。
type pendingKey struct {
	token chan struct{}
	refs  int
}

func newWSClient(cfg Config, onEvent func(string, jsonx.RawMessage)) *wsClient {
	return &wsClient{
		cfg:         cfg,
		pending:     make(map[string]chan *Frame),
		pendingKeys: make(map[string]*pendingKey),
		onEvent:     onEvent,
		closed:      make(chan struct{}),
	}
}

func (c *wsClient) dial(ctx context.Context) error {
	dialCtx, cancel := context.WithTimeout(ctx, c.cfg.DialTimeout)
	defer cancel()
	dialer := websocket.Dialer{
		HandshakeTimeout: c.cfg.DialTimeout,
		Proxy:            http.ProxyFromEnvironment,
	}
	conn, resp, err := dialer.DialContext(dialCtx, c.cfg.Endpoint, nil)
	if err != nil {
		if resp != nil {
			return fmt.Errorf("wechat: dial %s: HTTP %d: %w", c.cfg.Endpoint, resp.StatusCode, err)
		}
		return fmt.Errorf("wechat: dial %s: %w", c.cfg.Endpoint, err)
	}
	conn.SetReadLimit(maxFrameBytes)
	c.conn = conn
	return nil
}

func (c *wsClient) subscribe(ctx context.Context) error {
	subCtx, cancel := context.WithTimeout(ctx, subscribeTimeout)
	defer cancel()
	frame, err := c.request(subCtx, cmdSubscribe, map[string]string{
		"bot_id": c.cfg.BotID,
		"secret": c.cfg.Secret,
	})
	if err != nil {
		return err
	}
	if !frame.ok() {
		return fmt.Errorf("wechat: subscribe rejected: errcode=%d errmsg=%s", frame.errorCode(), frame.ErrMsg)
	}
	return nil
}

func (c *wsClient) request(ctx context.Context, cmd string, body any) (*Frame, error) {
	reqID, err := newReqID(cmd)
	if err != nil {
		return nil, err
	}
	return c.waitReply(ctx, reqID, cmd, body)
}

func (c *wsClient) reply(ctx context.Context, reqID, cmd string, body any) error {
	frame, err := c.replyWait(ctx, reqID, cmd, body)
	if err != nil {
		return err
	}
	if !frame.ok() {
		return &frameError{cmd: cmd, code: frame.errorCode(), msg: frame.ErrMsg}
	}
	return nil
}

func (c *wsClient) replyWait(ctx context.Context, reqID, cmd string, body any) (*Frame, error) {
	if reqID == "" {
		return nil, errors.New("wechat: missing req_id")
	}
	return c.waitReply(ctx, reqID, cmd, body)
}

// acquirePendingKey 取得 reqID 对应的串行闸门；等待期间响应 ctx 取消或连接关闭。
func (c *wsClient) acquirePendingKey(ctx context.Context, reqID string) (func(), error) {
	if ctx == nil {
		ctx = context.Background()
	}
	c.mu.Lock()
	key := c.pendingKeys[reqID]
	if key == nil {
		key = &pendingKey{token: make(chan struct{}, 1)}
		c.pendingKeys[reqID] = key
	}
	key.refs++
	hook := c.onReplyWait
	c.mu.Unlock()
	release := func() {
		c.mu.Lock()
		key.refs--
		if key.refs == 0 && c.pendingKeys[reqID] == key {
			delete(c.pendingKeys, reqID)
		}
		c.mu.Unlock()
	}
	if err := ctx.Err(); err != nil {
		release()
		return nil, err
	}
	select {
	case key.token <- struct{}{}:
	default:
		if hook != nil {
			hook(reqID)
		}
		select {
		case key.token <- struct{}{}:
		case <-ctx.Done():
			release()
			return nil, ctx.Err()
		case <-c.closed:
			release()
			return nil, errors.New("wechat: connection closed")
		}
	}
	// 取得闸门后再次检查取消/关闭，避免 select 竞态下发出一帧已取消的请求。
	if err := ctx.Err(); err != nil {
		<-key.token
		release()
		return nil, err
	}
	select {
	case <-c.closed:
		<-key.token
		release()
		return nil, errors.New("wechat: connection closed")
	default:
	}
	return func() {
		<-key.token
		release()
	}, nil
}

func (c *wsClient) waitReply(ctx context.Context, reqID, cmd string, body any) (*Frame, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	releaseKey, err := c.acquirePendingKey(ctx, reqID)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, fmt.Errorf("wechat: %s wait receipt: %w", cmd, err)
		}
		return nil, err
	}
	defer releaseKey()
	ch := make(chan *Frame, 1)
	c.mu.Lock()
	c.pending[reqID] = ch
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		if cur, ok := c.pending[reqID]; ok && cur == ch {
			delete(c.pending, reqID)
		}
		c.mu.Unlock()
	}()
	raw, err := marshalFrameBody(body)
	if err != nil {
		return nil, err
	}
	if err := c.write(Frame{Cmd: cmd, Headers: FrameHeaders{ReqID: reqID}, Body: raw}); err != nil {
		return nil, err
	}
	select {
	case f := <-ch:
		return f, nil
	case <-ctx.Done():
		return nil, fmt.Errorf("wechat: %s wait receipt: %w", cmd, ctx.Err())
	case <-c.closed:
		return nil, errors.New("wechat: connection closed")
	}
}

func (c *wsClient) write(frame Frame) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.conn == nil {
		return errors.New("wechat: connection not established")
	}
	data, err := jsonx.Marshal(frame)
	if err != nil {
		return fmt.Errorf("wechat: marshal frame: %w", err)
	}
	if err := c.conn.SetWriteDeadline(time.Now().Add(10 * time.Second)); err != nil {
		return fmt.Errorf("wechat: set write deadline: %w", err)
	}
	if err := c.conn.WriteMessage(websocket.TextMessage, data); err != nil {
		return fmt.Errorf("wechat: write frame: %w", err)
	}
	return nil
}

func (c *wsClient) readLoop(ctx context.Context) error {
	if err := c.conn.SetReadDeadline(time.Now().Add(heartbeatTimeout)); err != nil {
		return fmt.Errorf("wechat: set read deadline: %w", err)
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		_, data, err := c.conn.ReadMessage()
		if err != nil {
			return fmt.Errorf("wechat: read frame: %w", err)
		}
		if err := c.conn.SetReadDeadline(time.Now().Add(heartbeatTimeout)); err != nil {
			return fmt.Errorf("wechat: refresh read deadline: %w", err)
		}
		var frame Frame
		if err := jsonx.Unmarshal(data, &frame); err != nil {
			continue
		}
		c.dispatch(frame)
	}
}

func (c *wsClient) dispatch(frame Frame) {
	if frame.Headers.ReqID != "" {
		c.mu.Lock()
		ch, ok := c.pending[frame.Headers.ReqID]
		c.mu.Unlock()
		if ok {
			select {
			case ch <- &frame:
			default:
			}
			return
		}
	}
	switch frame.Cmd {
	case cmdCallback, cmdEventCallback:
		if c.onEvent != nil && len(frame.Body) > 0 {
			c.onEvent(frame.Headers.ReqID, frame.Body)
		}
	case cmdPing:
		_ = c.write(Frame{Cmd: cmdPing, Headers: frame.Headers})
	}
}

func (c *wsClient) pingLoop(ctx context.Context) {
	interval := c.cfg.PingInterval
	if interval <= 0 {
		interval = pingInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-c.closed:
			return
		case <-ticker.C:
			pingCtx, cancel := context.WithTimeout(ctx, c.cfg.RequestTimeout)
			frame, err := c.request(pingCtx, cmdPing, nil)
			cancel()
			if err != nil || !frame.ok() {
				_ = c.close()
				return
			}
		}
	}
}

func (c *wsClient) close() error {
	var err error
	c.once.Do(func() {
		close(c.closed)
		if c.conn != nil {
			err = c.conn.Close()
		}
	})
	return err
}

func marshalFrameBody(v any) (jsonx.RawMessage, error) {
	if v == nil {
		return nil, nil
	}
	return jsonx.Marshal(v)
}

func jsonUnmarshal(data jsonx.RawMessage, out any) error {
	return jsonx.Unmarshal(data, out)
}

func newReqID(cmd string) (string, error) {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", fmt.Errorf("wechat: generate req_id: %w", err)
	}
	return cmd + "-" + hex.EncodeToString(buf[:]), nil
}
