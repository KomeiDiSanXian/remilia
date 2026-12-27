package moderation

import (
	"context"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

// TestModerationSetupToleratesInvalidIdentityService 验证 moderation 对错误类型、typed nil
// 与缺失 identity 服务安全降级，且 nil Account 不会尝试共享存储。
func TestModerationSetupToleratesInvalidIdentityService(t *testing.T) {
	cases := map[string]struct {
		services     map[string]any
		wantResolver bool
	}{
		"absent":          {},
		"wrong-type":      {services: map[string]any{"identity": "bad"}},
		"typed-nil":       {services: map[string]any{"identity": (*identity.Hub)(nil)}},
		"resolver-no-acc": {services: map[string]any{"identity": identity.NewHub(nil)}, wantResolver: true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			inst, err := setup(&plugin.Context{
				Ctx:      context.Background(),
				Engine:   engine.New(),
				Config:   map[string]any{},
				Services: tc.services,
			})
			if err != nil {
				t.Fatalf("setup: %v", err)
			}
			p, ok := inst.(*Plugin)
			if !ok {
				t.Fatalf("instance type = %T", inst)
			}
			if (p.resolver != nil) != tc.wantResolver {
				t.Fatalf("resolver set = %v, want %v", p.resolver != nil, tc.wantResolver)
			}
			if p.subjectStore != nil {
				t.Fatalf("subjectStore = %#v, want nil without account", p.subjectStore)
			}
		})
	}
}
