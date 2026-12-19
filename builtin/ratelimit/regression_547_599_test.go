package ratelimit

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

// rlDeleteFailStore 可切换 ban 删除失败，并串行化切换与存储调用。
type rlDeleteFailStore struct {
	state.Store
	mu         sync.Mutex
	failDelete bool
}

func (s *rlDeleteFailStore) Delete(ctx context.Context, namespace, key string) error {
	s.mu.Lock()
	fail := s.failDelete
	s.mu.Unlock()
	if fail && strings.HasPrefix(key, "ban:") {
		return errors.New("ban delete failed 547")
	}
	return s.Store.Delete(ctx, namespace, key)
}

func (s *rlDeleteFailStore) setFailDelete(fail bool) {
	s.mu.Lock()
	s.failDelete = fail
	s.mu.Unlock()
}

// TestRatelimitUnbanFailureKeepsBanStateConsistent547 覆盖 #547：
// /rl unban 在持久化删除失败时不得先删除内存封禁；成功时先持久化再更新内存，
// 持久化记录与运行期状态保持一致。
func TestRatelimitUnbanFailureKeepsBanStateConsistent547(t *testing.T) {
	ctx := context.Background()
	st := &rlDeleteFailStore{Store: state.NewMemory()}
	cfg := testConfig(map[string]any{
		"per_minute":   1,
		"ban_after":    1,
		"ban_duration": "10m",
		"warn":         false,
	})
	eng, _, em, p := startHost(t, hostOptions{
		state: st, config: cfg, admins: []string{"admin"},
	})
	em.reset()
	process(t, eng, em, msgEvent("g", "u", "one"))
	process(t, eng, em, msgEvent("g", "u", "two"))
	if _, ok := p.Bans()["u"]; !ok {
		t.Fatal("auto ban missing before unban")
	}
	rawBefore, err := st.Get(ctx, namespace, "ban:u")
	if err != nil {
		t.Fatalf("persisted ban missing: %v", err)
	}
	var persisted banRecord
	if err := jsonx.Unmarshal(rawBefore, &persisted); err != nil {
		t.Fatalf("unmarshal persisted ban: %v", err)
	}

	st.setFailDelete(true)
	em.reset()
	process(t, eng, em, msgEvent("g", "admin", "/rl unban u"))
	if !strings.Contains(em.reply(), "解除封禁失败") {
		t.Fatalf("failed unban reply = %q", em.reply())
	}
	if _, ok := p.Bans()["u"]; !ok {
		t.Fatal("failed unban removed in-memory ban")
	}
	rawAfter, err := st.Get(ctx, namespace, "ban:u")
	if err != nil {
		t.Fatalf("failed unban removed persisted ban: %v", err)
	}
	if string(rawAfter) != string(rawBefore) {
		t.Fatalf("failed unban changed persisted ban: got %s want %s", rawAfter, rawBefore)
	}

	st.setFailDelete(false)
	em.reset()
	process(t, eng, em, msgEvent("g", "admin", "/rl unban u"))
	if !strings.Contains(em.reply(), "已解除") {
		t.Fatalf("successful unban reply = %q", em.reply())
	}
	if _, ok := p.Bans()["u"]; ok {
		t.Fatal("successful unban left in-memory ban")
	}
	if _, err := st.Get(ctx, namespace, "ban:u"); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("successful unban left persisted ban: %v", err)
	}
}

// TestRatelimitNonAdminManagementPrefixEnforced599 覆盖 #599：
// 非管理员以 /rl 开头的消息必须按普通消息计数并触发封禁，不能借管理前缀
// 绕过限速；重复消息只产生一次权限拒绝回复而非刷屏拒绝。
func TestRatelimitNonAdminManagementPrefixEnforced599(t *testing.T) {
	ctx := context.Background()
	eng, _, em, p := startHost(t, hostOptions{
		config: testConfig(map[string]any{
			"per_minute":     1,
			"ban_after":      1,
			"ban_duration":   "10m",
			"warn":           true,
			"purge_interval": "1h",
		}),
		admins: []string{"admin"},
	})
	em.reset()
	for range 5 {
		process(t, eng, em, msgEvent("g", "member", "/rl status"))
	}
	allowed, blocked, banned := p.Stats()
	if allowed != 1 || blocked != 4 || banned != 1 {
		t.Fatalf("stats = allowed %d blocked %d banned %d, want 1/4/1", allowed, blocked, banned)
	}
	if _, ok := p.Bans()["member"]; !ok {
		t.Fatal("non-admin /rl messages did not trigger auto ban")
	}
	if got := strings.Count(em.reply(), "权限不足"); got != 1 {
		t.Fatalf("permission denials = %d, want 1 (reply=%q)", got, em.reply())
	}
	if !strings.Contains(em.reply(), "限制发言") {
		t.Fatalf("missing ban/limit reply: %q", em.reply())
	}
	raw, err := p.store.Get(ctx, namespace, "ban:member")
	if err != nil {
		t.Fatalf("auto ban not persisted: %v", err)
	}
	var rec banRecord
	if err := jsonx.Unmarshal(raw, &rec); err != nil || rec.Reason == "" {
		t.Fatalf("persisted ban invalid: rec=%+v err=%v", rec, err)
	}
}

// TestRatelimitAuthorizedAdminManagementBypasses599 覆盖 #599：
// 已授权 admin 的 /rl 管理命令仍绕过限速/封禁统计并正常回复。
func TestRatelimitAuthorizedAdminManagementBypasses599(t *testing.T) {
	eng, _, em, p := startHost(t, hostOptions{
		config: testConfig(map[string]any{
			"per_minute":     1,
			"ban_after":      1,
			"warn":           true,
			"purge_interval": "1h",
		}),
		admins: []string{"admin"},
	})
	em.reset()
	for range 3 {
		process(t, eng, em, msgEvent("g", "admin", "/rl status"))
	}
	allowed, blocked, banned := p.Stats()
	if allowed != 0 || blocked != 0 || banned != 0 {
		t.Fatalf("admin management counted: allowed %d blocked %d banned %d", allowed, blocked, banned)
	}
	if len(p.Bans()) != 0 {
		t.Fatalf("admin management auto-banned users: %+v", p.Bans())
	}
	if em.count() != 3 || strings.Contains(em.reply(), "限制发言") || strings.Contains(em.reply(), "权限不足") {
		t.Fatalf("admin management replies = %q", em.reply())
	}
}

// TestRatelimitNonAdminAliasAndCaseEnforced599 覆盖 #599 的 /ratelimit 别名与
// 大小写变体：非 admin 仍被计数/拦截，不放行。
func TestRatelimitNonAdminAliasAndCaseEnforced599(t *testing.T) {
	for _, tc := range []struct {
		name        string
		command     string
		wantDenials int
	}{
		{name: "alias", command: "/ratelimit status", wantDenials: 1},
		{name: "uppercase", command: "/RL status", wantDenials: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eng, _, em, p := startHost(t, hostOptions{
				config: testConfig(map[string]any{
					"per_minute":     1,
					"ban_after":      0,
					"warn":           false,
					"purge_interval": "1h",
				}),
				admins: []string{"admin"},
			})
			em.reset()
			for range 2 {
				process(t, eng, em, msgEvent("g", "member", tc.command))
			}
			allowed, blocked, banned := p.Stats()
			if allowed != 1 || blocked != 1 || banned != 0 {
				t.Fatalf("stats = allowed %d blocked %d banned %d, want 1/1/0", allowed, blocked, banned)
			}
			if got := strings.Count(em.reply(), "权限不足"); got != tc.wantDenials {
				t.Fatalf("permission denials = %d, want %d (reply=%q)", got, tc.wantDenials, em.reply())
			}
		})
	}
}
