package jobs

import (
	"context"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/scheduler"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

// TestJobsSetupToleratesInvalidSchedulerService 验证 scheduler 服务缺失、nil、错误类型
// 与指针类型不会导致 Setup 失败或 panic，零值配置按默认行为处理。
func TestJobsSetupToleratesInvalidSchedulerService(t *testing.T) {
	cases := map[string]map[string]any{
		"absent":     nil,
		"nil":        {plugin.ServiceScheduler: nil},
		"wrong-type": {plugin.ServiceScheduler: "not-a-service-config"},
		"pointer":    {plugin.ServiceScheduler: &scheduler.ServiceConfig{}},
	}
	for name, services := range cases {
		t.Run(name, func(t *testing.T) {
			inst, err := New().Setup(&plugin.Context{
				Ctx:        context.Background(),
				PluginName: "jobs",
				Engine:     engine.New(),
				State:      state.NewMemory(),
				Services:   services,
			})
			if err != nil {
				t.Fatalf("Setup: %v", err)
			}
			if inst == nil {
				t.Fatal("Setup returned nil instance")
			}
		})
	}
}
