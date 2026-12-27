package qq

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

// #841：入群自动审批策略列表分页与 CRUD/execute/whitelist 路径、请求体和
// 响应映射。
func TestQQJoinApprovalStrategyCRUD841(t *testing.T) {
	now := time.Unix(1700000000, 0).UTC()
	const specialCursor = "a+b/c=="
	a, log := newQQGroupAdapter830(t, now, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v2/groups/join_approval_strategy":
			if r.URL.Query().Get("cursor") == "" {
				if r.URL.RawQuery != "limit=50" {
					t.Errorf("first query = %q", r.URL.RawQuery)
				}
				_, _ = w.Write([]byte(`{"strategies":[{
					"strategy_id":"st-1","group_openids":["g1"],"group_ids":[],
					"whitelist_user_count":2,"is_enable":"on",
					"expire_at":"2027-08-05T15:30:16+08:00",
					"created_at":"2026-08-05T15:30:16+08:00",
					"updated_at":"2026-08-05T15:45:28+08:00","remark":"r1"
				}],"next_cursor":"` + specialCursor + `"}`))
				return
			}
			if r.URL.RawQuery != "limit=50&cursor=a%2Bb%2Fc%3D%3D" {
				t.Errorf("second query = %q", r.URL.RawQuery)
			}
			_, _ = w.Write([]byte(`{"strategies":[{
				"strategy_id":"st-2","group_ids":["123"],"whitelist_user_count":0,
				"is_enable":"off","expire_at":"2027-08-05T15:30:16+08:00"
			}],"next_cursor":""}`))
		case r.Method == http.MethodPost && r.URL.Path == "/v2/groups/join_approval_strategy":
			_, _ = w.Write([]byte(`{"strategy_id":"st-3","is_enable":"on","expire_at":"2027-08-05T15:30:16+08:00"}`))
		case r.Method == http.MethodPatch && r.URL.Path == "/v2/groups/join_approval_strategy/st-1":
			_, _ = w.Write([]byte(`{"is_enable":"off","expire_at":"2027-08-05T15:30:16+08:00"}`))
		case r.Method == http.MethodDelete && r.URL.Path == "/v2/groups/join_approval_strategy/st-1":
			_, _ = w.Write([]byte(`{}`))
		case r.Method == http.MethodPost && r.URL.Path == "/v2/groups/join_approval_strategy/st-1/execute":
			_, _ = w.Write([]byte(`{}`))
		case r.Method == http.MethodPost && r.URL.Path == "/v2/groups/join_approval_strategy/st-1/whitelist_users":
			_, _ = w.Write([]byte(`{"strategy_id":"st-1","whitelist_user_count":2,"updated_at":"2026-08-05T15:45:28+08:00"}`))
		default:
			http.NotFound(w, r)
		}
	})
	list, err := a.ListJoinApprovalStrategies(context.Background())
	if err != nil {
		t.Fatalf("ListJoinApprovalStrategies: %v", err)
	}
	if len(list) != 2 || list[0].ID != "st-1" || !list[0].Enabled || list[0].WhitelistUserCount != 2 ||
		list[0].ExpireAt.Format(time.RFC3339) != "2027-08-05T15:30:16+08:00" ||
		list[0].CreatedAt.IsZero() || list[0].UpdatedAt.IsZero() || list[0].Remark != "r1" ||
		list[1].ID != "st-2" || list[1].Enabled || list[1].GroupIDs[0] != "123" {
		t.Fatalf("strategies = %+v", list)
	}

	enabled := true
	expire := time.Date(2027, 8, 5, 15, 30, 16, 0, time.FixedZone("CST", 8*3600))
	created, err := a.CreateJoinApprovalStrategy(context.Background(), transport.JoinApprovalStrategyCreate{
		GroupOpenIDs: []string{"g1"}, Enabled: &enabled, ExpireAt: &expire, Remark: "create remark",
	})
	if err != nil || created.ID != "st-3" || !created.Enabled {
		t.Fatalf("Create = %+v %v", created, err)
	}
	createReq := log.snapshot()[len(log.snapshot())-1]
	var createBody map[string]any
	_ = jsonx.Unmarshal(createReq.Body, &createBody)
	if createBody["group_openids"].([]any)[0] != "g1" || createBody["is_enable"] != "on" ||
		createBody["remark"] != "create remark" || createBody["expire_at"] == nil {
		t.Fatalf("create body = %+v", createBody)
	}
	disabled := false
	remark := "new remark"
	updated, err := a.UpdateJoinApprovalStrategy(context.Background(), "st-1", transport.JoinApprovalStrategyPatch{
		Enabled: &disabled, ExpireAt: &expire, Remark: &remark,
		GroupAction: &transport.JoinApprovalGroupAction{Add: true, GroupIDs: []string{"123"}},
	})
	if err != nil || updated.ID != "st-1" || updated.Enabled || updated.Remark != "new remark" {
		t.Fatalf("Update = %+v %v", updated, err)
	}
	patchReq := log.snapshot()[len(log.snapshot())-1]
	var patchBody map[string]any
	_ = jsonx.Unmarshal(patchReq.Body, &patchBody)
	action, _ := patchBody["group_action"].(map[string]any)
	if patchBody["is_enable"] != "off" || patchBody["remark"] != "new remark" ||
		action["op"] != "add" || action["group_ids"].([]any)[0] != "123" {
		t.Fatalf("patch body = %+v", patchBody)
	}
	if err := a.DeleteJoinApprovalStrategy(context.Background(), "st-1"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if err := a.ExecuteJoinApprovalStrategy(context.Background(), "st-1"); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	wl, err := a.UpdateJoinApprovalWhitelist(context.Background(), "st-1", []string{"1234567"}, true)
	if err != nil || wl.StrategyID != "st-1" || wl.WhitelistUserCount != 2 || wl.UpdatedAt.IsZero() {
		t.Fatalf("Whitelist = %+v %v", wl, err)
	}
	wlReq := log.snapshot()[len(log.snapshot())-1]
	var wlBody map[string]any
	_ = jsonx.Unmarshal(wlReq.Body, &wlBody)
	if wlBody["op"] != "add" || wlBody["whitelist_users"].([]any)[0] != "1234567" {
		t.Fatalf("whitelist body = %+v", wlBody)
	}

	// 验证请求方法与路径集合。
	got := log.snapshot()
	if len(got) != 7 {
		t.Fatalf("requests = %d, want 7: %+v", len(got), got)
	}
	wantMethods := []string{http.MethodGet, http.MethodGet, http.MethodPost, http.MethodPatch, http.MethodDelete, http.MethodPost, http.MethodPost}
	for i, want := range wantMethods {
		if got[i].Method != want {
			t.Fatalf("request[%d] method = %s, want %s", i, got[i].Method, want)
		}
	}
}

// #841：参数校验、分页循环检测与 ctx 取消。
func TestQQJoinApprovalStrategyValidation841(t *testing.T) {
	now := time.Unix(1700000000, 0).UTC()
	t.Run("ValidationNoRequests", func(t *testing.T) {
		var calls atomic.Int32
		a, _ := newQQGroupAdapter830(t, now, func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			_, _ = w.Write([]byte(`{}`))
		})
		ctx := context.Background()
		if _, err := a.CreateJoinApprovalStrategy(ctx, transport.JoinApprovalStrategyCreate{}); err == nil {
			t.Fatal("create without groups should fail")
		}
		if _, err := a.CreateJoinApprovalStrategy(ctx, transport.JoinApprovalStrategyCreate{
			GroupOpenIDs: []string{"g1"}, GroupIDs: []string{"1"},
		}); err == nil {
			t.Fatal("create with both group forms should fail")
		}
		tooMany := make([]string, maxJoinApprovalGroups+1)
		for i := range tooMany {
			tooMany[i] = "g"
		}
		if _, err := a.CreateJoinApprovalStrategy(ctx, transport.JoinApprovalStrategyCreate{GroupOpenIDs: tooMany}); err == nil {
			t.Fatal("create with too many groups should fail")
		}
		if _, err := a.UpdateJoinApprovalStrategy(ctx, "st-1", transport.JoinApprovalStrategyPatch{}); err == nil {
			t.Fatal("empty patch should fail")
		}
		if _, err := a.UpdateJoinApprovalStrategy(ctx, "st-1", transport.JoinApprovalStrategyPatch{
			GroupAction: &transport.JoinApprovalGroupAction{Add: true},
		}); err == nil {
			t.Fatal("group action without groups should fail")
		}
		if _, err := a.UpdateJoinApprovalStrategy(ctx, "", transport.JoinApprovalStrategyPatch{Remark: new(string)}); err == nil {
			t.Fatal("empty strategy id should fail")
		}
		if err := a.DeleteJoinApprovalStrategy(ctx, " "); err == nil {
			t.Fatal("empty delete id should fail")
		}
		if err := a.ExecuteJoinApprovalStrategy(ctx, ""); err == nil {
			t.Fatal("empty execute id should fail")
		}
		if _, err := a.UpdateJoinApprovalWhitelist(ctx, "st-1", nil, true); err == nil {
			t.Fatal("empty whitelist should fail")
		}
		tooManyUsers := make([]string, maxJoinApprovalWhitelist+1)
		for i := range tooManyUsers {
			tooManyUsers[i] = "1"
		}
		if _, err := a.UpdateJoinApprovalWhitelist(ctx, "st-1", tooManyUsers, true); err == nil {
			t.Fatal("oversize whitelist should fail")
		}
		if calls.Load() != 0 {
			t.Fatalf("validation sent %d requests, want 0", calls.Load())
		}
	})

	t.Run("ListCycle", func(t *testing.T) {
		var calls atomic.Int32
		a, _ := newQQGroupAdapter830(t, now, func(w http.ResponseWriter, r *http.Request) {
			n := calls.Add(1)
			if n > 5 {
				http.Error(w, "unbounded", http.StatusInternalServerError)
				return
			}
			if r.URL.Query().Get("cursor") == "" {
				_, _ = w.Write([]byte(`{"strategies":[],"next_cursor":"A"}`))
				return
			}
			_, _ = w.Write([]byte(`{"strategies":[],"next_cursor":"A"}`))
		})
		if _, err := a.ListJoinApprovalStrategies(context.Background()); !errors.Is(err, ErrGroupListCycle) {
			t.Fatalf("cycle err = %v, want ErrGroupListCycle", err)
		}
		if calls.Load() != 2 {
			t.Fatalf("calls = %d, want 2", calls.Load())
		}
	})

	t.Run("ListContextCancel", func(t *testing.T) {
		started := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once
		releaseFn := func() { once.Do(func() { close(release) }) }
		t.Cleanup(releaseFn)
		a, _ := newQQGroupAdapter830(t, now, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("cursor") == "" {
				_, _ = w.Write([]byte(`{"strategies":[],"next_cursor":"next"}`))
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
			_, err := a.ListJoinApprovalStrategies(ctx)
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
			t.Fatal("ListJoinApprovalStrategies did not abort after cancel")
		}
	})

	t.Run("BusinessError", func(t *testing.T) {
		a, _ := newQQGroupAdapter830(t, now, func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/execute") {
				_, _ = w.Write([]byte(`{"err_code":40011028,"message":"not found"}`))
				return
			}
			_, _ = w.Write([]byte(`{}`))
		})
		if err := a.ExecuteJoinApprovalStrategy(context.Background(), "st-1"); err == nil ||
			!strings.Contains(err.Error(), "40011028") {
			t.Fatalf("business error = %v", err)
		}
	})
}
