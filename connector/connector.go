// Package connector 定义 v2 的非平台入站连接器（connector/source）契约与内置实现。
//
// 连接器复用现有 transport.Source / Spool / Dedup / Cursor 能力：连接器只负责把外部
// 入站事件（签名 HTTP webhook、RSS/Atom 轮询等）转换成标准 event.Event wire，并由
// Runtime 在 durable spool append 成功之后调用 Ack / CommitCursor。这样：
//   - 平台适配器（OneBot/Telegram/...）的 Source/Codec/Sink 契约保持不变；
//   - 事件进入普通 spool → dispatch → engine/matcher → plugin/outbox 路径；
//   - webhook 只有在 spool append 成功后的 Ack 到达时才向调用方返回 2xx；
//   - polling 游标只有在 Ack 之后由 CommitCursor 持久化到账号作用域 state.Store。
//
// 新增连接器实现应实现 Source 接口，并在 connector/conformance 中通过一致性套件
// 验证生命周期、就绪、append/ack、游标、去重身份、取消/关闭与错误分类。
package connector

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

// HeaderConnector 是 Delivery.Raw.Headers 中的连接器标记头。
//
// 它只出现在进程内的 delivery 记录/历史中，用来让 connector.Codec 把连接器事件
// 与平台适配器 payload 区分开；原始 HTTP 头（可能包含 Authorization/secret）不会
// 写入 spool 或历史。
const HeaderConnector = "X-Remilia-Connector"

// Type 是连接器类型。
type Type string

const (
	// TypeWebhook 是签名入站 HTTP webhook。
	TypeWebhook Type = "webhook"
	// TypePoll 是条件 HTTP 轮询（RSS/Atom）。
	TypePoll Type = "poll"
)

// Valid 报告连接器类型是否受支持。
func (t Type) Valid() bool { return t == TypeWebhook || t == TypePoll }

// 错误分类。
//
// 所有连接器的错误都应包装这些哨兵错误，便于 HTTP 状态映射、运维分类与
// conformance 套件断言；错误文本不得包含 secret、Authorization 头或原始凭据。
var (
	// ErrClosed 表示连接器已经关闭。
	ErrClosed = errors.New("connector: closed")
	// ErrNotConnected 表示连接器尚未 Connect。
	ErrNotConnected = errors.New("connector: not connected")
	// ErrAlreadyConnected 表示重复 Connect。
	ErrAlreadyConnected = errors.New("connector: already connected")
	// ErrNotReady 表示连接器未就绪（例如 webhook 尚未开始监听）。
	ErrNotReady = errors.New("connector: not ready")
	// ErrInvalidCursor 表示游标格式非法或不属于当前连接器。
	ErrInvalidCursor = errors.New("connector: invalid cursor")
	// ErrInvalidSignature 表示签名缺失、格式错误或不匹配。
	ErrInvalidSignature = errors.New("connector: invalid signature")
	// ErrTimestampOutsideWindow 表示请求时间戳超出防重放窗口。
	ErrTimestampOutsideWindow = errors.New("connector: timestamp outside replay window")
	// ErrBodyTooLarge 表示请求/响应体超过大小上限。
	ErrBodyTooLarge = errors.New("connector: body too large")
	// ErrUnsupportedMediaType 表示 Content-Type 不在允许列表。
	ErrUnsupportedMediaType = errors.New("connector: unsupported media type")
	// ErrInvalidPayload 表示原始 payload 无法解析。
	ErrInvalidPayload = errors.New("connector: invalid payload")
	// ErrMapping 表示 payload-to-event 模板映射失败或缺少必要字段。
	ErrMapping = errors.New("connector: mapping failed")
	// ErrSpoolUnavailable 表示 spool 不可用或拒绝追加。
	ErrSpoolUnavailable = errors.New("connector: spool unavailable")
	// ErrBackpressure 表示入口队列/spool 背压。
	ErrBackpressure = errors.New("connector: backpressure")
	// ErrUpstream 表示轮询上游 HTTP 错误、超时或连接失败。
	ErrUpstream = errors.New("connector: upstream error")
	// ErrParse 表示 feed / 响应解析失败。
	ErrParse = errors.New("connector: parse error")
	// ErrState 表示游标/健康状态存储读写失败或 schema 不兼容。
	ErrState = errors.New("connector: state error")
	// ErrInvalidConfig 表示连接器配置非法。
	ErrInvalidConfig = errors.New("connector: invalid config")
	// ErrInvalidRequest 表示 HTTP 请求方法/路径等不合法。
	ErrInvalidRequest = errors.New("connector: invalid request")
	// ErrListen 表示 webhook 监听失败。
	ErrListen = errors.New("connector: listen failed")
)

// Health 是连接器的可观测健康快照。
//
// LastError/LastErrorAt 是最近一次错误；对于持久性错误（如 polling 上游失败或
// 游标状态读写失败），对应来源会同时通过 Source.LastError 暴露给 Runtime，
// 使 /readyz 反映入口不可用，并在成功后自动清理。
type Health struct {
	Ready               bool      `json:"ready"`
	LastError           string    `json:"last_error,omitempty"`
	LastErrorAt         time.Time `json:"last_error_at,omitzero"`
	LastSuccess         time.Time `json:"last_success,omitzero"`
	ConsecutiveFailures int       `json:"consecutive_failures,omitempty"`
	BackoffUntil        time.Time `json:"backoff_until,omitzero"`
}

// Stats 是连接器状态/计数快照，供 admin API、Prometheus 与测试使用。
//
// 不包含 URL、请求头、secret、原始 payload 或游标内容，避免敏感信息进入状态面。
type Stats struct {
	Name     string              `json:"name"`
	Type     Type                `json:"type"`
	Account  identity.AccountRef `json:"account"`
	Health   Health              `json:"health"`
	Intake   uint64              `json:"intake"`
	Accepted uint64              `json:"accepted"`
	Rejected uint64              `json:"rejected"`
	// Duplicates 是重复入站被识别并幂等接受的次数（不重复生成事件）。
	Duplicates uint64 `json:"duplicates"`
	// Errors 是处理失败的累计次数（签名/时间戳/解析/映射/上游/状态等）。
	Errors uint64 `json:"errors"`
	// Backpressure 是 spool 不可用/入口队列满/配额背压的累计次数。
	Backpressure uint64 `json:"backpressure"`
	// QueueDepth 是当前等待被 Runtime 消费或在途的 delivery 数。
	QueueDepth int `json:"queue_depth"`
	// Nacks 是 Runtime 在 spool append 失败后 Nack 的次数。
	Nacks uint64 `json:"nacks,omitempty"`
	// CursorErrors 是游标/状态持久化失败次数。
	CursorErrors uint64 `json:"cursor_errors,omitempty"`
}

// Source 是连接器入站源契约。
//
// 它嵌入现有 transport.Source 与 transport.CursorCommitter，因此可以直接放入
// runtime.Config.Sources，由 Runtime 负责 spool append → Ack → CommitCursor 顺序。
// 实现还必须提供名称/类型、就绪状态、状态快照与持久错误（Runtime 的 readiness
// 通过 LastError/LastErrorAt 观察 source 健康）。
type Source interface {
	transport.Source
	transport.CursorCommitter
	Name() string
	Type() Type
	Ready() bool
	Status() Stats
	// LastError 返回尚未恢复的持久性错误；nil 表示健康。
	LastError() error
	// LastErrorAt 返回持久性错误最近一次发生时间。
	LastErrorAt() time.Time
}

var namePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// ValidateName 校验连接器名称（与 egress 订阅名保持同一格式）。
func ValidateName(name string) error {
	if !namePattern.MatchString(name) {
		return fmt.Errorf("%w: invalid connector name %q (must match %s)", ErrInvalidConfig, name, namePattern)
	}
	return nil
}

// ValidateSecretConfig 做静态校验：secret 与 secret_file 至少配置一个且互斥。
//
// 它不读取文件，供 --check 等纯配置校验使用；实际文件读取由 ResolveSecret 完成。
func ValidateSecretConfig(secret, secretFile, key string) error {
	if strings.TrimSpace(secret) != "" && strings.TrimSpace(secretFile) != "" {
		return fmt.Errorf("%w: %s: secret and secret_file are mutually exclusive", ErrInvalidConfig, key)
	}
	if strings.TrimSpace(secret) == "" && strings.TrimSpace(secretFile) == "" {
		return fmt.Errorf("%w: %s: secret or secret_file is required", ErrInvalidConfig, key)
	}
	return nil
}

// ResolveSecret 解析可选的 secret_file 引用。
//
// 直接值保持原样（允许包含空格），文件内容只去掉末尾换行；错误只包含配置键与
// 文件系统错误，不包含 secret 内容。
func ResolveSecret(secret, secretFile, key string) (string, error) {
	if strings.TrimSpace(secret) != "" && strings.TrimSpace(secretFile) != "" {
		return "", fmt.Errorf("%w: %s: secret and secret_file are mutually exclusive", ErrInvalidConfig, key)
	}
	if strings.TrimSpace(secretFile) == "" {
		return secret, nil
	}
	data, err := os.ReadFile(secretFile)
	if err != nil {
		return "", fmt.Errorf("%w: %s: read secret_file: %v", ErrInvalidConfig, key, err)
	}
	resolved := strings.TrimRight(string(data), "\r\n")
	if strings.TrimSpace(resolved) == "" {
		return "", fmt.Errorf("%w: %s: secret_file is empty", ErrInvalidConfig, key)
	}
	return resolved, nil
}

// ValidateURL 校验连接器出站/轮询 URL：只允许 https，或回环地址的 http；
// 不允许 URL 内嵌 userinfo（凭据应放 secret/secret_file 或请求头）。
//
// 错误文本不包含完整 URL，避免查询参数中的临时凭据进入日志/错误。
func ValidateURL(raw string) error {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return fmt.Errorf("%w: url is required", ErrInvalidConfig)
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return fmt.Errorf("%w: invalid url: %v", ErrInvalidConfig, err)
	}
	if parsed.Scheme == "" || parsed.Host == "" {
		return fmt.Errorf("%w: invalid url: scheme and host are required", ErrInvalidConfig)
	}
	if parsed.User != nil {
		return fmt.Errorf("%w: url must not embed credentials; use secret_file or headers", ErrInvalidConfig)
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
		return fmt.Errorf("%w: http is only allowed for loopback hosts; use https", ErrInvalidConfig)
	default:
		return fmt.Errorf("%w: unsupported url scheme %q (https, or http for loopback)", ErrInvalidConfig, parsed.Scheme)
	}
}

// Codec 把连接器 delivery 的 event.Event JSON 解码出来，并把平台 delivery 委托给
// 原始平台 Codec；Encode 始终委托平台 Codec。
//
// 这是 app 接线使用的零侵入组合：未配置连接器时根本不构造它；配置连接器时把它
// 包在平台 Codec 外层，Raw.Headers[HeaderConnector] 只由连接器写入。
type Codec struct {
	// Platform 是账号的平台 Codec；nil 时只能解码连接器 delivery。
	Platform transport.Codec
}

// NewCodec 构造包装平台 Codec 的连接器 Codec。
func NewCodec(platform transport.Codec) *Codec {
	return &Codec{Platform: platform}
}

// Decode 实现 transport.Codec。
func (c *Codec) Decode(d transport.Delivery) (event.Event, error) {
	if name := d.Raw.Headers[HeaderConnector]; name != "" {
		var ev event.Event
		if err := jsonx.Unmarshal(d.Raw.Payload, &ev); err != nil {
			return event.Event{}, fmt.Errorf("%w: decode connector %q event: %v", ErrInvalidPayload, name, err)
		}
		if ev.Schema == 0 {
			ev.Schema = event.SchemaVersion
		}
		if ev.Seq == 0 {
			ev.Seq = d.Seq
		}
		if err := ev.Validate(); err != nil {
			return event.Event{}, fmt.Errorf("%w: connector %q event: %v", ErrInvalidPayload, name, err)
		}
		return ev, nil
	}
	if c == nil || c.Platform == nil {
		return event.Event{}, fmt.Errorf("%w: platform codec is not configured", ErrInvalidConfig)
	}
	return c.Platform.Decode(d)
}

// Encode 实现 transport.Codec。
func (c *Codec) Encode(e effect.Effect) (transport.RawCommand, error) {
	if c == nil || c.Platform == nil {
		return transport.RawCommand{}, fmt.Errorf("%w: platform codec is not configured", ErrInvalidConfig)
	}
	return c.Platform.Encode(e)
}

// WrapPlatformCodec 在配置了连接器时返回 connector.Codec；否则原样返回平台 Codec，
// 保持未启用连接器的账号行为完全不变。
func WrapPlatformCodec(platform transport.Codec, connectors int) transport.Codec {
	if connectors <= 0 {
		return platform
	}
	return NewCodec(platform)
}

// CloseSources 关闭一组连接器源并合并错误；Close 对已关闭源应保持幂等。
func CloseSources(sources []transport.Source) error {
	var errs []error
	for _, src := range sources {
		if src == nil {
			continue
		}
		if err := src.Close(context.Background()); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
