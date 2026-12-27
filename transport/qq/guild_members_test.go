package qq

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func newQQMemberAdapter859(t *testing.T, handler func(w http.ResponseWriter, r *http.Request)) (*Adapter, *qqRequestLog830) {
	t.Helper()
	return newQQGroupAdapter830(t, time.Unix(1700000000, 0).UTC(), handler)
}

func memberJSON859(id, name string) string {
	return `{"user":{"id":"` + id + `","username":"` + name + `","avatar":"https://e/` + id + `.png","bot":false,"union_openid":"un-` + id + `"},` +
		`"nick":"nick-` + id + `","roles":["1","4"],"joined_at":"2026-01-02T03:04:05+08:00","deaf":true,"mute":false,"pending":true}`
}

// #859：成员列表分页按 user id 去重、短页继续、after 游标转义与字段映射。
func TestQQGuildMembersList859(t *testing.T) {
	const special = "u+2/=="
	var calls atomic.Int32
	a, reqs := newQQMemberAdapter859(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/guilds/g1/members" {
			t.Errorf("path = %q", r.URL.Path)
		}
		n := calls.Add(1)
		switch n {
		case 1:
			if r.URL.RawQuery != "limit=400" {
				t.Errorf("page1 query = %q", r.URL.RawQuery)
			}
			// 短页（2 < 400）也必须继续，直到空回包。
			_, _ = w.Write([]byte(`[` + memberJSON859("u1", "alice") + `,` + memberJSON859(special, "bob") + `]`))
		case 2:
			if r.URL.Query().Get("after") != special || !strings.Contains(r.URL.RawQuery, "after=u%2B2%2F%3D%3D") {
				t.Errorf("page2 query = %q", r.URL.RawQuery)
			}
			// 重复返回 u2/special 需要去重，最后一名 u3 作为下一游标。
			_, _ = w.Write([]byte(`[` + memberJSON859(special, "bob") + `,` + memberJSON859("u3", "carol") + `]`))
		case 3:
			if r.URL.Query().Get("after") != "u3" {
				t.Errorf("page3 after = %q", r.URL.Query().Get("after"))
			}
			_, _ = w.Write([]byte(`[]`))
		default:
			t.Errorf("unexpected page %d", n)
			_, _ = w.Write([]byte(`[]`))
		}
	})
	list, err := a.ListGuildMembers(context.Background(), "g1")
	if err != nil {
		t.Fatalf("ListGuildMembers: %v", err)
	}
	if len(list) != 3 {
		t.Fatalf("members = %d, want 3: %+v", len(list), list)
	}
	if list[0].UserID != "u1" || list[0].DisplayName != "alice" || list[0].Nick != "nick-u1" ||
		list[0].AvatarURL != "https://e/u1.png" || list[0].UnionID != "un-u1" || list[0].IsBot ||
		len(list[0].Roles) != 2 || list[0].Roles[1] != "4" || list[0].JoinedAt.IsZero() ||
		!list[0].Deaf || list[0].Mute || !list[0].Pending {
		t.Fatalf("member[0] = %+v", list[0])
	}
	if list[1].UserID != special || list[2].UserID != "u3" {
		t.Fatalf("order = %q,%q,%q", list[0].UserID, list[1].UserID, list[2].UserID)
	}
	if calls.Load() != 3 || len(qqRequests830(reqs)) != 3 {
		t.Fatalf("calls=%d reqs=%d, want 3", calls.Load(), len(qqRequests830(reqs)))
	}
}

func TestQQGuildMembersBounds859(t *testing.T) {
	ctx := context.Background()
	t.Run("CycleImmediateAndNonAdjacent", func(t *testing.T) {
		var calls atomic.Int32
		a, _ := newQQMemberAdapter859(t, func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			_, _ = w.Write([]byte(`[` + memberJSON859("A", "a") + `]`))
		})
		if _, err := a.ListGuildMembers(ctx, "g1"); !errors.Is(err, ErrGroupListCycle) {
			t.Fatalf("immediate cycle err = %v", err)
		}
		if calls.Load() != 2 {
			t.Fatalf("immediate cycle calls = %d, want 2", calls.Load())
		}

		var n atomic.Int32
		b, _ := newQQMemberAdapter859(t, func(w http.ResponseWriter, r *http.Request) {
			switch n.Add(1) {
			case 1:
				_, _ = w.Write([]byte(`[` + memberJSON859("A", "a") + `]`))
			case 2:
				_, _ = w.Write([]byte(`[` + memberJSON859("B", "b") + `]`))
			case 3:
				_, _ = w.Write([]byte(`[` + memberJSON859("A", "a") + `]`))
			default:
				t.Errorf("unexpected call %d", n.Load())
				_, _ = w.Write([]byte(`[]`))
			}
		})
		if _, err := b.ListGuildMembers(ctx, "g1"); !errors.Is(err, ErrGroupListCycle) {
			t.Fatalf("non-adjacent cycle err = %v", err)
		}
		if n.Load() != 3 {
			t.Fatalf("non-adjacent calls = %d, want 3", n.Load())
		}
	})

	t.Run("PageLimit", func(t *testing.T) {
		var calls atomic.Int32
		a, _ := newQQMemberAdapter859(t, func(w http.ResponseWriter, r *http.Request) {
			n := calls.Add(1)
			_, _ = w.Write([]byte(`[` + memberJSON859("u"+strconv.Itoa(int(n)), "n") + `]`))
		})
		if _, err := a.ListGuildMembers(ctx, "g1"); !errors.Is(err, ErrGroupListPageLimit) {
			t.Fatalf("page limit err = %v", err)
		}
		if calls.Load() != maxGroupMemberPages {
			t.Fatalf("page limit calls = %d, want %d", calls.Load(), maxGroupMemberPages)
		}
	})

	t.Run("Cancel", func(t *testing.T) {
		started := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once
		releaseFn := func() { once.Do(func() { close(release) }) }
		t.Cleanup(releaseFn)
		var calls atomic.Int32
		a, _ := newQQMemberAdapter859(t, func(w http.ResponseWriter, r *http.Request) {
			if calls.Add(1) == 1 {
				_, _ = w.Write([]byte(`[` + memberJSON859("u1", "a") + `]`))
				return
			}
			close(started)
			select {
			case <-r.Context().Done():
			case <-release:
			}
		})
		cctx, cancel := context.WithCancel(ctx)
		defer cancel()
		done := make(chan error, 1)
		go func() {
			_, err := a.ListGuildMembers(cctx, "g1")
			done <- err
		}()
		<-started
		cancel()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("cancel err = %v", err)
			}
			releaseFn()
		case <-time.After(5 * time.Second):
			t.Fatal("ListGuildMembers did not abort")
		}
	})

	t.Run("ValidationAndMissingLastID", func(t *testing.T) {
		var calls atomic.Int32
		a, _ := newQQMemberAdapter859(t, func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			_, _ = w.Write([]byte(`[{"user":{"id":""},"nick":"x"}]`))
		})
		if _, err := a.ListGuildMembers(ctx, " "); err == nil {
			t.Fatal("empty guild should fail")
		}
		if calls.Load() != 0 {
			t.Fatalf("validation sent requests: %d", calls.Load())
		}
		if _, err := a.ListGuildMembers(ctx, "g1"); err == nil {
			t.Fatal("missing last user id should fail")
		}
	})
}

// #859：成员详情与移除（body 仅非零选项、days 枚举、路径转义）。
func TestQQGuildMemberGetRemove859(t *testing.T) {
	ctx := context.Background()
	t.Run("Get", func(t *testing.T) {
		var escaped string
		a, _ := newQQMemberAdapter859(t, func(w http.ResponseWriter, r *http.Request) {
			escaped = r.URL.EscapedPath()
			_, _ = w.Write([]byte(`{
				"user":{"id":"u/1","username":"alice","avatar":"https://e/a.png","bot":true,"union_openid":"un1"},
				"nick":"N","roles":["2"],"joined_at":"2026-01-02T03:04:05+08:00","deaf":false,"mute":true,"pending":false
			}`))
		})
		m, err := a.GetGuildMember(ctx, "g 1", "u/1")
		if err != nil {
			t.Fatalf("GetGuildMember: %v", err)
		}
		if m.UserID != "u/1" || m.DisplayName != "alice" || m.AvatarURL != "https://e/a.png" || !m.IsBot ||
			m.UnionID != "un1" || m.Nick != "N" || len(m.Roles) != 1 || m.Roles[0] != "2" ||
			m.JoinedAt.IsZero() || m.Deaf || !m.Mute || m.Pending {
			t.Fatalf("member = %+v", m)
		}
		if escaped != "/guilds/g%201/members/u%2F1" {
			t.Fatalf("escaped path = %q", escaped)
		}
	})
	t.Run("GetValidation", func(t *testing.T) {
		var calls atomic.Int32
		a, _ := newQQMemberAdapter859(t, func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			_, _ = w.Write([]byte(`{}`))
		})
		if _, err := a.GetGuildMember(ctx, "", "u1"); err == nil {
			t.Fatal("empty guild should fail")
		}
		if _, err := a.GetGuildMember(ctx, "g1", " "); err == nil {
			t.Fatal("empty user should fail")
		}
		if calls.Load() != 0 {
			t.Fatalf("validation sent requests: %d", calls.Load())
		}
	})
	t.Run("Remove", func(t *testing.T) {
		a, reqs := newQQMemberAdapter859(t, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusNoContent)
		})
		if err := a.RemoveGuildMember(ctx, "g/1", "u 1", transport.GuildMemberRemoveOptions{}); err != nil {
			t.Fatalf("Remove default: %v", err)
		}
		if err := a.RemoveGuildMember(ctx, "g1", "u1", transport.GuildMemberRemoveOptions{
			AddToBlacklist: true, DeleteHistoryMsgDays: -1,
		}); err != nil {
			t.Fatalf("Remove options: %v", err)
		}
		if err := a.RemoveGuildMember(ctx, "g1", "u1", transport.GuildMemberRemoveOptions{DeleteHistoryMsgDays: 30}); err != nil {
			t.Fatalf("Remove days=30: %v", err)
		}
		got := qqRequests830(reqs)
		if len(got) != 3 {
			t.Fatalf("requests = %d, want 3", len(got))
		}
		if got[0].Method != http.MethodDelete || got[0].Path != "/guilds/g/1/members/u 1" {
			t.Fatalf("remove request = %+v", got[0])
		}
		if len(decodeBody859(t, got[0].Body)) != 0 {
			t.Fatalf("default remove body should be empty object: %s", got[0].Body)
		}
		body := decodeBody859(t, got[1].Body)
		if body["add_blacklist"] != true || body["delete_history_msg_days"] != float64(-1) {
			t.Fatalf("remove options body = %+v", body)
		}
		body30 := decodeBody859(t, got[2].Body)
		if _, ok := body30["add_blacklist"]; ok || body30["delete_history_msg_days"] != float64(30) {
			t.Fatalf("remove days30 body = %+v", body30)
		}

		calls := len(qqRequests830(reqs))
		for _, bad := range []int{1, 2, 4, 31, -2} {
			if err := a.RemoveGuildMember(ctx, "g1", "u1", transport.GuildMemberRemoveOptions{DeleteHistoryMsgDays: bad}); err == nil {
				t.Fatalf("invalid days %d should fail", bad)
			}
		}
		if err := a.RemoveGuildMember(ctx, "", "u1", transport.GuildMemberRemoveOptions{}); err == nil {
			t.Fatal("empty guild should fail")
		}
		if err := a.RemoveGuildMember(ctx, "g1", " ", transport.GuildMemberRemoveOptions{}); err == nil {
			t.Fatal("empty user should fail")
		}
		if len(qqRequests830(reqs)) != calls {
			t.Fatal("validation sent remove requests")
		}
	})
}

func decodeBody859(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var body map[string]any
	if err := jsonx.Unmarshal(raw, &body); err != nil {
		t.Fatalf("decode body %s: %v", raw, err)
	}
	return body
}

// #859：身份组成员列表 start_index 分页、next=0 结束、数组兼容、循环/取消。
func TestQQRoleMembersList859(t *testing.T) {
	ctx := context.Background()
	const nextCursor = "n+1/=="
	var calls atomic.Int32
	a, reqs := newQQMemberAdapter859(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/guilds/g1/roles/r1/members" {
			t.Errorf("path = %q", r.URL.Path)
		}
		n := calls.Add(1)
		switch n {
		case 1:
			if r.URL.RawQuery != "limit=400" {
				t.Errorf("page1 query = %q", r.URL.RawQuery)
			}
			_, _ = w.Write([]byte(`{"data":[` + memberJSON859("u1", "alice") + `],"next":"` + nextCursor + `"}`))
		case 2:
			if r.URL.Query().Get("start_index") != nextCursor || !strings.Contains(r.URL.RawQuery, "start_index=n%2B1%2F%3D%3D") {
				t.Errorf("page2 query = %q", r.URL.RawQuery)
			}
			_, _ = w.Write([]byte(`{"data":[` + memberJSON859("u2", "bob") + `],"next":"0"}`))
		default:
			t.Errorf("unexpected page %d", n)
			_, _ = w.Write([]byte(`{"data":[],"next":""}`))
		}
	})
	list, err := a.ListRoleMembers(ctx, "g1", "r1")
	if err != nil || len(list) != 2 || list[0].UserID != "u1" || list[1].UserID != "u2" {
		t.Fatalf("ListRoleMembers = %+v %v", list, err)
	}
	if calls.Load() != 2 || len(qqRequests830(reqs)) != 2 {
		t.Fatalf("calls=%d reqs=%d, want 2", calls.Load(), len(qqRequests830(reqs)))
	}

	t.Run("ArrayShapeAndEmptyNext", func(t *testing.T) {
		var n atomic.Int32
		b, _ := newQQMemberAdapter859(t, func(w http.ResponseWriter, r *http.Request) {
			switch n.Add(1) {
			case 1:
				_, _ = w.Write([]byte(`[` + memberJSON859("u1", "a") + `]`))
			case 2:
				_, _ = w.Write([]byte(`{"data":[` + memberJSON859("u2", "b") + `],"next":""}`))
			default:
				t.Errorf("unexpected call %d", n.Load())
				_, _ = w.Write([]byte(`{"data":[],"next":""}`))
			}
		})
		list, err := b.ListRoleMembers(ctx, "g1", "r1")
		if err != nil {
			t.Fatalf("array shape: %v", err)
		}
		// 数组响应没有 next，按结束处理；第二次调用走对象 next="" 结束。
		if len(list) != 1 {
			t.Fatalf("array list = %+v", list)
		}
		second, err := b.ListRoleMembers(ctx, "g1", "r1")
		if err != nil || len(second) != 1 || second[0].UserID != "u2" {
			t.Fatalf("empty-next list = %+v %v", second, err)
		}
	})

	t.Run("CyclePageLimitCancelValidation", func(t *testing.T) {
		var cycleCalls atomic.Int32
		b, _ := newQQMemberAdapter859(t, func(w http.ResponseWriter, r *http.Request) {
			cycleCalls.Add(1)
			_, _ = w.Write([]byte(`{"data":[],"next":"A"}`))
		})
		if _, err := b.ListRoleMembers(ctx, "g1", "r1"); !errors.Is(err, ErrGroupListCycle) {
			t.Fatalf("role members cycle err = %v", err)
		}
		if cycleCalls.Load() != 2 {
			t.Fatalf("cycle calls = %d, want 2", cycleCalls.Load())
		}

		var n atomic.Int32
		c, _ := newQQMemberAdapter859(t, func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"data":[],"next":"n` + strconv.Itoa(int(n.Add(1))) + `"}`))
		})
		if _, err := c.ListRoleMembers(ctx, "g1", "r1"); !errors.Is(err, ErrGroupListPageLimit) {
			t.Fatalf("role members page limit err = %v", err)
		}
		if n.Load() != maxGroupMemberPages {
			t.Fatalf("role members page calls = %d", n.Load())
		}

		started := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once
		releaseFn := func() { once.Do(func() { close(release) }) }
		t.Cleanup(releaseFn)
		var k atomic.Int32
		d, _ := newQQMemberAdapter859(t, func(w http.ResponseWriter, r *http.Request) {
			if k.Add(1) == 1 {
				_, _ = w.Write([]byte(`{"data":[],"next":"N"}`))
				return
			}
			close(started)
			select {
			case <-r.Context().Done():
			case <-release:
			}
		})
		cctx, cancel := context.WithCancel(ctx)
		defer cancel()
		done := make(chan error, 1)
		go func() {
			_, err := d.ListRoleMembers(cctx, "g1", "r1")
			done <- err
		}()
		<-started
		cancel()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("role members cancel err = %v", err)
			}
			releaseFn()
		case <-time.After(5 * time.Second):
			t.Fatal("ListRoleMembers did not abort")
		}

		var calls atomic.Int32
		e, _ := newQQMemberAdapter859(t, func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			_, _ = w.Write([]byte(`{"data":[],"next":""}`))
		})
		if _, err := e.ListRoleMembers(ctx, "", "r1"); err == nil {
			t.Fatal("empty guild should fail")
		}
		if _, err := e.ListRoleMembers(ctx, "g1", " "); err == nil {
			t.Fatal("empty role should fail")
		}
		if calls.Load() != 0 {
			t.Fatalf("validation sent requests: %d", calls.Load())
		}
	})
}

// #859：RoleManager 列表/创建/更新/删除/成员角色 path/body 与校验。
func TestQQRoleManager859(t *testing.T) {
	ctx := context.Background()
	t.Run("ListAndCreate", func(t *testing.T) {
		var calls atomic.Int32
		a, reqs := newQQMemberAdapter859(t, func(w http.ResponseWriter, r *http.Request) {
			switch calls.Add(1) {
			case 1:
				if r.Method != http.MethodGet || r.URL.Path != "/guilds/g1/roles" {
					t.Errorf("list request = %s %s", r.Method, r.URL.Path)
				}
				_, _ = w.Write([]byte(`{"guild_id":"g1","roles":[
					{"id":"4","name":"管理员","color":4294927682,"hoist":1,"number":1,"member_limit":1},
					{"id":"2","name":"成员","color":4280276644,"hoist":0,"number":5,"member_limit":50}
				],"role_num_limit":"30"}`))
			case 2:
				// 数组 shape 兼容。
				_, _ = w.Write([]byte(`[{"id":"3","name":"数组","color":1,"hoist":0,"number":2}]`))
			case 3:
				if r.Method != http.MethodPost || r.URL.Path != "/guilds/g1/roles" {
					t.Errorf("create request = %s %s", r.Method, r.URL.Path)
				}
				_, _ = w.Write([]byte(`{"role_id":"r-new","role":{"id":"r-new","name":"新角色","color":99999,"hoist":1,"number":0,"member_limit":2000}}`))
			case 4:
				// 仅 role_id 响应回退输入字段。
				_, _ = w.Write([]byte(`{"role_id":"r-only"}`))
			case 5:
				_, _ = w.Write([]byte(`{}`))
			default:
				t.Errorf("unexpected call %d", calls.Load())
				_, _ = w.Write([]byte(`{}`))
			}
		})
		roles, err := a.ListGuildRoles(ctx, "g1")
		if err != nil || len(roles) != 2 {
			t.Fatalf("ListGuildRoles = %+v %v", roles, err)
		}
		if roles[0].ID != "4" || roles[0].Name != "管理员" || roles[0].Color != 4294927682 ||
			!roles[0].Hoist || roles[0].Position != 1 || roles[1].Hoist || roles[1].Position != 5 {
			t.Fatalf("roles = %+v", roles)
		}
		arr, err := a.ListGuildRoles(ctx, "g1")
		if err != nil || len(arr) != 1 || arr[0].ID != "3" {
			t.Fatalf("array roles = %+v %v", arr, err)
		}
		created, err := a.CreateGuildRole(ctx, "g1", transport.GuildRole{Name: "新角色", Color: 99999, Hoist: true})
		if err != nil || created.ID != "r-new" || created.Name != "新角色" || created.Color != 99999 || !created.Hoist {
			t.Fatalf("CreateGuildRole = %+v %v", created, err)
		}
		onlyID, err := a.CreateGuildRole(ctx, "g1", transport.GuildRole{Name: "仅ID", Color: 7, Hoist: false})
		if err != nil || onlyID.ID != "r-only" || onlyID.Name != "仅ID" || onlyID.Color != 7 || onlyID.Hoist {
			t.Fatalf("Create only role_id = %+v %v", onlyID, err)
		}
		if _, err := a.CreateGuildRole(ctx, "g1", transport.GuildRole{Name: "bad", Color: 0}); err == nil {
			t.Fatal("missing role id response should fail")
		}
		got := qqRequests830(reqs)
		if len(got) != 5 {
			t.Fatalf("requests before invalid create = %d, want 5", len(got))
		}
		createBody := decodeBody859(t, got[2].Body)
		if createBody["name"] != "新角色" || createBody["color"] != float64(99999) || createBody["hoist"] != float64(1) {
			t.Fatalf("create body = %+v", createBody)
		}
		onlyIDBody := decodeBody859(t, got[3].Body)
		if onlyIDBody["name"] != "仅ID" || onlyIDBody["color"] != float64(7) || onlyIDBody["hoist"] != float64(0) {
			t.Fatalf("create only-id body = %+v", onlyIDBody)
		}

		before := len(qqRequests830(reqs))
		for _, bad := range []transport.GuildRole{
			{Name: "x", Position: 1},
			{Name: "x", Permissions: []string{"p"}},
			{Name: "x", Mentionable: true},
			{Name: "x", Color: -1},
		} {
			if _, err := a.CreateGuildRole(ctx, "g1", bad); err == nil {
				t.Fatalf("invalid create %+v should fail", bad)
			}
		}
		if _, err := a.CreateGuildRole(ctx, " ", transport.GuildRole{Name: "x"}); err == nil {
			t.Fatal("empty guild should fail")
		}
		if len(qqRequests830(reqs)) != before {
			t.Fatal("invalid create sent requests")
		}
	})

	t.Run("UpdateDeleteMemberRoles", func(t *testing.T) {
		a, reqs := newQQMemberAdapter859(t, func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{}`))
		})
		name := "改名"
		color := 12345
		hoist := true
		if err := a.UpdateGuildRole(ctx, "g/1", "r/2", transport.RolePatch{Name: &name, Color: &color, Hoist: &hoist}); err != nil {
			t.Fatalf("UpdateGuildRole: %v", err)
		}
		colorOnly := 99
		if err := a.UpdateGuildRole(ctx, "g1", "r2", transport.RolePatch{Color: &colorOnly}); err != nil {
			t.Fatalf("UpdateGuildRole color: %v", err)
		}
		if err := a.DeleteGuildRole(ctx, "g1", "r2"); err != nil {
			t.Fatalf("DeleteGuildRole: %v", err)
		}
		if err := a.SetMemberRole(ctx, "g1", "u/1", "r/2"); err != nil {
			t.Fatalf("SetMemberRole: %v", err)
		}
		if err := a.UnsetMemberRole(ctx, "g1", "u1", "r2"); err != nil {
			t.Fatalf("UnsetMemberRole: %v", err)
		}
		got := qqRequests830(reqs)
		if len(got) != 5 {
			t.Fatalf("requests = %d, want 5", len(got))
		}
		if got[0].Method != http.MethodPatch || got[0].Path != "/guilds/g/1/roles/r/2" {
			t.Fatalf("update request = %+v", got[0])
		}
		body := decodeBody859(t, got[0].Body)
		if body["name"] != "改名" || body["color"] != float64(12345) || body["hoist"] != float64(1) {
			t.Fatalf("update body = %+v", body)
		}
		bodyColor := decodeBody859(t, got[1].Body)
		if len(bodyColor) != 1 || bodyColor["color"] != float64(99) {
			t.Fatalf("color-only patch body = %+v", bodyColor)
		}
		if got[2].Method != http.MethodDelete || got[2].Path != "/guilds/g1/roles/r2" {
			t.Fatalf("delete role request = %+v", got[2])
		}
		if got[3].Method != http.MethodPut || got[3].Path != "/guilds/g1/members/u/1/roles/r/2" ||
			len(decodeBody859(t, got[3].Body)) != 0 {
			t.Fatalf("set member role request = %+v", got[3])
		}
		if got[4].Method != http.MethodDelete || got[4].Path != "/guilds/g1/members/u1/roles/r2" {
			t.Fatalf("unset member role request = %+v", got[4])
		}

		before := len(qqRequests830(reqs))
		pos := 1
		perm := []string{"p"}
		mention := true
		neg := -1
		for _, patch := range []transport.RolePatch{
			{},
			{Position: &pos},
			{Name: &name, Permissions: perm},
			{Mentionable: &mention},
			{Color: &neg},
		} {
			if err := a.UpdateGuildRole(ctx, "g1", "r2", patch); err == nil {
				t.Fatalf("invalid patch %+v should fail", patch)
			}
		}
		if err := a.UpdateGuildRole(ctx, "", "r2", transport.RolePatch{Name: &name}); err == nil {
			t.Fatal("empty guild should fail")
		}
		if err := a.UpdateGuildRole(ctx, "g1", "", transport.RolePatch{Name: &name}); err == nil {
			t.Fatal("empty role should fail")
		}
		if err := a.DeleteGuildRole(ctx, "g1", ""); err == nil {
			t.Fatal("empty role delete should fail")
		}
		if err := a.SetMemberRole(ctx, "g1", "", "r2"); err == nil {
			t.Fatal("empty user set role should fail")
		}
		if err := a.SetMemberRole(ctx, "g1", "u1", ""); err == nil {
			t.Fatal("empty role set role should fail")
		}
		if err := a.UnsetMemberRole(ctx, "", "u1", "r2"); err == nil {
			t.Fatal("empty guild unset role should fail")
		}
		if err := a.UnsetMemberRole(ctx, "g1", "", "r2"); err == nil {
			t.Fatal("empty user unset role should fail")
		}
		if err := a.UnsetMemberRole(ctx, "g1", "u1", ""); err == nil {
			t.Fatal("empty role unset role should fail")
		}
		if len(qqRequests830(reqs)) != before {
			t.Fatal("invalid role patches/ids sent requests")
		}
	})

	t.Run("Errors", func(t *testing.T) {
		b, _ := newQQMemberAdapter859(t, func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"err_code":40011028,"message":"denied"}`))
		})
		if _, err := b.ListGuildRoles(ctx, "g1"); err == nil || !strings.Contains(err.Error(), "40011028") {
			t.Fatalf("role list business err = %v", err)
		}
		if err := b.DeleteGuildRole(ctx, "g1", "r1"); err == nil || !strings.Contains(err.Error(), "40011028") {
			t.Fatalf("role delete business err = %v", err)
		}
	})
}
