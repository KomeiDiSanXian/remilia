package qq

// ws.go 实现 QQ 官方机器人 WebSocket gateway 入站。
//
// 协议：GET /gateway 获取 wss 地址 → op10 Hello → op2 Identify →
// 定时 op1 心跳；op0 Dispatch 转成与 webhook 相同的 {op,t,d} 载荷交给 Decode。
// 出站仍走 HTTP OpenAPI。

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
	qqIntents = 1<<0 | 1<<1 | 1<<9 | 1<<10 | 1<<12 | 1<<18 | 1<<19 |
		1<<24 | 1<<25 | 1<<26 | 1<<27 | 1<<28 | 1<<29 | 1<<30
	qqReconnectMin = time.Second
	qqReconnectMax = time.Minute
)

type wsPayload struct {
	Op int              `json:"op"`
	D  jsonx.RawMessage `json:"d,omitempty"`
	S  int64            `json:"s,omitempty"`
	T  string           `json:"t,omitempty"`
	ID string           `json:"id,omitempty"`
}

func (a *Adapter) runWS(ctx context.Context, done chan struct{}) {
	defer close(done)
	delay := qqReconnectMin
	for {
		if ctx.Err() != nil {
			return
		}
		started := time.Now()
		err := a.connectWS(ctx)
		if ctx.Err() != nil {
			return
		}
		if err == nil {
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

func (a *Adapter) connectWS(ctx context.Context) error {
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
	identify := map[string]any{
		"op": 2,
		"d": map[string]any{
			"token":   "QQBot " + token,
			"intents": qqIntents,
			"shard":   []int{0, 1},
			"properties": map[string]string{
				"$os": "linux", "$browser": "remilia", "$device": "remilia",
			},
		},
	}
	if err := write(identify); err != nil {
		return err
	}

	hbCtx, cancelHB := context.WithCancel(ctx)
	defer cancelHB()
	var lastSeq atomic.Int64
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-hbCtx.Done():
				return
			case <-ticker.C:
				var d any
				if seq := lastSeq.Load(); seq > 0 {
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
		if frame.S > 0 {
			lastSeq.Store(frame.S)
		}
		switch frame.Op {
		case 0:
			if frame.T == "" || frame.T == "READY" || frame.T == "RESUMED" {
				continue
			}
			payload, err := jsonx.Marshal(frame)
			if err != nil {
				continue
			}
			receipt := transport.Receipt("qq:ws:" + strconv.FormatInt(frame.S, 10) + ":" + frame.T)
			select {
			case a.events <- transport.Delivery{Receipt: receipt, Raw: transport.RawEvent{Payload: payload}}:
			case <-ctx.Done():
				return ctx.Err()
			}
		case 7, 9:
			return errors.New("qq: ws reconnect requested")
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
