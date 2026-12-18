package qq

// ws.go 实现 QQ 官方机器人 WebSocket gateway 入站。
//
// 协议：GET /gateway 获取 wss 地址 → op10 Hello → op2 Identify → 定时 op1
// 心跳；op0 Dispatch 转成与 webhook 相同的 {op,t,d} 载荷交给 Decode。
// 重连时若保留有 session_id + seq 则发送 op6 Resume，服务端返回 op9（无效
// 会话）后清空状态并回退 op2 Identify（#219）。出站仍走 HTTP OpenAPI。

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

const (
	// defaultIntents 是未显式配置 qq.intents 时的安全默认值（#219）：
	// 频道基础事件、群/C2C 事件、公域频道消息等非特权订阅。
	//
	// 刻意排除的特权 intent（需要平台单独开通，缺失时 gateway 会以 4014
	// 关闭连接）：
	//   - 1<<9  GUILD_MESSAGES（私域频道消息）
	//   - 1<<10 GUILD_MESSAGE_REACTIONS（表情表态）
	//   - 1<<12 DIRECT_MESSAGE（私信消息）
	//   - 1<<26 INTERACTION（互动事件）
	//   - 1<<27 MESSAGE_AUDIT（消息审核）
	//   - 1<<28 FORUMS_EVENT（论坛事件）
	//   - 1<<29 AUDIO_ACTION（音频操作）
	//
	// 需要这些事件时在配置里显式设置 qq.intents，例如 1<<25|1<<26|1<<30。
	defaultIntents = 1<<0 | 1<<1 | 1<<18 | 1<<19 | 1<<24 | 1<<25 | 1<<30
	// privilegedIntents 汇总默认值排除的特权位，供注释、测试与排查引用。
	privilegedIntents = 1<<9 | 1<<10 | 1<<12 | 1<<26 | 1<<27 | 1<<28 | 1<<29
	qqReconnectMin    = time.Second
	qqReconnectMax    = time.Minute
	// wsHandshakeTimeout 是 Connect 等待首个 READY/RESUMED（或首个失败）的
	// 上限，也是连接建立后等待鉴权确认的读超时（#267）。gateway 只回 Hello
	// 却不下发 READY 时按失败处理，避免 Connect 误报成功。
	wsHandshakeTimeout = 15 * time.Second
)

type wsPayload struct {
	Op int              `json:"op"`
	D  jsonx.RawMessage `json:"d,omitempty"`
	S  int64            `json:"s,omitempty"`
	T  string           `json:"t,omitempty"`
	ID string           `json:"id,omitempty"`
}

// wsAuthFrame 是 gateway 鉴权帧：op2 Identify 或 op6 Resume（#219）。
type wsAuthFrame struct {
	Op int        `json:"op"`
	D  wsAuthData `json:"d"`
}

// wsAuthData 同时承载 Identify 与 Resume 字段，未使用的字段由
// omitempty/omitzero 省略。
type wsAuthData struct {
	Token      string            `json:"token"`
	Intents    int               `json:"intents,omitzero"`
	Shard      []int             `json:"shard,omitempty"`
	Properties map[string]string `json:"properties,omitempty"`
	SessionID  string            `json:"session_id,omitempty"`
	Seq        int64             `json:"seq,omitempty"`
}

// wsSession 保存 gateway 会话的 session_id 与最新序号，跨重连保留以便
// 用 op6 Resume 补发断线期间的事件（#219）。
type wsSession struct {
	mu        sync.Mutex
	sessionID string
	seq       atomic.Int64
}

func (s *wsSession) id() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sessionID
}

func (s *wsSession) lastSeq() int64 { return s.seq.Load() }

func (s *wsSession) setSeq(seq int64) {
	if seq > 0 {
		s.seq.Store(seq)
	}
}

// begin 在 READY 时清空旧会话并采用服务端新下发的 session_id/序号。
func (s *wsSession) begin(sessionID string, seq int64) {
	s.mu.Lock()
	s.sessionID = sessionID
	s.mu.Unlock()
	s.seq.Store(0)
	s.setSeq(seq)
}

// reset 清空会话状态；下次重连将回退到 Identify（op9 无效会话、
// Resume 未被确认或 READY 重建会话时使用）。
func (s *wsSession) reset() {
	s.mu.Lock()
	s.sessionID = ""
	s.mu.Unlock()
	s.seq.Store(0)
}

// effectiveIntents 返回 Identify 使用的 intent 掩码（#219）：显式配置优先，
// 否则使用不含特权位的安全默认值。
func (a *Adapter) effectiveIntents() int {
	if a.cfg.Intents != 0 {
		return a.cfg.Intents
	}
	return defaultIntents
}

// identifyFrame 构造首次连接或无效会话后的 op2 Identify 载荷。
func identifyFrame(token string, intents int) wsAuthFrame {
	return wsAuthFrame{
		Op: 2,
		D: wsAuthData{
			Token:   "QQBot " + token,
			Intents: intents,
			Shard:   []int{0, 1},
			Properties: map[string]string{
				"$os": "linux", "$browser": "remilia", "$device": "remilia",
			},
		},
	}
}

// resumeFrame 构造重连时的 op6 Resume 载荷，携带上次会话的 session_id
// 与最后收到的序号，避免断线窗口丢事件。
func resumeFrame(token, sessionID string, seq int64) wsAuthFrame {
	return wsAuthFrame{
		Op: 6,
		D: wsAuthData{
			Token:     "QQBot " + token,
			SessionID: sessionID,
			Seq:       seq,
		},
	}
}

// authFrame 优先复用会话发送 Resume；没有可恢复会话时回退 Identify。
func authFrame(token string, intents int, session *wsSession) wsAuthFrame {
	if sessionID := session.id(); sessionID != "" {
		return resumeFrame(token, sessionID, session.lastSeq())
	}
	return identifyFrame(token, intents)
}

// runWS 是 WS 后台重连循环（#267）。
//
// ready 用于把首个连接结果交给 Connect：会话建立成功（READY/RESUMED）时
// 收到 nil，首个失败收到错误。之后的失败只更新 gateway 健康信号，
// 不阻塞后台重连。
func (a *Adapter) runWS(ctx context.Context, done chan struct{}, ready chan<- error) {
	defer close(done)
	// #267：后台循环退出（Close 或不可恢复错误）后 gateway 不再健康。
	defer func() {
		a.wsMu.Lock()
		a.wsHealthy = false
		a.wsMu.Unlock()
	}()
	session := &wsSession{}
	delay := qqReconnectMin
	reported := false
	report := func(err error) {
		if reported {
			return
		}
		reported = true
		select {
		case ready <- err:
		default:
		}
	}
	for {
		if ctx.Err() != nil {
			report(ctx.Err())
			return
		}
		started := time.Now()
		err := a.connectWS(ctx, session, func() { report(nil) })
		if ctx.Err() != nil {
			report(ctx.Err())
			return
		}
		if err == nil {
			return
		}
		// #267：后台重连失败也要暴露给 readiness，而不是静默重试。
		a.recordGatewayError(err)
		report(err)
		if time.Since(started) >= time.Minute {
			delay = qqReconnectMin
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
		delay *= 2
		if delay > qqReconnectMax {
			delay = qqReconnectMax
		}
	}
}

// connectWS 建立一条 gateway 连接并跑完它的生命周期。
//
// onReady 在收到 READY/RESUMED（鉴权确认）后调用一次；非 nil 时由
// runWS 用于结束 Connect 的等待（#267）。
func (a *Adapter) connectWS(ctx context.Context, session *wsSession, onReady func()) (retErr error) {
	token, err := a.accessToken(ctx)
	if err != nil {
		return err
	}
	url, err := a.gatewayURL(ctx, token)
	if err != nil {
		return err
	}
	dialer := websocket.Dialer{HandshakeTimeout: 10 * time.Second, Proxy: http.ProxyFromEnvironment}
	conn, _, err := dialer.DialContext(ctx, url, nil)
	if err != nil {
		return fmt.Errorf("qq: ws dial: %w", err)
	}
	defer func() { _ = conn.Close() }()
	conn.SetReadLimit(8 << 20)
	stopClose := make(chan struct{})
	defer close(stopClose)
	go func() {
		select {
		case <-ctx.Done():
			_ = conn.Close()
		case <-stopClose:
		}
	}()
	_ = conn.SetReadDeadline(time.Now().Add(20 * time.Second))
	_, data, err := conn.ReadMessage()
	if err != nil {
		return fmt.Errorf("qq: ws hello: %w", err)
	}
	var hello wsPayload
	if err := jsonx.Unmarshal(data, &hello); err != nil || hello.Op != 10 {
		return errors.New("qq: ws expected hello")
	}
	var hb struct {
		HeartbeatInterval int `json:"heartbeat_interval"`
	}
	_ = jsonx.Unmarshal(hello.D, &hb)
	interval := time.Duration(hb.HeartbeatInterval) * time.Millisecond
	if interval <= 0 {
		interval = 45 * time.Second
	}
	_ = conn.SetReadDeadline(time.Time{})

	var writeMu sync.Mutex
	write := func(v any) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		raw, err := jsonx.Marshal(v)
		if err != nil {
			return err
		}
		return conn.WriteMessage(websocket.TextMessage, raw)
	}
	auth := authFrame(token, a.effectiveIntents(), session)
	resuming := auth.Op == 6
	// Resume 后没有等到 READY/RESUMED 就断开，说明服务端不认这个会话；
	// 清空状态让下次重连回退 Identify，避免反复 Resume 失败（#219）。
	acked := false
	defer func() {
		if resuming && !acked && retErr != nil {
			session.reset()
		}
	}()
	if err := write(auth); err != nil {
		return err
	}
	// #267：鉴权帧发出后必须在有限时间内收到 READY/RESUMED，否则连接视为
	// 失败（例如错误 intents 被 4014 关闭、gateway 只回 Hello）。
	_ = conn.SetReadDeadline(time.Now().Add(wsHandshakeTimeout))

	hbCtx, cancelHB := context.WithCancel(ctx)
	defer cancelHB()
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-hbCtx.Done():
				return
			case <-ticker.C:
				var d any
				if seq := session.lastSeq(); seq > 0 {
					d = seq
				}
				if err := write(map[string]any{"op": 1, "d": d}); err != nil {
					cancelHB()
					return
				}
			}
		}
	}()

	for {
		_, raw, err := conn.ReadMessage()
		if err != nil {
			return fmt.Errorf("qq: ws read: %w", err)
		}
		var frame wsPayload
		if err := jsonx.Unmarshal(raw, &frame); err != nil {
			continue
		}
		session.setSeq(frame.S)
		switch frame.Op {
		case 0:
			switch frame.T {
			case "READY":
				// 新会话：清空旧状态并记录 READY 下发的 session_id（#219）。
				var ready struct {
					SessionID string `json:"session_id"`
				}
				_ = jsonx.Unmarshal(frame.D, &ready)
				session.begin(ready.SessionID, frame.S)
				acked = true
				_ = conn.SetReadDeadline(time.Time{})
				a.clearGatewayError()
				if onReady != nil {
					onReady()
				}
				continue
			case "RESUMED":
				acked = true
				_ = conn.SetReadDeadline(time.Time{})
				a.clearGatewayError()
				if onReady != nil {
					onReady()
				}
				continue
			case "":
				continue
			}
			payload, err := jsonx.Marshal(frame)
			if err != nil {
				continue
			}
			// #370：gateway 序号只在单个 session 内单调，重新 Identify 后会从 1
			// 开始。receipt 必须带上 session_id，否则新会话的事件会与旧会话同序
			// 号事件撞键，被 Redis Streams/内存 spool 当作重复投递丢弃。
			sessionID := session.id()
			if sessionID == "" {
				sessionID = "no-session"
			}
			receipt := transport.Receipt("qq:ws:" + sessionID + ":" + strconv.FormatInt(frame.S, 10) + ":" + frame.T)
			select {
			case a.events <- transport.Delivery{Receipt: receipt, Raw: transport.RawEvent{Payload: payload}}:
			case <-ctx.Done():
				return ctx.Err()
			}
		case 7:
			// op7 要求重连：保留 session_id/seq，下次连接用 Resume 续上。
			return errors.New("qq: ws reconnect requested")
		case 9:
			// op9 无效会话：丢弃 session_id/seq，下次重连回退 Identify。
			session.reset()
			return errors.New("qq: ws invalid session")
		case 10:
			// 服务端重新下发 Hello：继续使用当前连接即可。
		}
	}
}

func (a *Adapter) gatewayURL(ctx context.Context, token string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.cfg.BaseURL+"/gateway", nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "QQBot "+token)
	resp, err := a.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("qq: gateway: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", err
	}
	if resp.StatusCode >= 300 {
		return "", fmt.Errorf("qq: gateway status %d: %s", resp.StatusCode, string(raw))
	}
	var out struct {
		URL string `json:"url"`
	}
	if err := jsonx.Unmarshal(raw, &out); err != nil || out.URL == "" {
		return "", errors.New("qq: gateway response has no url")
	}
	return out.URL, nil
}
