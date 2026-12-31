// Package wsfaketest 提供实现 wskeep.Conn 的确定性内存 fake 连接，供 #903
// 及后续 WS 保活/deadline 测试复用。
package wsfaketest

import (
	"errors"
	"os"
	"sync"
	"time"
)

// Frame 是 fake 连接读出的帧或写入记录。
type Frame struct {
	Type int
	Data []byte
	Err  error
}

// Conn 是可控的 wskeep.Conn 实现；所有阻塞点均使用 channel/虚拟 deadline，
// 可在 testing/synctest bubble 内确定性地推进时间。
type Conn struct {
	mu sync.Mutex

	readCh  chan Frame
	writeCh chan Frame

	closed     bool
	closedCh   chan struct{}
	closeOnce  sync.Once
	writeEver  bool
	writeCount int

	readDeadline  time.Time
	writeDeadline time.Time
	readDeadSig   chan struct{}
	writeDeadSig  chan struct{}

	pongHandler func(string) error
	autoPong    bool

	writeGate   <-chan struct{}
	writeErr    error
	writeHook   func(frameType int, data []byte) error
	writeHookMu sync.RWMutex
}

// New 创建 fake 连接。
func New() *Conn {
	return &Conn{
		readCh:       make(chan Frame, 128),
		writeCh:      make(chan Frame, 256),
		closedCh:     make(chan struct{}),
		readDeadSig:  make(chan struct{}, 1),
		writeDeadSig: make(chan struct{}, 1),
	}
}

// PushText 把一条文本帧放入读队列。
func (c *Conn) PushText(s string) {
	c.PushFrame(Frame{Type: 1, Data: []byte(s)})
}

// PushFrame 把一帧放入读队列；带 Err 时 ReadMessage 直接返回该错误。
func (c *Conn) PushFrame(f Frame) {
	select {
	case c.readCh <- f:
	default:
		// 测试队列足够大；阻塞发送会掩盖测试问题，不应发生。
		panic("wsfaketest: read queue full")
	}
}

// PushReadError 使下一次 ReadMessage 返回 err。
func (c *Conn) PushReadError(err error) {
	c.PushFrame(Frame{Err: err})
}

// Pong 手动触发已安装的 pong handler，模拟收到对端 pong。
func (c *Conn) Pong() error {
	c.mu.Lock()
	h := c.pongHandler
	c.mu.Unlock()
	if h == nil {
		return nil
	}
	return h("")
}

// SetAutoPong 控制收到 ping 写帧时是否自动触发 pong handler。
func (c *Conn) SetAutoPong(enabled bool) {
	c.mu.Lock()
	c.autoPong = enabled
	c.mu.Unlock()
}

// SetWriteGate 设置写阻塞闸门；非 nil 时所有 WriteMessage 等待闸门关闭或
// 写 deadline 到期。传入 nil 解除阻塞。
func (c *Conn) SetWriteGate(gate <-chan struct{}) {
	c.mu.Lock()
	c.writeGate = gate
	c.mu.Unlock()
}

// SetWriteError 设置立即返回的写错误；nil 恢复成功写。
func (c *Conn) SetWriteError(err error) {
	c.mu.Lock()
	c.writeErr = err
	c.mu.Unlock()
}

// SetWriteHook 安装写前钩子，可按帧内容返回错误或注入检查。
func (c *Conn) SetWriteHook(h func(frameType int, data []byte) error) {
	c.writeHookMu.Lock()
	c.writeHook = h
	c.writeHookMu.Unlock()
}

// Writes 返回写入记录流。
func (c *Conn) Writes() <-chan Frame { return c.writeCh }

// ClosedCh 在 Close 被调用后关闭。
func (c *Conn) ClosedCh() <-chan struct{} { return c.closedCh }

// Closed 报告连接是否已关闭。
func (c *Conn) Closed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}

// ReadDeadline 返回最近设置的读 deadline。
func (c *Conn) ReadDeadline() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.readDeadline
}

// WriteDeadline 返回最近设置的写 deadline。
func (c *Conn) WriteDeadline() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.writeDeadline
}

// WriteCount 返回成功写入帧数。
func (c *Conn) WriteCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.writeCount
}

func (c *Conn) signal(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// ReadMessage 实现 wskeep.Conn。
func (c *Conn) ReadMessage() (int, []byte, error) {
	for {
		c.mu.Lock()
		if c.closed {
			c.mu.Unlock()
			return 0, nil, errClosed
		}
		deadline := c.readDeadline
		c.mu.Unlock()

		var timer *time.Timer
		var timerC <-chan time.Time
		if !deadline.IsZero() {
			remain := time.Until(deadline)
			if remain <= 0 {
				return 0, nil, os.ErrDeadlineExceeded
			}
			timer = time.NewTimer(remain)
			timerC = timer.C
		}
		select {
		case f := <-c.readCh:
			if timer != nil {
				timer.Stop()
			}
			if f.Err != nil {
				return 0, nil, f.Err
			}
			return f.Type, append([]byte(nil), f.Data...), nil
		case <-c.closedCh:
			if timer != nil {
				timer.Stop()
			}
			return 0, nil, errClosed
		case <-timerC:
			c.mu.Lock()
			cur := c.readDeadline
			c.mu.Unlock()
			if !cur.IsZero() && time.Now().Before(cur) {
				continue
			}
			return 0, nil, os.ErrDeadlineExceeded
		case <-c.readDeadSig:
			if timer != nil {
				timer.Stop()
			}
			continue
		}
	}
}

// WriteMessage 实现 wskeep.Conn。
func (c *Conn) WriteMessage(messageType int, data []byte) error {
	for {
		c.mu.Lock()
		if c.closed {
			c.mu.Unlock()
			return errClosed
		}
		deadline := c.writeDeadline
		gate := c.writeGate
		writeErr := c.writeErr
		c.mu.Unlock()

		if writeErr != nil {
			return writeErr
		}
		if gate == nil {
			break
		}
		var timer *time.Timer
		var timerC <-chan time.Time
		if !deadline.IsZero() {
			remain := time.Until(deadline)
			if remain <= 0 {
				return os.ErrDeadlineExceeded
			}
			timer = time.NewTimer(remain)
			timerC = timer.C
		}
		select {
		case <-gate:
			if timer != nil {
				timer.Stop()
			}
			// 闸门已打开，继续写。
		case <-c.closedCh:
			if timer != nil {
				timer.Stop()
			}
			return errClosed
		case <-timerC:
			c.mu.Lock()
			cur := c.writeDeadline
			c.mu.Unlock()
			if !cur.IsZero() && time.Now().Before(cur) {
				continue
			}
			return os.ErrDeadlineExceeded
		case <-c.writeDeadSig:
			if timer != nil {
				timer.Stop()
			}
			continue
		}
	}

	c.writeHookMu.RLock()
	hook := c.writeHook
	c.writeHookMu.RUnlock()
	if hook != nil {
		if err := hook(messageType, data); err != nil {
			return err
		}
	}

	record := Frame{Type: messageType, Data: append([]byte(nil), data...)}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return errClosed
	}
	c.writeEver = true
	c.writeCount++
	autoPong := c.autoPong && messageType == 9
	c.mu.Unlock()
	select {
	case c.writeCh <- record:
	default:
		panic("wsfaketest: write queue full")
	}
	if autoPong {
		_ = c.Pong()
	}
	return nil
}

// SetReadDeadline 实现 wskeep.Conn。
func (c *Conn) SetReadDeadline(t time.Time) error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return errClosed
	}
	c.readDeadline = t
	c.mu.Unlock()
	c.signal(c.readDeadSig)
	return nil
}

// SetWriteDeadline 实现 wskeep.Conn。
func (c *Conn) SetWriteDeadline(t time.Time) error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return errClosed
	}
	c.writeDeadline = t
	c.mu.Unlock()
	c.signal(c.writeDeadSig)
	return nil
}

// SetPongHandler 实现 wskeep.Conn。
func (c *Conn) SetPongHandler(h func(appData string) error) {
	c.mu.Lock()
	c.pongHandler = h
	c.mu.Unlock()
}

// SetReadLimit 实现 wskeep.Conn（no-op）。
func (c *Conn) SetReadLimit(int64) {}

// Close 实现 wskeep.Conn。
func (c *Conn) Close() error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	c.mu.Unlock()
	c.closeOnce.Do(func() { close(c.closedCh) })
	return nil
}

var errClosed = errors.New("wsfaketest: use of closed connection")
