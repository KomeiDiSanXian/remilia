package auditlog

import (
	"context"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

// TestAuditlogOfflineServiceUsesTypedHelper 验证 offline 服务 true 使用空存储，
// 错误类型按非离线处理且不导致 Setup 失败。
func TestAuditlogOfflineServiceUsesTypedHelper(t *testing.T) {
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
			inst, err := setup(&plugin.Context{
				Ctx:        context.Background(),
				PluginName: "auditlog",
				Engine:     engine.New(),
				Config:     map[string]any{"dir": t.TempDir(), "backend": backendJSONL},
				Services:   map[string]any{plugin.ServiceOffline: tc.service},
			})
			if err != nil {
				t.Fatalf("setup: %v", err)
			}
			p, ok := inst.(*Plugin)
			if !ok {
				t.Fatalf("instance type = %T", inst)
			}
			t.Cleanup(func() {
				if err := p.Close(); err != nil {
					t.Errorf("Close: %v", err)
				}
			})
			if p.offline != tc.wantOffline {
				t.Fatalf("offline = %v, want %v", p.offline, tc.wantOffline)
			}
			_, isOfflineStore := p.store.(offlineStore)
			if isOfflineStore != tc.wantOffline {
				t.Fatalf("offline store = %v, want %v", isOfflineStore, tc.wantOffline)
			}
		})
	}
}
