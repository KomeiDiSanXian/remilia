package app

import (
	"io"
	"log"
	"log/slog"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/internal/logbuf"
	"github.com/KomeiDiSanXian/remilia/v2/secret"
)

// TestAccountLoggingRoutesToScopedViewAndRedacts563 验证账号日志装配：
// 插件 slog 与标准库日志只进入本账号视图，写入前脱敏，不影响其他账号视图。
func TestAccountLoggingRoutesToScopedViewAndRedacts563(t *testing.T) {
	const sentinel = "ACCOUNT-LOG-SENTINEL-563"
	root := logbuf.New(50)
	redactor := secret.NewRegistry(sentinel)
	primaryOut := io.Discard
	baseLogger := slog.New(slog.NewTextHandler(primaryOut, &slog.HandlerOptions{Level: slog.LevelDebug}))

	viewA, loggerA, logfA := accountLogging(root, baseLogger, redactor, "t/p/a")
	viewB, loggerB, logfB := accountLogging(root, baseLogger, redactor, "t/p/b")
	if viewA == nil || viewB == nil || loggerA == nil || loggerB == nil {
		t.Fatal("accountLogging returned nil view/logger")
	}

	oldOutput, oldFlags := log.Writer(), log.Flags()
	var stdOut strings.Builder
	// 生产入口由 logManager 的 RedactingWriter 包装标准库日志输出；这里等价注入。
	log.SetOutput(secret.NewRedactingWriter(&stdOut, redactor))
	log.SetFlags(0)
	t.Cleanup(func() {
		log.SetOutput(oldOutput)
		log.SetFlags(oldFlags)
	})

	loggerA.Info("plugin event", "secret", sentinel)
	logfA("[runtime t/p/a] failure with %s", sentinel)
	loggerB.Info("b event", "secret", sentinel)
	logfB("[runtime t/p/b] b failure %s", sentinel)

	gotA := strings.Join(viewA.Tail(10), "\n")
	gotB := strings.Join(viewB.Tail(10), "\n")
	if !strings.Contains(gotA, "plugin event") || !strings.Contains(gotA, "[runtime t/p/a]") {
		t.Fatalf("view A missing own logs: %q", gotA)
	}
	if !strings.Contains(gotB, "b event") || !strings.Contains(gotB, "[runtime t/p/b]") {
		t.Fatalf("view B missing own logs: %q", gotB)
	}
	if strings.Contains(gotA, "b event") || strings.Contains(gotA, "[runtime t/p/b]") {
		t.Fatalf("view A leaked B logs: %q", gotA)
	}
	if strings.Contains(gotB, "plugin event") || strings.Contains(gotB, "[runtime t/p/a]") {
		t.Fatalf("view B leaked A logs: %q", gotB)
	}
	for _, out := range []string{gotA, gotB, stdOut.String()} {
		if strings.Contains(out, sentinel) {
			t.Fatalf("scoped/std log leaked secret %q: %q", sentinel, out)
		}
		if !strings.Contains(out, "<redacted>") {
			t.Fatalf("output missing redaction marker: %q", out)
		}
	}
}
