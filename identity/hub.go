package identity

import (
	"context"
	"sync"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/state"
)

// Hub 是节点级 identity 服务：持有基础 state.Store，按租户缓存图实例。
//
// Hub 不保存任何账号级状态；同一租户下的所有账号共享同一个图，因此 /link
// 签发的关联码可以在另一个账号兑换。Hub 实现 Manager，可注入
// Context.Services["identity"]。
type Hub struct {
	store state.Store
	now   func() time.Time

	mu     sync.Mutex
	graphs map[string]*StoreGraph
	shared map[string]state.Store
}

// NewHub 在基础存储上创建节点级 identity 服务。
func NewHub(store state.Store) *Hub {
	return NewHubWithClock(store, time.Now)
}

// NewHubWithClock 与 NewHub 相同，但可注入时钟（测试用）。
func NewHubWithClock(store state.Store, now func() time.Time) *Hub {
	if now == nil {
		now = time.Now
	}
	return &Hub{
		store:  store,
		now:    now,
		graphs: make(map[string]*StoreGraph),
		shared: make(map[string]state.Store),
	}
}

// Enabled 实现 Manager。
func (h *Hub) Enabled() bool {
	return h != nil && h.store != nil
}

// Graph 实现 Manager。
func (h *Hub) Graph(tenant string) Graph {
	if h == nil || h.store == nil {
		return noopGraph{}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if graph, ok := h.graphs[tenant]; ok {
		return graph
	}
	graph := NewStoreGraphWithClock(h.store, tenant, h.now)
	h.graphs[tenant] = graph
	return graph
}

// ResolveUser 实现 Resolver；未关联或参数非法时返回 false。
func (h *Hub) ResolveUser(ctx context.Context, account AccountRef, platformUID string) (string, bool) {
	if h == nil || h.store == nil || platformUID == "" {
		return "", false
	}
	if err := account.Validate(); err != nil {
		return "", false
	}
	user, ok, err := h.Graph(account.Tenant).Resolve(ctx, account.Tenant, account.Platform, account.Account, platformUID)
	if err != nil || !ok {
		return "", false
	}
	return user.ID, true
}

// SharedStore 实现 Manager：返回租户级共享状态视图。
//
// namespace 由调用方决定（permission/moderation 各自一个），Hub 只加
// tenant:<tenant>/shared/ 前缀。该视图与身份图共用后端，但不共享 key 空间。
func (h *Hub) SharedStore(tenant string) (state.Store, bool) {
	if h == nil || h.store == nil || ValidateTenant(tenant) != nil {
		return nil, false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if store, ok := h.shared[tenant]; ok {
		return store, true
	}
	store := state.Scoped(h.store, tenantScopePrefix+tenant+"/shared")
	h.shared[tenant] = store
	return store, true
}

// Disabled 返回未启用 identity 时的空操作 Manager。
//
// 生产 wiring 在 identity.enabled=false 时不注入该服务；它主要供测试和显式
// 降级的调用方使用。解析永远返回 false，写操作返回 ErrDisabled。
func Disabled() Manager { return disabledManager{} }

type disabledManager struct{}

func (disabledManager) Enabled() bool { return false }

func (disabledManager) Graph(string) Graph { return noopGraph{} }

func (disabledManager) SharedStore(string) (state.Store, bool) { return nil, false }

func (disabledManager) ResolveUser(context.Context, AccountRef, string) (string, bool) {
	return "", false
}

type noopGraph struct{}

func (noopGraph) Resolve(context.Context, string, string, string, string) (User, bool, error) {
	return User{}, false, nil
}

func (noopGraph) Link(context.Context, string, string, Link) (User, error) {
	return User{}, ErrDisabled
}

func (noopGraph) Unlink(context.Context, string, string, Link) (User, error) {
	return User{}, ErrDisabled
}

func (noopGraph) Bind(context.Context, string, string, string) (User, error) {
	return User{}, ErrDisabled
}

func (noopGraph) Get(context.Context, string, string) (User, bool, error) {
	return User{}, false, nil
}

func (noopGraph) Erase(context.Context, string, string) error { return ErrDisabled }

func (noopGraph) List(context.Context, string, int) ([]User, error) { return nil, nil }

func (noopGraph) CreateLinkCode(context.Context, string, Link, string, time.Duration) (LinkCode, error) {
	return LinkCode{}, ErrDisabled
}

func (noopGraph) RedeemLinkCode(context.Context, string, Link, string) (User, error) {
	return User{}, ErrDisabled
}
