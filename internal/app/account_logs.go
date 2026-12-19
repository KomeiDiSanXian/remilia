package app

import (
	"context"
	"errors"
	"log"
	"log/slog"

	"github.com/KomeiDiSanXian/remilia/v2/internal/logbuf"
	"github.com/KomeiDiSanXian/remilia/v2/secret"
)

// accountLogf 是账号作用域的日志写入函数：同时写进程日志与账号日志视图，
// 后者在写入前按配置密钥值脱敏（#563）。
type accountLogf func(format string, args ...any)

// teeSlogHandler 把日志同时分发给进程日志 handler 与账号日志缓冲 handler。
//
// Enabled 沿用进程日志的级别过滤，避免把低于配置级别的日志额外写入账号视图。
type teeSlogHandler struct {
	primary   slog.Handler
	secondary slog.Handler
}

func (t *teeSlogHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return t.primary.Enabled(ctx, level)
}

func (t *teeSlogHandler) Handle(ctx context.Context, record slog.Record) error {
	first := t.primary.Handle(ctx, record)
	second := t.secondary.Handle(ctx, record)
	return errors.Join(first, second)
}

func (t *teeSlogHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &teeSlogHandler{primary: t.primary.WithAttrs(attrs), secondary: t.secondary.WithAttrs(attrs)}
}

func (t *teeSlogHandler) WithGroup(name string) slog.Handler {
	return &teeSlogHandler{primary: t.primary.WithGroup(name), secondary: t.secondary.WithGroup(name)}
}

// accountLogging 构造账号隔离的日志视图、同时写进程日志与账号视图的 slog logger，
// 以及 usage 于 runtime/scheduler/outbox 回调的账号作用域标准库日志函数。
//
// 日志写入账号视图前经 secret.RedactingWriter 脱敏；未配置全局日志缓冲时保持原有
// 行为（不写视图，标准日志仍走进程 logger）。
func accountLogging(logs *logbuf.Buffer, logger *slog.Logger, redactor *secret.Registry, accountKey string) (*logbuf.Buffer, *slog.Logger, accountLogf) {
	if logs == nil {
		return nil, logger, func(format string, args ...any) { log.Printf(format, args...) }
	}
	view := logs.AccountView(accountKey)
	if logger == nil {
		logger = slog.Default()
	}
	writer := secret.NewRedactingWriter(view, redactor)
	secondary := slog.NewTextHandler(writer, &slog.HandlerOptions{Level: slog.LevelDebug})
	scopedLogger := slog.New(&teeSlogHandler{
		primary:   logger.Handler(),
		secondary: secondary,
	})
	stdLogger := log.New(writer, "", log.LstdFlags)
	writeLog := func(format string, args ...any) {
		log.Printf(format, args...)
		stdLogger.Printf(format, args...)
	}
	return view, scopedLogger, writeLog
}
