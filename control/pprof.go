package control

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/pprof"
	"sync"
	"time"
)

// PProfConfig 是独立 pprof listener 的配置。
type PProfConfig struct {
	// Addr 是监听地址，如 127.0.0.1:8091。
	Addr string
	// Token 非空时要求 Authorization: Bearer <token>。
	// 空 token 只允许绑定回环地址。
	Token string
}

// PProfServer 是受保护的标准库 pprof HTTP server。
//
// 默认关闭；只有显式启用时才会监听。它不依赖 admin mux，便于把 profile
// 端点限制在回环地址或单独的内网端口。
type PProfServer struct {
	cfg PProfConfig

	mu   sync.Mutex
	http *http.Server
	ln   net.Listener

	// stopStarted/stopDone/stopErr 由 mu 保护；并发 Stop 等待同一关闭流程并
	// 观察一致结果（#565/#571）。
	stopStarted bool
	stopDone    chan struct{}
	stopErr     error
}

// NewPProf 创建 pprof server，但不监听端口。
func NewPProf(cfg PProfConfig) (*PProfServer, error) {
	if cfg.Addr == "" {
		return nil, errors.New("control: pprof addr is required")
	}
	// 与 admin 一致：非回环监听必须显式配置 token，避免 profile 暴露到公网。
	if cfg.Token == "" && !isLoopbackListen(cfg.Addr) {
		return nil, fmt.Errorf("control: pprof token is required when listening on non-loopback address %q", cfg.Addr)
	}
	mux := http.NewServeMux()
	registerPProf(mux)
	s := &PProfServer{cfg: cfg}
	s.http = &http.Server{
		Handler:           tokenAuth(mux, cfg.Token),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}
	return s, nil
}

// Start 监听端口并在后台服务。
func (s *PProfServer) Start() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ln != nil {
		return errors.New("control: pprof already started")
	}
	ln, err := net.Listen("tcp", s.cfg.Addr)
	if err != nil {
		return fmt.Errorf("control: pprof listen: %w", err)
	}
	s.ln = ln
	go func() {
		_ = s.http.Serve(ln)
	}()
	return nil
}

// Addr 返回实际监听地址（支持 :0）。
func (s *PProfServer) Addr() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ln == nil {
		return ""
	}
	return s.ln.Addr().String()
}

// Stop 优雅关闭。
//
// #565：与 admin Server 一致，宽限 ctx 到期/取消时强制 Close 活动连接，
// 使 profile/trace 等长请求不会阻塞后续 shutdown 阶段。
func (s *PProfServer) Stop(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	s.mu.Lock()
	if s.stopStarted {
		done := s.stopDone
		s.mu.Unlock()
		return s.waitStop(ctx, done)
	}
	if s.ln == nil {
		s.mu.Unlock()
		return nil
	}
	s.stopStarted = true
	done := make(chan struct{})
	s.stopDone = done
	s.ln = nil
	srv := s.http
	s.mu.Unlock()

	err := srv.Shutdown(ctx)
	if err != nil {
		if closeErr := srv.Close(); closeErr != nil && !errors.Is(closeErr, http.ErrServerClosed) {
			err = errors.Join(err, closeErr)
		}
	}
	s.mu.Lock()
	s.stopErr = err
	close(done)
	s.mu.Unlock()
	return err
}

func (s *PProfServer) waitStop(ctx context.Context, done <-chan struct{}) error {
	select {
	case <-done:
		return s.stopResult()
	default:
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case <-done:
		if err := ctx.Err(); err != nil {
			return err
		}
		return s.stopResult()
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *PProfServer) stopResult() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stopErr
}

// registerPProf 把标准库 pprof handler 挂到 mux；/debug/pprof/ 覆盖命名 profile。
func registerPProf(mux *http.ServeMux) {
	mux.HandleFunc("/debug/pprof/", pprof.Index)
	mux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
	mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
	mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
	mux.HandleFunc("/debug/pprof/trace", pprof.Trace)
}

// tokenAuth 在 token 非空时校验 Bearer token；空 token 表示调用方已保证监听安全。
func tokenAuth(next http.Handler, token string) http.Handler {
	if token == "" {
		return next
	}
	want := []byte(token)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got := bearerToken(r.Header.Get("Authorization"))
		if got == "" || subtle.ConstantTimeCompare([]byte(got), want) != 1 {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
			return
		}
		next.ServeHTTP(w, r)
	})
}
