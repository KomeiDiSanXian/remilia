//go:build v1parity

package permission

import (
	"fmt"
	"testing"
)

func BenchmarkParityAuthorize(b *testing.B) {
	pm := NewPermissionManager()
	if err := pm.AssignRole("owner", "admin"); err != nil {
		b.Fatal(err)
	}
	if err := pm.AssignRole("admin", "admin"); err != nil {
		b.Fatal(err)
	}
	if err := pm.AssignRole("trusted", "user"); err != nil {
		b.Fatal(err)
	}
	pm.GrantPermission("granted", Permission{Resource: "command:weather", Action: "execute"})
	for i := 0; i < 10; i++ {
		pm.GrantPermission("many", Permission{Resource: fmt.Sprintf("command:p%d", i), Action: "execute"})
	}
	exact := Permission{Resource: "command:weather", Action: "execute"}
	prefix := Permission{Resource: "command:music", Action: "execute"}
	miss := Permission{Resource: "command:none", Action: "execute"}
	admin := Permission{Resource: "admin", Action: "*"}
	user := Permission{Resource: "query:profile", Action: "view"}
	long := Permission{Resource: "command:z", Action: "execute"}

	cases := []struct {
		name string
		user string
		perm Permission
	}{
		{"Owner/Admin", "owner", admin},
		{"Admin/Admin", "admin", admin},
		{"Trusted/Admin", "trusted", admin},
		{"GroupAdmin/Admin", "u", admin},
		{"Grant/Exact", "granted", exact},
		{"Grant/Prefix", "trusted", prefix},
		{"Grant/Miss", "granted", miss},
		{"Many/Miss", "many", long},
		{"None/Admin", "none", admin},
		{"Any/User", "none", user},
	}
	for _, c := range cases {
		b.Run(c.name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				_ = pm.HasPermission(c.user, c.perm)
			}
		})
	}
}
