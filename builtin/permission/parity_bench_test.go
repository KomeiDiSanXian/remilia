package permission

import (
	"context"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/event"
)

func benchPermission() *Plugin {
	return &Plugin{
		owners:  map[string]bool{"owner": true},
		admins:  map[string]bool{"admin": true},
		trusted: map[string]bool{"trusted": true},
		grants: map[string]map[string]bool{
			"granted": {"command:weather": true, "command.*": true},
			"many": {
				"a": true, "b": true, "c": true, "d": true, "e": true,
				"f": true, "g": true, "h": true, "i": true, "j": true,
			},
		},
	}
}

func benchEvent(user string, role event.GroupRole) event.Event {
	return event.Event{
		Kind: event.KindGroupMessage,
		Sender: event.User{
			ID:        user,
			GroupRole: role,
		},
	}
}

// BenchmarkParityAuthorize 测量权限判定热路径：单个 goroutine，预置 owner/
// admin/trusted/grants（含 10 条 grant）内存角色表，覆盖 11 种用户/权限组合
// （命中、通配、未命中），每次迭代测量 Authorize 的分支与 map 查找延迟及分配。
func BenchmarkParityAuthorize(b *testing.B) {
	p := benchPermission()
	ctx := context.Background()
	cases := []struct {
		name string
		ev   event.Event
		perm string
	}{
		{"Owner/Admin", benchEvent("owner", ""), "admin"},
		{"Admin/Admin", benchEvent("admin", ""), "admin"},
		{"Trusted/Admin", benchEvent("trusted", ""), "admin"},
		{"GroupAdmin/ChatAdmin", benchEvent("u", event.GroupRoleAdmin), permChatAdmin},
		{"GroupAdmin/Admin", benchEvent("u", event.GroupRoleAdmin), "admin"},
		{"Grant/Exact", benchEvent("granted", ""), "command:weather"},
		{"Grant/Prefix", benchEvent("granted", ""), "command:music"},
		{"Grant/Miss", benchEvent("granted", ""), "command:none"},
		{"Many/Miss", benchEvent("many", ""), "z"},
		{"None/Admin", benchEvent("none", ""), "admin"},
		{"Any/User", benchEvent("none", ""), "user"},
	}
	for _, c := range cases {
		b.Run(c.name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				_ = p.Authorize(ctx, c.ev, c.perm)
			}
		})
	}
}
