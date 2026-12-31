package wechat

// ws_adapter.go 把长连接客户端接入 transport.Source/Codec/Sink。
//
// 入站回调帧的 req_id 是唯一回复授权：收到 aibot_msg_callback 后把它存进
// ticket，Encode/Send 再原样透传给 aibot_respond_msg。

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func (a *Adapter) runWS(ctx context.Context, ready chan<- error) {
	delay := a.cfg.ReconnectDelay
	attempts := 0
	first := true
	for {
		if ctx.Err() != nil {
			if first {
				ready <- ctx.Err()
			}
			return
		}
		started := time.Now()
		err := a.runWSSession(ctx, func() {
			if first {
				ready <- nil
				first = false
			}
		})
		if ctx.Err() != nil {
			if first {
				ready <- ctx.Err()
			}
			return
		}
		if first {
			ready <- err
			return
		}
		a.mu.Lock()
		kicked := a.kicked
		a.mu.Unlock()
		if kicked {
			return
		}
		if time.Since(started) >= healthyConn {
			attempts = 0
			delay = a.cfg.ReconnectDelay
		} else {
			attempts++
			if a.cfg.MaxReconnect > 0 && attempts > a.cfg.MaxReconnect {
				// #904：重连耗尽必须把适配器标为不健康/断开、记录 LastError、
				// 唤醒 Recv 并清理 runCancel，否则会留下永久“假健康”的死连接。
				a.markWSReconnectExhausted(err)
				return
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
		delay = min(delay*2, maxReconnectDelay)
	}
}

// runWSSession 建立一条连接并跑完其生命周期；onReady 在订阅成功后调用一次。
func (a *Adapter) runWSSession(ctx context.Context, onReady func()) error {
	client := newWSClient(a.cfg, a.handleWSEvent)
	if err := client.dial(ctx); err != nil {
		return err
	}
	a.setWS(client)
	defer a.clearWS(client)
	defer func() { _ = client.close() }()

	readCtx, cancelRead := context.WithCancel(ctx)
	defer cancelRead()
	readErr := make(chan error, 1)
	go func() { readErr <- client.readLoop(readCtx) }()

	if err := client.subscribe(ctx); err != nil {
		cancelRead()
		return err
	}
	onReady()
	go client.pingLoop(readCtx)

	select {
	case err := <-readErr:
		return err
	case <-ctx.Done():
		cancelRead()
		return ctx.Err()
	}
}

// markWSReconnectExhausted 在 MaxReconnect 耗尽后把连接状态收敛为断开/不健康：
// 清理 connected/runCancel/ws，记录 LastError，并关闭健康唤醒通道让 Recv 与
// runtime 观察到错误；随后的 Connect 会重置该状态并允许恢复（#904）。
func (a *Adapter) markWSReconnectExhausted(lastErr error) {
	if lastErr == nil {
		lastErr = errors.New("wechat: reconnect exhausted")
	}
	exhausted := fmt.Errorf("wechat: reconnect exhausted: %w", lastErr)
	a.mu.Lock()
	if a.closed || a.kicked {
		a.mu.Unlock()
		return
	}
	a.connected = false
	a.connecting = false
	cancel := a.runCancel
	a.runCancel = nil
	a.ws = nil
	a.kickErr = exhausted
	a.kickErrAt = time.Now()
	if a.kickCh != nil {
		close(a.kickCh)
		a.kickCh = nil
	}
	a.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// handleKick 处理 disconnected_event（#375）：标记被踢、清理连接状态并唤醒
// Recv/健康检查，让 runtime 能把 source 标为不健康；之后 Connect 可重新连接。
func (a *Adapter) handleKick() {
	a.mu.Lock()
	if a.kicked {
		a.mu.Unlock()
		return
	}
	a.kicked = true
	a.connected = false
	a.connecting = false
	a.kickErr = fmt.Errorf("%w (bot_id=%s)", ErrKicked, a.cfg.BotID)
	a.kickErrAt = time.Now()
	if a.kickCh != nil {
		close(a.kickCh)
		a.kickCh = nil
	}
	ws := a.ws
	a.ws = nil
	cancel := a.runCancel
	a.runCancel = nil
	a.mu.Unlock()
	if ws != nil {
		_ = ws.close()
	}
	if cancel != nil {
		cancel()
	}
}

func (a *Adapter) setWS(client *wsClient) {
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		_ = client.close()
		return
	}
	a.ws = client
	a.mu.Unlock()
}

func (a *Adapter) clearWS(client *wsClient) {
	a.mu.Lock()
	if a.ws == client {
		a.ws = nil
	}
	a.mu.Unlock()
}

func (a *Adapter) currentWS() *wsClient {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.ws
}

// handleWSEvent 把下行回调帧转成 Delivery 并放入事件通道。
func (a *Adapter) handleWSEvent(reqID string, body jsonx.RawMessage) {
	var cb callback
	if err := jsonx.Unmarshal(body, &cb); err != nil {
		return
	}
	if cb.MsgType == "event" && cb.Event != nil && cb.Event.EventType == "disconnected_event" {
		a.handleKick()
		return
	}
	chat := cb.ChatID
	if chat == "" {
		chat = cb.From.UserID
	}
	receipt := event.MakeDedupKey(a.cfg.Account.Tenant, "wechat", a.cfg.Account.Account, chat, cb.MsgID)
	if reqID != "" {
		a.putWSTicket(receipt, reqID)
	}
	d := transport.Delivery{Receipt: transport.Receipt(receipt), Raw: transport.RawEvent{Payload: []byte(body)}}
	select {
	case a.events <- d:
	case <-a.done:
	}
}

// compile-time interface checks.
var (
	_ transport.Source             = (*Adapter)(nil)
	_ transport.Codec              = (*Adapter)(nil)
	_ transport.Sink               = (*Adapter)(nil)
	_ transport.MediaUploader      = (*Adapter)(nil)
	_ transport.MediaDownloader    = (*Adapter)(nil)
	_ transport.CapabilityReporter = (*Adapter)(nil)
)
