package qq

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

type qqRequest830 struct {
	Method string
	Path   string
	Query  string
	Body   []byte
}

type qqRequestLog830 struct {
	mu   sync.Mutex
	reqs []qqRequest830
}

func (l *qqRequestLog830) snapshot() []qqRequest830 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]qqRequest830(nil), l.reqs...)
}

func newQQGroupAdapter830(t *testing.T, now time.Time, handler func(w http.ResponseWriter, r *http.Request)) (*Adapter, *qqRequestLog830) {
	t.Helper()
	log := &qqRequestLog830{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/getAppAccessToken") {
			_, _ = w.Write([]byte(`{"access_token":"tok","expires_in":"7200"}`))
			return
		}
		raw, _ := io.ReadAll(r.Body)
		log.mu.Lock()
		log.reqs = append(log.reqs, qqRequest830{Method: r.Method, Path: r.URL.Path, Query: r.URL.RawQuery, Body: raw})
		log.mu.Unlock()
		handler(w, r)
	}))
	t.Cleanup(srv.Close)
	a, err := New(Config{
		Account:    identity.AccountRef{Tenant: "t", Platform: "qq", Account: "1"},
		AppID:      "app",
		AppSecret:  "secret",
		BaseURL:    srv.URL,
		TokenURL:   srv.URL + "/app/getAppAccessToken",
		ListenAddr: "127.0.0.1:0",
		Now:        func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return a, log
}

func qqRequests830(reqs *qqRequestLog830) []qqRequest830 {
	if reqs == nil {
		return nil
	}
	return reqs.snapshot()
}

// #830：KickMember 不发送文档未定义字段；permanent=true 通过 member_blacklist
// op=add 拉黑；BanMember 使用注入时钟、30 天上限与 del 空到期时间。
func TestQQKickBanMembers830(t *testing.T) {
	now := time.Unix(1700000000, 0).UTC()
	t.Run("KickPermanentAndPlain", func(t *testing.T) {
		a, reqs := newQQGroupAdapter830(t, now, func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{}`))
		})
		if err := a.KickMember(context.Background(), "g1", "u1", false); err != nil {
			t.Fatalf("KickMember(false): %v", err)
		}
		if err := a.KickMember(context.Background(), "g1", "u1", true); err != nil {
			t.Fatalf("KickMember(true): %v", err)
		}
		got := qqRequests830(reqs)
		if len(got) != 3 {
			t.Fatalf("requests = %+v, want 3", got)
		}
		if got[0].Path != "/v2/groups/g1/batch_remove_members" {
			t.Fatalf("first path = %q", got[0].Path)
		}
		var batch map[string]any
		if err := jsonx.Unmarshal(got[0].Body, &batch); err != nil {
			t.Fatalf("decode batch: %v", err)
		}
		if _, ok := batch["add_to_member_blacklist"]; ok {
			t.Fatalf("batch_remove_members carries undocumented field: %+v", batch)
		}
		if batch["member_openids"].([]any)[0] != "u1" || len(batch) != 1 {
			t.Fatalf("batch body = %+v", batch)
		}
		if got[1].Path != "/v2/groups/g1/batch_remove_members" ||
			got[2].Path != "/v2/groups/g1/member_blacklist" {
			t.Fatalf("permanent kick requests = %+v", got[1:])
		}
		var blacklist map[string]any
		if err := jsonx.Unmarshal(got[2].Body, &blacklist); err != nil {
			t.Fatalf("decode blacklist: %v", err)
		}
		if blacklist["op"] != "add" || blacklist["member_openids"].([]any)[0] != "u1" {
			t.Fatalf("blacklist body = %+v", blacklist)
		}
	})

	t.Run("KickPermanentBlacklistFailure", func(t *testing.T) {
		a, _ := newQQGroupAdapter830(t, now, func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/member_blacklist") {
				_, _ = w.Write([]byte(`{"fail_openids":["u1"]}`))
				return
			}
			_, _ = w.Write([]byte(`{}`))
		})
		err := a.KickMember(context.Background(), "g1", "u1", true)
		if err == nil || !strings.Contains(err.Error(), "blacklist") {
			t.Fatalf("err = %v, want blacklist failure", err)
		}
	})

	t.Run("BanMemberClockLimitAndDel", func(t *testing.T) {
		a, reqs := newQQGroupAdapter830(t, now, func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{}`))
		})
		const max = 30 * 24 * time.Hour
		if err := a.BanMember(context.Background(), "g1", "u1", max); err != nil {
			t.Fatalf("BanMember 30d: %v", err)
		}
		got := qqRequests830(reqs)
		if len(got) != 1 {
			t.Fatalf("requests = %d, want 1", len(got))
		}
		var body struct {
			Members []struct {
				OpenID       string `json:"member_openid"`
				Op           string `json:"op"`
				MuteExpireAt string `json:"mute_expire_at"`
			} `json:"members"`
		}
		if err := jsonx.Unmarshal(got[0].Body, &body); err != nil || len(body.Members) != 1 {
			t.Fatalf("decode ban body %s: %v", got[0].Body, err)
		}
		if body.Members[0].Op != "add" ||
			body.Members[0].MuteExpireAt != now.Add(max).Format(time.RFC3339) {
			t.Fatalf("ban member = %+v", body.Members[0])
		}
		if err := a.BanMember(context.Background(), "g1", "u1", max+time.Second); err == nil ||
			!strings.Contains(err.Error(), "30 days") {
			t.Fatalf("over-limit ban err = %v", err)
		}
		if got := qqRequests830(reqs); len(got) != 1 {
			t.Fatalf("over-limit ban sent request: %+v", got)
		}
		if err := a.BanMember(context.Background(), "g1", "u1", 0); err != nil {
			t.Fatalf("BanMember del: %v", err)
		}
		got = qqRequests830(reqs)
		if len(got) != 2 {
			t.Fatalf("requests after del = %d, want 2", len(got))
		}
		var delBody map[string]any
		_ = jsonx.Unmarshal(got[1].Body, &delBody)
		members := delBody["members"].([]any)
		state := members[0].(map[string]any)
		if state["op"] != "del" || state["mute_expire_at"] != "" {
			t.Fatalf("del state = %+v", state)
		}
	})
}

// #830：GetGroupInfo 映射新增群主/分类/标签字段；bot_state 解析角色与权限。
func TestQQGroupInfoAndBotState830(t *testing.T) {
	now := time.Unix(1700000000, 0).UTC()
	a, _ := newQQGroupAdapter830(t, now, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/groups/g1/info":
			_, _ = w.Write([]byte(`{
				"group_openid":"g1","group_name":"G","group_member_num":3,
				"group_finger_memo":"memo","union_group_openid":"ug",
				"group_class_text":"文化","group_tags":["阅读","成长"],
				"owner_openid":"owner-1","owner_union_openid":"owner-u1"}`))
		case "/v2/groups/g1/bot_state":
			_, _ = w.Write([]byte(`{
				"member_openid":"bot-m","joined_at":"2025-06-15T14:30:00+08:00",
				"allow_proactive_msg":true,"recv_msg_setting":"all","member_role":"admin",
				"admin_permissions":[
					{"permission":"remove_member","group_authorized":true},
					{"permission":"recall_others_message","group_authorized":false}]}`))
		default:
			http.NotFound(w, r)
		}
	})
	gi, err := a.GetGroupInfo(context.Background(), "g1")
	if err != nil {
		t.Fatalf("GetGroupInfo: %v", err)
	}
	if gi.OwnerID != "owner-1" || gi.OwnerUnionID != "owner-u1" ||
		gi.Category != "文化" || len(gi.Tags) != 2 || gi.Tags[0] != "阅读" {
		t.Fatalf("group info = %+v", gi)
	}
	st, err := a.GetGroupBotState(context.Background(), "g1")
	if err != nil {
		t.Fatalf("GetGroupBotState: %v", err)
	}
	if st.MemberID != "bot-m" || !st.AllowProactiveMsg || st.RecvMsgSetting != "all" ||
		st.Role != event.GroupRoleAdmin || st.JoinedAt.IsZero() ||
		len(st.AdminPermissions) != 2 || !st.AdminPermissions[0].GroupAuthorized ||
		st.AdminPermissions[1].Permission != "recall_others_message" {
		t.Fatalf("bot state = %+v", st)
	}
}

// #830：群公告/黑名单/禁言状态/入群申请列表与审批接口的路径、转义、分页
// 与字段映射。
func TestQQGroupExtendedManagement830(t *testing.T) {
	now := time.Unix(1700000000, 0).UTC()
	t.Run("AnnouncementsPaginationCursorEscaping", func(t *testing.T) {
		const cursor = "a+b/c=="
		var calls atomic.Int32
		a, reqs := newQQGroupAdapter830(t, now, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v2/groups/g1/announces" {
				http.NotFound(w, r)
				return
			}
			switch r.URL.Query().Get("cursor") {
			case "":
				if r.URL.RawQuery != "limit=50" {
					t.Errorf("first query = %q", r.URL.RawQuery)
				}
				_, _ = w.Write([]byte(`{"announces":[{"content":"instruction","publish_time":"2026-12-03T16:20:34+08:00","pinned":false,"publisher_openid":"p1","publisher_name":"A","read_count":0,"images":[],"type":"instruction"}],"next_cursor":"` + cursor + `"}`))
			case cursor:
				if r.URL.RawQuery != "limit=50&cursor=a%2Bb%2Fc%3D%3D" {
					t.Errorf("second query = %q", r.URL.RawQuery)
				}
				_, _ = w.Write([]byte(`{"announces":[{"content":"ann","publish_time":"2026-12-03T16:31:08+08:00","pinned":true,"publisher_openid":"p1","publisher_name":"B","read_count":2,"images":["https://img"],"type":"announcement"}],"next_cursor":""}`))
			default:
				http.Error(w, "unexpected cursor", http.StatusBadRequest)
			}
			calls.Add(1)
		})
		list, err := a.ListGroupAnnouncements(context.Background(), "g1")
		if err != nil {
			t.Fatalf("ListGroupAnnouncements: %v", err)
		}
		if len(list) != 2 || list[0].Type != "instruction" || list[0].PublishTime.IsZero() ||
			!list[1].Pinned || list[1].ReadCount != 2 || len(list[1].Images) != 1 {
			t.Fatalf("announcements = %+v", list)
		}
		if calls.Load() != 2 || len(qqRequests830(reqs)) != 2 {
			t.Fatalf("calls = %d", calls.Load())
		}
	})

	t.Run("BlacklistListCycleAndUpdate", func(t *testing.T) {
		a, reqs := newQQGroupAdapter830(t, now, func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/member_blacklist"):
				if r.URL.Query().Get("cursor") == "" {
					_, _ = w.Write([]byte(`{"users":[{"union_openid":"un1","member_openid":"u1","username":"Alice","banned_at":"2025-07-01T10:30:00+08:00","bot":false}],"next_cursor":"next"}`))
					return
				}
				_, _ = w.Write([]byte(`{"users":[],"next_cursor":"next"}`))
			case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/member_blacklist"):
				_, _ = w.Write([]byte(`{"fail_openids":["u2"]}`))
			default:
				http.NotFound(w, r)
			}
		})
		if _, err := a.ListGroupBlacklist(context.Background(), "g1"); !errors.Is(err, ErrGroupListCycle) {
			t.Fatalf("cycle err = %v, want ErrGroupListCycle", err)
		}
		failed, err := a.UpdateGroupBlacklist(context.Background(), "g1", []string{"u1", "u2"}, true)
		if err != nil || len(failed) != 1 || failed[0] != "u2" {
			t.Fatalf("UpdateGroupBlacklist = %v %v", failed, err)
		}
		got := qqRequests830(reqs)
		var last qqRequest830
		for _, req := range got {
			if req.Method == http.MethodPost {
				last = req
			}
		}
		var body map[string]any
		_ = jsonx.Unmarshal(last.Body, &body)
		if last.Path != "/v2/groups/g1/member_blacklist" || body["op"] != "add" {
			t.Fatalf("blacklist update request = %+v body=%+v", last, body)
		}
		if _, err := a.UpdateGroupBlacklist(context.Background(), "g1", nil, false); err == nil {
			t.Fatal("empty blacklist batch should fail")
		}
		tooMany := make([]string, maxGroupBlacklistBatch+1)
		for i := range tooMany {
			tooMany[i] = "u"
		}
		if _, err := a.UpdateGroupBlacklist(context.Background(), "g1", tooMany, true); err == nil {
			t.Fatal("oversize blacklist batch should fail")
		}
	})

	t.Run("MuteState", func(t *testing.T) {
		a, _ := newQQGroupAdapter830(t, now, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v2/groups/g1/restrict_chat_setting" {
				http.NotFound(w, r)
				return
			}
			_, _ = w.Write([]byte(`{
				"global_rule":{"mode":"schedule",
					"schedule_rules":[{"task_id":"t1","start_at":"2026-07-22T10:44:00+08:00","end_at":"2026-07-22T11:44:00+08:00","enabled":false}],
					"recurring_rules":[{"task_id":"r1","weekdays":[1,2,3,4,5,6,7],"start_time":"13:05","end_time":"14:05","enabled":true}]},
				"members":[{"member_openid":"u1","mute_expire_at":"2026-08-05T11:23:04+08:00","username":"Alice","union_openid":"un1"}]}`))
		})
		state, err := a.GetGroupMuteState(context.Background(), "g1")
		if err != nil {
			t.Fatalf("GetGroupMuteState: %v", err)
		}
		if state.GlobalRule.Mode != "schedule" || len(state.GlobalRule.ScheduleRules) != 1 ||
			state.GlobalRule.ScheduleRules[0].TaskID != "t1" || state.GlobalRule.ScheduleRules[0].Enabled ||
			len(state.GlobalRule.RecurringRules) != 1 || len(state.GlobalRule.RecurringRules[0].Weekdays) != 7 ||
			len(state.Members) != 1 || state.Members[0].UserID != "u1" ||
			state.Members[0].MuteExpireAt.IsZero() || state.Members[0].UnionID != "un1" {
			t.Fatalf("mute state = %+v", state)
		}
	})

	t.Run("JoinRequestsListAndDecide", func(t *testing.T) {
		a, reqs := newQQGroupAdapter830(t, now, func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/join_request_list"):
				_, _ = w.Write([]byte(`{"list":[{
					"join_request_id":"req-1","risk_tips":"","union_openid":"un1",
					"member_openid":"u1","username":"Alice","apply_at":"2026-08-05T14:19:09+08:00",
					"apply_source":"self_apply","invited_by":"","bot":false,
					"verify_info":{"method":"verify_message","verify_message":"hello","review_qa_list":[{"question":"q","answer":"a"}]}
				}],"next_cursor":""}`))
			case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/approval_join_request/"):
				_, _ = w.Write([]byte(`{}`))
			default:
				http.NotFound(w, r)
			}
		})
		list, err := a.ListGroupJoinRequests(context.Background(), "g1")
		if err != nil {
			t.Fatalf("ListGroupJoinRequests: %v", err)
		}
		if len(list) != 1 || list[0].ID != "req-1" || list[0].UserID != "u1" ||
			list[0].DisplayName != "Alice" || list[0].ApplyAt.IsZero() ||
			list[0].VerifyInfo.Method != "verify_message" || list[0].VerifyInfo.VerifyMessage != "hello" ||
			len(list[0].VerifyInfo.ReviewQA) != 1 || list[0].VerifyInfo.ReviewQA[0].Answer != "a" {
			t.Fatalf("join requests = %+v", list)
		}
		if err := a.DecideGroupJoinRequest(context.Background(), "g1", "u1", transport.GroupJoinDecision{
			RequestID: "req-1", Approve: true,
		}); err != nil {
			t.Fatalf("approve: %v", err)
		}
		if err := a.DecideGroupJoinRequest(context.Background(), "g1", "u2", transport.GroupJoinDecision{
			RequestID: "req-2", Approve: false, RejectReason: "no", AddToBlacklist: true,
		}); err != nil {
			t.Fatalf("decline: %v", err)
		}
		if err := a.DecideGroupJoinRequest(context.Background(), "g1", "", transport.GroupJoinDecision{}); err == nil {
			t.Fatal("empty member id should fail")
		}
		got := qqRequests830(reqs)
		var posts []qqRequest830
		for _, req := range got {
			if req.Method == http.MethodPost {
				posts = append(posts, req)
			}
		}
		if len(posts) != 2 {
			t.Fatalf("posts = %+v", posts)
		}
		if posts[0].Path != "/v2/groups/g1/approval_join_request/u1" {
			t.Fatalf("approve path = %q", posts[0].Path)
		}
		var approve map[string]any
		_ = jsonx.Unmarshal(posts[0].Body, &approve)
		if approve["op"] != "approve" || approve["join_request_id"] != "req-1" {
			t.Fatalf("approve body = %+v", approve)
		}
		if posts[1].Path != "/v2/groups/g1/approval_join_request/u2" {
			t.Fatalf("decline path = %q", posts[1].Path)
		}
		var decline map[string]any
		_ = jsonx.Unmarshal(posts[1].Body, &decline)
		if decline["op"] != "decline" || decline["reject_reason"] != "no" ||
			decline["add_to_member_blacklist"] != true {
			t.Fatalf("decline body = %+v", decline)
		}
	})
}
