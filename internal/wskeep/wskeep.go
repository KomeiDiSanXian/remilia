// Package wskeep 提供 WebSocket 连接保活、读写 deadline 的公共原语（#903）。
//
// 各传输适配器通过 Conn 接口共享同一套 bounded write、pong 刷新读 deadline
// 与周期 ping 行为；测试可用 fake Conn 注入确定性的阻塞/超时/关闭事件。
package wskeep

import (
	"context"
	"errors"
	"os"
	"sync"
	"time"
)

const (
	// DefaultPingInterval 是 WS 控制帧 ping 的默认发送周期。
	DefaultPingInterval = 30 * time.Second
	// DefaultReadTimeout 是等待对端消息/控制 pong 的默认读超时。
	DefaultReadTimeout = 75 * time.Second
	// DefaultWriteTimeout 是单次 WS 写入的默认上限。
	DefaultWriteTimeout = 10 * time.Second
	// PingPayload 是周期 ping 控制帧携带的载荷。
	PingPayload = "remilia-ping"
)

// Conn 是 gorilla/websocket.Conn 的最小保活接口，生产与测试实现共用。
type Conn interface {
	ReadMessage() (int, []byte, error)
	WriteMessage(messageType int, data []byte) error
	SetReadDeadline(t time.Time) error
	SetWriteDeadline(t time.Time) error
	SetPongHandler(h func(appData string) error)
	SetReadLimit(limit int64)
	Close() error
}

// Deadline 返回受 fallback 与 ctx deadline 共同约束的截止时间。
func Deadline(ctx context.Context, fallback time.Duration, now time.Time) time.Time {
	if fallback <= 0 {
		fallback = DefaultWriteTimeout
	}
	deadline := now.Add(fallback)
	if ctx != nil {
		if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
			deadline = d
		}
	}
	return deadline
}

// Write 在 mu 保护下执行一次带 deadline 的 WS 写入。
//
// ctx 在写入阻塞期间取消时会关闭 conn，确保阻塞的 WriteMessage 能及时返回；
// 调用方负责在需要时清理/重连连接。返回的错误可能是 ctx.Err()、
// deadline 超时或底层写错误。
func Write(conn Conn, mu *sync.Mutex, ctx context.Context, messageType int, data []byte, timeout time.Duration) error {
	if conn == nil {
		return errors.New("wskeep: nil connection")
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	if mu != nil {
		mu.Lock()
		defer mu.Unlock()
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	if err := conn.SetWriteDeadline(Deadline(ctx, timeout, time.Now())); err != nil {
		return err
	}
	if ctx != nil && ctx.Done() != nil {
		stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
		defer stop()
	}
	return conn.WriteMessage(messageType, data)
}

// ArmReadDeadline 设置初始读 deadline 并安装 pong handler，每次 pong 都会
// 把读 deadline 刷新为 now()+timeout。
func ArmReadDeadline(conn Conn, timeout time.Duration, now func() time.Time) error {
	if conn == nil {
		return errors.New("wskeep: nil connection")
	}
	if timeout <= 0 {
		timeout = DefaultReadTimeout
	}
	if now == nil {
		now = time.Now
	}
	if err := conn.SetReadDeadline(now().Add(timeout)); err != nil {
		return err
	}
	conn.SetPongHandler(func(string) error {
		return conn.SetReadDeadline(now().Add(timeout))
	})
	return nil
}

// RefreshReadDeadline 把读 deadline 刷新为 now()+timeout。
func RefreshReadDeadline(conn Conn, timeout time.Duration, now func() time.Time) error {
	if conn == nil {
		return errors.New("wskeep: nil connection")
	}
	if timeout <= 0 {
		timeout = DefaultReadTimeout
	}
	if now == nil {
		now = time.Now
	}
	return conn.SetReadDeadline(now().Add(timeout))
}

// RunPing 按 interval 周期调用 ping，直到 ctx 取消、ping 返回错误或停止。
// ping 返回错误时会调用 onError（如关闭连接触发读循环退出与重连）。
func RunPing(ctx context.Context, interval time.Duration, ping func() error, onError func(error)) {
	if interval <= 0 {
		interval = DefaultPingInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := ping(); err != nil {
				if onError != nil {
					onError(err)
				}
				return
			}
		}
	}
}

// IsTimeout 判断错误是否来自 context 或网络 deadline 超时。
func IsTimeout(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) {
		return true
	}
	var timeoutErr interface{ Timeout() bool }
	return errors.As(err, &timeoutErr) && timeoutErr.Timeout()
}
