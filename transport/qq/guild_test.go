package qq

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func newQQGuildAdapter851(t *testing.T, handler func(w http.ResponseWriter, r *http.Request)) (*Adapter, *qqRequestLog830) {
	t.Helper()
	return newQQGroupAdapter830(t, time.Unix(1700000000, 0).UTC(), handler)
}

func decodeBody851(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var body map[string]any
	if err := jsonx.Unmarshal(raw, &body); err != nil {
		t.Fatalf("decode body %s: %v", raw, err)
	}
	return body
}

// #851：机器人详情与分享链接。
func TestQQBotInfoAndShareLink851(t *testing.T) {
	a, reqs := newQQGuildAdapter851(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/users/@me":
			_, _ = w.Write([]byte(`{
				"id":"bot-1","username":"小助手","avatar":"https://e/a.png","bot":true,
				"union_openid":"union-1","union_user_account":"acct-1",
				"share_url":"https://qun.qq.com/share","welcome_msg":"欢迎"
			}`))
		case "/v2/generate_url_link":
			_, _ = w.Write([]byte(`{"data":{"url":"https://qun.qq.com/qunpro/robot/qunshare?data=xxx"}}`))
		default:
			http.NotFound(w, r)
		}
	})
	ctx := context.Background()
	profile, err := a.GetBotInfo(ctx)
	if err != nil {
		t.Fatalf("GetBotInfo: %v", err)
	}
	if profile.ID != "bot-1" || profile.DisplayName != "小助手" || profile.AvatarURL != "https://e/a.png" ||
		!profile.IsBot || profile.UnionID != "union-1" || profile.UnionAccount != "acct-1" ||
		profile.ShareURL != "https://qun.qq.com/share" || profile.WelcomeMessage != "欢迎" {
		t.Fatalf("profile = %+v", profile)
	}

	url, err := a.GenerateShareLink(ctx, "custom_data_123")
	if err != nil || url != "https://qun.qq.com/qunpro/robot/qunshare?data=xxx" {
		t.Fatalf("GenerateShareLink = %q %v", url, err)
	}
	// 空 callback_data 不发字段；32 rune 边界可发送。
	if _, err := a.GenerateShareLink(ctx, ""); err != nil {
		t.Fatalf("GenerateShareLink empty: %v", err)
	}
	if _, err := a.GenerateShareLink(ctx, strings.Repeat("中", 32)); err != nil {
		t.Fatalf("GenerateShareLink 32 rune: %v", err)
	}
	if _, err := a.GenerateShareLink(ctx, strings.Repeat("中", 33)); err == nil {
		t.Fatal("33 rune callback_data should fail")
	}
	got := qqRequests830(reqs)
	if len(got) != 4 {
		t.Fatalf("requests = %d, want 4 (33-rune rejected before request)", len(got))
	}
	if got[0].Method != http.MethodGet || got[0].Path != "/users/@me" {
		t.Fatalf("bot info request = %+v", got[0])
	}
	for i, req := range got[1:] {
		if req.Method != http.MethodPost || req.Path != "/v2/generate_url_link" {
			t.Fatalf("share link request[%d] = %+v", i, req)
		}
	}
	body := decodeBody851(t, got[1].Body)
	if body["callback_data"] != "custom_data_123" {
		t.Fatalf("share body = %+v", body)
	}
	emptyBody := decodeBody851(t, got[2].Body)
	if _, ok := emptyBody["callback_data"]; ok {
		t.Fatalf("empty callback_data should be omitted: %+v", emptyBody)
	}

	// 响应缺失 data.url 报错。
	bad, _ := newQQGuildAdapter851(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"data":{}}`))
	})
	if _, err := bad.GenerateShareLink(ctx, "x"); err == nil {
		t.Fatal("missing data.url should fail")
	}

	// 业务错误与路径转义（统一 err_code 处理）。
	errored, _ := newQQGuildAdapter851(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/guilds/") {
			_, _ = w.Write([]byte(`{"err_code":40011028,"message":"not found"}`))
			return
		}
		_, _ = w.Write([]byte(`{}`))
	})
	if _, err := errored.GetGuild(ctx, "g1"); err == nil || !strings.Contains(err.Error(), "40011028") {
		t.Fatalf("GetGuild business error = %v", err)
	}
}

func guildListJSON851(prefix string, count int, lastID string) string {
	var b strings.Builder
	b.WriteByte('[')
	for i := range count {
		if i > 0 {
			b.WriteByte(',')
		}
		id := fmt.Sprintf("%s-%03d", prefix, i)
		if i == count-1 && lastID != "" {
			id = lastID
		}
		fmt.Fprintf(&b, `{"id":%q,"name":"频道%d","icon":"https://e/%d.png","owner_id":"own","owner":%t,"joined_at":"2026-01-02T03:04:05+08:00","member_count":%d,"max_members":5000,"description":"desc"}`,
			id, i, i, i%2 == 0, i+1)
	}
	b.WriteByte(']')
	return b.String()
}

// #851：机器人频道列表双 shape、after 游标转义/映射、分页循环/页数上限与取消。
func TestQQGuildListAndDetail851(t *testing.T) {
	const special = "g+a/b=="
	t.Run("ListPaginationBothShapes", func(t *testing.T) {
		var calls atomic.Int32
		a, _ := newQQGuildAdapter851(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/users/@me/guilds" {
				http.NotFound(w, r)
				return
			}
			n := calls.Add(1)
			switch n {
			case 1:
				if r.URL.Query().Get("limit") != "100" || r.URL.Query().Get("after") != "" {
					t.Errorf("page1 query = %q", r.URL.RawQuery)
				}
				_, _ = w.Write([]byte(guildListJSON851("g", 100, special)))
			case 2:
				if r.URL.Query().Get("after") != special {
					t.Errorf("page2 after = %q", r.URL.Query().Get("after"))
				}
				if !strings.Contains(r.URL.RawQuery, "after=g%2Ba%2Fb%3D%3D") {
					t.Errorf("page2 raw query not escaped: %q", r.URL.RawQuery)
				}
				_, _ = w.Write([]byte(`{"guilds":[{"id":"g-last","name":"最后","icon":"https://e/last.png","owner_id":"own2","owner":true,"joined_at":"2026-05-06T07:08:09Z","member_count":9,"max_members":100,"description":"d2"}]}`))
			default:
				t.Errorf("unexpected extra page %d", n)
				_, _ = w.Write([]byte(`[]`))
			}
		})
		list, err := a.ListGuilds(context.Background())
		if err != nil {
			t.Fatalf("ListGuilds: %v", err)
		}
		if len(list) != 101 {
			t.Fatalf("guild count = %d, want 101", len(list))
		}
		if list[0].ID != "g-000" || list[0].Name != "频道0" || !list[0].Owner ||
			list[0].JoinedAt.Format(time.RFC3339) != "2026-01-02T03:04:05+08:00" ||
			list[0].MemberCount != 1 || list[0].MaxMembers != 5000 || list[0].IconURL != "https://e/0.png" {
			t.Fatalf("guild[0] = %+v", list[0])
		}
		if list[99].ID != special || list[100].ID != "g-last" || !list[100].Owner || list[100].Description != "d2" {
			t.Fatalf("tail guilds = %+v / %+v", list[99], list[100])
		}
	})

	t.Run("ListCycle", func(t *testing.T) {
		var calls atomic.Int32
		a, _ := newQQGuildAdapter851(t, func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			_, _ = w.Write([]byte(guildListJSON851("c", 100, "A")))
		})
		if _, err := a.ListGuilds(context.Background()); !errors.Is(err, ErrGroupListCycle) {
			t.Fatalf("cycle err = %v, want ErrGroupListCycle", err)
		}
		if calls.Load() != 2 {
			t.Fatalf("cycle calls = %d, want 2", calls.Load())
		}
	})

	t.Run("ListPageLimit", func(t *testing.T) {
		var calls atomic.Int32
		a, _ := newQQGuildAdapter851(t, func(w http.ResponseWriter, r *http.Request) {
			n := calls.Add(1)
			_, _ = w.Write([]byte(guildListJSON851(fmt.Sprintf("p%d", n), 100, "")))
		})
		if _, err := a.ListGuilds(context.Background()); !errors.Is(err, ErrGroupListPageLimit) {
			t.Fatalf("page limit err = %v, want ErrGroupListPageLimit", err)
		}
		if calls.Load() != maxGroupMemberPages {
			t.Fatalf("page limit calls = %d, want %d", calls.Load(), maxGroupMemberPages)
		}
	})

	t.Run("ListCancel", func(t *testing.T) {
		started := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once
		releaseFn := func() { once.Do(func() { close(release) }) }
		t.Cleanup(releaseFn)
		var calls atomic.Int32
		a, _ := newQQGuildAdapter851(t, func(w http.ResponseWriter, r *http.Request) {
			if calls.Add(1) == 1 {
				_, _ = w.Write([]byte(guildListJSON851("k", 100, "")))
				return
			}
			close(started)
			select {
			case <-r.Context().Done():
			case <-release:
			}
		})
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan error, 1)
		go func() {
			_, err := a.ListGuilds(ctx)
			done <- err
		}()
		<-started
		cancel()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("cancel err = %v, want context.Canceled", err)
			}
			releaseFn()
		case <-time.After(5 * time.Second):
			t.Fatal("ListGuilds did not abort after cancel")
		}
	})

	t.Run("GetGuildAndPathEscape", func(t *testing.T) {
		var escapedPath string
		a, _ := newQQGuildAdapter851(t, func(w http.ResponseWriter, r *http.Request) {
			escapedPath = r.URL.EscapedPath()
			_, _ = w.Write([]byte(`{"id":"g/1","name":"频道","icon":"https://e/i.png","owner_id":"o","owner":true,"joined_at":"2026-01-02T03:04:05+08:00","member_count":12,"max_members":34,"description":"d"}`))
		})
		g, err := a.GetGuild(context.Background(), "g/1")
		if err != nil {
			t.Fatalf("GetGuild: %v", err)
		}
		if g.ID != "g/1" || g.Name != "频道" || g.OwnerID != "o" || !g.Owner ||
			g.MemberCount != 12 || g.MaxMembers != 34 || g.Description != "d" || g.JoinedAt.IsZero() {
			t.Fatalf("guild = %+v", g)
		}
		if escapedPath != "/guilds/g%2F1" {
			t.Fatalf("escaped path = %q, want /guilds/g%%2F1", escapedPath)
		}
		if _, err := a.GetGuild(context.Background(), " "); err == nil {
			t.Fatal("empty guild id should fail")
		}
	})
}

// #851：子频道列表/创建/详情/修改/删除映射与校验。
func TestQQGuildChannelCRUD851(t *testing.T) {
	ctx := context.Background()
	t.Run("CRUD", func(t *testing.T) {
		a, reqs := newQQGuildAdapter851(t, func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/guilds/g1/channels":
				_, _ = w.Write([]byte(`{"channels":[
					{"id":"c1","guild_id":"g1","name":"文字","type":0,"sub_type":1,"position":2,"parent_id":"0","owner_id":"o1","private_type":0,"speak_permission":1,"application_id":"app","permissions":"0"},
					{"id":"c2","guild_id":"g1","name":"语音","type":2,"sub_type":3,"position":3,"parent_id":"c1","owner_id":"o2","private_type":2,"speak_permission":2}
				]}`))
			case r.Method == http.MethodPost && r.URL.Path == "/guilds/g1/channels":
				_, _ = w.Write([]byte(`{"id":"c-new","guild_id":"g1","name":"新频道","type":2,"sub_type":3,"position":4,"parent_id":"0","owner_id":"o1","private_type":2,"speak_permission":2,"application_id":"app2"}`))
			case r.Method == http.MethodGet && r.URL.Path == "/channels/c-new":
				_, _ = w.Write([]byte(`{"id":"c-new","guild_id":"g1","name":"新频道","type":2,"sub_type":3,"position":4,"parent_id":"0","private_type":2,"speak_permission":2}`))
			case r.Method == http.MethodPatch && r.URL.Path == "/channels/c-new":
				_, _ = w.Write([]byte(`{"id":"c-new","guild_id":"g1","name":"改名","type":0,"sub_type":0,"position":5,"parent_id":"c1","private_type":1,"speak_permission":0}`))
			case r.Method == http.MethodDelete && r.URL.Path == "/channels/c-new":
				_, _ = w.Write([]byte(`{}`))
			default:
				http.NotFound(w, r)
			}
		})
		list, err := a.ListGuildChannels(ctx, "g1")
		if err != nil || len(list) != 2 {
			t.Fatalf("ListGuildChannels = %+v %v", list, err)
		}
		if list[0].ID != "c1" || list[0].GuildID != "g1" || list[0].Name != "文字" || list[0].Type != 0 ||
			list[0].SubType != 1 || list[0].Position != 2 || list[0].ParentID != "0" || list[0].OwnerID != "o1" ||
			list[0].PrivateType != 0 || list[0].SpeakPermission != 1 || list[0].ApplicationID != "app" ||
			list[0].Permissions != "0" || list[1].PrivateType != 2 || list[1].SpeakPermission != 2 {
			t.Fatalf("channels = %+v", list)
		}

		created, err := a.CreateGuildChannel(ctx, "g1", transport.GuildChannelCreate{
			Name: " 新频道 ", Type: 2, SubType: 3, Position: 4, ParentID: "0",
			PrivateType: 2, PrivateUserIDs: []string{"u1", "u2"}, SpeakPermission: 2, ApplicationID: "app2",
		})
		if err != nil || created.ID != "c-new" || created.Name != "新频道" || created.ApplicationID != "app2" {
			t.Fatalf("CreateGuildChannel = %+v %v", created, err)
		}
		createReq := qqRequests830(reqs)[1]
		createBody := decodeBody851(t, createReq.Body)
		if createBody["name"] != "新频道" || createBody["type"] != float64(2) || createBody["sub_type"] != float64(3) ||
			createBody["position"] != float64(4) || createBody["parent_id"] != "0" ||
			createBody["private_type"] != float64(2) || createBody["speak_permission"] != float64(2) ||
			createBody["application_id"] != "app2" {
			t.Fatalf("create body = %+v", createBody)
		}
		if ids := createBody["private_user_ids"].([]any); len(ids) != 2 || ids[0] != "u1" {
			t.Fatalf("private_user_ids = %+v", createBody["private_user_ids"])
		}
		if rid := qqRequests830(reqs)[0]; rid.Method != http.MethodGet {
			t.Fatalf("list request = %+v", rid)
		}

		got, err := a.GetGuildChannel(ctx, "c-new")
		if err != nil || got.ID != "c-new" || got.Position != 4 || got.PrivateType != 2 {
			t.Fatalf("GetGuildChannel = %+v %v", got, err)
		}
		name, pos, parent, private, speak := "改名", 5, "c1", 1, 0
		updated, err := a.UpdateGuildChannel(ctx, "c-new", transport.GuildChannelPatch{
			Name: &name, Position: &pos, ParentID: &parent, PrivateType: &private, SpeakPermission: &speak,
		})
		if err != nil || updated.Name != "改名" || updated.Position != 5 || updated.ParentID != "c1" ||
			updated.PrivateType != 1 || updated.SpeakPermission != 0 {
			t.Fatalf("UpdateGuildChannel = %+v %v", updated, err)
		}
		allReqs := qqRequests830(reqs)
		if len(allReqs) != 4 {
			t.Fatalf("requests before delete = %d, want 4", len(allReqs))
		}
		patchReq := allReqs[3]
		if patchReq.Method != http.MethodPatch {
			t.Fatalf("patch request = %+v", patchReq)
		}
		patchBody := decodeBody851(t, patchReq.Body)
		if patchBody["name"] != "改名" || patchBody["position"] != float64(5) ||
			patchBody["parent_id"] != "c1" || patchBody["private_type"] != float64(1) ||
			patchBody["speak_permission"] != float64(0) {
			t.Fatalf("patch body = %+v", patchBody)
		}
		if err := a.DeleteGuildChannel(ctx, "c-new"); err != nil {
			t.Fatalf("DeleteGuildChannel: %v", err)
		}
		delReqs := qqRequests830(reqs)
		if len(delReqs) != 5 {
			t.Fatalf("requests after delete = %d, want 5", len(delReqs))
		}
		delReq := delReqs[4]
		if delReq.Method != http.MethodDelete || delReq.Path != "/channels/c-new" {
			t.Fatalf("delete request = %+v", delReq)
		}
	})

	t.Run("ValidationNoRequests", func(t *testing.T) {
		var calls atomic.Int32
		a, _ := newQQGuildAdapter851(t, func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			_, _ = w.Write([]byte(`{}`))
		})
		if _, err := a.ListGuildChannels(ctx, ""); err == nil {
			t.Fatal("empty guild id should fail")
		}
		base := transport.GuildChannelCreate{Name: "n", Type: 0, SubType: 0, Position: 1}
		badCreates := []transport.GuildChannelCreate{
			{Name: " ", Type: 0},
			{Name: "n", Type: 3},
			{Name: "n", Type: 0, SubType: 4},
			{Name: "n", Type: 0, Position: -1},
			{Name: "n", Type: 0, PrivateType: 3},
			{Name: "n", Type: 0, SpeakPermission: 3},
		}
		for i, input := range badCreates {
			if _, err := a.CreateGuildChannel(ctx, "g1", input); err == nil {
				t.Fatalf("bad create[%d] should fail", i)
			}
		}
		if _, err := a.CreateGuildChannel(ctx, "g1", base); err != nil {
			t.Fatalf("valid create should encode: %v", err)
		}
		if _, err := a.GetGuildChannel(ctx, " "); err == nil {
			t.Fatal("empty channel id get should fail")
		}
		if _, err := a.UpdateGuildChannel(ctx, "c1", transport.GuildChannelPatch{}); err == nil {
			t.Fatal("empty patch should fail")
		}
		empty := " "
		neg := -1
		badPrivate, badSpeak := 4, 4
		for i, patch := range []transport.GuildChannelPatch{
			{Name: &empty},
			{Position: &neg},
			{PrivateType: &badPrivate},
			{SpeakPermission: &badSpeak},
		} {
			if _, err := a.UpdateGuildChannel(ctx, "c1", patch); err == nil {
				t.Fatalf("bad patch[%d] should fail", i)
			}
		}
		if err := a.DeleteGuildChannel(ctx, ""); err == nil {
			t.Fatal("empty channel id delete should fail")
		}
		if calls.Load() != 1 {
			t.Fatalf("validation sent %d requests, want only the 1 valid create", calls.Load())
		}
	})

	t.Run("ArrayListAndObjectPatch", func(t *testing.T) {
		a, reqs := newQQGuildAdapter851(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet {
				_, _ = w.Write([]byte(`[{"id":"c1","guild_id":"g1","name":"n","type":4,"sub_type":0,"position":1}]`))
				return
			}
			_, _ = w.Write([]byte(`{"id":"c1","guild_id":"g1","name":"only","type":0,"sub_type":0,"position":1}`))
		})
		list, err := a.ListGuildChannels(ctx, "g1")
		if err != nil || len(list) != 1 || list[0].Type != 4 {
			t.Fatalf("array channels = %+v %v", list, err)
		}
		only := "only"
		if _, err := a.UpdateGuildChannel(ctx, "c1", transport.GuildChannelPatch{Name: &only}); err != nil {
			t.Fatalf("partial patch: %v", err)
		}
		patchBody := decodeBody851(t, qqRequests830(reqs)[1].Body)
		if len(patchBody) != 1 || patchBody["name"] != "only" {
			t.Fatalf("partial patch body = %+v", patchBody)
		}
	})
}

// #851：频道私信会话创建映射与校验。
func TestQQDirectMessageChannel851(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name       string
		response   string
		wantCreate time.Time
		wantErr    bool
	}{
		{name: "StringTime", response: `{"guild_id":"dg1","channel_id":"dc1","create_time":"1642545606"}`, wantCreate: time.Unix(1642545606, 0).UTC()},
		{name: "NumberTime", response: `{"guild_id":"dg1","channel_id":"dc1","create_time":1642545606}`, wantCreate: time.Unix(1642545606, 0).UTC()},
		{name: "EmptyTime", response: `{"guild_id":"dg1","channel_id":"dc1","create_time":""}`},
		{name: "InvalidTime", response: `{"guild_id":"dg1","channel_id":"dc1","create_time":"bad"}`, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a, reqs := newQQGuildAdapter851(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.Path != "/users/@me/dms" {
					t.Errorf("request = %s %s", r.Method, r.URL.Path)
				}
				_, _ = w.Write([]byte(tc.response))
			})
			dm, err := a.CreateDirectMessageChannel(ctx, "u1", "g1")
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got %+v", dm)
				}
				return
			}
			if err != nil {
				t.Fatalf("CreateDirectMessageChannel: %v", err)
			}
			if dm.GuildID != "dg1" || dm.ChannelID != "dc1" || !dm.CreatedAt.Equal(tc.wantCreate) {
				t.Fatalf("dm = %+v, want create %v", dm, tc.wantCreate)
			}
			body := decodeBody851(t, qqRequests830(reqs)[0].Body)
			if body["recipient_id"] != "u1" || body["source_guild_id"] != "g1" {
				t.Fatalf("dm body = %+v", body)
			}
		})
	}

	var calls atomic.Int32
	a, _ := newQQGuildAdapter851(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = w.Write([]byte(`{}`))
	})
	if _, err := a.CreateDirectMessageChannel(ctx, "", "g1"); err == nil {
		t.Fatal("empty recipient should fail")
	}
	if _, err := a.CreateDirectMessageChannel(ctx, "u1", " "); err == nil {
		t.Fatal("empty source guild should fail")
	}
	if calls.Load() != 0 {
		t.Fatalf("validation sent %d requests", calls.Load())
	}
}
