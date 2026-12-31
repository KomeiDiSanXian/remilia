// Package inboundhttp 提供入站 HTTP 服务器与请求体读取的共享加固原语。
//
// 所有对外监听入站请求的适配器/连接器都应通过 NewServer 设置
// ReadHeaderTimeout、ReadTimeout、IdleTimeout 与 MaxHeaderBytes，并在读取
// 请求体时通过 ReadBody 同时应用大小上限与请求级读取截止时间，避免慢速
// 请求或超大 body 长期占用 goroutine/连接（#902）。
//
// 本包只提供确定性策略原语，不包含平台签名或业务解析逻辑。
package inboundhttp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"
)

const (
	// DefaultReadHeaderTimeout 是默认请求头读取超时。
	DefaultReadHeaderTimeout = 10 * time.Second
	// DefaultReadTimeout 是默认完整请求（含请求体）读取超时。
	DefaultReadTimeout = 30 * time.Second
	// DefaultIdleTimeout 是 keep-alive 空闲连接超时。
	DefaultIdleTimeout = 120 * time.Second
	// DefaultMaxHeaderBytes 是默认请求头上限（1 MiB）。
	DefaultMaxHeaderBytes = 1 << 20
)

var (
	// ErrInvalidTimeout 表示配置了负数超时。
	ErrInvalidTimeout = errors.New("inboundhttp: timeout must be >= 0")
	// ErrBodyTooLarge 表示请求体超过调用方声明的上限。
	ErrBodyTooLarge = errors.New("inboundhttp: request body too large")
	// ErrBodyTimeout 表示读取请求体超过截止时间。
	ErrBodyTimeout = errors.New("inboundhttp: request body read timed out")
)

// Timeouts 是一组入站 HTTP 服务器超时配置；零值字段使用默认值。
type Timeouts struct {
	ReadHeaderTimeout time.Duration
	ReadTimeout       time.Duration
	IdleTimeout       time.Duration
	MaxHeaderBytes    int
}

// Normalize 校验负值并补齐零值默认值。
func (t Timeouts) Normalize() (Timeouts, error) {
	if t.ReadHeaderTimeout < 0 || t.ReadTimeout < 0 || t.IdleTimeout < 0 {
		return Timeouts{}, ErrInvalidTimeout
	}
	if t.ReadHeaderTimeout == 0 {
		t.ReadHeaderTimeout = DefaultReadHeaderTimeout
	}
	if t.ReadTimeout == 0 {
		t.ReadTimeout = DefaultReadTimeout
	}
	if t.IdleTimeout == 0 {
		t.IdleTimeout = DefaultIdleTimeout
	}
	if t.MaxHeaderBytes <= 0 {
		t.MaxHeaderBytes = DefaultMaxHeaderBytes
	}
	return t, nil
}

// NewServer 按 Timeouts 构造入站 HTTP 服务器。
func NewServer(handler http.Handler, t Timeouts) (*http.Server, error) {
	normalized, err := t.Normalize()
	if err != nil {
		return nil, err
	}
	return &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: normalized.ReadHeaderTimeout,
		ReadTimeout:       normalized.ReadTimeout,
		IdleTimeout:       normalized.IdleTimeout,
		MaxHeaderBytes:    normalized.MaxHeaderBytes,
	}, nil
}

// ReadBody 在大小上限与读取截止时间内读取完整请求体。
//
// 先检查 Content-Length（超限时不读取 body），再为底层连接设置读取截止时间，
// 并通过 http.MaxBytesReader 有界读取，确保 chunked/未知长度请求也会被有界
// 截断。只有完整消费请求体（读到 EOF 且长度未超限）后才清除本次 handler 设置
// 的 deadline，保证 keep-alive 连接可复用；任何错误、超时或超限路径都会把
// deadline 置为已过期并标记 requestTooLarge（真实 net/http server），让服务器
// 跳过或立即终止 handler 返回后的未读 body drain，避免慢客户端在 chunk 中途
// 停滞时无界占用连接/goroutine（#902）。
func ReadBody(w http.ResponseWriter, r *http.Request, maxBytes int64, timeout time.Duration) ([]byte, error) {
	if r == nil {
		return nil, errors.New("inboundhttp: nil request")
	}
	if maxBytes <= 0 {
		return nil, errors.New("inboundhttp: max body bytes must be > 0")
	}
	if r.ContentLength > maxBytes {
		expireReadDeadline(w)
		return nil, ErrBodyTooLarge
	}
	if r.Body == nil {
		return []byte{}, nil
	}
	if timeout <= 0 {
		timeout = DefaultReadTimeout
	}
	complete := false
	if w != nil {
		rc := http.NewResponseController(w)
		if err := rc.SetReadDeadline(time.Now().Add(timeout)); err == nil {
			defer func() {
				if complete {
					// 请求体已完整消费：清除本次 handler deadline，允许后续
					// keep-alive 请求复用连接。
					_ = rc.SetReadDeadline(time.Time{})
					return
				}
				// 错误/超时/超限后 body 可能仍未读到 EOF；把 deadline 置为
				// 已过期，使 net/http 的 post-handler drain 立即失败并关闭
				// 连接，而不是在 deadline 归零后被停滞客户端无限阻塞。
				_ = rc.SetReadDeadline(expiredReadDeadline())
			}()
		}
	}
	var reader io.Reader
	if w != nil {
		reader = http.MaxBytesReader(w, r.Body, maxBytes)
	} else {
		reader = io.LimitReader(r.Body, maxBytes+1)
	}
	data, err := io.ReadAll(reader)
	if err != nil {
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			return nil, ErrBodyTooLarge
		}
		if IsTimeout(err) {
			return nil, fmt.Errorf("%w: %w", ErrBodyTimeout, err)
		}
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, ErrBodyTooLarge
	}
	complete = true
	return data, nil
}

func expireReadDeadline(w http.ResponseWriter) {
	if w == nil {
		return
	}
	_ = http.NewResponseController(w).SetReadDeadline(expiredReadDeadline())
}

func expiredReadDeadline() time.Time {
	return time.Unix(1, 0)
}

// IsTimeout 报告错误是否为读取超时（含 context deadline / net.Error timeout）。
func IsTimeout(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrBodyTimeout) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}
