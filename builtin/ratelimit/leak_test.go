package ratelimit

import (
	"context"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/internal/leaktest"
)

// TestPurgeLoopStopsOnHostStopWithoutGoroutineLeak 验证 ratelimit 的周期性
// purge 后台循环在 Host.Stop（Teardown -> Close）后退出且不泄漏 goroutine。
func TestPurgeLoopStopsOnHostStopWithoutGoroutineLeak(t *testing.T) {
	leaktest.Check(t)
	_, host, _, p := startHost(t, hostOptions{
		config: map[string]any{"purge_interval": "1h"},
	})
	if err := p.Close(); err != nil {
		t.Fatalf("Close ratelimit: %v", err)
	}
	if err := host.Stop(context.Background()); err != nil {
		t.Fatalf("Stop host: %v", err)
	}
}
