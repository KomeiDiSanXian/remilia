// Package webhook 提供通用 HTTP 入口：验签、读取 body、Append 后回 200。
//
// 它只负责“把原始投递 durable 地写入 spool”，不解析平台事件、不调用 handler。
package webhook

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

// Config 是 webhook ingress 的配置。
type Config struct {
	Account identity.AccountRef
	Spool   spool.Spool

	// Parse 把一次 HTTP 请求转换成一条或多条 Delivery；Receipt 必须稳定。
	Parse func(r *http.Request, body []byte) ([]transport.Delivery, error)
	// Verify 是可选验签；返回错误时回 401。
	Verify func(r *http.Request, body []byte) error
	// Ready 是可选 readiness；返回 false 时回 503。
	Ready func() bool

	Path              string
	Addr              string
	MaxBodyBytes      int64
	ReadHeaderTimeout time.Duration
	ShutdownTimeout   time.Duration
}

// Receiver 是 webhook ingress。
type Receiver struct {
	cfg Config

	mu       sync.Mutex
	server   *http.Server
	listener net.Listener
	addr     string
	closed   bool
}

// New 校验配置并创建 Receiver。
func New(cfg Config) (*Receiver, error) {
	if err := cfg.Account.Validate(); err != nil {
		return nil, err
	}
	if cfg.Spool == nil {
		return nil, errors.New("webhook: spool is required")
	}
	if cfg.Parse == nil {
		return nil, errors.New("webhook: parse func is required")
	}
	if cfg.Path == "" {
		cfg.Path = "/"
	}
	if cfg.Addr == "" {
		cfg.Addr = ":8080"
	}
	if cfg.MaxBodyBytes <= 0 {
		cfg.MaxBodyBytes = 4 << 20
	}
	if cfg.ReadHeaderTimeout <= 0 {
		cfg.ReadHeaderTimeout = 10 * time.Second
	}
	if cfg.ShutdownTimeout <= 0 {
		cfg.ShutdownTimeout = 10 * time.Second
	}
	return &Receiver{cfg: cfg}, nil
}

// Handler 返回 HTTP handler，便于测试或挂到已有 mux。
func (r *Receiver) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc(r.cfg.Path, r.handle)
	return mux
}

// Start 启动 HTTP server；ctx 取消时优雅关闭。
func (r *Receiver) Start(ctx context.Context) error {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return errors.New("webhook: closed")
	}
	if r.server != nil {
		r.mu.Unlock()
		return errors.New("webhook: already started")
	}
	ln, err := net.Listen("tcp", r.cfg.Addr)
	if err != nil {
		r.mu.Unlock()
		return fmt.Errorf("webhook: listen: %w", err)
	}
	srv := &http.Server{
		Handler:           r.Handler(),
		ReadHeaderTimeout: r.cfg.ReadHeaderTimeout,
	}
	r.server = srv
	r.listener = ln
	r.addr = ln.Addr().String()
	r.mu.Unlock()

	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), r.cfg.ShutdownTimeout)
		defer cancel()
		_ = r.Close(shutdownCtx)
	}()
	go func() {
		_ = srv.Serve(ln)
	}()
	return nil
}

// Addr 返回实际监听地址；Start 前为空。
func (r *Receiver) Addr() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.addr
}

// Close 优雅关闭；重复调用安全。
func (r *Receiver) Close(ctx context.Context) error {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil
	}
	r.closed = true
	srv := r.server
	ln := r.listener
	r.mu.Unlock()
	if ln != nil {
		_ = ln.Close()
	}
	if srv == nil {
		return nil
	}
	if err := srv.Shutdown(ctx); err != nil && !errors.Is(err, net.ErrClosed) {
		return err
	}
	return nil
}

func (r *Receiver) handle(w http.ResponseWriter, req *http.Request) {
	if r.cfg.Ready != nil && !r.cfg.Ready() {
		http.Error(w, "not ready", http.StatusServiceUnavailable)
		return
	}
	if req.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, req.Body, r.cfg.MaxBodyBytes))
	if err != nil {
		http.Error(w, "body too large", http.StatusRequestEntityTooLarge)
		return
	}
	if r.cfg.Verify != nil {
		if err := r.cfg.Verify(req, body); err != nil {
			http.Error(w, "invalid signature", http.StatusUnauthorized)
			return
		}
	}
	deliveries, err := r.cfg.Parse(req, body)
	if err != nil {
		http.Error(w, "invalid payload", http.StatusBadRequest)
		return
	}
	if len(deliveries) == 0 {
		http.Error(w, "empty payload", http.StatusBadRequest)
		return
	}
	for _, d := range deliveries {
		if _, err := r.cfg.Spool.Append(req.Context(), d); err != nil {
			http.Error(w, "spool unavailable", http.StatusServiceUnavailable)
			return
		}
	}
	w.WriteHeader(http.StatusOK)
}
