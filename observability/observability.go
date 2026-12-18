// Package observability 提供 v2 的 OpenTelemetry 追踪接入。
//
// 设计约束：
//   - 未启用追踪时不注册任何 provider，所有 helper 走全局 no-op tracer，
//     调用方不需要 if enabled 分支。
//   - trace context 只通过 context.Context 在进程内传播；持久化边界
//     （spool/outbox 重放）用 Event.TraceID、event.dedup_key 等属性保持关联。
//   - 本包只负责 tracing；Prometheus 仍由 control 暴露，两者互不影响。
//   - 配置变更需要重启（热加载见 #179）。
package observability

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
)

// instrumentationName 是 remilia 自身 span 的 instrumentation scope。
const instrumentationName = "github.com/KomeiDiSanXian/remilia/v2"

// defaultServiceName 是未配置 service_name 时写入 resource 的服务名。
const defaultServiceName = "remilia"

// Config 是 tracing 配置。
type Config struct {
	// Enabled 为 false 时不创建 exporter，helper 全部退化为 no-op。
	Enabled bool
	// Endpoint 是 OTLP/HTTP 端点，例如 http://127.0.0.1:4318 或
	// https://otlp.example.com/otlp。缺少 scheme 时按 Insecure 补全。
	Endpoint string
	// ServiceName 写入 resource 的 service.name；空值使用 remilia。
	ServiceName string
	// SampleRatio 是根 span 的采样比例（0..1）；<=0 表示不采样，>=1 表示全采样。
	// 子 span 跟随父 span 的采样决定（ParentBased）。
	SampleRatio float64
	// Insecure 为 true 时使用明文 HTTP。
	Insecure bool
	// Headers 是附加到 OTLP 请求的认证/租户头。
	Headers map[string]string
}

// Shutdown 关闭 exporter 并 flush 缓冲的 span；可安全重复调用。
type Shutdown func(context.Context) error

// Setup 初始化全局 tracer provider 与 W3C 传播器，并返回关闭函数。
//
// 未启用时返回可调用的空操作关闭函数。启用但 Endpoint 为空时返回错误；
// 该函数不会主动连接 collector，连接失败只会体现在导出日志中。
func Setup(ctx context.Context, cfg Config) (Shutdown, error) {
	if !cfg.Enabled {
		return func(context.Context) error { return nil }, nil
	}
	if strings.TrimSpace(cfg.Endpoint) == "" {
		return nil, errors.New("observability: tracing endpoint is required when tracing is enabled")
	}
	endpoint := normalizeEndpoint(cfg.Endpoint, cfg.Insecure)
	if err := validateEndpoint(endpoint); err != nil {
		return nil, err
	}
	opts := []otlptracehttp.Option{
		otlptracehttp.WithEndpointURL(endpoint),
	}
	if cfg.Insecure {
		opts = append(opts, otlptracehttp.WithInsecure())
	}
	if len(cfg.Headers) > 0 {
		opts = append(opts, otlptracehttp.WithHeaders(cfg.Headers))
	}
	exp, err := otlptracehttp.New(ctx, opts...)
	if err != nil {
		return nil, fmt.Errorf("observability: create otlp exporter: %w", err)
	}
	tp, err := newTracerProvider(cfg, exp)
	if err != nil {
		_ = exp.Shutdown(context.Background())
		return nil, err
	}
	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(
		propagation.TraceContext{},
		propagation.Baggage{},
	))
	return tp.Shutdown, nil
}

// newTracerProvider 用给定 exporter 构造 SDK provider，便于测试注入内存 exporter。
func newTracerProvider(cfg Config, exp sdktrace.SpanExporter) (*sdktrace.TracerProvider, error) {
	name := strings.TrimSpace(cfg.ServiceName)
	if name == "" {
		name = defaultServiceName
	}
	res, err := resource.Merge(
		resource.Default(),
		resource.NewSchemaless(attribute.String("service.name", name)),
	)
	if err != nil {
		return nil, fmt.Errorf("observability: build resource: %w", err)
	}
	ratio := cfg.SampleRatio
	if ratio < 0 {
		ratio = 0
	}
	if ratio > 1 {
		ratio = 1
	}
	return sdktrace.NewTracerProvider(
		sdktrace.WithBatcher(exp),
		sdktrace.WithResource(res),
		sdktrace.WithSampler(sdktrace.ParentBased(sdktrace.TraceIDRatioBased(ratio))),
	), nil
}

// normalizeEndpoint 为缺少 scheme 的端点补全 http/https。
func normalizeEndpoint(endpoint string, insecure bool) string {
	ep := strings.TrimSpace(endpoint)
	if strings.Contains(ep, "://") {
		return ep
	}
	if insecure {
		return "http://" + ep
	}
	return "https://" + ep
}

// validateEndpoint 在创建 exporter 前校验 URL 结构；错误信息不回显原始
// endpoint，避免端点中的 userinfo/query 凭据进入日志或错误文本。
func validateEndpoint(endpoint string) error {
	parsed, err := url.Parse(endpoint)
	if err != nil || parsed.Host == "" ||
		(!strings.EqualFold(parsed.Scheme, "http") && !strings.EqualFold(parsed.Scheme, "https")) {
		return errors.New("observability: invalid tracing endpoint URL (want http(s) URL with host)")
	}
	return nil
}

// Tracer 返回指定名称的 tracer；未启用时由全局 no-op provider 兜底。
func Tracer(name string) trace.Tracer {
	if name == "" {
		name = instrumentationName
	}
	return otel.Tracer(name)
}

// defaultTracerProvider 记录包初始化时的全局 provider。
//
// 未调用 Setup(enabled) 且未显式 otel.SetTracerProvider 时，全局 provider
// 仍是 OTel 的默认代理；此时 Start 仍会分配非录制 span 和 context。
// 热路径（engine.Process）在默认 no-op provider 下跳过 Start，避免每事件
// 额外分配；显式安装任何 provider（含测试）后仍走正常追踪路径。
var defaultTracerProvider = otel.GetTracerProvider()

// noopSpan 是未启用追踪时返回的零值 span。
var noopSpan = trace.SpanFromContext(context.Background())

// tracingActive 报告当前是否安装了非默认的全局 tracer provider。
func tracingActive() bool {
	p := otel.GetTracerProvider()
	// 默认 provider 的动态类型是包内指针类型；不同的动态类型比较恒为 false，
	// 不会因不可比较的自定义 provider 类型触发 panic。
	return p != nil && p != defaultTracerProvider
}

// StartSpan 是 nil-safe 的 span 起点。
func StartSpan(ctx context.Context, name string, attrs ...attribute.KeyValue) (context.Context, trace.Span) {
	if ctx == nil {
		ctx = context.Background()
	}
	if !tracingActive() {
		return ctx, noopSpan
	}
	return Tracer(instrumentationName).Start(ctx, name, trace.WithAttributes(attrs...))
}

// StartEventSpan 在事件入口创建 event.ingest span。
func StartEventSpan(ctx context.Context, ev event.Event) (context.Context, trace.Span) {
	return StartEventOp(ctx, "event.ingest", ev)
}

// StartEventOp 创建带事件属性的命名 span。
func StartEventOp(ctx context.Context, name string, ev event.Event) (context.Context, trace.Span) {
	if ctx == nil {
		ctx = context.Background()
	}
	if !tracingActive() {
		return ctx, noopSpan
	}
	return StartSpan(ctx, name, EventAttrs(ev)...)
}

// StartEffectSpan 在出站入口创建 outbox.send span。
func StartEffectSpan(ctx context.Context, eff effect.Effect, extra ...attribute.KeyValue) (context.Context, trace.Span) {
	return StartEffectOp(ctx, "outbox.send", eff, extra...)
}

// StartEffectOp 创建带效果属性的命名 span。
func StartEffectOp(ctx context.Context, name string, eff effect.Effect, extra ...attribute.KeyValue) (context.Context, trace.Span) {
	if ctx == nil {
		ctx = context.Background()
	}
	if !tracingActive() {
		return ctx, noopSpan
	}
	attrs := append(EffectAttrs(eff), extra...)
	return StartSpan(ctx, name, attrs...)
}

// EventAttrs 返回事件关联属性；event.dedup_key 是跨 spool 重放稳定的关联 ID。
func EventAttrs(ev event.Event) []attribute.KeyValue {
	attrs := []attribute.KeyValue{
		attribute.String("event.id", ev.ID),
		attribute.String("event.dedup_key", ev.DedupKey),
		attribute.String("event.kind", string(ev.Kind)),
		attribute.String("event.chat_id", ev.Chat.ID),
		attribute.String("account.tenant", ev.Tenant),
		attribute.String("account.platform", ev.Platform),
		attribute.String("account.account", ev.Account),
	}
	if ev.TraceID != "" {
		attrs = append(attrs, attribute.String("event.trace_id", ev.TraceID))
	}
	return attrs
}

// EffectAttrs 返回效果关联属性；event.dedup_key 取自 Effect.ReplyTo，
// 因此文件/Redis outbox 重放后仍能与原事件关联。
func EffectAttrs(eff effect.Effect) []attribute.KeyValue {
	return []attribute.KeyValue{
		attribute.String("effect.id", eff.ID),
		attribute.String("effect.dedup_key", eff.DedupKey),
		attribute.String("effect.action", string(eff.Action)),
		attribute.String("effect.shard_key", eff.ShardKey),
		attribute.String("event.dedup_key", eff.ReplyTo),
	}
}

// TraceID 返回 ctx 中的 trace id；没有有效 span 时返回空字符串。
func TraceID(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	sc := trace.SpanContextFromContext(ctx)
	if !sc.IsValid() {
		return ""
	}
	return sc.TraceID().String()
}

// SpanContextValid 报告 ctx 是否携带可传播的 span context。
func SpanContextValid(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	return trace.SpanContextFromContext(ctx).IsValid()
}
