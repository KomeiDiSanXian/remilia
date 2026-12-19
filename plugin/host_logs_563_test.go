package plugin

// 回归 #563：对应修复的确定性回归测试。

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/logbuf"
)

// TestHostAccountLogsViewAndLoggerMetadata563 验证账号 Host 注入的 Context.Logs
// 只包含本账号条目，且插件 logger 携带 account/plugin/scope 元数据。
func TestHostAccountLogsViewAndLoggerMetadata563(t *testing.T) {
	shared := logbuf.New(20)
	if _, err := shared.Write([]byte("process-global\n")); err != nil {
		t.Fatalf("global write: %v", err)
	}
	if _, err := shared.WriteAccount("t/p/b", []byte("account-B-secret\n")); err != nil {
		t.Fatalf("B write: %v", err)
	}
	if _, err := shared.WriteAccount("t/p/a", []byte("account-A-own\n")); err != nil {
		t.Fatalf("A write: %v", err)
	}
	var captured *logbuf.Buffer
	reg := NewRegistry()
	if err := reg.Register(func() *Descriptor {
		return &Descriptor{
			Manifest: Manifest{
				APIVersion: "v2", Name: "capturelogs", Version: "1.0.0",
				Scope: ScopeAccount, Source: SourceBuiltin, Isolation: IsolationInProc,
			},
			Setup: func(pctx *Context) (any, error) {
				captured = pctx.Logs
				pctx.Logger.Info("plugin-log-probe")
				return struct{}{}, nil
			},
		}
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	var logOut bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logOut, &slog.HandlerOptions{Level: slog.LevelDebug}))
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	h, err := NewHost(HostConfig{
		Scope: ScopeAccount, Account: &account, Registry: reg,
		Logs: shared, Logger: logger,
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = h.Stop(context.Background()) })

	if captured == nil {
		t.Fatal("account plugin Context.Logs is nil")
	}
	tail := strings.Join(captured.Tail(10), "\n")
	if !strings.Contains(tail, "account-A-own") {
		t.Fatalf("account view missing own line: %q", tail)
	}
	if strings.Contains(tail, "account-B-secret") || strings.Contains(tail, "process-global") {
		t.Fatalf("account view leaked cross-account/global line: %q", tail)
	}
	if _, err := captured.Write([]byte("plugin-written-A\n")); err != nil {
		t.Fatalf("view Write: %v", err)
	}
	if got := strings.Join(shared.AccountView("t/p/a").Tail(10), "\n"); !strings.Contains(got, "plugin-written-A") {
		t.Fatalf("view write not stored under account A: %q", got)
	}
	if got := strings.Join(shared.AccountView("t/p/b").Tail(10), "\n"); strings.Contains(got, "plugin-written-A") {
		t.Fatalf("view write leaked to account B: %q", got)
	}

	logLine := logOut.String()
	for _, want := range []string{"plugin-log-probe", "plugin=capturelogs", "scope=account", "account=t/p/a"} {
		if !strings.Contains(logLine, want) {
			t.Fatalf("plugin logger missing %q: %q", want, logLine)
		}
	}
}
