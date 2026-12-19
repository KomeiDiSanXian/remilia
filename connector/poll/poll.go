// Package poll 提供条件 HTTP 轮询（RSS/Atom）连接器。
//
// 语义：
//   - 每次 Recv 周期按 interval 发起 GET；携带已持久化的 ETag/Last-Modified
//     （If-None-Match / If-Modified-Since），304 表示没有新条目；
//   - 新条目按确定性身份（guid/id → link → 内容摘要）映射为标准 event.Event；
//   - 只有 Runtime 在 durable spool append 成功之后调用 Ack 的 delivery 才从待确认
//     队列移除；Nack 保留 delivery 以便重试；
//   - CommitCursor 把 Seen 集合、ETag/Last-Modified 与持久错误/健康状态写入账号作用域
//     state.Store；崩溃后重启会从旧游标重新拉取，spool 按确定性 Receipt 去重；
//   - 上游失败/解析失败使用指数退避，并把 LastError/LastErrorAt/失败次数/下次重试
//     时间持久化到 state.Store 与 Status()，成功后自动恢复。
package poll

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/connector"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/httpguard"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

// 默认值。
const (
	DefaultInterval       = 30 * time.Second
	DefaultTimeout        = 10 * time.Second
	DefaultMaxBodyBytes   = 4 << 20 // 4 MiB
	DefaultMaxItems       = 100
	DefaultMaxSeen        = 1024
	DefaultBackoffInitial = time.Second
	DefaultBackoffMax     = 30 * time.Second
	DefaultUserAgent      = "remilia-connector-poll/1"
	DefaultSecretHeader   = "Authorization"
	DefaultSecretPrefix   = "Bearer "

	// StateSchemaVersion 是轮询游标/健康状态 JSON 的 schema 版本。
	StateSchemaVersion = 1
	// StateKey 是游标状态在 namespace 内的 key。
	StateKey = "cursor"
	// CursorPrefix 是 Poll 生成的 transport.Cursor 前缀。
	CursorPrefix = "poll:"
)

// StateNamespace 返回连接器使用的 state.Store namespace（调用方应传入账号作用域 Store）。
func StateNamespace(name string) string { return "connector:" + name }

// Config 是轮询连接器配置。
type Config struct {
	Account identity.AccountRef
	Name    string
	// State 必须是账号作用域的 state.Store；游标/健康状态写入 namespace connector:<name>。
	State state.Store

	URL string
	// Headers 是每次请求附加的静态头；值不应包含凭据，凭据优先使用 Secret/SecretFile。
	Headers map[string]string
	// Secret/SecretFile 是可选的认证凭据（互斥）；会写入 SecretHeader。
	Secret       string
	SecretFile   string
	SecretHeader string
	SecretPrefix string

	Interval time.Duration
	Timeout  time.Duration
	// MaxBodyBytes 是响应体大小上限。
	MaxBodyBytes int64
	// MaxItems 是单次 PollOnce 最多返回的新 delivery 数；剩余条目下次轮询继续处理。
	MaxItems int
	// MaxSeen 是 Seen 集合的最大长度（FIFO 淘汰旧身份），保证状态增长有界。
	MaxSeen int
	// BackoffInitial/BackoffMax 是失败后的指数退避边界。
	BackoffInitial time.Duration
	BackoffMax     time.Duration
	UserAgent      string
	Mapping        connector.Mapping
	// HTTPClient 可选；默认使用带同主机重定向限制的客户端。
	HTTPClient *http.Client
	// Now 是时间源（测试可注入）；nil 时使用 time.Now。
	Now func() time.Time
	// Wait 是等待 hook（测试可注入）；nil 时使用计时器。参数 d 为正的等待时长。
	Wait func(ctx context.Context, d time.Duration) error
}

func (c Config) normalize() Config {
	if c.Interval == 0 {
		c.Interval = DefaultInterval
	}
	if c.Timeout == 0 {
		c.Timeout = DefaultTimeout
	}
	if c.MaxBodyBytes == 0 {
		c.MaxBodyBytes = DefaultMaxBodyBytes
	}
	if c.MaxItems == 0 {
		c.MaxItems = DefaultMaxItems
	}
	if c.MaxSeen == 0 {
		c.MaxSeen = DefaultMaxSeen
	}
	if c.BackoffInitial == 0 {
		c.BackoffInitial = DefaultBackoffInitial
	}
	if c.BackoffMax == 0 {
		c.BackoffMax = DefaultBackoffMax
	}
	if c.UserAgent == "" {
		c.UserAgent = DefaultUserAgent
	}
	if strings.TrimSpace(c.SecretHeader) == "" {
		c.SecretHeader = DefaultSecretHeader
	}
	if c.SecretPrefix == "" {
		c.SecretPrefix = DefaultSecretPrefix
	}
	return c
}

// Validate 做静态校验（不读取 secret_file、不访问网络、不读写 state）。
func (c Config) Validate() error {
	n := c.normalize()
	if err := n.Account.Validate(); err != nil {
		return fmt.Errorf("%w: account: %v", connector.ErrInvalidConfig, err)
	}
	if err := connector.ValidateName(n.Name); err != nil {
		return err
	}
	if err := connector.ValidateURL(n.URL); err != nil {
		return err
	}
	if strings.TrimSpace(n.Secret) != "" && strings.TrimSpace(n.SecretFile) != "" {
		return fmt.Errorf("%w: poll.secret and secret_file are mutually exclusive", connector.ErrInvalidConfig)
	}
	if err := validateHeader(n.SecretHeader, "x"); err != nil {
		return fmt.Errorf("%w: secret_header: %v", connector.ErrInvalidConfig, err)
	}
	for name, value := range n.Headers {
		if err := validateHeader(name, value); err != nil {
			return fmt.Errorf("%w: headers: %v", connector.ErrInvalidConfig, err)
		}
		switch strings.ToLower(strings.TrimSpace(name)) {
		case "if-none-match", "if-modified-since":
			return fmt.Errorf("%w: headers must not set %q; conditional headers come from cursor state", connector.ErrInvalidConfig, name)
		}
		if (strings.TrimSpace(n.Secret) != "" || strings.TrimSpace(n.SecretFile) != "") && strings.EqualFold(name, n.SecretHeader) {
			return fmt.Errorf("%w: headers must not set secret_header %q; use secret/secret_file", connector.ErrInvalidConfig, n.SecretHeader)
		}
	}
	if n.Interval <= 0 {
		return fmt.Errorf("%w: interval must be > 0", connector.ErrInvalidConfig)
	}
	if n.Timeout <= 0 {
		return fmt.Errorf("%w: timeout must be > 0", connector.ErrInvalidConfig)
	}
	if n.MaxBodyBytes <= 0 {
		return fmt.Errorf("%w: max_body_bytes must be > 0", connector.ErrInvalidConfig)
	}
	if n.MaxItems <= 0 {
		return fmt.Errorf("%w: max_items must be > 0", connector.ErrInvalidConfig)
	}
	if n.MaxSeen <= 0 {
		return fmt.Errorf("%w: max_seen must be > 0", connector.ErrInvalidConfig)
	}
	if n.BackoffInitial <= 0 {
		return fmt.Errorf("%w: backoff_initial must be > 0", connector.ErrInvalidConfig)
	}
	if n.BackoffMax < n.BackoffInitial {
		return fmt.Errorf("%w: backoff_max must be >= backoff_initial", connector.ErrInvalidConfig)
	}
	if _, err := connector.NewMapper(n.Account, n.Name, connector.TypePoll, n.Mapping, connector.DefaultPollMapping(), n.Now); err != nil {
		return err
	}
	return nil
}

func validateHeader(name, value string) error {
	if name == "" {
		return errors.New("header name is empty")
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') {
			continue
		}
		switch c {
		case '!', '#', '$', '%', '&', '\'', '*', '+', '-', '.', '^', '_', '`', '|', '~':
			continue
		}
		return fmt.Errorf("invalid header name %q", name)
	}
	if strings.ContainsAny(value, "\r\n\x00") {
		return fmt.Errorf("header %q contains control characters", name)
	}
	return nil
}

// pollState 是持久化到 state.Store 的游标/健康状态（schema 版本只增不改）。
type pollState struct {
	SchemaVersion       int       `json:"schema_version"`
	ETag                string    `json:"etag,omitempty"`
	LastModified        string    `json:"last_modified,omitempty"`
	Seen                []string  `json:"seen,omitempty"`
	LastSuccess         time.Time `json:"last_success,omitzero"`
	LastError           string    `json:"last_error,omitempty"`
	LastErrorAt         time.Time `json:"last_error_at,omitzero"`
	ConsecutiveFailures int       `json:"consecutive_failures,omitempty"`
	BackoffUntil        time.Time `json:"backoff_until,omitzero"`
}

func (s pollState) clone() pollState {
	out := s
	out.Seen = append([]string(nil), s.Seen...)
	return out
}

type Source struct {
	cfg       Config
	state     state.Store
	secret    string
	headers   map[string]string
	secrets   []string
	mapper    *connector.Mapper
	now       func() time.Time
	client    *http.Client
	ownHTTP   bool
	namespace string

	pollMu sync.Mutex
	mu     sync.Mutex

	connected bool
	closed    bool
	loaded    bool
	current   pollState
	seenSet   map[string]struct{}

	pending      map[transport.Receipt]transport.Delivery
	pendingOrder []transport.Receipt

	batchActive       bool
	batchComplete     bool
	batchETag         string
	batchLastModified string
	batchSet          map[string]struct{}

	closeCtx    context.Context
	closeCancel context.CancelFunc

	intake       atomic.Uint64
	accepted     atomic.Uint64
	rejected     atomic.Uint64
	duplicates   atomic.Uint64
	errors       atomic.Uint64
	backpressure atomic.Uint64
	nacks        atomic.Uint64
	cursorErrors atomic.Uint64
}

// New 校验配置、解析 secret_file 并构造轮询连接器；不发起网络请求。
func New(cfg Config) (*Source, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	cfg = cfg.normalize()
	if cfg.State == nil {
		return nil, fmt.Errorf("%w: poll connector %q requires a state.Store", connector.ErrInvalidConfig, cfg.Name)
	}
	secret, err := resolveOptionalSecret(cfg.Secret, cfg.SecretFile, "poll.secret")
	if err != nil {
		return nil, err
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	mapper, err := connector.NewMapper(cfg.Account, cfg.Name, connector.TypePoll, cfg.Mapping, connector.DefaultPollMapping(), now)
	if err != nil {
		return nil, err
	}
	headers := make(map[string]string, len(cfg.Headers)+2)
	for name, value := range cfg.Headers {
		headers[http.CanonicalHeaderKey(name)] = value
	}
	redactSecrets := []string{secret}
	if secret != "" {
		headers[http.CanonicalHeaderKey(cfg.SecretHeader)] = cfg.SecretPrefix + secret
		redactSecrets = append(redactSecrets, cfg.SecretPrefix+secret)
	}
	for name, value := range headers {
		lower := strings.ToLower(name)
		if strings.ContainsAny(lower, "auth") || strings.Contains(lower, "token") || strings.Contains(lower, "secret") ||
			strings.Contains(lower, "cookie") || strings.Contains(lower, "key") || strings.Contains(lower, "password") {
			if value != "" {
				redactSecrets = append(redactSecrets, value)
				if fields := strings.Fields(value); len(fields) >= 2 {
					switch strings.ToLower(fields[0]) {
					case "bearer", "basic", "token":
						redactSecrets = append(redactSecrets, fields[1])
					}
				}
			}
		}
	}
	client := cfg.HTTPClient
	ownHTTP := false
	if client == nil {
		client = newDefaultClient()
		ownHTTP = true
	}
	closeCtx, closeCancel := context.WithCancel(context.Background())
	return &Source{
		cfg:         cfg,
		state:       cfg.State,
		secret:      secret,
		headers:     headers,
		secrets:     uniqueNonEmpty(redactSecrets),
		mapper:      mapper,
		now:         now,
		client:      client,
		ownHTTP:     ownHTTP,
		namespace:   StateNamespace(cfg.Name),
		seenSet:     make(map[string]struct{}),
		pending:     make(map[transport.Receipt]transport.Delivery),
		batchSet:    make(map[string]struct{}),
		closeCtx:    closeCtx,
		closeCancel: closeCancel,
	}, nil
}

func uniqueNonEmpty(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, v := range values {
		if v == "" {
			continue
		}
		if _, ok := seen[v]; ok {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	return out
}

func resolveOptionalSecret(secret, secretFile, key string) (string, error) {
	if strings.TrimSpace(secretFile) == "" {
		return secret, nil
	}
	return connector.ResolveSecret(secret, secretFile, key)
}

func newDefaultClient() *http.Client {
	transport := &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   5 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		TLSHandshakeTimeout:   5 * time.Second,
		MaxIdleConns:          8,
		MaxIdleConnsPerHost:   2,
		IdleConnTimeout:       90 * time.Second,
		ExpectContinueTimeout: time.Second,
		ForceAttemptHTTP2:     true,
	}
	return &http.Client{
		Transport:     transport,
		CheckRedirect: checkPollRedirect,
	}
}

// checkPollRedirect 对每一跳重定向执行端点准入：只允许 http/https，明文 http
// 仅限回环地址；scheme/host/有效端口任一变化（含 HTTPS→HTTP 降级）均拒绝，
// 并在拒绝前清空请求头，避免 Authorization/secret_header/自定义秘密头被转发。
func checkPollRedirect(req *http.Request, via []*http.Request) error {
	reject := func(message string) error {
		httpguard.ClearRequestHeaders(req)
		return errors.New(message)
	}
	if req == nil || req.URL == nil {
		return reject("poll: invalid redirect url")
	}
	if len(via) >= httpguard.MaxRedirects {
		return reject("poll: too many redirects")
	}
	u := req.URL
	if u.Host == "" || u.Hostname() == "" || u.User != nil || u.Opaque != "" {
		return reject("poll: invalid redirect url")
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
	case "http":
	default:
		return reject("poll: unsupported redirect scheme")
	}
	if len(via) > 0 {
		if first := via[0]; first != nil && first.URL != nil {
			if httpguard.IsHTTPSDowngrade(first.URL, u) {
				return reject("poll: https downgrade redirect refused")
			}
			if !httpguard.SameOrigin(first.URL, u) {
				return reject("poll: cross-host redirect refused")
			}
		}
		if last := via[len(via)-1]; last != nil && last.URL != nil {
			if httpguard.IsHTTPSDowngrade(last.URL, u) {
				return reject("poll: https downgrade redirect refused")
			}
			if !httpguard.SameOrigin(last.URL, u) {
				return reject("poll: cross-host redirect refused")
			}
		}
	}
	if strings.EqualFold(u.Scheme, "http") && !httpguard.IsLoopbackHost(u.Hostname()) {
		return reject("poll: non-loopback http redirect refused")
	}
	return nil
}

// Name 实现 connector.Source。
func (s *Source) Name() string { return s.cfg.Name }

// Type 实现 connector.Source。
func (s *Source) Type() connector.Type { return connector.TypePoll }

// Identity 实现 transport.Source。
func (s *Source) Identity() identity.AccountRef { return s.cfg.Account }

// Connect 加载持久化游标/健康状态并标记就绪。
func (s *Source) Connect(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	s.pollMu.Lock()
	defer s.pollMu.Unlock()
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

	loaded := pollState{SchemaVersion: StateSchemaVersion}
	raw, err := s.state.Get(ctx, s.namespace, StateKey)
	switch {
	case err == nil:
		if err := jsonx.Unmarshal(raw, &loaded); err != nil {
			return s.redactErr(fmt.Errorf("%w: decode cursor state: %v", connector.ErrState, err))
		}
		if loaded.SchemaVersion != StateSchemaVersion {
			return s.redactErr(fmt.Errorf("%w: unsupported cursor schema %d", connector.ErrState, loaded.SchemaVersion))
		}
		if len(loaded.Seen) > s.cfg.MaxSeen {
			loaded.Seen = loaded.Seen[len(loaded.Seen)-s.cfg.MaxSeen:]
		}
	case errors.Is(err, state.ErrNotFound):
		// 首次启动。
	default:
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return s.redactErr(fmt.Errorf("%w: load cursor state: %v", connector.ErrState, err))
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return connector.ErrClosed
	}
	s.current = loaded
	s.seenSet = make(map[string]struct{}, len(loaded.Seen))
	for _, id := range loaded.Seen {
		s.seenSet[id] = struct{}{}
	}
	s.loaded = true
	s.connected = true
	s.mu.Unlock()
	return nil
}

// Close 停止后续轮询并取消在途请求/等待；重复调用安全。
func (s *Source) Close(ctx context.Context) error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	s.connected = false
	s.mu.Unlock()
	s.closeCancel()
	if s.ownHTTP {
		s.client.CloseIdleConnections()
	}
	return nil
}

// Ready 实现 connector.Source：已连接、未关闭且没有未恢复的持久错误。
func (s *Source) Ready() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.connected && !s.closed && s.current.LastError == ""
}

// LastError 返回持久化健康状态中的错误；成功轮询/304 后清空。
func (s *Source) LastError() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.current.LastError == "" {
		return nil
	}
	return errors.New(s.current.LastError)
}

// LastErrorAt 返回持久化健康状态中最近错误时间。
func (s *Source) LastErrorAt() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.current.LastErrorAt
}

// Status 实现 connector.Source。
func (s *Source) Status() connector.Stats {
	s.mu.Lock()
	ready := s.connected && !s.closed && s.current.LastError == ""
	health := connector.Health{
		Ready:               ready,
		LastError:           s.current.LastError,
		LastErrorAt:         s.current.LastErrorAt,
		LastSuccess:         s.current.LastSuccess,
		ConsecutiveFailures: s.current.ConsecutiveFailures,
		BackoffUntil:        s.current.BackoffUntil,
	}
	depth := len(s.pendingOrder)
	s.mu.Unlock()
	return connector.Stats{
		Name:         s.cfg.Name,
		Type:         connector.TypePoll,
		Account:      s.cfg.Account,
		Health:       health,
		Intake:       s.intake.Load(),
		Accepted:     s.accepted.Load(),
		Rejected:     s.rejected.Load(),
		Duplicates:   s.duplicates.Load(),
		Errors:       s.errors.Load(),
		Backpressure: s.backpressure.Load(),
		QueueDepth:   depth,
		Nacks:        s.nacks.Load(),
		CursorErrors: s.cursorErrors.Load(),
	}
}

// Recv 实现 transport.Source：循环轮询/退避，返回新 delivery；上游错误通过持久健康
// 状态与 Next backoff 在内部恢复，不终止 source goroutine，只有 ctx 取消/Close 退出。
func (s *Source) Recv(ctx context.Context) ([]transport.Delivery, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := s.lifecycleErr(); err != nil {
			return nil, err
		}
		deliveries, err := s.PollOnce(ctx)
		if err == nil {
			if len(deliveries) > 0 {
				return deliveries, nil
			}
			if err := s.wait(ctx, s.cfg.Interval); err != nil {
				return nil, err
			}
			continue
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		if errors.Is(err, connector.ErrClosed) {
			return nil, err
		}
		if err := s.wait(ctx, s.backoffDelay()); err != nil {
			return nil, err
		}
	}
}

func (s *Source) lifecycleErr() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return connector.ErrClosed
	}
	if !s.connected {
		return connector.ErrNotConnected
	}
	return nil
}

func (s *Source) wait(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		d = time.Millisecond
	}
	reqCtx, cancel := s.withClose(ctx)
	defer cancel()
	if err := reqCtx.Err(); err != nil {
		return s.contextErr(ctx)
	}
	if s.cfg.Wait != nil {
		err := s.cfg.Wait(reqCtx, d)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if s.isClosed() {
				return connector.ErrClosed
			}
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if s.isClosed() {
			return connector.ErrClosed
		}
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-s.closeCtx.Done():
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return connector.ErrClosed
	case <-timer.C:
		return nil
	}
}

func (s *Source) contextErr(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.isClosed() {
		return connector.ErrClosed
	}
	return ctx.Err()
}

func (s *Source) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

func (s *Source) withClose(ctx context.Context) (context.Context, context.CancelFunc) {
	reqCtx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(s.closeCtx, cancel)
	if s.closeCtx.Err() != nil {
		cancel()
	}
	return reqCtx, func() {
		stop()
		cancel()
	}
}

// PollOnce 执行一次条件 GET（或返回尚未确认的 pending delivery）。
//
// 它是确定性的测试入口：不等待 interval/backoff，直接返回本次发生的新 delivery 或
// 包装错误；失败时记录持久错误状态与退避时间。Recv 在其外层实现等待与重试。
func (s *Source) PollOnce(ctx context.Context) ([]transport.Delivery, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.pollMu.Lock()
	defer s.pollMu.Unlock()

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, connector.ErrClosed
	}
	if !s.connected {
		s.mu.Unlock()
		return nil, connector.ErrNotConnected
	}
	if len(s.pendingOrder) > 0 {
		out := make([]transport.Delivery, 0, len(s.pendingOrder))
		for _, receipt := range s.pendingOrder {
			if d, ok := s.pending[receipt]; ok {
				out = append(out, cloneDelivery(d))
			}
		}
		s.mu.Unlock()
		return out, nil
	}
	etag := s.current.ETag
	lastMod := s.current.LastModified
	s.mu.Unlock()

	reqCtx, cancelClose := s.withClose(ctx)
	defer cancelClose()
	timeoutCtx, cancelTimeout := context.WithTimeout(reqCtx, s.cfg.Timeout)
	defer cancelTimeout()

	req, err := http.NewRequestWithContext(timeoutCtx, http.MethodGet, s.cfg.URL, nil)
	if err != nil {
		return nil, s.recordFailure(ctx, fmt.Errorf("%w: build request failed", connector.ErrInvalidConfig), 0)
	}
	for name, value := range s.headers {
		req.Header.Set(name, value)
	}
	if req.Header.Get("User-Agent") == "" && s.cfg.UserAgent != "" {
		req.Header.Set("User-Agent", s.cfg.UserAgent)
	}
	if etag != "" {
		req.Header.Set("If-None-Match", etag)
	}
	if lastMod != "" {
		req.Header.Set("If-Modified-Since", lastMod)
	}

	resp, err := s.client.Do(req)
	if err != nil {
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if s.isClosed() {
			return nil, connector.ErrClosed
		}
		if errors.Is(timeoutCtx.Err(), context.DeadlineExceeded) {
			return nil, s.recordFailure(ctx, fmt.Errorf("%w: request timed out", connector.ErrUpstream), 0)
		}
		if urlErr, ok := errors.AsType[*url.Error](err); ok {
			err = urlErr.Err
		}
		return nil, s.recordFailure(ctx, fmt.Errorf("%w: %v", connector.ErrUpstream, err), 0)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusNotModified {
		if etag == "" && lastMod == "" {
			return nil, s.recordFailure(ctx, fmt.Errorf("%w: unexpected 304 without conditional headers", connector.ErrUpstream), 0)
		}
		newETag := resp.Header.Get("ETag")
		if newETag == "" {
			newETag = etag
		}
		newLastMod := resp.Header.Get("Last-Modified")
		if newLastMod == "" {
			newLastMod = lastMod
		}
		if err := s.persistNoItemsSuccess(ctx, newETag, newLastMod); err != nil {
			return nil, err
		}
		return nil, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		retryAfter := parseRetryAfter(resp.Header.Get("Retry-After"), s.now().UTC())
		statusText := http.StatusText(resp.StatusCode)
		if statusText == "" {
			statusText = "status " + strconv.Itoa(resp.StatusCode)
		}
		return nil, s.recordFailure(ctx, fmt.Errorf("%w: http status %d %s", connector.ErrUpstream, resp.StatusCode, statusText), retryAfter)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, s.cfg.MaxBodyBytes+1))
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if s.isClosed() {
			return nil, connector.ErrClosed
		}
		return nil, s.recordFailure(ctx, fmt.Errorf("%w: read response body failed", connector.ErrUpstream), 0)
	}
	if int64(len(body)) > s.cfg.MaxBodyBytes {
		return nil, s.recordFailure(ctx, fmt.Errorf("%w: response body exceeds max_body_bytes", connector.ErrBodyTooLarge), 0)
	}
	respETag := resp.Header.Get("ETag")
	respLastMod := resp.Header.Get("Last-Modified")
	if strings.TrimSpace(string(body)) == "" {
		if err := s.persistNoItemsSuccess(ctx, respETag, respLastMod); err != nil {
			return nil, err
		}
		return nil, nil
	}
	feed, err := parseFeed(body)
	if err != nil {
		return nil, s.recordFailure(ctx, err, 0)
	}
	deliveries, batchIDs, duplicates, truncated, mappingErr := s.buildDeliveries(ctx, feed)
	if mappingErr != nil {
		return nil, s.recordFailure(ctx, mappingErr, 0)
	}
	if len(deliveries) == 0 {
		if err := s.persistNoItemsSuccess(ctx, respETag, respLastMod); err != nil {
			return nil, err
		}
		s.duplicates.Add(duplicates)
		return nil, nil
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, connector.ErrClosed
	}
	if ctx.Err() != nil {
		s.mu.Unlock()
		return nil, ctx.Err()
	}
	now := s.now().UTC()
	s.clearFailureLocked(now)
	s.pending = make(map[transport.Receipt]transport.Delivery, len(deliveries))
	s.pendingOrder = make([]transport.Receipt, 0, len(deliveries))
	for _, d := range deliveries {
		s.pending[d.Receipt] = cloneDelivery(d)
		s.pendingOrder = append(s.pendingOrder, d.Receipt)
	}
	s.batchActive = true
	s.batchComplete = !truncated
	s.batchETag = respETag
	s.batchLastModified = respLastMod
	s.batchSet = make(map[string]struct{}, len(batchIDs))
	for _, id := range batchIDs {
		s.batchSet[id] = struct{}{}
	}
	s.mu.Unlock()
	s.intake.Add(uint64(len(deliveries)))
	s.duplicates.Add(duplicates)
	return deliveries, nil
}

func (s *Source) buildDeliveries(ctx context.Context, feed feedResult) ([]transport.Delivery, []string, uint64, bool, error) {
	var deliveries []transport.Delivery
	var batchIDs []string
	var duplicates uint64
	truncated := false
	batchSeen := make(map[string]struct{}, len(feed.Items))
	s.mu.Lock()
	defer s.mu.Unlock()
	if ctx.Err() != nil {
		return nil, nil, 0, false, ctx.Err()
	}
	for _, item := range feed.Items {
		if _, ok := s.seenSet[item.DedupID]; ok {
			duplicates++
			continue
		}
		if _, ok := batchSeen[item.DedupID]; ok {
			duplicates++
			continue
		}
		if len(deliveries) >= s.cfg.MaxItems {
			truncated = true
			break
		}
		ev, err := s.mapper.Render(connector.Input{
			Payload: item.View,
			Flat:    item.View,
			Headers: map[string]string{},
			Raw:     []byte(item.DedupID),
		})
		if err != nil {
			return nil, nil, 0, false, err
		}
		cursor := transport.Cursor(CursorPrefix + item.DedupID)
		delivery, err := connector.NewDelivery(s.cfg.Name, ev, &cursor)
		if err != nil {
			return nil, nil, 0, false, err
		}
		batchSeen[item.DedupID] = struct{}{}
		batchIDs = append(batchIDs, item.DedupID)
		deliveries = append(deliveries, delivery)
	}
	return deliveries, batchIDs, duplicates, truncated, nil
}

func (s *Source) persistNoItemsSuccess(ctx context.Context, etag, lastModified string) error {
	persistCtx := context.WithoutCancel(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return connector.ErrClosed
	}
	snapshot := s.current.clone()
	now := s.now().UTC()
	s.clearFailureLocked(now)
	s.current.ETag = etag
	s.current.LastModified = lastModified
	if err := s.saveStateLocked(persistCtx); err != nil {
		s.restoreStateLocked(snapshot)
		s.recordStateFailureLocked(now, err)
		return s.redactedStateError(err)
	}
	return nil
}

func (s *Source) clearFailureLocked(now time.Time) {
	s.current.LastError = ""
	s.current.LastErrorAt = time.Time{}
	s.current.ConsecutiveFailures = 0
	s.current.BackoffUntil = time.Time{}
	s.current.LastSuccess = now
}

func (s *Source) restoreStateLocked(snapshot pollState) {
	s.current = snapshot
	s.seenSet = make(map[string]struct{}, len(snapshot.Seen))
	for _, id := range snapshot.Seen {
		s.seenSet[id] = struct{}{}
	}
}

func (s *Source) saveStateLocked(ctx context.Context) error {
	raw, err := jsonx.Marshal(s.current)
	if err != nil {
		return err
	}
	return s.state.Put(ctx, s.namespace, StateKey, raw)
}

func (s *Source) recordStateFailureLocked(now time.Time, cause error) {
	text := connector.RedactString(fmt.Sprintf("%s: %v", connector.ErrState, cause), s.secrets...)
	s.current.LastError = text
	s.current.LastErrorAt = now
	s.cursorErrors.Add(1)
	s.errors.Add(1)
	s.rejected.Add(1)
}

func (s *Source) redactedStateError(cause error) error {
	return s.redactErr(fmt.Errorf("%w: %v", connector.ErrState, cause))
}

func (s *Source) recordFailure(ctx context.Context, cause error, retryAfter time.Duration) error {
	red := s.redactErr(cause)
	now := s.now().UTC()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.current.ConsecutiveFailures++
	delay := backoffDelay(s.current.ConsecutiveFailures, s.cfg.BackoffInitial, s.cfg.BackoffMax)
	if retryAfter > delay {
		delay = min(retryAfter, s.cfg.BackoffMax)
	}
	s.current.LastError = red.Error()
	s.current.LastErrorAt = now
	s.current.BackoffUntil = now.Add(delay)
	s.errors.Add(1)
	s.rejected.Add(1)
	persistCtx := context.WithoutCancel(ctx)
	if err := s.saveStateLocked(persistCtx); err != nil {
		s.cursorErrors.Add(1)
	}
	return red
}

func (s *Source) backoffDelay() time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now().UTC()
	if !s.current.BackoffUntil.IsZero() {
		if remaining := s.current.BackoffUntil.Sub(now); remaining > 0 {
			return remaining
		}
	}
	failures := s.current.ConsecutiveFailures
	if failures <= 0 {
		failures = 1
	}
	return backoffDelay(failures, s.cfg.BackoffInitial, s.cfg.BackoffMax)
}

func backoffDelay(failures int, initial, maxDelay time.Duration) time.Duration {
	if failures <= 0 {
		failures = 1
	}
	if initial <= 0 {
		initial = DefaultBackoffInitial
	}
	if maxDelay < initial {
		maxDelay = initial
	}
	delay := initial
	for i := 1; i < failures && delay < maxDelay; i++ {
		if delay > maxDelay/2 {
			delay = maxDelay
			break
		}
		delay *= 2
	}
	if delay > maxDelay {
		delay = maxDelay
	}
	return delay
}

func parseRetryAfter(value string, now time.Time) time.Duration {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0
	}
	if seconds, err := strconv.Atoi(value); err == nil {
		if seconds <= 0 {
			return 0
		}
		return time.Duration(seconds) * time.Second
	}
	if at, err := http.ParseTime(value); err == nil {
		if delay := at.Sub(now); delay > 0 {
			return delay
		}
	}
	return 0
}

func (s *Source) redactErr(cause error) error {
	if cause == nil {
		return nil
	}
	text := connector.RedactString(cause.Error(), s.secrets...)
	sentinels := []error{
		connector.ErrUpstream,
		connector.ErrParse,
		connector.ErrBodyTooLarge,
		connector.ErrMapping,
		connector.ErrState,
		connector.ErrInvalidPayload,
		connector.ErrInvalidConfig,
	}
	for _, sentinel := range sentinels {
		if !errors.Is(cause, sentinel) {
			continue
		}
		detail := strings.TrimPrefix(text, sentinel.Error())
		detail = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(detail), ":"))
		if detail == "" {
			return sentinel
		}
		return fmt.Errorf("%w: %s", sentinel, detail)
	}
	return errors.New(text)
}

// Ack 在 Runtime 完成 durable spool append 后移除待确认 delivery 并计数。
func (s *Source) Ack(ctx context.Context, receipt transport.Receipt) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return connector.ErrClosed
	}
	if _, ok := s.pending[receipt]; ok {
		delete(s.pending, receipt)
		s.removePendingOrderLocked(receipt)
		s.accepted.Add(1)
	}
	return nil
}

// Nack 保留待确认 delivery 以便下次 Recv 重试；不推进游标。
func (s *Source) Nack(ctx context.Context, receipt transport.Receipt, err error) error {
	s.nacks.Add(1)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return connector.ErrClosed
	}
	if _, ok := s.pending[receipt]; ok {
		s.backpressure.Add(1)
	}
	return nil
}

func (s *Source) removePendingOrderLocked(receipt transport.Receipt) {
	for i, item := range s.pendingOrder {
		if item == receipt {
			s.pendingOrder = append(s.pendingOrder[:i], s.pendingOrder[i+1:]...)
			break
		}
	}
}

// CommitCursor 持久化已确认条目的 Seen 集合与批次 ETag/Last-Modified。
//
// 游标提交使用去取消的 context 写入 state.Store，保证 Runtime 在 shutdown 竞态中
// 已经 durable append 的事件不会因 source ctx 取消而丢失游标更新。
func (s *Source) CommitCursor(ctx context.Context, cursor transport.Cursor) error {
	raw := string(cursor)
	if !strings.HasPrefix(raw, CursorPrefix) {
		return fmt.Errorf("%w: %q", connector.ErrInvalidCursor, raw)
	}
	dedupID := strings.TrimPrefix(raw, CursorPrefix)
	if dedupID == "" {
		return fmt.Errorf("%w: empty cursor", connector.ErrInvalidCursor)
	}
	persistCtx := context.WithoutCancel(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return connector.ErrClosed
	}
	snapshot := s.current.clone()
	batchSnapshot := struct {
		active   bool
		complete bool
		etag     string
		lastMod  string
		set      map[string]struct{}
	}{
		active:   s.batchActive,
		complete: s.batchComplete,
		etag:     s.batchETag,
		lastMod:  s.batchLastModified,
		set:      make(map[string]struct{}, len(s.batchSet)),
	}
	for id := range s.batchSet {
		batchSnapshot.set[id] = struct{}{}
	}
	now := s.now().UTC()
	if _, ok := s.seenSet[dedupID]; !ok {
		s.seenSet[dedupID] = struct{}{}
		s.current.Seen = append(s.current.Seen, dedupID)
		if len(s.current.Seen) > s.cfg.MaxSeen {
			drop := len(s.current.Seen) - s.cfg.MaxSeen
			for _, old := range s.current.Seen[:drop] {
				delete(s.seenSet, old)
			}
			s.current.Seen = append([]string(nil), s.current.Seen[drop:]...)
		}
	}
	if s.batchActive {
		delete(s.batchSet, dedupID)
		if len(s.batchSet) == 0 {
			if s.batchComplete {
				s.current.ETag = s.batchETag
				s.current.LastModified = s.batchLastModified
			}
			s.batchActive = false
			s.batchComplete = false
			s.batchETag = ""
			s.batchLastModified = ""
		}
	}
	if err := s.saveStateLocked(persistCtx); err != nil {
		s.restoreStateLocked(snapshot)
		s.batchActive = batchSnapshot.active
		s.batchComplete = batchSnapshot.complete
		s.batchETag = batchSnapshot.etag
		s.batchLastModified = batchSnapshot.lastMod
		s.batchSet = batchSnapshot.set
		s.recordStateFailureLocked(now, err)
		return s.redactedStateError(err)
	}
	return nil
}

// Shard 实现 transport.Source：连接器不支持平台分片。
func (s *Source) Shard() (id, total int, ok bool) { return 0, 1, false }

func cloneDelivery(d transport.Delivery) transport.Delivery {
	c := d
	c.Raw.Payload = append([]byte(nil), d.Raw.Payload...)
	if d.Raw.Headers != nil {
		c.Raw.Headers = make(map[string]string, len(d.Raw.Headers))
		maps.Copy(c.Raw.Headers, d.Raw.Headers)
	}
	if d.Cursor != nil {
		cursor := *d.Cursor
		c.Cursor = &cursor
	}
	return c
}

var _ connector.Source = (*Source)(nil)
