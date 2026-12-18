package auditlog

import (
	"context"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/internal/leaktest"
)

// TestRetentionLoopStopsOnHostStopWithoutGoroutineLeak 验证 auditlog 的
// 后台 retention 循环在 Host.Stop（Teardown -> Close）后退出且不泄漏 goroutine。
func TestRetentionLoopStopsOnHostStopWithoutGoroutineLeak(t *testing.T) {
	leaktest.Check(t)
	env := newTestEnv(t, map[string]any{
		"dir":                t.TempDir(),
		"retention_interval": "1h",
	})
	if err := env.plugin.Close(); err != nil {
		t.Fatalf("Close auditlog: %v", err)
	}
	if err := env.host.Stop(context.Background()); err != nil {
		t.Fatalf("Stop host: %v", err)
	}
}
