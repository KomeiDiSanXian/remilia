package permission

import (
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

// TestPermissionIdentityHelpersToleratesInvalidService 验证 identity resolver/store 查找对
// nil Context、缺失服务、错误类型与 typed nil 都返回 nil，不发生 panic。
func TestPermissionIdentityHelpersToleratesInvalidService(t *testing.T) {
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	cases := []struct {
		name string
		ctx  *plugin.Context
	}{
		{name: "nil-context", ctx: nil},
		{name: "absent", ctx: &plugin.Context{Account: &account}},
		{name: "wrong-type", ctx: &plugin.Context{Account: &account, Services: map[string]any{"identity": "bad"}}},
		{name: "typed-nil", ctx: &plugin.Context{Account: &account, Services: map[string]any{"identity": (*identity.Hub)(nil)}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := identityResolver(tc.ctx); got != nil {
				t.Fatalf("identityResolver = %#v, want nil", got)
			}
			if got := identitySubjectStore(tc.ctx); got != nil {
				t.Fatalf("identitySubjectStore = %#v, want nil", got)
			}
		})
	}
}
