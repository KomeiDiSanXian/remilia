package permission

import (
	"context"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/event"
)

func benchPermission() *Plugin {
	p := &Plugin{
		owners:  map[string]bool{"owner": true},
		admins:  map[string]bool{"admin": true},
		trusted: map[string]bool{"trusted": true},
		grants: map[string]map[string]bool{
			"granted": {"command:weather": true},
			"prefix":  {"command:*": true},
			"many": {
				"command:p0": true, "command:p1": true, "command:p2": true, "command:p3": true, "command:p4": true,
				"command:p5": true, "command:p6": true, "command:p7": true, "command:p8": true, "command:p9": true,
			},
		},
	}
	// 与 setup 一致构建热路径索引，避免 benchmark 测到仅测试辅助构造的慢路径。
	p.rebuildAuthIndexes()
	return p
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
		{"Grant/Prefix", benchEvent("prefix", ""), "command:music"},
		{"Grant/Miss", benchEvent("granted", ""), "command:none"},
		{"Many/Miss", benchEvent("many", ""), "command:z"},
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

// TestParityAuthorizeOutcomes 固定 parity fixture 的授权结果，防止再次出现
// v1/v2 语义错配（如把 command:* 写成不匹配的 command.* 或测到不同分支）。
func TestParityAuthorizeOutcomes(t *testing.T) {
	p := benchPermission()
	ctx := context.Background()
	cases := []struct {
		name string
		ev   event.Event
		perm string
		want bool
	}{
		{"Owner/Admin", benchEvent("owner", ""), "admin", true},
		{"Admin/Admin", benchEvent("admin", ""), "admin", true},
		{"Trusted/Admin", benchEvent("trusted", ""), "admin", false},
		{"GroupAdmin/ChatAdmin", benchEvent("u", event.GroupRoleAdmin), permChatAdmin, true},
		{"GroupAdmin/Admin", benchEvent("u", event.GroupRoleAdmin), "admin", false},
		{"Grant/Exact", benchEvent("granted", ""), "command:weather", true},
		{"Grant/Prefix", benchEvent("prefix", ""), "command:music", true},
		{"Grant/Miss", benchEvent("granted", ""), "command:none", false},
		{"Many/Miss", benchEvent("many", ""), "command:z", false},
		{"None/Admin", benchEvent("none", ""), "admin", false},
		{"Any/User", benchEvent("none", ""), "user", true},
	}
	for _, c := range cases {
		if got := p.Authorize(ctx, c.ev, c.perm); got != c.want {
			t.Errorf("parity fixture %s: Authorize = %v, want %v", c.name, got, c.want)
		}
	}
}
