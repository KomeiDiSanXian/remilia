package updater

import (
	"context"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

// TestUpdaterOfflineServiceUsesTypedHelper 验证 offline 服务 true 进入离线模式，
// 错误类型按非离线处理且不导致 Setup 失败。
func TestUpdaterOfflineServiceUsesTypedHelper(t *testing.T) {
	cases := map[string]struct {
		service     any
		wantOffline bool
	}{
		"true":       {service: true, wantOffline: true},
		"wrong-type": {service: "true", wantOffline: false},
		"nil":        {service: nil, wantOffline: false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			inst, err := New().Setup(&plugin.Context{
				Ctx:        context.Background(),
				PluginName: "updater",
				Engine:     engine.New(),
				Config:     map[string]any{"data_dir": t.TempDir()},
				Services:   map[string]any{plugin.ServiceOffline: tc.service},
			})
			if err != nil {
				t.Fatalf("Setup: %v", err)
			}
			p, ok := inst.(*Plugin)
			if !ok {
				t.Fatalf("instance type = %T", inst)
			}
			if p.offline != tc.wantOffline {
				t.Fatalf("offline = %v, want %v", p.offline, tc.wantOffline)
			}
		})
	}
}
