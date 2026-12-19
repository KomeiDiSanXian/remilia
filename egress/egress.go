// Package egress 提供 v2 的规范化事件出口（event egress，见 #237）。
//
// 出口把运行时已经解码、派发的事件与发送成功的效果转换成版本化 Envelope，
// 按订阅过滤后推送到外部系统。它是**可选能力**：默认关闭，未启用时不占用
// 任何 goroutine，也不改变入口与消息发送路径。
//
// 语义：
//   - 发布（PublishEvent/PublishEffect）是非阻塞的：每个订阅有独立有界队列，
//     队列满时按策略丢弃并计数，绝不等待接收方；慢订阅者不会拖慢 ingress。
//   - 投递是 at-least-once：失败按指数退避重试，重试耗尽或遇到不可重试错误
//     后写入 JSONL 死信（DLQ）；进程关闭时未投递项也进入 DLQ。
//   - 发布本身是 best-effort：队列压力、进程崩溃或订阅被移除都可能丢失事件。
//     需要严格不丢的平台应直接消费 spool/outbox。
//   - Envelope 只包含规范化字段；平台扩展 Refs 与 Segment.Extra 在发布前被
//     剥离，媒体只保留 hash/URL/ID 引用，不包含字节或本地路径。
package egress

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

// ErrUnsupportedSchema 表示 Envelope 的 schema 版本缺失或高于当前支持版本（#652）。
var ErrUnsupportedSchema = errors.New("egress: unsupported schema")

// SchemaVersion 是 Envelope 的 wire schema 版本；只增不改。
const SchemaVersion uint32 = 1

// Type 是出口载荷类型。
type Type string

const (
	// TypeEvent 表示一条规范化入口事件。
	TypeEvent Type = "event"
	// TypeEffect 表示一条已成功发送的效果。
	TypeEffect Type = "effect"
)

// DropPolicy 是订阅队列满时的丢弃策略。
type DropPolicy string

const (
	// DropOldest 丢弃队列中最旧的待投递项，保留新事件（默认）。
	DropOldest DropPolicy = "drop_oldest"
	// DropNewest 丢弃刚发布的新事件，保留队列中已有项。
	DropNewest DropPolicy = "drop_newest"
)

// Valid 报告丢弃策略是否合法。
func (p DropPolicy) Valid() bool { return p == DropOldest || p == DropNewest }

// 默认值；由 Config 归一化时补齐。
const (
	DefaultQueueSize  = 256
	DefaultWorkers    = 1
	DefaultTimeout    = 10 * time.Second
	DefaultRetryMax   = 5
	DefaultBackoff    = 500 * time.Millisecond
	DefaultMaxBackoff = 30 * time.Second
)

// Envelope 是出口的版本化 wire 信封。
//
// Schema 固定为 1：接收方必须先校验 schema，未知版本应拒绝而不是猜测。
// Type=event 时 Event 非空、Effect 为空；Type=effect 时相反。
type Envelope struct {
	Schema     uint32         `json:"schema"`
	ID         string         `json:"id"`
	Type       Type           `json:"type"`
	Tenant     string         `json:"tenant"`
	Platform   string         `json:"platform"`
	Account    string         `json:"account"`
	Kind       string         `json:"kind"`
	OccurredAt time.Time      `json:"occurred_at"`
	TraceID    string         `json:"trace_id,omitempty"`
	Event      *event.Event   `json:"event,omitempty"`
	Effect     *effect.Effect `json:"effect,omitempty"`
}

// AccountRef 返回信封所属账号。
func (e Envelope) AccountRef() identity.AccountRef {
	return identity.AccountRef{Tenant: e.Tenant, Platform: e.Platform, Account: e.Account}
}

// Validate 校验信封的最小必要字段与 schema 版本。
func (e Envelope) Validate() error {
	if e.Schema == 0 || e.Schema > SchemaVersion {
		return fmt.Errorf("%w %d (current %d)", ErrUnsupportedSchema, e.Schema, SchemaVersion)
	}
	for name, value := range map[string]string{
		"id":       e.ID,
		"tenant":   e.Tenant,
		"platform": e.Platform,
		"account":  e.Account,
		"kind":     e.Kind,
	} {
		if value == "" {
			return fmt.Errorf("egress: %s is empty", name)
		}
	}
	if e.OccurredAt.IsZero() {
		return errors.New("egress: occurred_at is zero")
	}
	switch e.Type {
	case TypeEvent:
		if e.Event == nil {
			return errors.New("egress: event payload is required for type event")
		}
		if e.Effect != nil {
			return errors.New("egress: effect payload must be empty for type event")
		}
	case TypeEffect:
		if e.Effect == nil {
			return errors.New("egress: effect payload is required for type effect")
		}
		if e.Event != nil {
			return errors.New("egress: event payload must be empty for type effect")
		}
	default:
		return fmt.Errorf("egress: unsupported type %q", e.Type)
	}
	return nil
}

// EnvelopeForEvent 把规范化事件转换成信封；Refs 与 Segment.Extra 会被剥离。
func EnvelopeForEvent(ev event.Event) Envelope {
	if ev.Schema == 0 {
		// 适配器漏填时补当前 schema，保证订阅方看到的事件自带版本。
		ev.Schema = event.SchemaVersion
	}
	ev = RedactEvent(ev)
	occurred := ev.OccurredAt
	if occurred.IsZero() {
		occurred = ev.ReceivedAt
	}
	id := ev.ID
	if id == "" {
		id = ev.DedupKey
	}
	return Envelope{
		Schema:     SchemaVersion,
		ID:         id,
		Type:       TypeEvent,
		Tenant:     ev.Tenant,
		Platform:   ev.Platform,
		Account:    ev.Account,
		Kind:       string(ev.Kind),
		OccurredAt: occurred,
		TraceID:    ev.TraceID,
		Event:      &ev,
	}
}

// EnvelopeForEffect 把已成功发送的效果转换成信封。
//
// effect 没有事件时间；occurred_at 使用发布时刻（UTC），表示“发送成功时间”。
// Segment.Extra（含本机 file_path）会被剥离，媒体只保留 hash/URL/ID。
func EnvelopeForEffect(account identity.AccountRef, e effect.Effect) Envelope {
	e = RedactEffect(e)
	id := e.ID
	if id == "" {
		id = e.DedupKey
	}
	return Envelope{
		Schema:     SchemaVersion,
		ID:         id,
		Type:       TypeEffect,
		Tenant:     account.Tenant,
		Platform:   account.Platform,
		Account:    account.Account,
		Kind:       string(e.Action),
		OccurredAt: time.Now().UTC(),
		Effect:     &e,
	}
}

// RedactEvent 返回剥离平台扩展后的副本。
//
// 剥离 Refs（平台原始扩展，可能含原始 payload/凭据）和 Segment.Extra
// （适配器私有字段，可能含本机路径或平台凭据）。MediaHash/URL/MediaID 保留；
// URL 中的 userinfo（user:pass@host）会被去掉。
func RedactEvent(ev event.Event) event.Event {
	ev.Refs = nil
	ev.Segments = RedactSegments(ev.Segments)
	ev.Sender.AvatarURL = RedactURL(ev.Sender.AvatarURL)
	if len(ev.Caps.Mentions) > 0 {
		mentions := make([]event.User, len(ev.Caps.Mentions))
		copy(mentions, ev.Caps.Mentions)
		for i := range mentions {
			mentions[i].AvatarURL = RedactURL(mentions[i].AvatarURL)
		}
		ev.Caps.Mentions = mentions
	}
	return ev
}

// RedactEffect 返回剥离适配器私有字段后的副本。
func RedactEffect(e effect.Effect) effect.Effect {
	e.Message.Segments = RedactSegments(e.Message.Segments)
	if len(e.Message.Forward) > 0 {
		forward := make([]effect.ForwardNode, len(e.Message.Forward))
		copy(forward, e.Message.Forward)
		for i := range forward {
			forward[i].Segments = RedactSegments(forward[i].Segments)
		}
		e.Message.Forward = forward
	}
	return e
}

// RedactSegments 返回去掉 Extra 与 URL userinfo 的段副本。
func RedactSegments(segments []event.Segment) []event.Segment {
	if len(segments) == 0 {
		return nil
	}
	out := make([]event.Segment, len(segments))
	for i, seg := range segments {
		seg.Extra = nil
		seg.URL = RedactURL(seg.URL)
		out[i] = seg
	}
	return out
}

// RedactURL 去掉 URL 中的 userinfo（user:pass@host），保留 scheme/host/path/query。
//
// 对 url.Parse 失败的畸形 URL 仍按 authority 中的最后一个 @ 剥离 userinfo，
// 避免凭据因非法转义等解析错误原样泄漏；无法识别 authority 时原样返回。
func RedactURL(raw string) string {
	if raw == "" {
		return raw
	}
	parsed, err := url.Parse(raw)
	if err == nil {
		if parsed.User == nil {
			return raw
		}
		parsed.User = nil
		return parsed.String()
	}
	return stripRawURLUserinfo(raw)
}

func stripRawURLUserinfo(raw string) string {
	prefix := ""
	start := 0
	if idx := strings.Index(raw, "://"); idx >= 0 {
		start = idx + 3
		prefix = raw[:start]
	} else if strings.HasPrefix(raw, "//") {
		start = 2
		prefix = "//"
	} else {
		return raw
	}
	tail := raw[start:]
	authority := tail
	suffix := ""
	if end := strings.IndexAny(tail, "/?#"); end >= 0 {
		authority = tail[:end]
		suffix = tail[end:]
	}
	at := strings.LastIndex(authority, "@")
	if at < 0 {
		return raw
	}
	return prefix + authority[at+1:] + suffix
}

// Filters 是订阅的过滤条件；空列表表示不限制该维度。
type Filters struct {
	Tenants   []string `json:"tenants,omitempty"`
	Platforms []string `json:"platforms,omitempty"`
	Accounts  []string `json:"accounts,omitempty"`
	Kinds     []string `json:"kinds,omitempty"`
	Types     []Type   `json:"types,omitempty"`
}

// filterSet 是预编译的过滤集合，避免每条事件重复构造 map。
type filterSet struct {
	tenants   map[string]struct{}
	platforms map[string]struct{}
	accounts  map[string]struct{}
	kinds     map[string]struct{}
	types     map[Type]struct{}
}

func newFilterSet(f Filters) filterSet {
	return filterSet{
		tenants:   stringSet(f.Tenants),
		platforms: stringSet(f.Platforms),
		accounts:  stringSet(f.Accounts),
		kinds:     stringSet(f.Kinds),
		types:     typeSet(f.Types),
	}
}

func stringSet(values []string) map[string]struct{} {
	if len(values) == 0 {
		return nil
	}
	out := make(map[string]struct{}, len(values))
	for _, value := range values {
		out[value] = struct{}{}
	}
	return out
}

func typeSet(values []Type) map[Type]struct{} {
	if len(values) == 0 {
		return nil
	}
	out := make(map[Type]struct{}, len(values))
	for _, value := range values {
		out[value] = struct{}{}
	}
	return out
}

func matchSet(set map[string]struct{}, value string) bool {
	if len(set) == 0 {
		return true
	}
	_, ok := set[value]
	return ok
}

// Match 报告信封是否满足过滤条件。
func (f filterSet) Match(env Envelope) bool {
	if !matchSet(f.tenants, env.Tenant) {
		return false
	}
	if !matchSet(f.platforms, env.Platform) {
		return false
	}
	if len(f.accounts) > 0 {
		if _, ok := f.accounts[env.Tenant+"/"+env.Platform+"/"+env.Account]; !ok {
			return false
		}
	}
	if !matchSet(f.kinds, env.Kind) {
		return false
	}
	if len(f.types) > 0 {
		if _, ok := f.types[env.Type]; !ok {
			return false
		}
	}
	return true
}

// RetryPolicy 是单个订阅的重试策略。
type RetryPolicy struct {
	// Max 是最大尝试次数（含首次投递），至少 1。
	Max int `json:"max"`
	// Backoff 是首次重试的等待时间；之后指数翻倍。
	Backoff time.Duration `json:"backoff"`
	// MaxBackoff 是单次退避上限；Retry-After 也会被它截断。
	MaxBackoff time.Duration `json:"max_backoff"`
}

// Subscription 是一个出口订阅。
type Subscription struct {
	Name           string        `json:"name"`
	URL            string        `json:"url"`
	Secret         string        `json:"secret"`
	SecretPrevious string        `json:"secret_previous,omitempty"`
	Timeout        time.Duration `json:"timeout"`
	Retry          RetryPolicy   `json:"retry"`
	Filters        Filters       `json:"filters"`
}

// Config 是出口配置。
type Config struct {
	Enabled    bool
	QueueSize  int
	Workers    int
	DropPolicy DropPolicy
	DLQDir     string
	// DLQRetention 是 egress JSONL 死信的保留/轮转策略；零值使用有界默认值。
	DLQRetention RetentionPolicy
	// DLQMaxListRecords 限制 API/CLI 列表的最大记录数；<=0 使用默认 10000。
	DLQMaxListRecords int
	Subscriptions     []Subscription
}

// normalize 填充默认值；不修改调用方的切片。
func (c Config) normalize() Config {
	if c.QueueSize == 0 {
		c.QueueSize = DefaultQueueSize
	}
	if c.Workers == 0 {
		c.Workers = DefaultWorkers
	}
	if c.DropPolicy == "" {
		c.DropPolicy = DropOldest
	}
	subs := make([]Subscription, len(c.Subscriptions))
	copy(subs, c.Subscriptions)
	for i := range subs {
		if subs[i].Timeout == 0 {
			subs[i].Timeout = DefaultTimeout
		}
		if subs[i].Retry.Max == 0 {
			subs[i].Retry.Max = DefaultRetryMax
		}
		if subs[i].Retry.Backoff == 0 {
			subs[i].Retry.Backoff = DefaultBackoff
		}
		if subs[i].Retry.MaxBackoff == 0 {
			subs[i].Retry.MaxBackoff = DefaultMaxBackoff
		}
	}
	c.Subscriptions = subs
	return c
}

// Validate 校验配置；内部先补齐默认值，因此可直接用于 --check。
func (c Config) Validate() error { return c.normalize().validate() }

func (c Config) validate() error {
	if c.QueueSize <= 0 {
		return fmt.Errorf("egress: queue_size must be > 0, got %d", c.QueueSize)
	}
	if c.Workers <= 0 {
		return fmt.Errorf("egress: workers must be > 0, got %d", c.Workers)
	}
	if !c.DropPolicy.Valid() {
		return fmt.Errorf("egress: unsupported drop_policy %q (drop_oldest|drop_newest)", c.DropPolicy)
	}
	if c.Enabled && len(c.Subscriptions) == 0 {
		return errors.New("egress: at least one subscription is required when enabled")
	}
	if c.Enabled && strings.TrimSpace(c.DLQDir) == "" {
		return errors.New("egress: dlq_dir is required when enabled")
	}
	seen := make(map[string]struct{}, len(c.Subscriptions))
	for i, sub := range c.Subscriptions {
		if err := sub.validate(i); err != nil {
			return err
		}
		if _, dup := seen[sub.Name]; dup {
			return fmt.Errorf("egress: duplicate subscription name %q", sub.Name)
		}
		seen[sub.Name] = struct{}{}
	}
	return nil
}

func (s Subscription) validate(index int) error {
	prefix := fmt.Sprintf("egress: subscriptions[%d]", index)
	if !validName(s.Name) {
		return fmt.Errorf("%s: invalid name %q (must match %s)", prefix, s.Name, namePattern)
	}
	prefix = fmt.Sprintf("egress: subscription %q", s.Name)
	if err := validateWebhookURL(s.URL); err != nil {
		return fmt.Errorf("%s: %w", prefix, err)
	}
	if strings.TrimSpace(s.Secret) == "" {
		return fmt.Errorf("%s: secret is required", prefix)
	}
	if s.Timeout <= 0 {
		return fmt.Errorf("%s: timeout must be > 0", prefix)
	}
	if s.Retry.Max < 1 {
		return fmt.Errorf("%s: retry.max must be >= 1", prefix)
	}
	if s.Retry.Backoff <= 0 {
		return fmt.Errorf("%s: retry.backoff must be > 0", prefix)
	}
	if s.Retry.MaxBackoff < s.Retry.Backoff {
		return fmt.Errorf("%s: retry.max_backoff must be >= retry.backoff", prefix)
	}
	for _, account := range s.Filters.Accounts {
		if _, err := identity.ParseKey(account); err != nil {
			return fmt.Errorf("%s: filters.accounts: %w", prefix, err)
		}
	}
	for _, kind := range s.Filters.Kinds {
		if strings.TrimSpace(kind) == "" {
			return fmt.Errorf("%s: filters.kinds contains an empty value", prefix)
		}
	}
	for _, typ := range s.Filters.Types {
		if typ != TypeEvent && typ != TypeEffect {
			return fmt.Errorf("%s: filters.types: unsupported type %q (event|effect)", prefix, typ)
		}
	}
	return nil
}

var namePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

func validName(name string) bool { return namePattern.MatchString(name) }

// validateWebhookURL 只允许 https，或指向回环地址的 http。
//
// URL 中不允许内嵌 userinfo（user:pass@host），避免把凭据写进配置/日志；
// 认证信息应放在 secret 或订阅方自己的基础设施里。
func validateWebhookURL(raw string) error {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return fmt.Errorf("invalid url: %w", err)
	}
	if parsed.Scheme == "" || parsed.Host == "" {
		return fmt.Errorf("invalid url %q: scheme and host are required", raw)
	}
	if parsed.User != nil {
		return errors.New("url must not embed credentials; use secret instead")
	}
	switch strings.ToLower(parsed.Scheme) {
	case "https":
		return nil
	case "http":
		host := parsed.Hostname()
		if strings.EqualFold(host, "localhost") {
			return nil
		}
		if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
			return nil
		}
		return fmt.Errorf("http is only allowed for loopback hosts, got %q; use https", parsed.Host)
	default:
		return fmt.Errorf("unsupported url scheme %q (https, or http for loopback)", parsed.Scheme)
	}
}

// Delivery 是一次待投递的信封。
//
// Body 是 Envelope 的确定性 JSON 序列化结果，同一信封在多个订阅间共享；
// Sink 实现必须只读，不得修改 Body 或 Envelope。
type Delivery struct {
	Envelope Envelope
	Body     []byte
}

// Sink 是单次投递后端（HTTP webhook、Redis Stream 等）。
//
// Deliver 返回实现 Retryable() bool 的错误时由 Dispatcher 按分类重试；
// 普通错误（网络/超时）默认可重试，PermanentError 直接进入 DLQ。
// Close 在 Dispatcher 关闭时调用一次。
type Sink interface {
	Deliver(ctx context.Context, d Delivery) error
	Close(ctx context.Context) error
}

// SubscriptionStats 是单个订阅的进程内计数快照。
type SubscriptionStats struct {
	Name       string `json:"name"`
	Delivered  uint64 `json:"delivered"`
	Failed     uint64 `json:"failed"`
	Dropped    uint64 `json:"dropped"`
	DLQ        uint64 `json:"dlq"`
	QueueDepth int    `json:"queue_depth"`
}

// Dispatcher 把信封扇出到各订阅的独立队列；零值/未启用时为 nil 安全。
type Dispatcher struct {
	cfg    Config
	subs   []*subscriber
	dlq    *DLQ
	logger *slog.Logger
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	closed atomic.Bool
	// updateMu 串行化密钥热重载（#429）。
	updateMu sync.Mutex
}

type subscriber struct {
	cfg       Subscription
	sink      Sink
	filters   filterSet
	queue     *envelopeQueue
	delivered atomic.Uint64
	failed    atomic.Uint64
	dropped   atomic.Uint64
	dlq       atomic.Uint64
}

type options struct {
	sinkFactory func(Subscription) (Sink, error)
	httpClient  *httpClientProvider
	logger      *slog.Logger
}

// Option 覆盖 Dispatcher 的默认构造（测试/Redis 适配器用）。
type Option func(*options)

// WithSinkFactory 覆盖每个订阅的默认 HTTP Sink 构造。
func WithSinkFactory(factory func(Subscription) (Sink, error)) Option {
	return func(o *options) { o.sinkFactory = factory }
}

// WithHTTPClient 设置默认 HTTP Sink 使用的客户端（共享连接池）。
func WithHTTPClient(client HTTPDoer) Option {
	return func(o *options) { o.httpClient = &httpClientProvider{client: client} }
}

// WithLogger 设置运行期日志器；默认丢弃日志（Dispatcher 不写全局 logger）。
func WithLogger(logger *slog.Logger) Option {
	return func(o *options) { o.logger = logger }
}

// New 校验配置并启动投递 worker；未启用时返回 (nil, nil)。
//
// 返回的 *Dispatcher 是 nil 安全的方法接收者：未启用或 nil 时所有 Publish*
// 都是 no-op，这样调用方可以直接注入 dispatcher.PublishEvent。
func New(cfg Config, opts ...Option) (*Dispatcher, error) {
	cfg = cfg.normalize()
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	if !cfg.Enabled {
		return nil, nil
	}
	var o options
	for _, opt := range opts {
		opt(&o)
	}
	logger := o.logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	dlq, err := OpenDLQWithOptions(cfg.DLQDir, DLQOptions{
		Retention:      cfg.DLQRetention,
		MaxListRecords: cfg.DLQMaxListRecords,
	})
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	d := &Dispatcher{
		cfg:    cfg,
		dlq:    dlq,
		logger: logger,
		ctx:    ctx,
		cancel: cancel,
	}
	var client HTTPDoer
	if o.httpClient != nil {
		client = o.httpClient.client
	}
	for _, sub := range cfg.Subscriptions {
		sink := Sink(nil)
		if o.sinkFactory != nil {
			sink, err = o.sinkFactory(sub)
		} else {
			sink, err = NewHTTP(HTTPConfig{
				URL:    sub.URL,
				Secret: sub.Secret,
				Client: client,
			})
		}
		if err != nil {
			cancel()
			d.wg.Wait()
			d.closeSinks()
			_ = d.closeDLQ()
			return nil, fmt.Errorf("egress: subscription %q: %w", sub.Name, err)
		}
		if sink == nil {
			cancel()
			d.wg.Wait()
			d.closeSinks()
			_ = d.closeDLQ()
			return nil, fmt.Errorf("egress: subscription %q: sink factory returned nil", sub.Name)
		}
		s := &subscriber{
			cfg:     sub,
			sink:    sink,
			filters: newFilterSet(sub.Filters),
			queue:   newEnvelopeQueue(cfg.QueueSize, cfg.DropPolicy),
		}
		d.subs = append(d.subs, s)
		for i := 0; i < cfg.Workers; i++ {
			d.wg.Add(1)
			go d.worker(s)
		}
	}
	d.importRequeue()
	return d, nil
}

// Enabled 报告出口是否启用。
func (d *Dispatcher) Enabled() bool { return d != nil && d.cfg.Enabled }

// PublishEvent 发布一条已派发的规范化事件；不阻塞调用方。
func (d *Dispatcher) PublishEvent(ctx context.Context, ev event.Event) {
	if d == nil {
		return
	}
	d.publish(EnvelopeForEvent(ev))
}

// PublishEffect 发布一条已成功发送的效果；不阻塞调用方。
func (d *Dispatcher) PublishEffect(ctx context.Context, account identity.AccountRef, e effect.Effect) {
	if d == nil {
		return
	}
	d.publish(EnvelopeForEffect(account, e))
}

// Publish 发布一个已经构造好的信封；不阻塞调用方。
func (d *Dispatcher) Publish(ctx context.Context, env Envelope) {
	if d == nil {
		return
	}
	d.publish(env)
}

func (d *Dispatcher) publish(env Envelope) {
	if !d.cfg.Enabled || d.closed.Load() {
		return
	}
	if err := env.Validate(); err != nil {
		d.logf(slog.LevelWarn, "egress drop invalid envelope", "delivery", env.ID, "error", err)
		return
	}
	body, err := jsonx.Marshal(env)
	if err != nil {
		d.logf(slog.LevelWarn, "egress encode envelope", "delivery", env.ID, "error", err)
		return
	}
	item := Delivery{Envelope: env, Body: body}
	for _, s := range d.subs {
		if !s.filters.Match(env) {
			continue
		}
		dropped, ok := s.queue.push(item)
		if dropped {
			s.dropped.Add(1)
			d.logf(slog.LevelWarn, "egress queue full, dropped delivery",
				"subscription", s.cfg.Name, "delivery", env.ID, "policy", d.cfg.DropPolicy)
		}
		if !ok && !dropped {
			// Close 与 Publish 的竞态：队列已关闭，按丢弃计数而不是静默丢失。
			s.dropped.Add(1)
			d.logf(slog.LevelDebug, "egress queue closed, dropped delivery",
				"subscription", s.cfg.Name, "delivery", env.ID)
		}
	}
}

// UpdateSecrets 原子应用仅涉及订阅 secret/secret_previous 的配置变更（#429）。
//
// 非密钥字段（enabled/queue/workers/subscription URL/filters/retry 等）变化返回错误，
// 由调用方报告 restart_required；成功时既有队列与 worker 继续运行，不丢事件。
func (d *Dispatcher) UpdateSecrets(cfg Config) error {
	if d == nil {
		return errors.New("egress: dispatcher is not enabled")
	}
	next := cfg.normalize()
	if err := next.validate(); err != nil {
		return err
	}
	if !next.Enabled {
		return errors.New("egress: unsupported secret hot reload: egress must remain enabled")
	}
	d.updateMu.Lock()
	defer d.updateMu.Unlock()
	if d.closed.Load() {
		return errors.New("egress: dispatcher is closed")
	}
	if len(next.Subscriptions) != len(d.subs) || !sameEgressStructure(d.cfg, next) {
		return errors.New("egress: unsupported secret hot reload: non-secret egress configuration changed")
	}
	updaters := make([]interface{ UpdateSecret(string) error }, len(next.Subscriptions))
	previousSecrets := make([]string, len(next.Subscriptions))
	for i, sub := range next.Subscriptions {
		if strings.TrimSpace(sub.Secret) == "" {
			return fmt.Errorf("egress: subscription %q: secret is required", sub.Name)
		}
		updater, ok := d.subs[i].sink.(interface{ UpdateSecret(string) error })
		if !ok {
			return fmt.Errorf("egress: subscription %q sink does not support secret hot reload", sub.Name)
		}
		updaters[i] = updater
		if i < len(d.cfg.Subscriptions) {
			previousSecrets[i] = d.cfg.Subscriptions[i].Secret
		}
	}
	for i, sub := range next.Subscriptions {
		if err := updaters[i].UpdateSecret(sub.Secret); err != nil {
			// 已更新的 sink 必须恢复旧密钥，避免被拒绝的配置留下部分轮换（#607）。
			var rollbackErrs []error
			for j := i; j >= 0; j-- {
				if previousSecrets[j] == "" {
					continue
				}
				if rbErr := updaters[j].UpdateSecret(previousSecrets[j]); rbErr != nil {
					rollbackErrs = append(rollbackErrs, fmt.Errorf("rollback subscription %q: %w", next.Subscriptions[j].Name, rbErr))
				}
			}
			if len(rollbackErrs) > 0 {
				return errors.Join(fmt.Errorf("egress: subscription %q: %w", sub.Name, err), errors.Join(rollbackErrs...))
			}
			return fmt.Errorf("egress: subscription %q: %w", sub.Name, err)
		}
	}
	for i, sub := range next.Subscriptions {
		if i < len(d.cfg.Subscriptions) {
			d.cfg.Subscriptions[i].Secret = sub.Secret
		}
	}
	return nil
}

func sameEgressStructure(a, b Config) bool {
	if a.Enabled != b.Enabled || a.QueueSize != b.QueueSize || a.Workers != b.Workers ||
		a.DropPolicy != b.DropPolicy || a.DLQDir != b.DLQDir || len(a.Subscriptions) != len(b.Subscriptions) {
		return false
	}
	for i := range a.Subscriptions {
		sa, sb := a.Subscriptions[i], b.Subscriptions[i]
		sa.Secret, sa.SecretPrevious = "", ""
		sb.Secret, sb.SecretPrevious = "", ""
		if !reflect.DeepEqual(sa, sb) {
			return false
		}
	}
	return true
}

// Stats 返回各订阅的计数快照；未启用时返回 nil。
func (d *Dispatcher) Stats() []SubscriptionStats {
	if d == nil || !d.cfg.Enabled {
		return nil
	}
	out := make([]SubscriptionStats, 0, len(d.subs))
	for _, s := range d.subs {
		out = append(out, SubscriptionStats{
			Name:       s.cfg.Name,
			Delivered:  s.delivered.Load(),
			Failed:     s.failed.Load(),
			Dropped:    s.dropped.Load(),
			DLQ:        s.dlq.Load(),
			QueueDepth: s.queue.len(),
		})
	}
	return out
}

// DLQ 返回死信存储；未启用或未配置目录时为 nil。
func (d *Dispatcher) DLQ() *DLQ {
	if d == nil {
		return nil
	}
	return d.dlq
}

func (d *Dispatcher) worker(s *subscriber) {
	defer d.wg.Done()
	for {
		item, ok := s.queue.pop(d.ctx)
		if !ok {
			return
		}
		d.deliver(s, item)
	}
}

var errShutdown = errors.New("egress: shutdown")

func (d *Dispatcher) deliver(s *subscriber, item Delivery) {
	policy := s.cfg.Retry
	attempts := 0
	for {
		if d.ctx.Err() != nil {
			d.deadLetter(s, item, attempts, errShutdown)
			return
		}
		attempts++
		ctx, cancel := context.WithTimeout(d.ctx, s.cfg.Timeout)
		err := s.sink.Deliver(ctx, item)
		cancel()
		if err == nil {
			s.delivered.Add(1)
			return
		}
		s.failed.Add(1)
		d.logf(slog.LevelWarn, "egress delivery failed",
			"subscription", s.cfg.Name, "delivery", item.Envelope.ID,
			"type", item.Envelope.Type, "kind", item.Envelope.Kind,
			"attempt", attempts, "error", err)
		if attempts >= policy.Max || !IsRetryable(err) {
			d.deadLetter(s, item, attempts, err)
			return
		}
		delay := retryDelay(policy, attempts)
		var limited interface{ RetryAfter() time.Duration }
		if errors.As(err, &limited) {
			if after := limited.RetryAfter(); after > delay {
				delay = after
			}
		}
		if delay > policy.MaxBackoff {
			delay = policy.MaxBackoff
		}
		if delay <= 0 {
			continue
		}
		timer := time.NewTimer(delay)
		select {
		case <-d.ctx.Done():
			timer.Stop()
			d.deadLetter(s, item, attempts, errors.Join(errShutdown, err))
			return
		case <-timer.C:
		}
	}
}

// retryDelay 返回带 ±20% 抖动的指数退避，避免大量订阅同时重试。
func retryDelay(policy RetryPolicy, attempt int) time.Duration {
	delay := policy.Backoff
	for i := 1; i < attempt && delay < policy.MaxBackoff; i++ {
		delay *= 2
		if delay > policy.MaxBackoff {
			delay = policy.MaxBackoff
		}
	}
	jittered := max(min(time.Duration(float64(delay)*(0.8+randFloat()*0.4)), policy.MaxBackoff), time.Millisecond)
	return jittered
}

func (d *Dispatcher) deadLetter(s *subscriber, item Delivery, attempts int, cause error) {
	if d.dlq == nil {
		d.logf(slog.LevelError, "egress dead letter without dlq",
			"subscription", s.cfg.Name, "delivery", item.Envelope.ID, "error", cause)
		return
	}
	rec := DLQRecord{
		Time:         time.Now().UTC(),
		Subscription: s.cfg.Name,
		DeliveryID:   item.Envelope.ID,
		Type:         item.Envelope.Type,
		Kind:         item.Envelope.Kind,
		Attempts:     attempts,
		Reason:       cause.Error(),
		BodyHash:     BodyHash(item.Body),
		Body:         item.Body,
	}
	if status, ok := errors.AsType[*StatusError](cause); ok {
		rec.Status = status.Code
	}
	if err := d.dlq.Append(rec); err != nil {
		d.logf(slog.LevelError, "egress dlq append",
			"subscription", s.cfg.Name, "delivery", item.Envelope.ID, "error", err)
		return
	}
	s.dlq.Add(1)
	d.logf(slog.LevelWarn, "egress delivery dead-lettered",
		"subscription", s.cfg.Name, "delivery", item.Envelope.ID, "attempts", attempts, "error", cause)
}

// importRequeue 把 remilia-dlq 手动 requeue 的信封重新入队（重启后生效）。
//
// #378：requeue 导入绝不能通过会触发 DropOldest/DropNewest 的非阻塞 push
// 丢弃信封，也不能在队列已满时清空整个 requeue 文件。这里只在队列表有空位
// 时入队，剩余未入队的信封按原顺序原子写回 requeue 文件，下次启动继续导入。
func (d *Dispatcher) importRequeue() {
	if d.dlq == nil {
		return
	}
	for _, s := range d.subs {
		envelopes, err := d.dlq.Requeued(s.cfg.Name)
		if err != nil {
			d.logf(slog.LevelWarn, "egress requeue read", "subscription", s.cfg.Name, "error", err)
			continue
		}
		if len(envelopes) == 0 {
			continue
		}
		imported := 0
		skipped := 0
		var retained []Envelope
		queueFull := false
		for _, env := range envelopes {
			if !s.filters.Match(env) {
				skipped++
				continue
			}
			body, err := jsonx.Marshal(env)
			if err != nil {
				skipped++
				continue
			}
			if queueFull {
				retained = append(retained, env)
				continue
			}
			if !s.queue.tryPush(Delivery{Envelope: env, Body: body}) {
				// 队列已满或已关闭：保留当前及后续条目，绝不触发队列丢弃策略。
				queueFull = true
				retained = append(retained, env)
				continue
			}
			imported++
		}
		if len(retained) > 0 {
			if err := d.dlq.ReplaceRequeued(s.cfg.Name, retained); err != nil {
				d.logf(slog.LevelWarn, "egress requeue retain",
					"subscription", s.cfg.Name, "retained", len(retained), "error", err)
				continue
			}
			d.logf(slog.LevelInfo, "egress requeue imported partially",
				"subscription", s.cfg.Name, "count", imported, "skipped", skipped, "retained", len(retained))
			continue
		}
		if err := d.dlq.ClearRequeued(s.cfg.Name); err != nil {
			d.logf(slog.LevelWarn, "egress requeue clear", "subscription", s.cfg.Name, "error", err)
			continue
		}
		d.logf(slog.LevelInfo, "egress requeue imported", "subscription", s.cfg.Name, "count", imported, "skipped", skipped)
	}
}

// Close 停止接受新信封，等待队列排空并关闭 sink；ctx 到期时中止在途重试，
// 剩余项写入 DLQ（reason=shutdown），保证不会静默丢弃。
func (d *Dispatcher) Close(ctx context.Context) error {
	if d == nil || !d.cfg.Enabled {
		return nil
	}
	if !d.closed.CompareAndSwap(false, true) {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	for _, s := range d.subs {
		s.queue.close()
	}
	done := make(chan struct{})
	go func() {
		d.wg.Wait()
		close(done)
	}()
	var closeErr error
	select {
	case <-done:
	case <-ctx.Done():
		closeErr = ctx.Err()
		d.cancel()
		<-done
	}
	for _, s := range d.subs {
		for {
			item, ok := s.queue.pop(context.Background())
			if !ok {
				break
			}
			d.deadLetter(s, item, 0, errShutdown)
		}
		if err := s.sink.Close(context.Background()); err != nil && closeErr == nil {
			closeErr = err
		}
	}
	d.cancel()
	if err := d.closeDLQ(); err != nil && closeErr == nil {
		closeErr = err
	}
	return closeErr
}

func (d *Dispatcher) closeSinks() {
	for _, s := range d.subs {
		if s.sink != nil {
			_ = s.sink.Close(context.Background())
		}
	}
}

func (d *Dispatcher) closeDLQ() error {
	if d.dlq == nil {
		return nil
	}
	return d.dlq.Close()
}

func (d *Dispatcher) logf(level slog.Level, msg string, args ...any) {
	if d == nil || d.logger == nil {
		return
	}
	d.logger.Log(context.Background(), level, msg, args...)
}
