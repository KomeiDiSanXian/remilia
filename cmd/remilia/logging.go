package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"

	"github.com/KomeiDiSanXian/remilia/v2/internal/app"
	"github.com/KomeiDiSanXian/remilia/v2/secret"
)

// normalizeLogFormat 归一化日志格式；空值回落到 text。
func normalizeLogFormat(format string) string {
	return app.NormalizeLogFormat(format)
}

// parseLogLevel 把配置值映射为 slog.Level。
func parseLogLevel(level string) (slog.Level, error) {
	return app.ParseLogLevel(level)
}

// logManager 持有可热加载的 slog handler 与日志文件。
//
// 热加载不重建插件/runtime：handler 通过 swappableHandler 原地替换，
// 之前分发出去的 *slog.Logger 自动使用新的 level/format/file。
// 标准库 log 的输出通过 Write 走同一组 sink（console + 环形缓冲 + 文件）。
type logManager struct {
	console io.Writer
	ring    io.Writer

	mu        sync.RWMutex
	cfg       LoggingConfig
	sink      logSink
	swappable *swappableHandler
	logger    *slog.Logger
	redactor  *secret.Registry
}

// logSink 是一次配置生成的全部输出状态；整体替换保证一致。
type logSink struct {
	handler slog.Handler
	file    *os.File
	writer  io.Writer // 标准库 log 的 sink
}

// newLogManager 按配置构造日志器。
//
// console 通常是 os.Stderr；ring 是进程内日志环形缓冲（可为 nil）。
// file 非空时目录自动创建，文件以 0600 追加写入；console 输出始终保留。
func newLogManager(cfg LoggingConfig, console, ring io.Writer) (*logManager, error) {
	return newLogManagerWithRedactor(cfg, console, ring, nil)
}

// newLogManagerWithRedactor 构造带密钥脱敏的日志管理器（#429）。
func newLogManagerWithRedactor(cfg LoggingConfig, console, ring io.Writer, redactor *secret.Registry) (*logManager, error) {
	if console == nil {
		console = io.Discard
	}
	m := &logManager{console: console, ring: ring, redactor: redactor}
	sink, err := m.build(cfg)
	if err != nil {
		return nil, err
	}
	m.cfg = cfg
	m.sink = sink
	m.swappable = newSwappableHandler(sink.handler)
	m.logger = slog.New(m.swappable)
	return m, nil
}

// build 构造一组新的输出状态；失败时不改动任何运行中的状态。
func (m *logManager) build(cfg LoggingConfig) (logSink, error) {
	level, err := parseLogLevel(cfg.Level)
	if err != nil {
		return logSink{}, err
	}
	format := normalizeLogFormat(cfg.Format)
	if format != "text" && format != "json" {
		return logSink{}, fmt.Errorf("logging.format: unsupported format %q (text|json)", cfg.Format)
	}

	handlerWriters := []io.Writer{m.console}
	var file *os.File
	if cfg.File != "" {
		if dir := filepath.Dir(cfg.File); dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return logSink{}, fmt.Errorf("logging.file: %w", err)
			}
		}
		f, err := os.OpenFile(cfg.File, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			return logSink{}, fmt.Errorf("logging.file: %w", err)
		}
		file = f
		handlerWriters = append(handlerWriters, f)
	}

	opts := &slog.HandlerOptions{Level: level, AddSource: cfg.AddSource}
	handlerWriter := secret.NewRedactingWriter(io.MultiWriter(handlerWriters...), m.redactor)
	var handler slog.Handler
	if format == "json" {
		handler = slog.NewJSONHandler(handlerWriter, opts)
	} else {
		handler = slog.NewTextHandler(handlerWriter, opts)
	}
	handler = secret.NewRedactingHandler(handler, m.redactor)

	stdWriters := []io.Writer{m.console}
	if m.ring != nil {
		stdWriters = append(stdWriters, m.ring)
	}
	if file != nil {
		stdWriters = append(stdWriters, file)
	}
	stdWriter := secret.NewRedactingWriter(io.MultiWriter(stdWriters...), m.redactor)
	return logSink{handler: handler, file: file, writer: stdWriter}, nil
}

// Logger 返回进程日志器；热加载后无需重新获取。
func (m *logManager) Logger() *slog.Logger {
	return m.logger
}

// Writer 返回标准库 log 的输出目标；热加载后自动指向新的 sink。
func (m *logManager) Writer() io.Writer {
	return m
}

// Write 实现 io.Writer。
func (m *logManager) Write(p []byte) (int, error) {
	m.mu.RLock()
	sink := m.sink
	m.mu.RUnlock()
	return sink.writer.Write(p)
}

// Apply 原子应用新的日志配置。
//
// 先构造新 handler 与文件，全部成功后才替换；构造失败时旧配置保持生效，
// 调用方（配置热加载）据此拒绝整份配置。
func (m *logManager) Apply(cfg LoggingConfig) error {
	next, err := m.build(cfg)
	if err != nil {
		return err
	}
	m.mu.Lock()
	prev := m.sink
	m.sink = next
	// 先换 handler 再发布 cfg：通过 Config() 观察到新配置的调用方，
	// 其随后写出的日志一定已使用新 handler。
	m.swappable.Swap(next.handler)
	m.cfg = cfg
	m.mu.Unlock()
	if prev.file != nil {
		_ = prev.file.Close()
	}
	return nil
}

// Config 返回当前生效的日志配置。
func (m *logManager) Config() LoggingConfig {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.cfg
}

// Close 关闭日志文件；重复调用安全。
func (m *logManager) Close() error {
	m.mu.Lock()
	file := m.sink.file
	m.sink.file = nil
	m.mu.Unlock()
	if file == nil {
		return nil
	}
	return file.Close()
}

// swappableHandler 是底层 handler 可被原子替换的 slog.Handler。
type swappableHandler struct {
	mu    sync.RWMutex
	inner slog.Handler
	gen   uint64
}

// newSwappableHandler 包装初始 handler。
func newSwappableHandler(inner slog.Handler) *swappableHandler {
	return &swappableHandler{inner: inner}
}

// Swap 替换底层 handler，并递增 generation 让派生 view 重建缓存。
func (h *swappableHandler) Swap(inner slog.Handler) {
	h.mu.Lock()
	h.inner = inner
	h.gen++
	h.mu.Unlock()
}

func (h *swappableHandler) snapshot() (slog.Handler, uint64) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.inner, h.gen
}

// Enabled 实现 slog.Handler。
func (h *swappableHandler) Enabled(ctx context.Context, level slog.Level) bool {
	inner, _ := h.snapshot()
	return inner.Enabled(ctx, level)
}

// Handle 实现 slog.Handler。
func (h *swappableHandler) Handle(ctx context.Context, record slog.Record) error {
	inner, _ := h.snapshot()
	return inner.Handle(ctx, record)
}

// WithAttrs 实现 slog.Handler；返回跟随热加载的 view。
func (h *swappableHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	if len(attrs) == 0 {
		return h
	}
	return &handlerView{root: h, ops: []handlerOp{{attrs: attrs}}}
}

// WithGroup 实现 slog.Handler；返回跟随热加载的 view。
func (h *swappableHandler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	return &handlerView{root: h, ops: []handlerOp{{group: name}}}
}

// handlerOp 是 WithAttrs/WithGroup 的一次调用，顺序必须保留。
type handlerOp struct {
	group string
	attrs []slog.Attr
}

// handlerView 缓存“根 handler + 派生操作”的结果，并随根 generation 失效。
type handlerView struct {
	root *swappableHandler
	ops  []handlerOp

	mu     sync.Mutex
	gen    uint64
	cached slog.Handler
}

func (v *handlerView) current() slog.Handler {
	inner, gen := v.root.snapshot()
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.cached == nil || v.gen != gen {
		h := inner
		for _, op := range v.ops {
			if op.group != "" {
				h = h.WithGroup(op.group)
				continue
			}
			h = h.WithAttrs(op.attrs)
		}
		v.cached = h
		v.gen = gen
	}
	return v.cached
}

// Enabled 实现 slog.Handler。
func (v *handlerView) Enabled(ctx context.Context, level slog.Level) bool {
	return v.current().Enabled(ctx, level)
}

// Handle 实现 slog.Handler。
func (v *handlerView) Handle(ctx context.Context, record slog.Record) error {
	return v.current().Handle(ctx, record)
}

// WithAttrs 实现 slog.Handler。
func (v *handlerView) WithAttrs(attrs []slog.Attr) slog.Handler {
	if len(attrs) == 0 {
		return v
	}
	return v.derive(handlerOp{attrs: attrs})
}

// WithGroup 实现 slog.Handler。
func (v *handlerView) WithGroup(name string) slog.Handler {
	if name == "" {
		return v
	}
	return v.derive(handlerOp{group: name})
}

func (v *handlerView) derive(op handlerOp) *handlerView {
	ops := make([]handlerOp, len(v.ops), len(v.ops)+1)
	copy(ops, v.ops)
	ops = append(ops, op)
	return &handlerView{root: v.root, ops: ops}
}
