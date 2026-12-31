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
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/internal/wskeep"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

const (
	// defaultIntents 是未显式配置 qq.intents 时的默认订阅（#219/#877）：
	// 频道基础事件、群/C2C 事件、公域频道消息，以及 INTERACTION（1<<26）。
	//
	// #877：Capabilities.Buttons=true，QQ 回调按钮依赖 interaction 事件；
	// 默认值若排除 1<<26，点击回调按钮时客户端只会提示“请求第三方失败”，
	// 不会收到 INTERACTION_CREATE。因此默认包含 1<<26；账号缺少 INTERACTION
	// 权限时 gateway 会以 4014 关闭，需显式配置 qq.intents 去掉该位。
	//
	// 仍然排除、需要平台单独开通的特权 intent（缺失时 gateway 会以 4014
	// 关闭连接）：
	//   - 1<<9  GUILD_MESSAGES（私域频道消息）
	//   - 1<<10 GUILD_MESSAGE_REACTIONS（表情表态）
	//   - 1<<12 DIRECT_MESSAGE（私信消息）
	//   - 1<<27 MESSAGE_AUDIT（消息审核）
	//   - 1<<28 FORUMS_EVENT（论坛事件）
	//   - 1<<29 AUDIO_ACTION（音频操作）
	//
	// 需要这些事件时在配置里显式设置 qq.intents，例如 1<<25|1<<26|1<<30。
	// #853：按官方 2026-12 payload intents 表移除废弃的 1<<18/1<<19；
	// 事件页仍确认 GROUP_MEMBER_EVENT 为 1<<24，保留。
	defaultIntents = 1<<0 | 1<<1 | 1<<24 | 1<<25 | interactionIntent | 1<<30
	// interactionIntent 是 QQ 互动事件（按钮回调/快捷菜单/反馈等）intent 位；
	// 默认包含（#877），账号缺少权限时通过显式 qq.intents 去掉。
	interactionIntent = 1 << 26
	// privilegedIntents 汇总默认值排除的特权位，供注释、测试与排查引用。
	privilegedIntents = 1<<9 | 1<<10 | 1<<12 | 1<<27 | 1<<28 | 1<<29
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

// maxWSPendingSeqs 限制当前会话已收到但尚未 durable 提交的序号数，避免持续
// append 失败时 pending 无界增长；达到上限后断开连接触发 Resume 重放（#537）。
const maxWSPendingSeqs = 4096

// wsSession 保存 gateway 会话的 session_id 与已 durable 提交的最新序号，跨
// 重连保留以便用 op6 Resume 补发断线期间的事件（#219）。
//
// #537：序号只在 runtime 完成 spool durable append 并调用 Ack/CommitCursor
// 后推进；收到但尚未提交的 dispatch 序号保存在 pending 中，失败/关闭时不
// 推进 Resume 序号，让 op6 从最后 durable 位置重放。
type wsSession struct {
	mu        sync.Mutex
	sessionID string
	seq       int64
	pending   []int64
	// pendingSet/acked 与 pending 同步维护：acked 允许乱序提交但只按连续
	// pending 队列推进 seq，避免后续成功事件的 Ack 跳过前面失败的事件。
	pendingSet map[int64]bool
	acked      map[int64]bool
}

func (s *wsSession) id() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sessionID
}

func (s *wsSession) lastSeq() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.seq
}

// begin 在 READY 时清空旧会话并采用服务端新下发的 session_id/序号。
func (s *wsSession) begin(sessionID string, seq int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sessionID = sessionID
	s.seq = 0
	s.pending = nil
	s.pendingSet = nil
	s.acked = nil
	if seq > 0 {
		s.seq = seq
	}
}

// reset 清空会话状态；下次重连将回退到 Identify（op9 无效会话、
// Resume 未被确认或 READY 重建会话时使用）。
func (s *wsSession) reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sessionID = ""
	s.seq = 0
	s.pending = nil
	s.pendingSet = nil
	s.acked = nil
}

// register 登记已收到、待 durable 提交的 dispatch 序号。
//
// 返回 false 表示 pending 已达上限，调用方应断开连接并让 Resume 重放。
func (s *wsSession) register(seq int64) bool {
	if seq <= 0 {
		return true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if seq <= s.seq {
		return true
	}
	if s.pendingSet == nil {
		s.pendingSet = make(map[int64]bool)
		s.acked = make(map[int64]bool)
	}
	if s.pendingSet[seq] {
		return true
	}
	if len(s.pending) >= maxWSPendingSeqs {
		return false
	}
	i := len(s.pending)
	for i > 0 && s.pending[i-1] > seq {
		i--
	}
	s.pending = append(s.pending, 0)
	copy(s.pending[i+1:], s.pending[i:])
	s.pending[i] = seq
	s.pendingSet[seq] = true
	return true
}

// commit 在 durable append 后提交指定序号（#537）。
//
// 只推进当前 session 的序号；旧 session 的迟到 Ack/CommitCursor 不会污染
// 新会话。若前面仍有未提交的 dispatch 序号，则只记录本次已提交，不跳过
// 更早的未提交序号；全部连续提交后再推进到最高已提交序号。
func (s *wsSession) commit(sessionID string, seq int64) bool {
	if seq <= 0 || sessionID == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sessionID == "" || s.sessionID != sessionID {
		return false
	}
	if seq <= s.seq {
		return true
	}
	if len(s.pending) == 0 {
		s.seq = seq
		return true
	}
	if seq < s.pending[0] {
		// 尚未触及最早未提交事件，推进基线不会跳过它。
		s.seq = seq
		return true
	}
	if !s.pendingSet[seq] {
		return false
	}
	s.acked[seq] = true
	for len(s.pending) > 0 && s.acked[s.pending[0]] {
		next := s.pending[0]
		delete(s.acked, next)
		delete(s.pendingSet, next)
		s.pending = s.pending[1:]
		s.seq = next
	}
	if len(s.pending) == 0 {
		s.pending = nil
		s.pendingSet = nil
		s.acked = nil
	}
	return true
}

// observeControl 在 READY/RESUMED 等控制帧上推进基线序号。
//
// 不跳过任何尚未 durable 提交的 dispatch 序号；存在更早 pending 时保留
// 原基线，等待 Resume 重放后再由 Ack/CommitCursor 推进（#537）。
func (s *wsSession) observeControl(seq int64) {
	if seq <= 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if seq <= s.seq {
		return
	}
	if len(s.pending) > 0 && s.pending[0] <= seq {
		return
	}
	s.seq = seq
}

// wsCursor 构造携带 session 与序号的 QQ WS 游标（#537）。
func wsCursor(sessionID string, seq int64) transport.Cursor {
	return transport.Cursor("qq:ws:" + sessionID + ":" + strconv.FormatInt(seq, 10))
}

// parseWSReceipt 解析 QQ WS receipt：qq:ws:<session>:<seq>:<type>。
func parseWSReceipt(receipt transport.Receipt) (string, int64, bool) {
	s, ok := strings.CutPrefix(string(receipt), "qq:ws:")
	if !ok {
		return "", 0, false
	}
	i := strings.LastIndexByte(s, ':')
	if i < 0 {
		return "", 0, false
	}
	s = s[:i]
	i = strings.LastIndexByte(s, ':')
	if i < 0 {
		return "", 0, false
	}
	seq, err := strconv.ParseInt(s[i+1:], 10, 64)
	if err != nil || seq <= 0 {
		return "", 0, false
	}
	sessionID := s[:i]
	if sessionID == "" {
		sessionID = "no-session"
	}
	return sessionID, seq, true
}

// parseWSCursor 解析 QQ WS 游标：qq:ws:<session>:<seq>。
func parseWSCursor(cursor transport.Cursor) (string, int64, bool) {
	s, ok := strings.CutPrefix(string(cursor), "qq:ws:")
	if !ok {
		return "", 0, false
	}
	i := strings.LastIndexByte(s, ':')
	if i < 0 {
		return "", 0, false
	}
	seq, err := strconv.ParseInt(s[i+1:], 10, 64)
	if err != nil || seq <= 0 {
		return "", 0, false
	}
	sessionID := s[:i]
	if sessionID == "" {
		sessionID = "no-session"
	}
	return sessionID, seq, true
}

// effectiveIntents 返回 Identify 使用的 intent 掩码（#219）：显式配置优先，
// 否则使用不含特权位的安全默认值。
func (a *Adapter) effectiveIntents() int {
	if a.cfg.Intents != 0 {
		return a.cfg.Intents
	}
	return defaultIntents
}

// identifyFrame 构造默认单分片的 op2 Identify 载荷（#219）。
func identifyFrame(token string, intents int) wsAuthFrame {
	return identifyFrameWithShard(token, intents, 0, 1)
}

// identifyFrameWithShard 构造指定分片的 op2 Identify 载荷（#853）。
func identifyFrameWithShard(token string, intents, shardID, shardCount int) wsAuthFrame {
	if shardCount <= 0 {
		shardCount = 1
	}
	if shardID < 0 || shardID >= shardCount {
		shardID, shardCount = 0, 1
	}
	return wsAuthFrame{
		Op: 2,
		D: wsAuthData{
			Token:   "QQBot " + token,
			Intents: intents,
			Shard:   []int{shardID, shardCount},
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

// authFrame 优先复用会话发送 Resume；没有可恢复会话时回退默认单分片 Identify。
func authFrame(token string, intents int, session *wsSession) wsAuthFrame {
	return authFrameWithShard(token, intents, session, 0, 1)
}

// authFrameWithShard 在 Identify 时携带分片配置；Resume 帧不带分片/ints（#853）。
func authFrameWithShard(token string, intents int, session *wsSession, shardID, shardCount int) wsAuthFrame {
	if sessionID := session.id(); sessionID != "" {
		return resumeFrame(token, sessionID, session.lastSeq())
	}
	return identifyFrameWithShard(token, intents, shardID, shardCount)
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
	a.setWSSession(session)
	defer a.clearWSSession(session)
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
		// #853：永久 close code（无效 opcode/payload、无效 shard/intents/version、
		// 无权限、已下架/封禁等）不可重试，停止后台循环。
		if isQQWSFatal(err) {
			return
		}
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
func (a *Adapter) wsGatewayEndpoint(ctx context.Context) (string, error) {
	if a.wsGatewayURL != nil {
		return a.wsGatewayURL(ctx)
	}
	return a.gatewayURL(ctx)
}

func (a *Adapter) dialWS(ctx context.Context, url string) (wskeep.Conn, error) {
	if a.wsDial != nil {
		return a.wsDial(ctx, url)
	}
	dialer := websocket.Dialer{HandshakeTimeout: 10 * time.Second, Proxy: http.ProxyFromEnvironment}
	conn, _, err := dialer.DialContext(ctx, url, nil)
	if err != nil {
		return nil, err
	}
	return conn, nil
}

func (a *Adapter) connectWS(ctx context.Context, session *wsSession, onReady func()) (retErr error) {
	// 直接调用 connectWS 的测试/单连接路径也把会话挂到适配器上，使
	// Ack/CommitCursor/Nack 能定位当前会话（#537）。
	a.setWSSession(session)
	token, err := a.accessToken(ctx)
	if err != nil {
		return err
	}
	url, err := a.wsGatewayEndpoint(ctx)
	if err != nil {
		return err
	}
	conn, err := a.dialWS(ctx, url)
	if err != nil {
		return fmt.Errorf("qq: ws dial: %w", err)
	}
	a.setWSConn(conn)
	defer a.clearWSConn(conn)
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
		wrapped := wrapQQWSReadError("hello", err)
		if code, ok := qqWSCloseCode(wrapped); ok && code >= 4000 && !qqWSResumeRetryableClose(code) {
			session.reset()
		}
		return wrapped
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
	// #903：每次心跳等待 op11 ACK 的窗口；read deadline 覆盖心跳+ACK 窗口。
	ackTimeout := a.wsHeartbeatAckTimeout
	if ackTimeout <= 0 {
		ackTimeout = max(interval, time.Second)
	}
	readTimeout := interval + 2*ackTimeout
	writeTimeout := a.wsWriteTimeout
	if writeTimeout <= 0 {
		writeTimeout = 10 * time.Second
	}

	var writeMu sync.Mutex
	write := func(v any) error {
		raw, err := jsonx.Marshal(v)
		if err != nil {
			return err
		}
		return wskeep.Write(conn, &writeMu, ctx, websocket.TextMessage, raw, writeTimeout)
	}
	auth := authFrameWithShard(token, a.effectiveIntents(), session, a.cfg.ShardID, a.cfg.ShardCount)
	resuming := auth.Op == 6
	// #903：只有显式非重试 close code 才在 Resume 未确认时清空会话；普通
	// 传输断开/读超时/1000/1001/1006 保留 session_id/seq 供下次 op6 Resume。
	// #853：4008/4009 官方允许重试 Resume，必须保留会话不清理。
	acked := false
	defer func() {
		if resuming && !acked && retErr != nil {
			if code, ok := qqWSCloseCode(retErr); ok && code >= 4000 && !qqWSResumeRetryableClose(code) {
				session.reset()
			}
		}
	}()
	// #903：Hello 之后鉴权仍未完成时继续保留有限读 deadline，不再清空。
	_ = conn.SetReadDeadline(time.Now().Add(wsHandshakeTimeout))
	if err := write(auth); err != nil {
		return err
	}

	var ready atomic.Bool
	conn.SetPongHandler(func(string) error {
		if !ready.Load() {
			return nil
		}
		return conn.SetReadDeadline(time.Now().Add(readTimeout))
	})

	var hbSent, hbAcked atomic.Uint64
	hbCtx, cancelHB := context.WithCancel(ctx)
	hbErrCh := make(chan error, 1)
	hbDone := make(chan struct{})
	reportHB := func(err error) {
		select {
		case hbErrCh <- err:
		default:
		}
		_ = conn.Close()
	}
	var hbAckMu sync.Mutex
	var hbAckTimer *time.Timer
	var hbAckGen uint64
	stopAckTimerLocked := func() {
		hbAckGen++
		if hbAckTimer != nil {
			hbAckTimer.Stop()
			hbAckTimer = nil
		}
	}
	armAckTimer := func(sent uint64) {
		hbAckMu.Lock()
		defer hbAckMu.Unlock()
		if hbAckTimer != nil || hbAcked.Load() >= sent {
			return
		}
		hbAckGen++
		gen := hbAckGen
		hbAckTimer = time.AfterFunc(ackTimeout, func() {
			hbAckMu.Lock()
			if gen != hbAckGen {
				hbAckMu.Unlock()
				return
			}
			hbAckTimer = nil
			unacked := hbAcked.Load() < sent
			hbAckMu.Unlock()
			if unacked {
				reportHB(errors.New("qq: ws heartbeat ack timeout"))
			}
		})
	}
	ackHeartbeat := func() {
		hbAckMu.Lock()
		hbAcked.Store(hbSent.Load())
		stopAckTimerLocked()
		hbAckMu.Unlock()
	}
	go func() {
		defer close(hbDone)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-hbCtx.Done():
				return
			case <-ticker.C:
				sent := hbSent.Add(1)
				var d any
				if seq := session.lastSeq(); seq > 0 {
					d = seq
				}
				if err := write(map[string]any{"op": 1, "d": d}); err != nil {
					reportHB(fmt.Errorf("qq: ws heartbeat: %w", err))
					return
				}
				armAckTimer(sent)
			}
		}
	}()
	defer func() {
		hbAckMu.Lock()
		stopAckTimerLocked()
		hbAckMu.Unlock()
		cancelHB()
		_ = conn.Close()
		<-hbDone
	}()
	// #267：鉴权帧发出后必须在有限时间内收到 READY/RESUMED，否则连接视为
	// 失败（例如错误 intents 被 4014 关闭、gateway 只回 Hello）。
	_ = conn.SetReadDeadline(time.Now().Add(wsHandshakeTimeout))

	for {
		_, raw, err := conn.ReadMessage()
		if err != nil {
			select {
			case herr := <-hbErrCh:
				return herr
			default:
			}
			wrapped := wrapQQWSReadError("read", err)
			// #853：官方 4xxx 错误中 4008/4009 可继续 Resume；其余 4xxx
			//（4006/4007、4900–4913、永久码）清空会话下次 Identify。
			// 普通网络断开/1000/1001/1006 保留会话继续 Resume（#267）。
			if code, ok := qqWSCloseCode(wrapped); ok && code >= 4000 && !qqWSResumeRetryableClose(code) {
				session.reset()
			}
			return wrapped
		}
		if ready.Load() {
			_ = conn.SetReadDeadline(time.Now().Add(readTimeout))
		}
		var frame wsPayload
		if err := jsonx.Unmarshal(raw, &frame); err != nil {
			continue
		}
		// #537：禁止在读取到帧时提前推进序号；dispatch 序号先登记为待提交，
		// 只有 runtime 完成 spool durable append 并调用 Ack/CommitCursor 后
		// 才推进 Resume 序号。
		switch frame.Op {
		case 1:
			// #853：服务端也可发送 op1 心跳（Send/Receive）；立即回发客户端
			// 心跳帧，d 为当前最新 durable seq（无序号时为 null）。
			var d any
			if seq := session.lastSeq(); seq > 0 {
				d = seq
			}
			if err := write(map[string]any{"op": 1, "d": d}); err != nil {
				return err
			}
		case 11:
			// #903：op11 是 op1 心跳的 ACK；记录已确认到当前已发送心跳。
			ackHeartbeat()
		case 0:
			switch frame.T {
			case "READY":
				// 新会话：清空旧状态并记录 READY 下发的 session_id（#219）。
				var readyFrame struct {
					SessionID string `json:"session_id"`
				}
				_ = jsonx.Unmarshal(frame.D, &readyFrame)
				session.begin(readyFrame.SessionID, frame.S)
				acked = true
				ready.Store(true)
				_ = conn.SetReadDeadline(time.Now().Add(readTimeout))
				a.clearGatewayError()
				if onReady != nil {
					onReady()
				}
				continue
			case "RESUMED":
				// RESUMED 是恢复确认，基线序号可推进但不跳过未 durable 的
				// pending dispatch（#537）。
				session.observeControl(frame.S)
				acked = true
				ready.Store(true)
				_ = conn.SetReadDeadline(time.Now().Add(readTimeout))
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
			// #537：先登记未提交序号，避免 runtime 并发 Ack 时看不到该事件，
			// 也避免后续事件的 Ack 跨过失败事件。
			if !session.register(frame.S) {
				return fmt.Errorf("qq: ws too many uncommitted events (seq %d)", frame.S)
			}
			receipt := transport.Receipt("qq:ws:" + sessionID + ":" + strconv.FormatInt(frame.S, 10) + ":" + frame.T)
			d := transport.Delivery{Receipt: receipt, Raw: transport.RawEvent{Payload: payload}}
			if frame.S > 0 {
				cursor := wsCursor(sessionID, frame.S)
				d.Cursor = &cursor
			}
			select {
			case a.events <- d:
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

// qqWSCloseError 保留 gateway close code（#853）。
type qqWSCloseError struct {
	op   string
	code int
	text string
}

func (e *qqWSCloseError) Error() string {
	msg := fmt.Sprintf("qq: ws %s close %d", e.op, e.code)
	if e.code == 4014 {
		// #877：4014 表示 intents 无效或缺少对应权限；给出可操作提示。
		msg += " (invalid intents or missing permission; callback buttons require INTERACTION 1<<26; if the account lacks INTERACTION permission, set qq.intents explicitly without 1<<26)"
	}
	if e.text != "" {
		msg += ": " + e.text
	}
	return msg
}

func wrapQQWSReadError(op string, err error) error {
	if ce, ok := errors.AsType[*websocket.CloseError](err); ok {
		return &qqWSCloseError{op: op, code: ce.Code, text: ce.Text}
	}
	return fmt.Errorf("qq: ws %s: %w", op, err)
}

func qqWSCloseCode(err error) (int, bool) {
	if ce, ok := errors.AsType[*qqWSCloseError](err); ok {
		return ce.code, true
	}
	if raw, ok := errors.AsType[*websocket.CloseError](err); ok {
		return raw.Code, true
	}
	return 0, false
}

// qqWSResumeRetryableClose 按官方错误表判断 close 后是否允许继续 Resume。
func qqWSResumeRetryableClose(code int) bool {
	switch code {
	case 4008, 4009:
		return true
	default:
		return false
	}
}

// isQQWSFatal 判断 close code 是否为不可重试的永久错误。
func isQQWSFatal(err error) bool {
	code, ok := qqWSCloseCode(err)
	if !ok {
		return false
	}
	switch code {
	case 4001, 4002, 4010, 4011, 4012, 4013, 4014, 4914, 4915:
		return true
	default:
		return false
	}
}

func (a *Adapter) gatewayURL(ctx context.Context) (string, error) {
	// #853：分片启用时使用 /gateway/bot 获取带分片信息的接入点。
	endpoint := "/gateway"
	if a.cfg.ShardCount > 1 {
		endpoint = "/gateway/bot"
	}
	raw, err := a.doAPI(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", fmt.Errorf("qq: gateway: %w", err)
	}
	var out struct {
		URL string `json:"url"`
	}
	if err := jsonx.Unmarshal(raw, &out); err != nil || out.URL == "" {
		return "", errors.New("qq: gateway response has no url")
	}
	return out.URL, nil
}
