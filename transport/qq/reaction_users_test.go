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
)

// #857：表态用户列表两页聚合、cookie 转义与路径转义/字段映射。
func TestQQReactionUsersPaginationAndMapping857(t *testing.T) {
	const specialCookie = "1+2/=="
	var calls atomic.Int32
	a, reqs := newQQReactionAdapter857(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("method = %s, want GET", r.Method)
		}
		n := calls.Add(1)
		switch n {
		case 1:
			if r.URL.Query().Get("limit") != "50" || r.URL.Query().Get("cookie") != "" {
				t.Errorf("page1 query = %q", r.URL.RawQuery)
			}
			if r.URL.RawQuery != "limit=50" {
				t.Errorf("page1 raw query = %q, want limit=50", r.URL.RawQuery)
			}
			_, _ = w.Write([]byte(`{"users":[{"id":"u1","username":"alice","avatar":"https://e/a.png"}],"cookie":"` + specialCookie + `","is_end":false}`))
		case 2:
			if r.URL.Query().Get("cookie") != specialCookie {
				t.Errorf("page2 cookie = %q", r.URL.Query().Get("cookie"))
			}
			if !strings.Contains(r.URL.RawQuery, "cookie=1%2B2%2F%3D%3D") {
				t.Errorf("page2 raw query not escaped: %q", r.URL.RawQuery)
			}
			_, _ = w.Write([]byte(`{"users":[{"id":"u2","username":"bob","avatar":"https://e/b.png"}],"cookie":"ignored","is_end":true}`))
		default:
			t.Errorf("unexpected page %d", n)
			_, _ = w.Write([]byte(`{}`))
		}
	})
	users, err := a.ListReactionUsers(context.Background(), "c1", "m1", 1, "203")
	if err != nil {
		t.Fatalf("ListReactionUsers: %v", err)
	}
	if len(users) != 2 || users[0].ID != "u1" || users[0].DisplayName != "alice" || users[0].AvatarURL != "https://e/a.png" ||
		users[1].ID != "u2" || users[1].DisplayName != "bob" || users[1].AvatarURL != "https://e/b.png" {
		t.Fatalf("users = %+v", users)
	}
	got := qqRequests830(reqs)
	if len(got) != 2 {
		t.Fatalf("requests = %d, want 2", len(got))
	}
	for i, req := range got {
		if !strings.HasPrefix(req.Path, "/channels/c1/messages/m1/reactions/1/203") {
			t.Fatalf("request[%d] path = %q", i, req.Path)
		}
	}
}

// #857：路径参数转义（channel/message/emoji 含特殊字符）。
func TestQQReactionUsersPathEscape857(t *testing.T) {
	var escaped string
	a, _ := newQQReactionAdapter857(t, func(w http.ResponseWriter, r *http.Request) {
		escaped = r.URL.EscapedPath()
		_, _ = w.Write([]byte(`{"users":[],"cookie":"","is_end":true}`))
	})
	if _, err := a.ListReactionUsers(context.Background(), "c/1", "m 1", 2, "😀/x"); err != nil {
		t.Fatalf("ListReactionUsers: %v", err)
	}
	if !strings.Contains(escaped, "/channels/c%2F1/messages/m%201/reactions/2/") {
		t.Fatalf("escaped path = %q", escaped)
	}
}

// #857：is_end=true 优先停止；cookie 为空停止；空列表成功；循环/页数上限与取消。
func TestQQReactionUsersBounds857(t *testing.T) {
	t.Run("StopRulesAndEmpty", func(t *testing.T) {
		var calls atomic.Int32
		a, _ := newQQReactionAdapter857(t, func(w http.ResponseWriter, r *http.Request) {
			n := calls.Add(1)
			switch n {
			case 1:
				// is_end=true 即使 cookie 非空也立即停止。
				_, _ = w.Write([]byte(`{"users":[{"id":"u1","username":"a"}],"cookie":"next","is_end":true}`))
			case 2:
				// is_end=false 但 cookie 为空也停止。
				_, _ = w.Write([]byte(`{"users":[],"cookie":"","is_end":false}`))
			default:
				t.Errorf("unexpected call %d", n)
				_, _ = w.Write([]byte(`{}`))
			}
		})
		first, err := a.ListReactionUsers(context.Background(), "c1", "m1", 1, "1")
		if err != nil || len(first) != 1 || first[0].ID != "u1" {
			t.Fatalf("first = %+v %v", first, err)
		}
		empty, err := a.ListReactionUsers(context.Background(), "c1", "m1", 1, "1")
		if err != nil || len(empty) != 0 {
			t.Fatalf("empty = %+v %v", empty, err)
		}
		if calls.Load() != 2 {
			t.Fatalf("calls = %d, want 2", calls.Load())
		}
	})

	t.Run("CycleImmediateAndNonAdjacent", func(t *testing.T) {
		var calls atomic.Int32
		a, _ := newQQReactionAdapter857(t, func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			_, _ = w.Write([]byte(`{"users":[],"cookie":"A","is_end":false}`))
		})
		if _, err := a.ListReactionUsers(context.Background(), "c1", "m1", 1, "1"); !errors.Is(err, ErrGroupListCycle) {
			t.Fatalf("immediate cycle err = %v", err)
		}
		if calls.Load() != 2 {
			t.Fatalf("immediate cycle calls = %d, want 2", calls.Load())
		}

		var n atomic.Int32
		b, _ := newQQReactionAdapter857(t, func(w http.ResponseWriter, r *http.Request) {
			switch n.Add(1) {
			case 1:
				_, _ = w.Write([]byte(`{"users":[],"cookie":"A","is_end":false}`))
			case 2:
				_, _ = w.Write([]byte(`{"users":[],"cookie":"B","is_end":false}`))
			case 3:
				_, _ = w.Write([]byte(`{"users":[],"cookie":"A","is_end":false}`))
			default:
				t.Errorf("unexpected call %d", n.Load())
				_, _ = w.Write([]byte(`{"users":[],"is_end":true}`))
			}
		})
		if _, err := b.ListReactionUsers(context.Background(), "c1", "m1", 1, "1"); !errors.Is(err, ErrGroupListCycle) {
			t.Fatalf("non-adjacent cycle err = %v", err)
		}
		if n.Load() != 3 {
			t.Fatalf("non-adjacent calls = %d, want 3", n.Load())
		}
	})

	t.Run("PageLimit", func(t *testing.T) {
		var calls atomic.Int32
		a, _ := newQQReactionAdapter857(t, func(w http.ResponseWriter, r *http.Request) {
			n := calls.Add(1)
			_, _ = w.Write([]byte(`{"users":[],"cookie":"c` + strconvItoa857(int(n)) + `","is_end":false}`))
		})
		if _, err := a.ListReactionUsers(context.Background(), "c1", "m1", 1, "1"); !errors.Is(err, ErrGroupListPageLimit) {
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
		a, _ := newQQReactionAdapter857(t, func(w http.ResponseWriter, r *http.Request) {
			if calls.Add(1) == 1 {
				_, _ = w.Write([]byte(`{"users":[{"id":"u1","username":"a"}],"cookie":"next","is_end":false}`))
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
			_, err := a.ListReactionUsers(ctx, "c1", "m1", 1, "1")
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
			t.Fatal("ListReactionUsers did not abort after cancel")
		}
	})
}

func strconvItoa857(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [8]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}

// #857：参数校验不发请求；业务错误/解码错误透传。
func TestQQReactionUsersValidationAndErrors857(t *testing.T) {
	var calls atomic.Int32
	a, _ := newQQReactionAdapter857(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = w.Write([]byte(`{"users":[],"is_end":true}`))
	})
	ctx := context.Background()
	if _, err := a.ListReactionUsers(ctx, "", "m1", 1, "1"); err == nil {
		t.Fatal("empty channel should fail")
	}
	if _, err := a.ListReactionUsers(ctx, "c1", " ", 1, "1"); err == nil {
		t.Fatal("empty message should fail")
	}
	if _, err := a.ListReactionUsers(ctx, "c1", "m1", 3, "1"); err == nil {
		t.Fatal("invalid emoji type should fail")
	}
	if _, err := a.ListReactionUsers(ctx, "c1", "m1", 1, ""); err == nil {
		t.Fatal("empty emoji id should fail")
	}
	if calls.Load() != 0 {
		t.Fatalf("validation sent %d requests", calls.Load())
	}

	t.Run("BusinessError", func(t *testing.T) {
		b, _ := newQQReactionAdapter857(t, func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"err_code":40011028,"message":"denied"}`))
		})
		if _, err := b.ListReactionUsers(ctx, "c1", "m1", 1, "1"); err == nil || !strings.Contains(err.Error(), "40011028") {
			t.Fatalf("business err = %v", err)
		}
	})
	t.Run("InvalidJSON", func(t *testing.T) {
		b, _ := newQQReactionAdapter857(t, func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`not-json`))
		})
		if _, err := b.ListReactionUsers(ctx, "c1", "m1", 1, "1"); err == nil {
			t.Fatal("invalid JSON should fail")
		}
	})
}

func newQQReactionAdapter857(t *testing.T, handler func(w http.ResponseWriter, r *http.Request)) (*Adapter, *qqRequestLog830) {
	t.Helper()
	return newQQGroupAdapter830(t, time.Unix(1700000000, 0).UTC(), handler)
}
