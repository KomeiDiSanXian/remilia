// Package webhook 提供通用签名入站 HTTP webhook 连接器。
//
// 它把签名校验通过的 JSON 请求按配置模板映射为标准 event.Event wire，生成确定性
// DedupKey/Receipt，并交给 Runtime 的 source 循环持久化到 spool。HTTP 请求只有在
// Runtime durable append 成功后调用 Ack 时才返回 200；Nack（spool 配额/故障）返回
// 503 让上游重试。原始请求头（可能包含 Authorization/secret）不会写入 spool/历史/
// 状态；错误与响应不回显 secret。
package webhook

import (
	"context"
	"errors"
	"fmt"
	"mime"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/connector"
	"github.com/KomeiDiSanXian/remilia/v2/egress"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/inboundhttp"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

// 默认值。
const (
	DefaultPath              = "/"
	DefaultReplayWindow      = 5 * time.Minute
	DefaultMaxBodyBytes      = 4 << 20 // 4 MiB
	DefaultQueueSize         = 256
	DefaultReadHeaderTimeout = 10 * time.Second
	DefaultReadTimeout       = 30 * time.Second
	DefaultIdleTimeout       = 120 * time.Second
	DefaultShutdownTimeout   = 10 * time.Second
	DefaultContentType       = "application/json"
)

// Config 是 webhook 连接器配置。
type Config struct {
	Account identity.AccountRef
	Name    string
	// ListenAddr 是本地 HTTP 监听地址；必须显式配置。
	ListenAddr string
	Path       string
	// Secret 是当前 HMAC 密钥；SecretFile 可替代它（互斥）。
	Secret     string
	SecretFile string
	// SecretPrevious/SecretPreviousFile 用于密钥轮换期间同时接受旧密钥。
	SecretPrevious     string
	SecretPreviousFile string
	// TimestampHeader/SignatureHeader 默认 X-Remilia-Timestamp / X-Remilia-Signature。
	TimestampHeader string
	SignatureHeader string
	// ReplayWindow 是时间戳前后允许偏差；默认 5 分钟。
	ReplayWindow time.Duration
	// MaxBodyBytes 是请求体大小上限；超限返回 413。
	MaxBodyBytes int64
	// ContentTypes 是允许的 Content-Type media type 列表；默认 application/json。
	ContentTypes []string
	// QueueSize 是待 Runtime 消费的 delivery 队列上限；满时 handler 等待或按请求 ctx 取消。
	QueueSize int
	// ReadHeaderTimeout/ReadTimeout/IdleTimeout/ShutdownTimeout 控制 HTTP 服务器与请求体读取截止时间。
	ReadHeaderTimeout time.Duration
	ReadTimeout       time.Duration
	IdleTimeout       time.Duration
	ShutdownTimeout   time.Duration
	Mapping           connector.Mapping
	// Now 是签名窗口与状态时间源（测试可注入）；nil 时使用 time.Now。
	Now func() time.Time
}

func (c Config) normalize() Config {
	if strings.TrimSpace(c.Path) == "" {
		c.Path = DefaultPath
	}
	if strings.TrimSpace(c.TimestampHeader) == "" {
		c.TimestampHeader = egress.HeaderTimestamp
	}
	if strings.TrimSpace(c.SignatureHeader) == "" {
		c.SignatureHeader = egress.HeaderSignature
	}
	if c.ReplayWindow == 0 {
		c.ReplayWindow = DefaultReplayWindow
	}
	if c.MaxBodyBytes == 0 {
		c.MaxBodyBytes = DefaultMaxBodyBytes
	}
	if len(c.ContentTypes) == 0 {
		c.ContentTypes = []string{DefaultContentType}
	}
	if c.QueueSize == 0 {
		c.QueueSize = DefaultQueueSize
	}
	if c.ReadHeaderTimeout == 0 {
		c.ReadHeaderTimeout = DefaultReadHeaderTimeout
	}
	if c.ReadTimeout == 0 {
		c.ReadTimeout = DefaultReadTimeout
	}
	if c.IdleTimeout == 0 {
		c.IdleTimeout = DefaultIdleTimeout
	}
	if c.ShutdownTimeout == 0 {
		c.ShutdownTimeout = DefaultShutdownTimeout
	}
	return c
}

// Validate 做配置静态校验（不监听端口、不读取 secret_file）。
//
// 供 --check 与启动路径共用；模板在 Validate 中预编译，非法模板会直接失败。
func (c Config) Validate() error {
	normalized := c.normalize()
	if err := normalized.Account.Validate(); err != nil {
		return fmt.Errorf("%w: account: %v", connector.ErrInvalidConfig, err)
	}
	if err := connector.ValidateName(normalized.Name); err != nil {
		return err
	}
	if err := validateListenAddr(normalized.ListenAddr); err != nil {
		return err
	}
	if normalized.Path == "" || !strings.HasPrefix(normalized.Path, "/") {
		return fmt.Errorf("%w: path must start with '/'", connector.ErrInvalidConfig)
	}
	if err := connector.ValidateSecretConfig(normalized.Secret, normalized.SecretFile, "webhook.secret"); err != nil {
		return err
	}
	if strings.TrimSpace(normalized.SecretPrevious) != "" && strings.TrimSpace(normalized.SecretPreviousFile) != "" {
		return fmt.Errorf("%w: webhook.secret_previous and secret_previous_file are mutually exclusive", connector.ErrInvalidConfig)
	}
	if normalized.ReplayWindow <= 0 {
		return fmt.Errorf("%w: replay_window must be > 0", connector.ErrInvalidConfig)
	}
	if normalized.MaxBodyBytes <= 0 {
		return fmt.Errorf("%w: max_body_bytes must be > 0", connector.ErrInvalidConfig)
	}
	if normalized.QueueSize <= 0 {
		return fmt.Errorf("%w: queue_size must be > 0", connector.ErrInvalidConfig)
	}
	if normalized.ReadHeaderTimeout <= 0 {
		return fmt.Errorf("%w: read_header_timeout must be > 0", connector.ErrInvalidConfig)
	}
	if normalized.ReadTimeout <= 0 {
		return fmt.Errorf("%w: read_timeout must be > 0", connector.ErrInvalidConfig)
	}
	if normalized.IdleTimeout <= 0 {
		return fmt.Errorf("%w: idle_timeout must be > 0", connector.ErrInvalidConfig)
	}
	if normalized.ShutdownTimeout <= 0 {
		return fmt.Errorf("%w: shutdown_timeout must be > 0", connector.ErrInvalidConfig)
	}
	for _, raw := range normalized.ContentTypes {
		mediaType, _, err := mime.ParseMediaType(strings.TrimSpace(raw))
		if err != nil || mediaType == "" {
			return fmt.Errorf("%w: invalid content type %q", connector.ErrInvalidConfig, raw)
		}
	}
	if _, err := connector.NewMapper(normalized.Account, normalized.Name, connector.TypeWebhook, normalized.Mapping, connector.DefaultWebhookMapping(), normalized.Now); err != nil {
		return err
	}
	return nil
}

func validateListenAddr(addr string) error {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return fmt.Errorf("%w: listen is required", connector.ErrInvalidConfig)
	}
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("%w: invalid listen address: %v", connector.ErrInvalidConfig, err)
	}
	if port == "" {
		return fmt.Errorf("%w: listen address requires a port", connector.ErrInvalidConfig)
	}
	number, err := strconv.Atoi(port)
	if err != nil || number < 0 || number > 65535 {
		return fmt.Errorf("%w: invalid listen port %q", connector.ErrInvalidConfig, port)
	}
	return nil
}

// Source 是 webhook 连接器源；同时实现 connector.Source 与 http.Handler 入口。
type Source struct {
	cfg     Config
	secrets []string
	verify  []string
	types   map[string]struct{}
	mapper  *connector.Mapper
	now     func() time.Time

	mu        sync.Mutex
	connected bool
	closed    bool
	server    *http.Server
	ln        net.Listener
	addr      string
	lastErr   string
	lastErrAt time.Time
	lastOK    time.Time
	fatalErr  string
	fatalAt   time.Time
	waiters   map[transport.Receipt][]chan error

	closeCh   chan struct{}
	closeOnce sync.Once
	deliver   chan transport.Delivery

	intake       atomic.Uint64
	accepted     atomic.Uint64
	rejected     atomic.Uint64
	duplicates   atomic.Uint64
	errors       atomic.Uint64
	backpressure atomic.Uint64
	nacks        atomic.Uint64
}

// New 校验配置、解析 secret_file 并构造 Source；不监听端口。
func New(cfg Config) (*Source, error) {
	cfg = cfg.normalize()
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	secret, err := connector.ResolveSecret(cfg.Secret, cfg.SecretFile, "webhook.secret")
	if err != nil {
		return nil, err
	}
	previous := ""
	if strings.TrimSpace(cfg.SecretPrevious) != "" || strings.TrimSpace(cfg.SecretPreviousFile) != "" {
		previous, err = connector.ResolveSecret(cfg.SecretPrevious, cfg.SecretPreviousFile, "webhook.secret_previous")
		if err != nil {
			return nil, err
		}
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	mapper, err := connector.NewMapper(cfg.Account, cfg.Name, connector.TypeWebhook, cfg.Mapping, connector.DefaultWebhookMapping(), now)
	if err != nil {
		return nil, err
	}
	types := make(map[string]struct{}, len(cfg.ContentTypes))
	for _, raw := range cfg.ContentTypes {
		mt, _, err := mime.ParseMediaType(strings.TrimSpace(raw))
		if err != nil {
			return nil, fmt.Errorf("%w: invalid content type %q", connector.ErrInvalidConfig, raw)
		}
		types[strings.ToLower(mt)] = struct{}{}
	}
	verify := []string{secret}
	if previous != "" {
		verify = append(verify, previous)
	}
	secrets := append([]string(nil), verify...)
	return &Source{
		cfg:     cfg,
		secrets: secrets,
		verify:  verify,
		types:   types,
		mapper:  mapper,
		now:     now,
		waiters: make(map[transport.Receipt][]chan error),
		closeCh: make(chan struct{}),
		deliver: make(chan transport.Delivery, cfg.QueueSize),
	}, nil
}

// Name 实现 connector.Source。
func (s *Source) Name() string { return s.cfg.Name }

// Type 实现 connector.Source。
func (s *Source) Type() connector.Type { return connector.TypeWebhook }

// Identity 实现 transport.Source。
func (s *Source) Identity() identity.AccountRef { return s.cfg.Account }

// Connect 启动 HTTP 监听；不发起外部网络请求。
func (s *Source) Connect(ctx context.Context) error {
	if err := s.ctxErr(ctx); err != nil {
		return err
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return connector.ErrClosed
	}
	if s.connected {
		s.mu.Unlock()
		return connector.ErrAlreadyConnected
	}
	s.mu.Unlock()
	ln, err := net.Listen("tcp", s.cfg.ListenAddr)
	if err != nil {
		s.recordError(fmt.Errorf("%w: %v", connector.ErrListen, err))
		return fmt.Errorf("%w: %v", connector.ErrListen, err)
	}
	srv, err := inboundhttp.NewServer(s.Handler(), inboundhttp.Timeouts{
		ReadHeaderTimeout: s.cfg.ReadHeaderTimeout,
		ReadTimeout:       s.cfg.ReadTimeout,
		IdleTimeout:       s.cfg.IdleTimeout,
	})
	if err != nil {
		_ = ln.Close()
		return err
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		_ = ln.Close()
		return connector.ErrClosed
	}
	s.server = srv
	s.ln = ln
	s.addr = ln.Addr().String()
	s.connected = true
	s.mu.Unlock()
	go func() {
		if serveErr := srv.Serve(ln); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) && !errors.Is(serveErr, net.ErrClosed) {
			s.mu.Lock()
			if !s.closed {
				s.fatalErr = connector.RedactString(serveErr.Error(), s.secrets...)
				s.fatalAt = s.now().UTC()
			}
			s.mu.Unlock()
		}
	}()
	return nil
}

// Addr 返回实际监听地址；Connect 前为空。
func (s *Source) Addr() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.addr
}

// Handler 返回 webhook 的 HTTP handler（挂载配置的 Path）。
func (s *Source) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc(s.cfg.Path, s.handle)
	return mux
}

// Ready 实现 connector.Source。
func (s *Source) Ready() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.connected && !s.closed && s.fatalErr == ""
}

// Recv 从内部队列取出一条由 HTTP 入口生成、等待 Runtime 持久化的 delivery。
func (s *Source) Recv(ctx context.Context) ([]transport.Delivery, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, connector.ErrClosed
	}
	if !s.connected {
		s.mu.Unlock()
		return nil, connector.ErrNotConnected
	}
	s.mu.Unlock()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-s.closeCh:
		return nil, connector.ErrClosed
	case d := <-s.deliver:
		return []transport.Delivery{d}, nil
	}
}

// Ack 在 Runtime 完成 durable spool append 后唤醒等待中的 HTTP 请求返回 200。
//
// 与平台适配器一致，Ack/Nack 不因 source ctx 取消而跳过确认：Runtime 在 shutdown
// 竞态中已经完成 durable append 的 delivery 仍应让 handler 得到确定结果。
func (s *Source) Ack(ctx context.Context, receipt transport.Receipt) error {
	waiters := s.takeWaiters(receipt)
	for _, ch := range waiters {
		select {
		case ch <- nil:
		default:
		}
	}
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	if closed {
		return connector.ErrClosed
	}
	return nil
}

// Nack 在 spool append 失败/配额背压时唤醒等待中的 HTTP 请求返回 503。
func (s *Source) Nack(ctx context.Context, receipt transport.Receipt, err error) error {
	s.nacks.Add(1)
	waiters := s.takeWaiters(receipt)
	if err == nil {
		err = connector.ErrSpoolUnavailable
	}
	for _, ch := range waiters {
		select {
		case ch <- err:
		default:
		}
	}
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	if closed {
		return connector.ErrClosed
	}
	return nil
}

func (s *Source) takeWaiters(receipt transport.Receipt) []chan error {
	s.mu.Lock()
	defer s.mu.Unlock()
	waiters := s.waiters[receipt]
	delete(s.waiters, receipt)
	return waiters
}

// CommitCursor 对 webhook 无意义：webhook 没有流式游标，返回 ErrInvalidCursor。
func (s *Source) CommitCursor(ctx context.Context, cursor transport.Cursor) error {
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	if closed {
		return connector.ErrClosed
	}
	if cursor == "" {
		return nil
	}
	return fmt.Errorf("%w: webhook connector has no cursor", connector.ErrInvalidCursor)
}

// Shard 实现 transport.Source：连接器不支持平台分片。
func (s *Source) Shard() (id, total int, ok bool) { return 0, 1, false }

// Close 优雅关闭 HTTP server 与所有等待中的请求；重复调用安全。
func (s *Source) Close(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	s.closeOnce.Do(func() { close(s.closeCh) })
	s.mu.Lock()
	if s.closed {
		srv := s.server
		s.mu.Unlock()
		if srv != nil {
			_ = srv.Close()
		}
		return nil
	}
	s.closed = true
	s.connected = false
	srv := s.server
	ln := s.ln
	s.mu.Unlock()
	if ln != nil {
		_ = ln.Close()
	}
	if srv == nil {
		return nil
	}
	if err := srv.Shutdown(ctx); err != nil && !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, net.ErrClosed) {
		_ = srv.Close()
		return err
	}
	return nil
}

// LastError 返回持久性监听错误；单次请求验签/映射错误不使 Runtime 长期不 ready。
func (s *Source) LastError() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fatalErr == "" {
		return nil
	}
	return errors.New(s.fatalErr)
}

// LastErrorAt 返回持久性监听错误时间。
func (s *Source) LastErrorAt() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.fatalAt
}

// Status 实现 connector.Source。
func (s *Source) Status() connector.Stats {
	s.mu.Lock()
	ready := s.connected && !s.closed && s.fatalErr == ""
	health := connector.Health{
		Ready:       ready,
		LastError:   s.lastErr,
		LastErrorAt: s.lastErrAt,
		LastSuccess: s.lastOK,
	}
	if s.fatalErr != "" {
		health.LastError = s.fatalErr
		health.LastErrorAt = s.fatalAt
	}
	s.mu.Unlock()
	return connector.Stats{
		Name:         s.cfg.Name,
		Type:         connector.TypeWebhook,
		Account:      s.cfg.Account,
		Health:       health,
		Intake:       s.intake.Load(),
		Accepted:     s.accepted.Load(),
		Rejected:     s.rejected.Load(),
		Duplicates:   s.duplicates.Load(),
		Errors:       s.errors.Load(),
		Backpressure: s.backpressure.Load(),
		QueueDepth:   len(s.deliver),
		Nacks:        s.nacks.Load(),
	}
}

func (s *Source) ctxErr(ctx context.Context) error {
	if ctx == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	if closed {
		return connector.ErrClosed
	}
	return nil
}

func (s *Source) recordError(err error) {
	if err == nil {
		return
	}
	text := connector.RedactString(err.Error(), s.secrets...)
	s.mu.Lock()
	s.lastErr = text
	s.lastErrAt = s.now().UTC()
	s.mu.Unlock()
}

func (s *Source) noteSuccess() {
	now := s.now().UTC()
	s.mu.Lock()
	s.lastOK = now
	s.mu.Unlock()
}

func (s *Source) handle(w http.ResponseWriter, r *http.Request) {
	s.intake.Add(1)
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		s.reject(w, http.StatusMethodNotAllowed, "method not allowed", connector.ErrInvalidRequest, true)
		return
	}
	if !s.Ready() {
		s.reject(w, http.StatusServiceUnavailable, "not ready", connector.ErrNotReady, true)
		return
	}
	mediaType, _, err := mime.ParseMediaType(strings.TrimSpace(r.Header.Get("Content-Type")))
	if err != nil || mediaType == "" {
		s.reject(w, http.StatusUnsupportedMediaType, "unsupported media type", connector.ErrUnsupportedMediaType, false)
		return
	}
	if _, ok := s.types[strings.ToLower(mediaType)]; !ok {
		s.reject(w, http.StatusUnsupportedMediaType, "unsupported media type", connector.ErrUnsupportedMediaType, false)
		return
	}
	// 在读取请求体之前先拒绝超限声明、过期/畸形时间戳与畸形签名头，
	// 避免未认证请求触发无界或昂贵的 body 读取；body 读取本身仍受
	// MaxBodyBytes 与 ReadTimeout 截止时间约束（#902）。
	if r.ContentLength > s.cfg.MaxBodyBytes {
		s.reject(w, http.StatusRequestEntityTooLarge, "body too large", connector.ErrBodyTooLarge, false)
		return
	}
	if err := egress.CheckTimestamp(r.Header.Get(s.cfg.TimestampHeader), s.now(), s.cfg.ReplayWindow); err != nil {
		s.reject(w, http.StatusUnauthorized, "timestamp outside replay window", connector.ErrTimestampOutsideWindow, false)
		return
	}
	if err := egress.ValidateSignatureHeader(r.Header.Get(s.cfg.SignatureHeader)); err != nil {
		s.reject(w, http.StatusUnauthorized, "invalid signature", connector.ErrInvalidSignature, false)
		return
	}
	body, err := inboundhttp.ReadBody(w, r, s.cfg.MaxBodyBytes, s.cfg.ReadTimeout)
	if err != nil {
		switch {
		case errors.Is(err, inboundhttp.ErrBodyTooLarge):
			s.reject(w, http.StatusRequestEntityTooLarge, "body too large", connector.ErrBodyTooLarge, false)
		case errors.Is(err, inboundhttp.ErrBodyTimeout):
			s.reject(w, http.StatusRequestTimeout, "request timeout", connector.ErrInvalidRequest, false)
		default:
			s.reject(w, http.StatusBadRequest, "invalid body", connector.ErrInvalidPayload, false)
		}
		return
	}
	verifyErr := egress.VerifySignature(
		r.Header.Get(s.cfg.SignatureHeader),
		r.Header.Get(s.cfg.TimestampHeader),
		body,
		s.now(),
		s.cfg.ReplayWindow,
		s.verify...,
	)
	if verifyErr != nil {
		if errors.Is(verifyErr, egress.ErrTimestamp) {
			s.reject(w, http.StatusUnauthorized, "timestamp outside replay window", connector.ErrTimestampOutsideWindow, false)
			return
		}
		s.reject(w, http.StatusUnauthorized, "invalid signature", connector.ErrInvalidSignature, false)
		return
	}
	payload, flat, err := connector.DecodeJSONPayload(body)
	if err != nil {
		s.reject(w, http.StatusBadRequest, "invalid payload", err, false)
		return
	}
	ev, err := s.mapper.Render(connector.Input{
		Payload: payload,
		Flat:    flat,
		Headers: headerMap(r.Header),
		Raw:     body,
	})
	if err != nil {
		s.reject(w, http.StatusBadRequest, "mapping failed", err, false)
		return
	}
	d, err := connector.NewDelivery(s.cfg.Name, ev, nil)
	if err != nil {
		s.reject(w, http.StatusInternalServerError, "internal error", err, false)
		return
	}
	waiter := make(chan error, 1)
	s.mu.Lock()
	if s.closed || !s.connected {
		s.mu.Unlock()
		s.reject(w, http.StatusServiceUnavailable, "not ready", connector.ErrNotReady, true)
		return
	}
	s.waiters[d.Receipt] = append(s.waiters[d.Receipt], waiter)
	s.mu.Unlock()

	select {
	case s.deliver <- d:
	case <-r.Context().Done():
		s.removeWaiter(d.Receipt, waiter)
		s.rejected.Add(1)
		return
	case <-s.closeCh:
		s.removeWaiter(d.Receipt, waiter)
		s.reject(w, http.StatusServiceUnavailable, "not ready", connector.ErrClosed, true)
		return
	}

	select {
	case waitErr := <-waiter:
		if waitErr != nil {
			s.rejected.Add(1)
			s.errors.Add(1)
			s.backpressure.Add(1)
			s.recordError(waitErr)
			http.Error(w, "spool unavailable", http.StatusServiceUnavailable)
			return
		}
		s.accepted.Add(1)
		s.noteSuccess()
		w.WriteHeader(http.StatusOK)
	case <-r.Context().Done():
		s.removeWaiter(d.Receipt, waiter)
		s.rejected.Add(1)
	case <-s.closeCh:
		s.removeWaiter(d.Receipt, waiter)
		s.reject(w, http.StatusServiceUnavailable, "not ready", connector.ErrClosed, true)
	}
}

func (s *Source) removeWaiter(receipt transport.Receipt, waiter chan error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	list := s.waiters[receipt]
	for i, ch := range list {
		if ch == waiter {
			list = append(list[:i], list[i+1:]...)
			break
		}
	}
	if len(list) == 0 {
		delete(s.waiters, receipt)
	} else {
		s.waiters[receipt] = list
	}
}

func (s *Source) reject(w http.ResponseWriter, status int, msg string, cause error, backpressure bool) {
	s.rejected.Add(1)
	s.errors.Add(1)
	if backpressure {
		s.backpressure.Add(1)
	}
	if cause != nil {
		s.recordError(fmt.Errorf("%s: %w", msg, cause))
	}
	http.Error(w, msg, status)
}

func headerMap(h http.Header) map[string]string {
	out := make(map[string]string, len(h))
	for name, values := range h {
		if len(values) == 0 {
			continue
		}
		out[name] = strings.Join(values, ", ")
	}
	return out
}

var _ connector.Source = (*Source)(nil)
