package qq

// management_pagination_test.go 锁定 #595：GetGroupMemberList 的不透明游标
// 必须按查询参数转义，分页必须有页数/成员数上限与已访问游标循环检测
// （包括非相邻 A→B→A 循环），并响应 context 取消。

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func newQQManagementAdapter(t *testing.T, handler http.HandlerFunc) *Adapter {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/getAppAccessToken") {
			_, _ = w.Write([]byte(`{"access_token":"tok","expires_in":"7200"}`))
			return
		}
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
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return a
}

func writeQQMemberPage(t *testing.T, w http.ResponseWriter, memberID, nextCursor string) {
	t.Helper()
	payload, err := jsonx.Marshal(map[string]any{
		"members":     []map[string]any{{"member_openid": memberID, "username": memberID}},
		"next_cursor": nextCursor,
	})
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	_, _ = w.Write(payload)
}

// TestQQGetGroupMemberListCursorEscaping595 回归 #595：包含 + / = & ? # % 与
// 空格的游标必须原样到达服务端并完成多页聚合，顺序不变。
func TestQQGetGroupMemberListCursorEscaping595(t *testing.T) {
	cursors := []string{"a+b/c==", "x&y=1 /?#%", "space cursor"}
	pages := []struct {
		cursor string
		member string
		next   string
	}{
		{"", "u0", cursors[0]},
		{cursors[0], "u1", cursors[1]},
		{cursors[1], "u2", cursors[2]},
		{cursors[2], "u3", ""},
	}

	var (
		mu       sync.Mutex
		requests int
		raws     []string
	)
	a := newQQManagementAdapter(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v2/groups/g1/members" {
			http.NotFound(w, r)
			return
		}
		mu.Lock()
		index := requests
		requests++
		raws = append(raws, r.URL.RawQuery)
		mu.Unlock()
		if index >= len(pages) {
			http.Error(w, "unexpected extra page", http.StatusInternalServerError)
			return
		}
		want := pages[index]
		if got := r.URL.Query().Get("cursor"); got != want.cursor {
			t.Errorf("request %d cursor = %q, want %q (raw query %q)", index, got, want.cursor, r.URL.RawQuery)
		}
		wantRaw := ""
		if want.cursor != "" {
			wantRaw = "cursor=" + url.QueryEscape(want.cursor)
		}
		if r.URL.RawQuery != wantRaw {
			t.Errorf("request %d raw query = %q, want %q", index, r.URL.RawQuery, wantRaw)
		}
		writeQQMemberPage(t, w, want.member, want.next)
	})

	members, err := a.GetGroupMemberList(context.Background(), "g1")
	if err != nil {
		t.Fatalf("GetGroupMemberList: %v", err)
	}
	if len(members) != len(pages) {
		t.Fatalf("members = %d, want %d: %+v", len(members), len(pages), members)
	}
	for i, member := range members {
		if member.UserID != pages[i].member {
			t.Fatalf("members[%d].UserID = %q, want %q", i, member.UserID, pages[i].member)
		}
	}
	mu.Lock()
	gotRequests := requests
	gotRaws := append([]string(nil), raws...)
	mu.Unlock()
	if gotRequests != len(pages) {
		t.Fatalf("requests = %d, want %d", gotRequests, len(pages))
	}
	if gotRaws[0] != "" {
		t.Fatalf("first page raw query = %q, want empty", gotRaws[0])
	}
	for i, cursor := range cursors {
		want := "cursor=" + url.QueryEscape(cursor)
		if gotRaws[i+1] != want {
			t.Fatalf("page %d raw query = %q, want %q", i+2, gotRaws[i+1], want)
		}
	}
}

// TestQQGetGroupMemberListCursorCycleAndBounds595 回归 #595：A→B→A 非相邻
// 循环、自循环、超过页数上限都必须在有界请求内返回 typed error，而不是
// 无限翻页；恰好达到页数上限且游标结束仍正常成功。
func TestQQGetGroupMemberListCursorCycleAndBounds595(t *testing.T) {
	t.Run("non-adjacent-cycle", func(t *testing.T) {
		var calls atomic.Int32
		a := newQQManagementAdapter(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v2/groups/g1/members" {
				http.NotFound(w, r)
				return
			}
			n := calls.Add(1)
			if n > 10 {
				// 防止旧的无界实现在变异/回归时把测试挂死。
				http.Error(w, "unbounded pagination guard", http.StatusInternalServerError)
				return
			}
			switch r.URL.Query().Get("cursor") {
			case "":
				writeQQMemberPage(t, w, "u0", "cursor-A")
			case "cursor-A":
				writeQQMemberPage(t, w, "u1", "cursor-B")
			case "cursor-B":
				writeQQMemberPage(t, w, "u2", "cursor-A")
			default:
				writeQQMemberPage(t, w, "u?", "")
			}
		})
		members, err := a.GetGroupMemberList(context.Background(), "g1")
		if !errors.Is(err, ErrGroupMemberListCycle) {
			t.Fatalf("err = %v, want ErrGroupMemberListCycle", err)
		}
		if members != nil {
			t.Fatalf("members = %+v, want nil on error", members)
		}
		if got := calls.Load(); got != 3 {
			t.Fatalf("requests = %d, want 3 (detect A->B->A on third page)", got)
		}
	})

	t.Run("self-cycle", func(t *testing.T) {
		var calls atomic.Int32
		a := newQQManagementAdapter(t, func(w http.ResponseWriter, r *http.Request) {
			n := calls.Add(1)
			if n > 6 {
				http.Error(w, "unbounded pagination guard", http.StatusInternalServerError)
				return
			}
			if r.URL.Query().Get("cursor") == "" {
				writeQQMemberPage(t, w, "u0", "cursor-X")
				return
			}
			writeQQMemberPage(t, w, "u1", "cursor-X")
		})
		_, err := a.GetGroupMemberList(context.Background(), "g1")
		if !errors.Is(err, ErrGroupMemberListCycle) {
			t.Fatalf("err = %v, want ErrGroupMemberListCycle", err)
		}
		if got := calls.Load(); got != 2 {
			t.Fatalf("requests = %d, want 2 (detect X->X)", got)
		}
	})

	t.Run("page-limit", func(t *testing.T) {
		var calls atomic.Int32
		a := newQQManagementAdapter(t, func(w http.ResponseWriter, r *http.Request) {
			n := int(calls.Add(1))
			if n > maxGroupMemberPages+5 {
				http.Error(w, "unbounded pagination guard", http.StatusInternalServerError)
				return
			}
			writeQQMemberPage(t, w, fmt.Sprintf("u%d", n), fmt.Sprintf("page-%d", n))
		})
		members, err := a.GetGroupMemberList(context.Background(), "g1")
		if !errors.Is(err, ErrGroupMemberListPageLimit) {
			t.Fatalf("err = %v, want ErrGroupMemberListPageLimit", err)
		}
		if members != nil {
			t.Fatalf("members = %+v, want nil on page-limit error", members)
		}
		if got := int(calls.Load()); got != maxGroupMemberPages {
			t.Fatalf("requests = %d, want %d", got, maxGroupMemberPages)
		}
	})

	t.Run("exact-page-limit-succeeds", func(t *testing.T) {
		var calls atomic.Int32
		a := newQQManagementAdapter(t, func(w http.ResponseWriter, r *http.Request) {
			n := int(calls.Add(1))
			next := ""
			if n < maxGroupMemberPages {
				next = fmt.Sprintf("page-%d", n)
			}
			writeQQMemberPage(t, w, fmt.Sprintf("u%d", n), next)
		})
		members, err := a.GetGroupMemberList(context.Background(), "g1")
		if err != nil {
			t.Fatalf("GetGroupMemberList: %v", err)
		}
		if len(members) != maxGroupMemberPages {
			t.Fatalf("members = %d, want %d", len(members), maxGroupMemberPages)
		}
		if got := int(calls.Load()); got != maxGroupMemberPages {
			t.Fatalf("requests = %d, want %d", got, maxGroupMemberPages)
		}
		for i, member := range members {
			if want := fmt.Sprintf("u%d", i+1); member.UserID != want {
				t.Fatalf("members[%d].UserID = %q, want %q", i, member.UserID, want)
			}
		}
	})
}

// TestQQGetGroupMemberListMemberLimit595 回归 #595：单页成员数超过聚合安全
// 上限时返回 typed error，不构建无界结果切片。
func TestQQGetGroupMemberListMemberLimit595(t *testing.T) {
	members := make([]map[string]any, maxGroupMemberListMembers+1)
	for i := range members {
		members[i] = map[string]any{"member_openid": fmt.Sprintf("u%d", i)}
	}
	body, err := jsonx.Marshal(map[string]any{"members": members, "next_cursor": ""})
	if err != nil {
		t.Fatalf("marshal response: %v", err)
	}
	a := newQQManagementAdapter(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(body)
	})
	got, err := a.GetGroupMemberList(context.Background(), "g1")
	if !errors.Is(err, ErrGroupMemberListLimit) {
		t.Fatalf("err = %v, want ErrGroupMemberListLimit", err)
	}
	if got != nil {
		t.Fatalf("members = %d entries, want nil on member-limit error", len(got))
	}
}

// TestQQGetGroupMemberListContextCancellation595 回归 #595：context 取消必须
// 及时中止分页请求并返回 context.Canceled，不留下等待中的请求/goroutine。
func TestQQGetGroupMemberListContextCancellation595(t *testing.T) {
	secondPageStarted := make(chan struct{})
	releaseSecondPage := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseSecondPage) }) }
	t.Cleanup(release)
	var startedOnce sync.Once
	a := newQQManagementAdapter(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("cursor") == "" {
			writeQQMemberPage(t, w, "u0", "next-page")
			return
		}
		startedOnce.Do(func() { close(secondPageStarted) })
		select {
		case <-r.Context().Done():
		case <-releaseSecondPage:
		}
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	type result struct {
		members []transport.GroupMemberInfo
		err     error
	}
	done := make(chan result, 1)
	go func() {
		members, err := a.GetGroupMemberList(ctx, "g1")
		done <- result{members: members, err: err}
	}()

	select {
	case <-secondPageStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("second page request did not start (deadlock guard)")
	}
	cancel()
	select {
	case res := <-done:
		if !errors.Is(res.err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", res.err)
		}
		if res.members != nil {
			t.Fatalf("members = %+v, want nil on cancellation", res.members)
		}
	case <-time.After(5 * time.Second):
		release()
		t.Fatal("GetGroupMemberList did not abort after context cancellation (deadlock guard)")
	}
	release()
}
