package permission

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/internal/testutil"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/secret/envelope"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/state/encrypted"
	"github.com/KomeiDiSanXian/remilia/v2/state/filestore"
	"github.com/KomeiDiSanXian/remilia/v2/state/redisstore"
	"github.com/KomeiDiSanXian/remilia/v2/state/sqlitestore"
)

type sharedFixture686 struct {
	store  state.Store
	reopen func() state.Store
}

type sharedBackend686 struct {
	name     string
	newStore func(t *testing.T) sharedFixture686
}

func permissionTestKeyring686(t *testing.T) *envelope.Keyring {
	t.Helper()
	ring, err := envelope.NewKeyring("k1", envelope.Key{ID: "k1", Material: bytes.Repeat([]byte{0x61}, 32)})
	if err != nil {
		t.Fatalf("NewKeyring: %v", err)
	}
	return ring
}

func newPermissionRedisStore686(t *testing.T) (state.Store, func() state.Store) {
	t.Helper()
	raw := os.Getenv("REDIS_URL")
	if raw == "" {
		t.Skip("REDIS_URL not set; skipping Redis permission shared-subject integration test")
	}
	opt, err := redis.ParseURL(raw)
	if err != nil {
		t.Fatalf("redis.ParseURL: %v", err)
	}
	client := redis.NewClient(opt)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := client.Ping(ctx).Err(); err != nil {
		_ = client.Close()
		t.Fatalf("redis Ping: %v", err)
	}
	prefix := testutil.UniqueName(t, "permission-shared-686:") + ":"
	store, err := redisstore.Open(ctx, redisstore.Config{Client: client, Prefix: prefix})
	if err != nil {
		_ = client.Close()
		t.Fatalf("redisstore.Open: %v", err)
	}
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanupCancel()
		iter := client.Scan(cleanupCtx, 0, prefix+"*", 128).Iterator()
		var keys []string
		for key := range iter.Vals(cleanupCtx) {
			keys = append(keys, key)
		}
		if len(keys) > 0 {
			_ = client.Del(cleanupCtx, keys...).Err()
		}
		_ = client.Close()
	})
	return store, func() state.Store { return store }
}

func sharedBackends686() []sharedBackend686 {
	return []sharedBackend686{
		{name: "memory", newStore: func(*testing.T) sharedFixture686 {
			s := state.NewMemory()
			return sharedFixture686{store: s, reopen: func() state.Store { return s }}
		}},
		{name: "file", newStore: func(t *testing.T) sharedFixture686 {
			dir := t.TempDir()
			s, err := filestore.Open(filestore.Config{Dir: dir})
			if err != nil {
				t.Fatalf("filestore.Open: %v", err)
			}
			return sharedFixture686{store: s, reopen: func() state.Store {
				reopened, err := filestore.Open(filestore.Config{Dir: dir})
				if err != nil {
					t.Fatalf("filestore.Open reopen: %v", err)
				}
				return reopened
			}}
		}},
		{name: "sqlite", newStore: func(t *testing.T) sharedFixture686 {
			path := filepath.Join(t.TempDir(), "state.db")
			s, err := sqlitestore.Open(sqlitestore.Config{Path: path})
			if err != nil {
				t.Fatalf("sqlitestore.Open: %v", err)
			}
			t.Cleanup(func() { _ = s.Close() })
			return sharedFixture686{store: s, reopen: func() state.Store {
				reopened, err := sqlitestore.Open(sqlitestore.Config{Path: path})
				if err != nil {
					t.Fatalf("sqlitestore.Open reopen: %v", err)
				}
				t.Cleanup(func() { _ = reopened.Close() })
				return reopened
			}}
		}},
		{name: "encrypted", newStore: func(t *testing.T) sharedFixture686 {
			ring := permissionTestKeyring686(t)
			inner := state.NewMemory()
			wrap := func() state.Store {
				s, err := encrypted.New(inner, encrypted.Config{
					Scope:                "permission-shared-686",
					Keyring:              ring,
					AllowLegacyPlaintext: true,
				})
				if err != nil {
					t.Fatalf("encrypted.New: %v", err)
				}
				return s
			}
			return sharedFixture686{store: wrap(), reopen: wrap}
		}},
		{name: "redis", newStore: func(t *testing.T) sharedFixture686 {
			s, reopen := newPermissionRedisStore686(t)
			return sharedFixture686{store: s, reopen: reopen}
		}},
	}
}

func startPermissionHostWithLocalStore686(t *testing.T, hub *identity.Hub, account identity.AccountRef, local state.Store, cfg map[string]any) *linkedRoleHost {
	t.Helper()
	if cfg == nil {
		cfg = map[string]any{"admins": []any{"admin"}}
	}
	if local == nil {
		local = state.NewMemory()
	}
	reg := plugin.NewRegistry()
	if err := reg.Register(New); err != nil {
		t.Fatalf("Register permission: %v", err)
	}
	eng := engine.New()
	h, err := plugin.NewHost(plugin.HostConfig{
		Scope:    plugin.ScopeAccount,
		Account:  &account,
		Registry: reg,
		Engine:   eng,
		State:    local,
		Services: map[string]any{"identity": hub},
		Config:   map[string]map[string]any{"permission": cfg},
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = h.Stop(context.Background()) })
	inst, ok := h.Get("permission")
	if !ok {
		t.Fatal("permission instance missing")
	}
	return &linkedRoleHost{eng: eng, h: h, p: inst.(*Plugin)}
}

type sharedAccountEnv686 struct {
	hub  *identity.Hub
	a    *linkedRoleHost
	b    *linkedRoleHost
	user identity.User
}

func linkSharedUsers686(t *testing.T, base state.Store) (*identity.Hub, identity.User) {
	t.Helper()
	ctx := context.Background()
	hub := identity.NewHub(base)
	graph := hub.Graph("t")
	user, err := graph.Link(ctx, "t", "", identity.Link{Platform: "p", Account: "a", UID: "u1"})
	if err != nil {
		t.Fatalf("Link u1: %v", err)
	}
	if _, err := graph.Link(ctx, "t", user.ID, identity.Link{Platform: "p", Account: "b", UID: "u2"}); err != nil {
		t.Fatalf("Link u2: %v", err)
	}
	return hub, user
}

func startSharedAccountEnv686(t *testing.T, hub *identity.Hub, user identity.User, localA, localB state.Store, cfgA, cfgB map[string]any) *sharedAccountEnv686 {
	t.Helper()
	a := startPermissionHostWithLocalStore686(t, hub, identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}, localA, cfgA)
	b := startPermissionHostWithLocalStore686(t, hub, identity.AccountRef{Tenant: "t", Platform: "p", Account: "b"}, localB, cfgB)
	return &sharedAccountEnv686{hub: hub, a: a, b: b, user: user}
}

func newSharedAccountEnv686(t *testing.T, base state.Store, localA, localB state.Store, cfgA, cfgB map[string]any) *sharedAccountEnv686 {
	t.Helper()
	hub, user := linkSharedUsers686(t, base)
	return startSharedAccountEnv686(t, hub, user, localA, localB, cfgA, cfgB)
}

func sharedStore686(t *testing.T, hub *identity.Hub) state.Store {
	t.Helper()
	shared, ok := hub.SharedStore("t")
	if !ok {
		t.Fatal("shared store missing")
	}
	return shared
}

func decodeSharedSetForTest686(t *testing.T, raw []byte) map[string]bool {
	t.Helper()
	var values []string
	if err := jsonx.Unmarshal(raw, &values); err != nil {
		t.Fatalf("unmarshal shared set %q: %v", raw, err)
	}
	set := make(map[string]bool, len(values))
	for _, value := range values {
		set[value] = true
	}
	return set
}

func assertSharedSet686(t *testing.T, shared state.Store, key string, want ...string) {
	t.Helper()
	raw, err := shared.Get(context.Background(), namespace, key)
	if err != nil {
		if len(want) == 0 && errors.Is(err, state.ErrNotFound) {
			return
		}
		t.Fatalf("get shared %q: %v (want %v)", key, err, want)
	}
	got := decodeSharedSetForTest686(t, raw)
	wantSet := make(map[string]bool, len(want))
	for _, value := range want {
		wantSet[value] = true
	}
	if len(got) != len(wantSet) {
		t.Fatalf("shared %q = %v, want %v", key, got, wantSet)
	}
	for value := range wantSet {
		if !got[value] {
			t.Fatalf("shared %q = %v, missing %q", key, got, value)
		}
	}
}

func inspectLocalGrants686(t *testing.T, p *Plugin, userID string) map[string]bool {
	t.Helper()
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := make(map[string]bool)
	for perm := range p.grants[userID] {
		out[perm] = true
	}
	return out
}

// TestPermissionSharedSubjectSequentialWritesAcrossAccounts686 覆盖 #686：
// 两个账号实例共享租户存储时，A/B 顺序写入授权与角色分配必须基于共享权威
// 集合合并，任何一方都不能用陈旧本地快照覆盖或删除另一方的数据；空集合
// 才删除共享 key，计数/撤销不存在项不产生删除。
func TestPermissionSharedSubjectSequentialWritesAcrossAccounts686(t *testing.T) {
	for _, backend := range sharedBackends686() {
		t.Run(backend.name, func(t *testing.T) {
			fixture := backend.newStore(t)
			env := newSharedAccountEnv686(t, fixture.store, nil, nil, nil, nil)
			ctx := context.Background()
			shared := sharedStore686(t, env.hub)
			subject := env.user.ID

			if err := env.a.p.Grant(ctx, subject, "perm:alpha"); err != nil {
				t.Fatalf("A Grant alpha: %v", err)
			}
			// B 从未同步主体缓存：旧实现会以空/陈旧快照覆盖 A 的授权。
			if err := env.b.p.Grant(ctx, subject, "perm:beta"); err != nil {
				t.Fatalf("B Grant beta: %v", err)
			}
			assertSharedSet686(t, shared, "user:"+subject, "perm:alpha", "perm:beta")
			for _, inst := range []*Plugin{env.a.p, env.b.p} {
				if !inst.Has(subject, "perm:alpha") || !inst.Has(subject, "perm:beta") {
					t.Fatal("merged grants not visible locally after cross-account writes")
				}
			}

			if err := env.b.p.Revoke(ctx, subject, "perm:missing"); err != nil {
				t.Fatalf("B Revoke missing: %v", err)
			}
			assertSharedSet686(t, shared, "user:"+subject, "perm:alpha", "perm:beta")

			if err := env.a.p.Revoke(ctx, subject, "perm:alpha"); err != nil {
				t.Fatalf("A Revoke alpha: %v", err)
			}
			assertSharedSet686(t, shared, "user:"+subject, "perm:beta")
			if env.a.p.Has(subject, "perm:alpha") || !env.b.p.Has(subject, "perm:beta") {
				t.Fatal("revoke left stale alpha or dropped beta")
			}
			if err := env.b.p.Revoke(ctx, subject, "perm:beta"); err != nil {
				t.Fatalf("B Revoke beta: %v", err)
			}
			assertSharedSet686(t, shared, "user:"+subject)

			// 角色定义与分配：独立的共享 key 同样执行权威合并。
			for _, role := range []Role{
				{Name: "moderator", Level: 1, Permissions: []string{"user:mute"}},
				{Name: "support", Level: 1, Permissions: []string{"user:ping"}},
			} {
				if err := env.a.p.DefineRole(ctx, role); err != nil {
					t.Fatalf("DefineRole %s: %v", role.Name, err)
				}
			}
			if err := env.a.p.AssignRole(ctx, subject, "moderator"); err != nil {
				t.Fatalf("A AssignRole moderator: %v", err)
			}
			if err := env.b.p.AssignRole(ctx, subject, "support"); err != nil {
				t.Fatalf("B AssignRole support: %v", err)
			}
			assertSharedSet686(t, shared, rolesKeyPrefix+subject, "moderator", "support")
			for _, inst := range []*Plugin{env.a.p, env.b.p} {
				roles := inst.UserRoles(subject)
				if len(roles) != 2 || roles[0] != "moderator" || roles[1] != "support" {
					t.Fatalf("merged roles = %v, want [moderator support]", roles)
				}
			}
			if err := env.b.p.RevokeRole(ctx, subject, "ghost"); err != nil {
				t.Fatalf("B RevokeRole ghost: %v", err)
			}
			assertSharedSet686(t, shared, rolesKeyPrefix+subject, "moderator", "support")
			if err := env.a.p.RevokeRole(ctx, subject, "moderator"); err != nil {
				t.Fatalf("A RevokeRole moderator: %v", err)
			}
			assertSharedSet686(t, shared, rolesKeyPrefix+subject, "support")
			if env.a.p.HasRole(subject, "moderator") || !env.b.p.HasRole(subject, "support") {
				t.Fatal("role revoke left stale moderator or dropped support")
			}
			if err := env.b.p.RevokeRole(ctx, subject, "support"); err != nil {
				t.Fatalf("B RevokeRole support: %v", err)
			}
			assertSharedSet686(t, shared, rolesKeyPrefix+subject)
		})
	}
}

// TestPermissionSharedSubjectStaleRevokePreservesOtherAccountData686 覆盖 #686：
// 实例 B 本地缓存陈旧（仅见过 A 早期写入）时撤销最后一个本地权限/角色，
// 不能按旧快照删除共享 key，必须合并共享权威集合保留 A 后续写入。
func TestPermissionSharedSubjectStaleRevokePreservesOtherAccountData686(t *testing.T) {
	for _, backend := range sharedBackends686() {
		t.Run(backend.name, func(t *testing.T) {
			fixture := backend.newStore(t)
			env := newSharedAccountEnv686(t, fixture.store, nil, nil, nil, nil)
			ctx := context.Background()
			shared := sharedStore686(t, env.hub)
			subject := env.user.ID

			if err := env.a.p.Grant(ctx, subject, "perm:old"); err != nil {
				t.Fatalf("A Grant old: %v", err)
			}
			if !env.b.p.Has(subject, "perm:old") {
				t.Fatal("B did not warm old grant cache")
			}
			if err := env.a.p.Grant(ctx, subject, "perm:new"); err != nil {
				t.Fatalf("A Grant new: %v", err)
			}
			// B 缓存仍只有 perm:old；旧实现 Revoke 后本地为空会 Delete 共享 key。
			if err := env.b.p.Revoke(ctx, subject, "perm:old"); err != nil {
				t.Fatalf("B stale Revoke old: %v", err)
			}
			assertSharedSet686(t, shared, "user:"+subject, "perm:new")
			if env.b.p.Has(subject, "perm:old") || !env.b.p.Has(subject, "perm:new") {
				t.Fatal("stale revoke corrupted merged shared grants")
			}
			if err := env.b.p.Revoke(ctx, subject, "perm:never"); err != nil {
				t.Fatalf("B Revoke never: %v", err)
			}
			assertSharedSet686(t, shared, "user:"+subject, "perm:new")

			if err := env.a.p.DefineRole(ctx, Role{Name: "moderator", Level: 1, Permissions: []string{"user:mute"}}); err != nil {
				t.Fatalf("DefineRole moderator: %v", err)
			}
			if err := env.a.p.DefineRole(ctx, Role{Name: "support", Level: 1, Permissions: []string{"user:ping"}}); err != nil {
				t.Fatalf("DefineRole support: %v", err)
			}
			if err := env.a.p.AssignRole(ctx, subject, "moderator"); err != nil {
				t.Fatalf("A AssignRole moderator: %v", err)
			}
			if !env.b.p.HasRole(subject, "moderator") {
				t.Fatal("B did not warm old role assignment cache")
			}
			if err := env.a.p.AssignRole(ctx, subject, "support"); err != nil {
				t.Fatalf("A AssignRole support: %v", err)
			}
			if err := env.b.p.RevokeRole(ctx, subject, "moderator"); err != nil {
				t.Fatalf("B stale RevokeRole moderator: %v", err)
			}
			assertSharedSet686(t, shared, rolesKeyPrefix+subject, "support")
			if env.b.p.HasRole(subject, "moderator") || !env.b.p.HasRole(subject, "support") {
				t.Fatal("stale role revoke corrupted merged shared role assignments")
			}
			if err := env.b.p.RevokeRole(ctx, subject, "never"); err != nil {
				t.Fatalf("B RevokeRole never: %v", err)
			}
			assertSharedSet686(t, shared, rolesKeyPrefix+subject, "support")
		})
	}
}

// TestPermissionSharedSubjectConcurrentWritesAcrossAccounts686 覆盖 #686：
// 两个实例/多 goroutine 通过 barrier 同时向同一 usr_ 主体授予不同权限与角色，
// CAS 冲突重试后不得丢失任何更新；-race 下验证无数据竞争。
func TestPermissionSharedSubjectConcurrentWritesAcrossAccounts686(t *testing.T) {
	const workers = 10
	for _, backend := range sharedBackends686() {
		t.Run(backend.name, func(t *testing.T) {
			fixture := backend.newStore(t)
			env := newSharedAccountEnv686(t, fixture.store, nil, nil, nil, nil)
			ctx := context.Background()
			shared := sharedStore686(t, env.hub)
			subject := env.user.ID

			roleNames := make([]string, workers)
			for i := range workers {
				roleNames[i] = fmt.Sprintf("role-%d", i)
				if err := env.a.p.DefineRole(ctx, Role{Name: roleNames[i], Level: 1}); err != nil {
					t.Fatalf("DefineRole %s: %v", roleNames[i], err)
				}
			}

			start := make(chan struct{})
			errCh := make(chan error, workers*2)
			var wg sync.WaitGroup
			for i := range workers {
				wg.Go(func() {
					<-start
					inst := env.a.p
					if i%2 == 1 {
						inst = env.b.p
					}
					if err := inst.Grant(ctx, subject, fmt.Sprintf("perm:%d", i)); err != nil {
						errCh <- fmt.Errorf("Grant %d: %w", i, err)
						return
					}
					if err := inst.AssignRole(ctx, subject, roleNames[i]); err != nil {
						errCh <- fmt.Errorf("AssignRole %d: %w", i, err)
					}
				})
			}
			close(start)
			wg.Wait()
			close(errCh)
			for err := range errCh {
				t.Fatalf("concurrent write: %v", err)
			}

			wantPerms := make([]string, workers)
			for i := range workers {
				wantPerms[i] = fmt.Sprintf("perm:%d", i)
			}
			assertSharedSet686(t, shared, "user:"+subject, wantPerms...)
			assertSharedSet686(t, shared, rolesKeyPrefix+subject, roleNames...)
			for _, inst := range []*Plugin{env.a.p, env.b.p} {
				for i := range workers {
					if !inst.Has(subject, fmt.Sprintf("perm:%d", i)) {
						t.Fatalf("perm:%d lost after concurrent writes", i)
					}
					if !inst.HasRole(subject, roleNames[i]) {
						t.Fatalf("role %s lost after concurrent writes", roleNames[i])
					}
				}
			}
		})
	}
}

// casConflictStore686 在补充测试中模拟 CAS 冲突/取消，不改变底层数据。
type casConflictStore686 struct {
	state.Store
	mu         sync.Mutex
	remaining  int
	alwaysFail bool
	casCalls   atomic.Int64
	onConflict func()
}

func (s *casConflictStore686) CAS(ctx context.Context, namespace, key string, old, new []byte) (bool, error) {
	s.casCalls.Add(1)
	s.mu.Lock()
	always := s.alwaysFail
	conflict := s.remaining > 0
	if conflict {
		s.remaining--
	}
	hook := s.onConflict
	s.mu.Unlock()
	if always || conflict {
		if hook != nil {
			hook()
		}
		return false, nil
	}
	return s.Store.CAS(ctx, namespace, key, old, new)
}

// DeleteIf 转发到底层 CondDelete 语义，保证条件删除测试真实生效。
func (s *casConflictStore686) DeleteIf(ctx context.Context, namespace, key string, old []byte) (bool, error) {
	return state.DeleteIf(ctx, s.Store, namespace, key, old)
}

// TestPermissionSharedSubjectCASRetryConflictAndCancellation686 覆盖 #686：
// CAS 冲突会重新读取权威值重试；持续冲突在有限次数后返回明确错误且共享
// 数据/本地缓存不变；重试期间取消返回 context 错误且无部分写入。
func TestPermissionSharedSubjectCASRetryConflictAndCancellation686(t *testing.T) {
	ctx := context.Background()
	base := state.NewMemory()
	faults := &casConflictStore686{Store: base}
	env := newSharedAccountEnv686(t, faults, nil, nil, nil, nil)
	shared := sharedStore686(t, env.hub)
	subject := env.user.ID
	if err := env.a.p.Grant(ctx, subject, "perm:base"); err != nil {
		t.Fatalf("base grant: %v", err)
	}

	faults.mu.Lock()
	faults.remaining = 1
	faults.mu.Unlock()
	callsBefore := faults.casCalls.Load()
	if err := env.b.p.Grant(ctx, subject, "perm:retry"); err != nil {
		t.Fatalf("Grant with one CAS conflict: %v", err)
	}
	if faults.casCalls.Load()-callsBefore < 2 {
		t.Fatal("CAS conflict was not retried")
	}
	assertSharedSet686(t, shared, "user:"+subject, "perm:base", "perm:retry")

	// 持续冲突：有限重试后返回冲突错误，不写入共享/本地缓存。
	faults.mu.Lock()
	faults.alwaysFail = true
	faults.mu.Unlock()
	callsBefore = faults.casCalls.Load()
	err := env.b.p.Grant(ctx, subject, "perm:never")
	if !errors.Is(err, errSharedWriteConflict) {
		t.Fatalf("persistent conflict error = %v, want errSharedWriteConflict", err)
	}
	attempts := faults.casCalls.Load() - callsBefore
	if attempts != maxSharedWriteAttempts {
		t.Fatalf("CAS attempts = %d, want bounded %d", attempts, maxSharedWriteAttempts)
	}
	assertSharedSet686(t, shared, "user:"+subject, "perm:base", "perm:retry")
	if inspectLocalGrants686(t, env.b.p, subject)["perm:never"] {
		t.Fatal("failed conflict write mutated local cache")
	}

	// 重试因取消中止：下一次循环检查 ctx 并返回 context.Canceled。
	faults.mu.Lock()
	faults.alwaysFail = false
	faults.remaining = 1
	faults.mu.Unlock()
	runCtx, cancel := context.WithCancel(ctx)
	faults.mu.Lock()
	faults.onConflict = cancel
	faults.mu.Unlock()
	err = env.b.p.Grant(runCtx, subject, "perm:canceled")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled retry error = %v, want context.Canceled", err)
	}
	assertSharedSet686(t, shared, "user:"+subject, "perm:base", "perm:retry")
	if inspectLocalGrants686(t, env.b.p, subject)["perm:canceled"] {
		t.Fatal("canceled write mutated local cache")
	}
	faults.mu.Lock()
	faults.onConflict = nil
	faults.mu.Unlock()

	// 预先取消的 context 也不得写入共享/本地。
	preCanceled, cancel2 := context.WithCancel(ctx)
	cancel2()
	if err := env.b.p.Grant(preCanceled, subject, "perm:precancel"); !errors.Is(err, context.Canceled) {
		t.Fatalf("pre-canceled Grant error = %v, want context.Canceled", err)
	}
	assertSharedSet686(t, shared, "user:"+subject, "perm:base", "perm:retry")
}

// faultSharedStore686 注入共享存储读/CAS/条件删除失败。
type faultSharedStore686 struct {
	state.Store
	mu           sync.Mutex
	failGet      bool
	failCAS      bool
	failDelete   bool
	failDeleteIf bool
}

func (s *faultSharedStore686) set(fn func(*faultSharedStore686)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	fn(s)
}

func (s *faultSharedStore686) Get(ctx context.Context, namespace, key string) ([]byte, error) {
	s.mu.Lock()
	fail := s.failGet
	s.mu.Unlock()
	if fail {
		return nil, errors.New("injected shared get failure 686")
	}
	return s.Store.Get(ctx, namespace, key)
}

func (s *faultSharedStore686) CAS(ctx context.Context, namespace, key string, old, new []byte) (bool, error) {
	s.mu.Lock()
	fail := s.failCAS
	s.mu.Unlock()
	if fail {
		return false, errors.New("injected shared cas failure 686")
	}
	return s.Store.CAS(ctx, namespace, key, old, new)
}

func (s *faultSharedStore686) Delete(ctx context.Context, namespace, key string) error {
	s.mu.Lock()
	fail := s.failDelete
	s.mu.Unlock()
	if fail {
		return errors.New("injected shared delete failure 686")
	}
	return s.Store.Delete(ctx, namespace, key)
}

func (s *faultSharedStore686) DeleteIf(ctx context.Context, namespace, key string, old []byte) (bool, error) {
	s.mu.Lock()
	fail := s.failDeleteIf || s.failDelete
	s.mu.Unlock()
	if fail {
		return false, errors.New("injected shared delete-if failure 686")
	}
	return state.DeleteIf(ctx, s.Store, namespace, key, old)
}

// TestPermissionSharedSubjectWriteFailuresRollbackAndRecover686 覆盖 #686：
// 共享 Get/CAS/条件删除失败或记录损坏时返回明确错误、共享原始字节不变、
// 本地缓存保持写前状态；后端恢复后重试成功并看到合并结果。
func TestPermissionSharedSubjectWriteFailuresRollbackAndRecover686(t *testing.T) {
	ctx := context.Background()
	base := state.NewMemory()
	faults := &faultSharedStore686{Store: base}
	env := newSharedAccountEnv686(t, faults, nil, nil, nil, nil)
	shared := sharedStore686(t, env.hub)
	subject := env.user.ID

	if err := env.a.p.Grant(ctx, subject, "perm:base"); err != nil {
		t.Fatalf("base grant: %v", err)
	}
	if err := env.a.p.Grant(ctx, subject, "perm:keep"); err != nil {
		t.Fatalf("keep grant: %v", err)
	}
	// 预热 B 缓存为权威集合。
	if !env.b.p.Has(subject, "perm:base") || !env.b.p.Has(subject, "perm:keep") {
		t.Fatal("B warmup failed")
	}
	localBefore := inspectLocalGrants686(t, env.b.p, subject)

	// Get 失败。
	faults.set(func(s *faultSharedStore686) { s.failGet = true })
	if err := env.b.p.Grant(ctx, subject, "perm:new"); err == nil {
		t.Fatal("Grant succeeded despite shared Get failure")
	}
	faults.set(func(s *faultSharedStore686) { s.failGet = false })
	assertSharedSet686(t, shared, "user:"+subject, "perm:base", "perm:keep")
	if got := inspectLocalGrants686(t, env.b.p, subject); len(got) != len(localBefore) || !got["perm:base"] || !got["perm:keep"] {
		t.Fatalf("local cache changed after Get failure: %v", got)
	}

	// CAS 失败（新增与撤销）。
	faults.set(func(s *faultSharedStore686) { s.failCAS = true })
	if err := env.b.p.Grant(ctx, subject, "perm:new"); err == nil {
		t.Fatal("Grant succeeded despite shared CAS failure")
	}
	if err := env.b.p.Revoke(ctx, subject, "perm:base"); err == nil {
		t.Fatal("Revoke succeeded despite shared CAS failure")
	}
	assertSharedSet686(t, shared, "user:"+subject, "perm:base", "perm:keep")
	got := inspectLocalGrants686(t, env.b.p, subject)
	if !got["perm:base"] || !got["perm:keep"] || got["perm:new"] {
		t.Fatalf("local cache changed after CAS failure: %v", got)
	}
	faults.set(func(s *faultSharedStore686) { s.failCAS = false })

	// 删除最后一个权限时条件删除失败：共享 key 与本地缓存保留。
	if err := env.a.p.Revoke(ctx, subject, "perm:base"); err != nil {
		t.Fatalf("setup remove base: %v", err)
	}
	if err := env.a.p.Revoke(ctx, subject, "perm:keep"); err != nil {
		t.Fatalf("setup remove keep: %v", err)
	}
	if err := env.a.p.Grant(ctx, subject, "perm:only"); err != nil {
		t.Fatalf("only grant: %v", err)
	}
	if !env.b.p.Has(subject, "perm:only") {
		t.Fatal("B did not warm only grant")
	}
	faults.set(func(s *faultSharedStore686) { s.failDeleteIf = true })
	if err := env.b.p.Revoke(ctx, subject, "perm:only"); err == nil {
		t.Fatal("Revoke succeeded despite conditional delete failure")
	}
	assertSharedSet686(t, shared, "user:"+subject, "perm:only")
	if !inspectLocalGrants686(t, env.b.p, subject)["perm:only"] {
		t.Fatal("failed delete lost local cached grant")
	}
	faults.set(func(s *faultSharedStore686) { s.failDeleteIf = false })

	// 后端恢复后重试成功，共享真正清空。
	if err := env.b.p.Revoke(ctx, subject, "perm:only"); err != nil {
		t.Fatalf("Revoke retry after recovery: %v", err)
	}
	assertSharedSet686(t, shared, "user:"+subject)
	if inspectLocalGrants686(t, env.b.p, subject)["perm:only"] {
		t.Fatal("successful delete left local cached grant")
	}

	// 损坏共享记录：拒绝覆盖原字节并保持本地缓存。
	if err := env.a.p.Grant(ctx, subject, "perm:warm"); err != nil {
		t.Fatalf("warm corrupt setup: %v", err)
	}
	if !env.b.p.Has(subject, "perm:warm") {
		t.Fatal("B warm corrupt setup failed")
	}
	corrupt := []byte("{broken-grants-686")
	if err := shared.Put(ctx, namespace, "user:"+subject, corrupt); err != nil {
		t.Fatalf("seed corrupt: %v", err)
	}
	if err := env.b.p.Grant(ctx, subject, "perm:after-corrupt"); !errors.Is(err, errSharedRecordCorrupt) {
		t.Fatalf("corrupt record Grant error = %v, want errSharedRecordCorrupt", err)
	}
	raw, err := shared.Get(ctx, namespace, "user:"+subject)
	if err != nil || !bytes.Equal(raw, corrupt) {
		t.Fatalf("corrupt record bytes changed: %q err=%v", raw, err)
	}
	if !inspectLocalGrants686(t, env.b.p, subject)["perm:warm"] {
		t.Fatal("corrupt write changed local cache")
	}

	// 损坏角色分配记录同样拒绝覆盖；损坏角色定义在读取路径 fail closed。
	if err := env.a.p.DefineRole(ctx, Role{Name: "moderator", Level: 1, Permissions: []string{"user:mute"}}); err != nil {
		t.Fatalf("DefineRole moderator: %v", err)
	}
	corruptRoles := []byte("{broken-roles-686")
	if err := shared.Put(ctx, namespace, rolesKeyPrefix+subject, corruptRoles); err != nil {
		t.Fatalf("seed corrupt roles: %v", err)
	}
	if err := env.b.p.AssignRole(ctx, subject, "moderator"); !errors.Is(err, errSharedRecordCorrupt) {
		t.Fatalf("corrupt roles AssignRole error = %v, want errSharedRecordCorrupt", err)
	}
	raw, err = shared.Get(ctx, namespace, rolesKeyPrefix+subject)
	if err != nil || !bytes.Equal(raw, corruptRoles) {
		t.Fatalf("corrupt roles bytes changed: %q err=%v", raw, err)
	}
	// 恢复有效记录后可继续合并写入。
	if err := shared.Delete(ctx, namespace, rolesKeyPrefix+subject); err != nil {
		t.Fatalf("delete corrupt roles: %v", err)
	}
	if err := env.b.p.AssignRole(ctx, subject, "moderator"); err != nil {
		t.Fatalf("AssignRole after recovery: %v", err)
	}
	assertSharedSet686(t, shared, rolesKeyPrefix+subject, "moderator")
}

// TestPermissionLocalRawSubjectWritesRemainAccountScoped686 覆盖 #686：
// 非 usr_ 的原始 UID 仍写账号本地存储，保持账号隔离，不泄漏到共享 store。
func TestPermissionLocalRawSubjectWritesRemainAccountScoped686(t *testing.T) {
	base := state.NewMemory()
	env := newSharedAccountEnv686(t, base, nil, nil, nil, nil)
	ctx := context.Background()
	if err := env.a.p.DefineRole(ctx, Role{Name: "moderator", Level: 1, Permissions: []string{"user:mute"}}); err != nil {
		t.Fatalf("DefineRole: %v", err)
	}
	if err := env.a.p.Grant(ctx, "raw-user", "perm:local"); err != nil {
		t.Fatalf("Grant raw: %v", err)
	}
	if err := env.a.p.AssignRole(ctx, "raw-user", "moderator"); err != nil {
		t.Fatalf("AssignRole raw: %v", err)
	}
	if !env.a.p.Has("raw-user", "perm:local") || !env.a.p.HasRole("raw-user", "moderator") {
		t.Fatal("account-local writes missing in A")
	}
	if env.b.p.Has("raw-user", "perm:local") || env.b.p.HasRole("raw-user", "moderator") {
		t.Fatal("account-local raw UID state leaked to account B")
	}
	shared := sharedStore686(t, env.hub)
	if _, err := shared.Get(ctx, namespace, "user:raw-user"); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("raw UID grant leaked to shared store: err=%v", err)
	}
	if _, err := shared.Get(ctx, namespace, rolesKeyPrefix+"raw-user"); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("raw UID role leaked to shared store: err=%v", err)
	}
}

// TestPermissionSharedSubjectReopenAndReloadAcrossBackends686 覆盖 #686：
// 共享存储重开后新账号实例加载到跨账号合并后的授权/角色分配，且授权判定
// 继续生效（重启恢复语义）。
func TestPermissionSharedSubjectReopenAndReloadAcrossBackends686(t *testing.T) {
	for _, backend := range sharedBackends686() {
		t.Run(backend.name, func(t *testing.T) {
			fixture := backend.newStore(t)
			env := newSharedAccountEnv686(t, fixture.store, nil, nil, nil, nil)
			ctx := context.Background()
			subject := env.user.ID
			if err := env.a.p.Grant(ctx, subject, "perm:alpha"); err != nil {
				t.Fatalf("A Grant: %v", err)
			}
			if err := env.b.p.Grant(ctx, subject, "perm:beta"); err != nil {
				t.Fatalf("B Grant: %v", err)
			}
			if err := env.a.p.DefineRole(ctx, Role{Name: "moderator", Level: 1, Permissions: []string{"user:mute"}}); err != nil {
				t.Fatalf("DefineRole moderator: %v", err)
			}
			if err := env.a.p.DefineRole(ctx, Role{Name: "support", Level: 1, Permissions: []string{"user:ping"}}); err != nil {
				t.Fatalf("DefineRole support: %v", err)
			}
			if err := env.a.p.AssignRole(ctx, subject, "moderator"); err != nil {
				t.Fatalf("A AssignRole: %v", err)
			}
			if err := env.b.p.AssignRole(ctx, subject, "support"); err != nil {
				t.Fatalf("B AssignRole: %v", err)
			}

			reopened := fixture.reopen()
			hub2 := identity.NewHub(reopened)
			a2 := startPermissionHostWithLocalStore686(t, hub2, identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}, nil, nil)
			b2 := startPermissionHostWithLocalStore686(t, hub2, identity.AccountRef{Tenant: "t", Platform: "p", Account: "b"}, nil, nil)
			for _, inst := range []*Plugin{a2.p, b2.p} {
				if !inst.Has(subject, "perm:alpha") || !inst.Has(subject, "perm:beta") {
					t.Fatal("reopened instance missing merged grants")
				}
				roles := inst.UserRoles(subject)
				if len(roles) != 2 || roles[0] != "moderator" || roles[1] != "support" {
					t.Fatalf("reopened roles = %v, want [moderator support]", roles)
				}
			}
			if !a2.p.Authorize(ctx, idEvent("a", "u1"), "user:mute") {
				t.Fatal("reopened A lost moderator authorization")
			}
			if !b2.p.Authorize(ctx, idEvent("b", "u2"), "user:ping") {
				t.Fatal("reopened B lost support authorization")
			}
			if !a2.p.Authorize(ctx, idEvent("a", "u1"), "perm:beta") {
				t.Fatal("reopened A lost merged direct grant")
			}
		})
	}
}

func sharedPermCommandEvent686(account, sender, text string) event.Event {
	return event.Event{
		ID: "ev-686", DedupKey: "dd-686", Kind: event.KindGroupMessage, Seq: 1,
		Tenant: "t", Platform: "p", Account: account,
		Chat:     event.Chat{ID: "g1", IsGroup: true},
		Sender:   event.User{ID: sender, GroupRole: event.GroupRoleMember},
		Segments: []event.Segment{{Type: event.SegmentText, Text: text}},
	}
}

// TestPermissionSharedSubjectPermCommandsAcrossAccounts686 覆盖 #686 集成路径：
// 两个账号实例通过 /perm 命令对同一关联主体执行 grant/revoke/role define/
// assign/revoke，共享键保留双方变更且跨账号授权一致。
func TestPermissionSharedSubjectPermCommandsAcrossAccounts686(t *testing.T) {
	env := newSharedAccountEnv686(t, state.NewMemory(), nil, nil, nil, nil)
	ctx := context.Background()
	shared := sharedStore686(t, env.hub)
	subject := env.user.ID

	if got := processText(t, env.a.eng, sharedPermCommandEvent686("a", "admin", "/perm role define moderator 1 user:mute")); !strings.Contains(got, "已定义角色 moderator") {
		t.Fatalf("A /perm role define reply = %q", got)
	}
	if got := processText(t, env.a.eng, sharedPermCommandEvent686("a", "admin", "/perm grant u1 perm:one")); !strings.Contains(got, "已授予") {
		t.Fatalf("A /perm grant reply = %q", got)
	}
	if got := processText(t, env.b.eng, sharedPermCommandEvent686("b", "admin", "/perm grant u2 perm:two")); !strings.Contains(got, "已授予") {
		t.Fatalf("B /perm grant reply = %q", got)
	}
	assertSharedSet686(t, shared, "user:"+subject, "perm:one", "perm:two")
	if !env.b.p.Authorize(ctx, idEvent("b", "u2"), "perm:one") || !env.a.p.Authorize(ctx, idEvent("a", "u1"), "perm:two") {
		t.Fatal("cross-account /perm grant not visible through shared subject")
	}

	if got := processText(t, env.b.eng, sharedPermCommandEvent686("b", "admin", "/perm revoke u2 perm:one")); !strings.Contains(got, "已撤销") {
		t.Fatalf("B /perm revoke reply = %q", got)
	}
	assertSharedSet686(t, shared, "user:"+subject, "perm:two")
	if env.a.p.Authorize(ctx, idEvent("a", "u1"), "perm:one") {
		t.Fatal("revoked grant still authorized on A")
	}

	if got := processText(t, env.a.eng, sharedPermCommandEvent686("a", "admin", "/perm role assign u1 moderator")); !strings.Contains(got, "已授予") {
		t.Fatalf("A /perm role assign reply = %q", got)
	}
	if !env.b.p.Authorize(ctx, idEvent("b", "u2"), "user:mute") {
		t.Fatal("B did not authorize role assigned by A command")
	}
	if got := processText(t, env.b.eng, sharedPermCommandEvent686("b", "admin", "/perm role revoke u2 moderator")); !strings.Contains(got, "已撤销") {
		t.Fatalf("B /perm role revoke reply = %q", got)
	}
	assertSharedSet686(t, shared, rolesKeyPrefix+subject)
	assertSharedSet686(t, shared, "user:"+subject, "perm:two")
	if env.a.p.Authorize(ctx, idEvent("a", "u1"), "user:mute") {
		t.Fatal("role revoked by B command still authorized on A")
	}
}
