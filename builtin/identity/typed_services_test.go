package identity

import (
	"context"
	"testing"

	coreidentity "github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

// TestIdentitySetupToleratesInvalidIdentityService 验证 identity 服务缺失、错误类型与 typed nil
// 均按缺失服务降级，不向 Setup 泄漏 panic 或错误。
func TestIdentitySetupToleratesInvalidIdentityService(t *testing.T) {
	cases := map[string]map[string]any{
		"absent":     nil,
		"wrong-type": {"identity": "not-a-manager"},
		"typed-nil":  {"identity": (*coreidentity.Hub)(nil)},
	}
	for name, services := range cases {
		t.Run(name, func(t *testing.T) {
			inst, err := setup(&plugin.Context{
				Ctx:      context.Background(),
				Config:   map[string]any{},
				Services: services,
			})
			if err != nil {
				t.Fatalf("setup: %v", err)
			}
			p, ok := inst.(*Plugin)
			if !ok {
				t.Fatalf("instance type = %T", inst)
			}
			if p.manager != nil {
				t.Fatalf("manager = %#v, want nil", p.manager)
			}
		})
	}
}
