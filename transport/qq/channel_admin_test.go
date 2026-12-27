package qq

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func newQQAdminAdapter863(t *testing.T, handler func(w http.ResponseWriter, r *http.Request)) (*Adapter, *qqRequestLog830) {
	t.Helper()
	return newQQGroupAdapter830(t, time.Unix(1700000000, 0).UTC(), handler)
}

func decodeBody863(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var body map[string]any
	if err := jsonx.Unmarshal(raw, &body); err != nil {
		t.Fatalf("decode body %s: %v", raw, err)
	}
	return body
}

// #863：子频道用户/身份组权限 GET/PUT 映射、校验与路径转义。
func TestQQChannelPermissions863(t *testing.T) {
	ctx := context.Background()
	t.Run("GetUpdate", func(t *testing.T) {
		a, reqs := newQQAdminAdapter863(t, func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/members/u1/permissions"):
				_, _ = w.Write([]byte(`{"channel_id":"c1","user_id":"u1","permissions":"4"}`))
			case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/roles/r1/permissions"):
				_, _ = w.Write([]byte(`{"channel_id":"c1","role_id":"r1","permissions":"5"}`))
			default:
				_, _ = w.Write([]byte(`{}`))
			}
		})
		up, err := a.GetChannelUserPermissions(ctx, "c1", "u1")
		if err != nil || up.ChannelID != "c1" || up.UserID != "u1" || up.RoleID != "" || up.Permissions != "4" {
			t.Fatalf("GetChannelUserPermissions = %+v %v", up, err)
		}
		rp, err := a.GetChannelRolePermissions(ctx, "c1", "r1")
		if err != nil || rp.ChannelID != "c1" || rp.RoleID != "r1" || rp.Permissions != "5" {
			t.Fatalf("GetChannelRolePermissions = %+v %v", rp, err)
		}
		if err := a.UpdateChannelUserPermissions(ctx, "c1", "u/1", "1", ""); err != nil {
			t.Fatalf("Update user add: %v", err)
		}
		if err := a.UpdateChannelUserPermissions(ctx, "c1", "u1", "", "4"); err != nil {
			t.Fatalf("Update user remove: %v", err)
		}
		if err := a.UpdateChannelUserPermissions(ctx, "c 1", "u1", "1", "4"); err != nil {
			t.Fatalf("Update user both: %v", err)
		}
		if err := a.UpdateChannelRolePermissions(ctx, "c1", "r/1", "8", "2"); err != nil {
			t.Fatalf("Update role: %v", err)
		}
		got := qqRequests830(reqs)
		if len(got) != 6 {
			t.Fatalf("requests = %d, want 6", len(got))
		}
		if got[2].Method != http.MethodPut || got[2].Path != "/channels/c1/members/u/1/permissions" {
			t.Fatalf("update user request = %+v", got[2])
		}
		addOnly := decodeBody863(t, got[2].Body)
		if len(addOnly) != 1 || addOnly["add"] != "1" {
			t.Fatalf("add only body = %+v", addOnly)
		}
		removeOnly := decodeBody863(t, got[3].Body)
		if len(removeOnly) != 1 || removeOnly["remove"] != "4" {
			t.Fatalf("remove only body = %+v", removeOnly)
		}
		both := decodeBody863(t, got[4].Body)
		if both["add"] != "1" || both["remove"] != "4" {
			t.Fatalf("both body = %+v", both)
		}
		if got[5].Method != http.MethodPut || got[5].Path != "/channels/c1/roles/r/1/permissions" {
			t.Fatalf("update role request = %+v", got[5])
		}
		roleBody := decodeBody863(t, got[5].Body)
		if roleBody["add"] != "8" || roleBody["remove"] != "2" {
			t.Fatalf("role body = %+v", roleBody)
		}
	})

	t.Run("ValidationAndErrors", func(t *testing.T) {
		var calls int
		a, reqs := newQQAdminAdapter863(t, func(w http.ResponseWriter, r *http.Request) {
			calls++
			_, _ = w.Write([]byte(`{"err_code":40011028,"message":"denied"}`))
		})
		if _, err := a.GetChannelUserPermissions(ctx, "", "u1"); err == nil {
			t.Fatal("empty channel should fail")
		}
		if _, err := a.GetChannelUserPermissions(ctx, "c1", " "); err == nil {
			t.Fatal("empty user should fail")
		}
		if _, err := a.GetChannelRolePermissions(ctx, "c1", ""); err == nil {
			t.Fatal("empty role should fail")
		}
		if err := a.UpdateChannelUserPermissions(ctx, "", "u1", "1", ""); err == nil {
			t.Fatal("empty channel update should fail")
		}
		if err := a.UpdateChannelUserPermissions(ctx, "c1", "", "1", ""); err == nil {
			t.Fatal("empty user update should fail")
		}
		for _, pair := range [][2]string{{"", ""}, {" ", " "}, {"abc", ""}, {"", "-1"}, {"+1", ""}, {"0x1", ""}} {
			if err := a.UpdateChannelUserPermissions(ctx, "c1", "u1", pair[0], pair[1]); err == nil {
				t.Fatalf("invalid masks %v should fail", pair)
			}
			if err := a.UpdateChannelRolePermissions(ctx, "c1", "r1", pair[0], pair[1]); err == nil {
				t.Fatalf("invalid role masks %v should fail", pair)
			}
		}
		if err := a.UpdateChannelRolePermissions(ctx, "c1", "", "1", ""); err == nil {
			t.Fatal("empty role update should fail")
		}
		if calls != 0 {
			t.Fatalf("validation sent %d requests", calls)
		}
		if _, err := a.GetChannelUserPermissions(ctx, "c1", "u1"); err == nil || !strings.Contains(err.Error(), "40011028") {
			t.Fatalf("business error = %v", err)
		}
		if _, err := a.GetChannelRolePermissions(ctx, "c1", "r1"); err == nil || !strings.Contains(err.Error(), "40011028") {
			t.Fatalf("role business error = %v", err)
		}
		if err := a.UpdateChannelUserPermissions(ctx, "c1", "u1", "1", ""); err == nil || !strings.Contains(err.Error(), "40011028") {
			t.Fatalf("update business error = %v", err)
		}
		if len(qqRequests830(reqs)) != 3 {
			t.Fatalf("requests = %d, want 3", len(qqRequests830(reqs)))
		}
	})
}

// #863：频道 API 权限列表/申请映射与校验。
func TestQQGuildAPIPermissions863(t *testing.T) {
	ctx := context.Background()
	t.Run("ListAndDemand", func(t *testing.T) {
		a, reqs := newQQAdminAdapter863(t, func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/guilds/g1/api_permission":
				_, _ = w.Write([]byte(`{"apis":[
					{"path":"/guilds/{guild_id}","method":"GET","desc":"获取频道","auth_status":1},
					{"path":"/channels/{channel_id}/messages","method":"POST","desc":"发送消息","auth_status":0}
				]}`))
			case r.Method == http.MethodGet && r.URL.Path == "/guilds/g2/api_permission":
				_, _ = w.Write([]byte(`[{"path":"/x","method":"PUT","desc":"数组","auth_status":1}]`))
			default:
				_, _ = w.Write([]byte(`{
					"guild_id":"g1","channel_id":"c1",
					"api_identify":{"path":"/guilds/{guild_id}","method":"GET"},
					"title":"申请频道信息接口权限","desc":"展示频道信息"
				}`))
			}
		})
		list, err := a.ListGuildAPIPermissions(ctx, "g1")
		if err != nil || len(list) != 2 {
			t.Fatalf("ListGuildAPIPermissions = %+v %v", list, err)
		}
		if list[0].Path != "/guilds/{guild_id}" || list[0].Method != "GET" || list[0].Description != "获取频道" ||
			!list[0].Authorized || list[1].Authorized || list[1].Description != "发送消息" {
			t.Fatalf("list = %+v", list)
		}
		arr, err := a.ListGuildAPIPermissions(ctx, "g2")
		if err != nil || len(arr) != 1 || arr[0].Path != "/x" || !arr[0].Authorized {
			t.Fatalf("array list = %+v %v", arr, err)
		}
		demand, err := a.DemandGuildAPIPermission(ctx, "g1", "c1", "/guilds/{guild_id}", "GET", "展示频道信息")
		if err != nil {
			t.Fatalf("DemandGuildAPIPermission: %v", err)
		}
		if demand.GuildID != "g1" || demand.ChannelID != "c1" || demand.Path != "/guilds/{guild_id}" ||
			demand.Method != "GET" || demand.Title != "申请频道信息接口权限" || demand.Description != "展示频道信息" {
			t.Fatalf("demand = %+v", demand)
		}
		got := qqRequests830(reqs)
		if len(got) != 3 {
			t.Fatalf("requests = %d, want 3", len(got))
		}
		if got[2].Method != http.MethodPost || got[2].Path != "/guilds/g1/api_permission/demand" {
			t.Fatalf("demand request = %+v", got[2])
		}
		body := decodeBody863(t, got[2].Body)
		identify, _ := body["api_identify"].(map[string]any)
		if body["channel_id"] != "c1" || body["desc"] != "展示频道信息" ||
			identify["path"] != "/guilds/{guild_id}" || identify["method"] != "GET" {
			t.Fatalf("demand body = %+v", body)
		}
	})

	t.Run("ValidationAndErrors", func(t *testing.T) {
		var calls int
		a, _ := newQQAdminAdapter863(t, func(w http.ResponseWriter, r *http.Request) {
			calls++
			_, _ = w.Write([]byte(`{"err_code":40011028,"message":"denied"}`))
		})
		if _, err := a.ListGuildAPIPermissions(ctx, " "); err == nil {
			t.Fatal("empty guild should fail")
		}
		if _, err := a.DemandGuildAPIPermission(ctx, "", "c1", "/p", "GET", ""); err == nil {
			t.Fatal("empty guild should fail")
		}
		if _, err := a.DemandGuildAPIPermission(ctx, "g1", "", "/p", "GET", ""); err == nil {
			t.Fatal("empty channel should fail")
		}
		if _, err := a.DemandGuildAPIPermission(ctx, "g1", "c1", " ", "GET", ""); err == nil {
			t.Fatal("empty path should fail")
		}
		if _, err := a.DemandGuildAPIPermission(ctx, "g1", "c1", "/p", " ", ""); err == nil {
			t.Fatal("empty method should fail")
		}
		if calls != 0 {
			t.Fatalf("validation sent %d requests", calls)
		}
		if _, err := a.ListGuildAPIPermissions(ctx, "g1"); err == nil || !strings.Contains(err.Error(), "40011028") {
			t.Fatalf("list business err = %v", err)
		}
		if _, err := a.DemandGuildAPIPermission(ctx, "g1", "c1", "/p", "GET", ""); err == nil || !strings.Contains(err.Error(), "40011028") {
			t.Fatalf("demand business err = %v", err)
		}
	})
}

// #863：单人/批量/全员禁言 spec、body、响应与校验。
func TestQQGuildMute863(t *testing.T) {
	ctx := context.Background()
	endAt := time.Unix(1641916800, 0).UTC()
	t.Run("SingleBulkAll", func(t *testing.T) {
		a, reqs := newQQAdminAdapter863(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPatch && r.URL.Path == "/guilds/g1/mute" {
				_, _ = w.Write([]byte(`{"user_ids":["u1","u2"]}`))
				return
			}
			w.WriteHeader(http.StatusNoContent)
		})
		if err := a.MuteGuildMember(ctx, "g/1", "u/1", transport.GuildMuteSpec{Duration: 120 * time.Second}); err != nil {
			t.Fatalf("MuteGuildMember duration: %v", err)
		}
		if err := a.MuteGuildMember(ctx, "g1", "u1", transport.GuildMuteSpec{EndAt: &endAt}); err != nil {
			t.Fatalf("MuteGuildMember endAt: %v", err)
		}
		if err := a.MuteGuildMember(ctx, "g1", "u1", transport.GuildMuteSpec{Clear: true}); err != nil {
			t.Fatalf("MuteGuildMember clear: %v", err)
		}
		if err := a.MuteGuildMember(ctx, "g1", "u1", transport.GuildMuteSpec{Duration: 1500 * time.Millisecond}); err != nil {
			t.Fatalf("MuteGuildMember trunc duration: %v", err)
		}
		succeeded, err := a.MuteGuildMembers(ctx, "g1", []string{"u1", "u1", " u2 "}, transport.GuildMuteSpec{Duration: 60 * time.Second})
		if err != nil || len(succeeded) != 2 || succeeded[0] != "u1" || succeeded[1] != "u2" {
			t.Fatalf("MuteGuildMembers = %v %v", succeeded, err)
		}
		if _, err := a.MuteGuildMembers(ctx, "g1", []string{"u1"}, transport.GuildMuteSpec{Clear: true}); err != nil {
			t.Fatalf("MuteGuildMembers clear: %v", err)
		}
		if err := a.MuteGuild(ctx, "g1", transport.GuildMuteSpec{EndAt: &endAt}); err != nil {
			t.Fatalf("MuteGuild: %v", err)
		}
		got := qqRequests830(reqs)
		if len(got) != 7 {
			t.Fatalf("requests = %d, want 7", len(got))
		}
		if got[0].Method != http.MethodPatch || got[0].Path != "/guilds/g/1/members/u/1/mute" {
			t.Fatalf("single mute request = %+v", got[0])
		}
		if body := decodeBody863(t, got[0].Body); body["mute_seconds"] != "120" {
			t.Fatalf("duration body = %+v", body)
		}
		if body := decodeBody863(t, got[1].Body); body["mute_end_timestamp"] != "1641916800" {
			t.Fatalf("endAt body = %+v", body)
		}
		if body := decodeBody863(t, got[2].Body); body["mute_seconds"] != "0" {
			t.Fatalf("clear body = %+v", body)
		}
		if body := decodeBody863(t, got[3].Body); body["mute_seconds"] != "1" {
			t.Fatalf("trunc duration body = %+v", body)
		}
		bulk := decodeBody863(t, got[4].Body)
		ids, _ := bulk["user_ids"].([]any)
		if bulk["mute_seconds"] != "60" || len(ids) != 2 || ids[0] != "u1" || ids[1] != "u2" {
			t.Fatalf("bulk body = %+v", bulk)
		}
		if body := decodeBody863(t, got[5].Body); body["mute_seconds"] != "0" || len(body["user_ids"].([]any)) != 1 {
			t.Fatalf("bulk clear body = %+v", body)
		}
		guildBody := decodeBody863(t, got[6].Body)
		if guildBody["mute_end_timestamp"] != "1641916800" {
			t.Fatalf("guild mute body = %+v", guildBody)
		}
		if _, ok := guildBody["user_ids"]; ok {
			t.Fatalf("guild-wide mute must not carry user_ids: %+v", guildBody)
		}
	})

	t.Run("ValidationNoRequests", func(t *testing.T) {
		var calls int
		a, _ := newQQAdminAdapter863(t, func(w http.ResponseWriter, r *http.Request) {
			calls++
			_, _ = w.Write([]byte(`{}`))
		})
		zero := time.Time{}
		badSpecs := []transport.GuildMuteSpec{
			{},
			{Clear: true, Duration: time.Second},
			{Clear: true, EndAt: &endAt},
			{EndAt: &endAt, Duration: time.Second},
			{EndAt: &zero},
			{Duration: -time.Second},
			{Duration: 500 * time.Millisecond},
		}
		for i, spec := range badSpecs {
			if err := a.MuteGuildMember(ctx, "g1", "u1", spec); err == nil {
				t.Fatalf("bad single spec[%d] should fail", i)
			}
			if err := a.MuteGuild(ctx, "g1", spec); err == nil {
				t.Fatalf("bad guild spec[%d] should fail", i)
			}
			if _, err := a.MuteGuildMembers(ctx, "g1", []string{"u1"}, spec); err == nil {
				t.Fatalf("bad bulk spec[%d] should fail", i)
			}
		}
		if err := a.MuteGuildMember(ctx, "", "u1", transport.GuildMuteSpec{Clear: true}); err == nil {
			t.Fatal("empty guild should fail")
		}
		if err := a.MuteGuildMember(ctx, "g1", " ", transport.GuildMuteSpec{Clear: true}); err == nil {
			t.Fatal("empty user should fail")
		}
		if _, err := a.MuteGuildMembers(ctx, "g1", nil, transport.GuildMuteSpec{Clear: true}); err == nil {
			t.Fatal("empty user_ids should fail")
		}
		if _, err := a.MuteGuildMembers(ctx, "g1", []string{"u1", " "}, transport.GuildMuteSpec{Clear: true}); err == nil {
			t.Fatal("blank user id should fail")
		}
		if err := a.MuteGuild(ctx, " ", transport.GuildMuteSpec{Clear: true}); err == nil {
			t.Fatal("empty guild should fail")
		}
		if calls != 0 {
			t.Fatalf("validation sent %d requests", calls)
		}
	})

	t.Run("ErrorsAndCancel", func(t *testing.T) {
		b, _ := newQQAdminAdapter863(t, func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"err_code":40011028,"message":"denied"}`))
		})
		if err := b.MuteGuildMember(ctx, "g1", "u1", transport.GuildMuteSpec{Clear: true}); err == nil ||
			!strings.Contains(err.Error(), "40011028") {
			t.Fatalf("mute business err = %v", err)
		}
		if _, err := b.MuteGuildMembers(ctx, "g1", []string{"u1"}, transport.GuildMuteSpec{Clear: true}); err == nil ||
			!strings.Contains(err.Error(), "40011028") {
			t.Fatalf("bulk mute business err = %v", err)
		}
		if err := b.MuteGuild(ctx, "g1", transport.GuildMuteSpec{Clear: true}); err == nil ||
			!strings.Contains(err.Error(), "40011028") {
			t.Fatalf("guild mute business err = %v", err)
		}

		// 写请求 ctx 取消传播。
		started := make(chan struct{})
		release := make(chan struct{})
		c, _ := newQQAdminAdapter863(t, func(w http.ResponseWriter, r *http.Request) {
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
			done <- c.MuteGuild(cctx, "g1", transport.GuildMuteSpec{Clear: true})
		}()
		<-started
		cancel()
		select {
		case err := <-done:
			close(release)
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("mute cancel err = %v", err)
			}
		case <-time.After(5 * time.Second):
			close(release)
			t.Fatal("MuteGuild did not abort after cancel")
		}
	})
}

// #863：精华消息列表/添加/移除映射、all 支持与校验。
func TestQQPinnedMessages863(t *testing.T) {
	ctx := context.Background()
	t.Run("ListPinUnpin", func(t *testing.T) {
		a, reqs := newQQAdminAdapter863(t, func(w http.ResponseWriter, r *http.Request) {
			switch r.Method {
			case http.MethodGet:
				_, _ = w.Write([]byte(`{"guild_id":"g1","channel_id":"c1","message_ids":["m1","m2"]}`))
			case http.MethodPut:
				_, _ = w.Write([]byte(`{"guild_id":"g1","channel_id":"c1","message_ids":["m1","m2","m3"]}`))
			default:
				w.WriteHeader(http.StatusNoContent)
			}
		})
		list, err := a.ListPinnedMessages(ctx, "c1")
		if err != nil || list.GuildID != "g1" || list.ChannelID != "c1" || len(list.MessageIDs) != 2 ||
			list.MessageIDs[0] != "m1" || list.MessageIDs[1] != "m2" {
			t.Fatalf("ListPinnedMessages = %+v %v", list, err)
		}
		pinned, err := a.PinMessage(ctx, "c/1", "m/3")
		if err != nil || len(pinned.MessageIDs) != 3 || pinned.MessageIDs[2] != "m3" {
			t.Fatalf("PinMessage = %+v %v", pinned, err)
		}
		if err := a.UnpinMessage(ctx, "c1", "m3"); err != nil {
			t.Fatalf("UnpinMessage: %v", err)
		}
		if err := a.UnpinMessage(ctx, "c1", "all"); err != nil {
			t.Fatalf("UnpinMessage all: %v", err)
		}
		got := qqRequests830(reqs)
		if len(got) != 4 {
			t.Fatalf("requests = %d, want 4", len(got))
		}
		if got[0].Method != http.MethodGet || got[0].Path != "/channels/c1/pins" {
			t.Fatalf("list request = %+v", got[0])
		}
		if got[1].Method != http.MethodPut || got[1].Path != "/channels/c%2F1/pins/m%2F3" {
			// request log stores decoded URL.Path; verify raw escaped path via a re-check below.
			if got[1].Method != http.MethodPut || got[1].Path != "/channels/c/1/pins/m/3" {
				t.Fatalf("pin request = %+v", got[1])
			}
		}
		if got[2].Method != http.MethodDelete || got[2].Path != "/channels/c1/pins/m3" {
			t.Fatalf("unpin request = %+v", got[2])
		}
		if got[3].Method != http.MethodDelete || got[3].Path != "/channels/c1/pins/all" {
			t.Fatalf("unpin all request = %+v", got[3])
		}
	})

	t.Run("EscapedPathAndValidation", func(t *testing.T) {
		var escaped string
		a, _ := newQQAdminAdapter863(t, func(w http.ResponseWriter, r *http.Request) {
			escaped = r.URL.EscapedPath()
			_, _ = w.Write([]byte(`{"guild_id":"g1","channel_id":"c 1","message_ids":[]}`))
		})
		if _, err := a.PinMessage(ctx, "c 1", "m/2"); err != nil {
			t.Fatalf("PinMessage escape: %v", err)
		}
		if escaped != "/channels/c%201/pins/m%2F2" {
			t.Fatalf("escaped path = %q", escaped)
		}

		var calls int
		b, _ := newQQAdminAdapter863(t, func(w http.ResponseWriter, r *http.Request) {
			calls++
			_, _ = w.Write([]byte(`{"err_code":40011028,"message":"denied"}`))
		})
		if _, err := b.ListPinnedMessages(ctx, " "); err == nil {
			t.Fatal("empty channel list should fail")
		}
		if _, err := b.PinMessage(ctx, "", "m1"); err == nil {
			t.Fatal("empty channel pin should fail")
		}
		if _, err := b.PinMessage(ctx, "c1", " "); err == nil {
			t.Fatal("empty message pin should fail")
		}
		if err := b.UnpinMessage(ctx, "", "m1"); err == nil {
			t.Fatal("empty channel unpin should fail")
		}
		if err := b.UnpinMessage(ctx, "c1", " "); err == nil {
			t.Fatal("empty message unpin should fail")
		}
		if calls != 0 {
			t.Fatalf("validation sent %d requests", calls)
		}
		if _, err := b.ListPinnedMessages(ctx, "c1"); err == nil || !strings.Contains(err.Error(), "40011028") {
			t.Fatalf("list business err = %v", err)
		}
		if _, err := b.PinMessage(ctx, "c1", "m1"); err == nil || !strings.Contains(err.Error(), "40011028") {
			t.Fatalf("pin business err = %v", err)
		}
		if err := b.UnpinMessage(ctx, "c1", "m1"); err == nil || !strings.Contains(err.Error(), "40011028") {
			t.Fatalf("unpin business err = %v", err)
		}
	})
}
