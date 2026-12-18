package messagelog

import (
	"context"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/internal/leaktest"
)

// TestRetentionLoopStopsOnHostStopWithoutGoroutineLeak 验证 messagelog 的
// 后台 retention 循环在 Host.Stop（宿主关闭/Teardown -> Close）后确定性退出，
// 不留下持续 ticker goroutine。
func TestRetentionLoopStopsOnHostStopWithoutGoroutineLeak(t *testing.T) {
	leaktest.Check(t)
	_, h, _ := startHost(t, map[string]any{
		"dir":                t.TempDir(),
		"retention_interval": "1h",
	})
	inst, ok := h.Get("messagelog")
	if !ok {
		t.Fatal("messagelog instance missing")
	}
	if err := inst.(*Plugin).Close(); err != nil {
		t.Fatalf("Close messagelog: %v", err)
	}
	if err := h.Stop(context.Background()); err != nil {
		t.Fatalf("Stop host: %v", err)
	}
}
