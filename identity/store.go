package identity

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

const (
	// namespace 是 identity 图在租户级 state.Store 中使用的命名空间。
	namespace = "identity"
	// linkAttempts 限制 CAS 冲突时的重试次数，避免持续竞争下无限循环。
	// 32 个并发 /link 的测试在 race 检测下仍可能反复冲突，因此留足余量；
	// 纯内存 CAS 每次重试开销很小。
	linkAttempts = 256
	// tenantScopePrefix 是 Hub 为每个租户加在 namespace 前的前缀。
	tenantScopePrefix = "tenant:"
)

// StoreGraph 是基于 state.Store 的租户级身份图。
//
// store 是节点级基础存储；构造时会把 namespace 前缀改成
// tenant:<tenant>/identity，因此不同租户在文件/Redis 后端上物理隔离。
// 所有更新使用 CAS：并发 /link、/link bind 不会互相覆盖。
type StoreGraph struct {
	store  state.Store
	tenant string
	now    func() time.Time
}

// NewStoreGraph 创建租户级图。store 必须是节点级基础存储（不要按账号 scoped）。
func NewStoreGraph(store state.Store, tenant string) *StoreGraph {
	return NewStoreGraphWithClock(store, tenant, time.Now)
}

// NewStoreGraphWithClock 与 NewStoreGraph 相同，但可注入时钟（测试用）。
func NewStoreGraphWithClock(store state.Store, tenant string, now func() time.Time) *StoreGraph {
	if now == nil {
		now = time.Now
	}
	return &StoreGraph{
		store:  state.Scoped(store, tenantScopePrefix+tenant),
		tenant: tenant,
		now:    now,
	}
}

// Resolve 实现 Graph。
func (g *StoreGraph) Resolve(ctx context.Context, tenant, platform, account, uid string) (User, bool, error) {
	if err := g.checkTenant(tenant); err != nil {
		return User{}, false, err
	}
	link := Link{Platform: platform, Account: account, UID: uid}
	if err := link.Validate(); err != nil {
		return User{}, false, err
	}
	owner, found, err := g.indexOwner(ctx, link)
	if err != nil || !found {
		return User{}, false, err
	}
	user, ok, err := g.get(ctx, owner)
	if err != nil {
		return User{}, false, err
	}
	if !ok {
		// 反向索引指向已删除的主体（崩溃残影）：清掉索引并按未关联处理。
		if _, derr := state.DeleteIf(ctx, g.store, namespace, linkKey(link), []byte(owner)); derr != nil {
			return User{}, false, derr
		}
		return User{}, false, nil
	}
	return user, true, nil
}

// Link 实现 Graph。
//
// 同一个 Link 重复关联到同一主体是幂等的；关联到其他主体返回 ErrLinkConflict，
// 绝不自动合并。userID 为空表示创建新主体，此时会生成 usr_ 前缀的 ID。
func (g *StoreGraph) Link(ctx context.Context, tenant, userID string, link Link) (User, error) {
	if err := g.checkTenant(tenant); err != nil {
		return User{}, err
	}
	if err := link.Validate(); err != nil {
		return User{}, err
	}
	if userID != "" && strings.TrimSpace(userID) == "" {
		return User{}, fmt.Errorf("%w: user id is blank", ErrUserNotFound)
	}
	link = g.stampLink(link)

	for range linkAttempts {
		owner, found, err := g.indexOwner(ctx, link)
		if err != nil {
			return User{}, err
		}
		if found {
			// 反向索引可能指向已删除主体（崩溃/半提交残影）：确认主体仍存在，
			// 不存在则条件删除索引并重试，覆盖创建与附加两条路径（#888）。
			_, ok, gerr := g.get(ctx, owner)
			if gerr != nil {
				return User{}, gerr
			}
			if !ok {
				if _, derr := state.DeleteIf(ctx, g.store, namespace, linkKey(link), []byte(owner)); derr != nil {
					return User{}, derr
				}
				continue
			}
			if userID == "" || owner != userID {
				return User{}, fmt.Errorf("%w: %s already belongs to %s", ErrLinkConflict, link.Key(), owner)
			}
		}

		if userID == "" {
			// 创建新主体：先写主体记录再占用反向索引，避免并发创建者在索引
			// 已写入而主体尚未落盘的窗口内把正常创建误判为死索引（#888）。
			targetID, err := newUserID()
			if err != nil {
				return User{}, err
			}
			user := User{
				ID:        targetID,
				Tenant:    g.tenant,
				CreatedAt: g.now().UTC(),
				Links:     []Link{link},
			}
			raw, err := jsonx.Marshal(user)
			if err != nil {
				return User{}, err
			}
			ok, err := g.store.CAS(ctx, namespace, userKey(targetID), nil, raw)
			if err != nil {
				return User{}, err
			}
			if !ok {
				return User{}, fmt.Errorf("identity: user id %q already exists", targetID)
			}
			ok, err = g.store.CAS(ctx, namespace, linkKey(link), nil, []byte(targetID))
			if err != nil {
				_, _ = state.DeleteIf(ctx, g.store, namespace, userKey(targetID), raw)
				return User{}, err
			}
			if !ok {
				// 其他创建者/附加者已占用索引：回收本次新建的主体并重试，
				// 下一轮会看到 live owner 并返回 ErrLinkConflict。
				if _, derr := state.DeleteIf(ctx, g.store, namespace, userKey(targetID), raw); derr != nil {
					return User{}, derr
				}
				continue
			}
			return user, nil
		}

		claimed := false
		if !found {
			ok, err := g.store.CAS(ctx, namespace, linkKey(link), nil, []byte(userID))
			if err != nil {
				return User{}, err
			}
			if !ok {
				continue
			}
			claimed = true
		}

		user, err := g.attachLink(ctx, userID, link)
		if err != nil {
			// 只在本次真正占用索引时释放；预存在的同主体索引保持不动。
			if claimed {
				_, _ = state.DeleteIf(ctx, g.store, namespace, linkKey(link), []byte(userID))
			}
			return User{}, err
		}
		return user, nil
	}
	return User{}, fmt.Errorf("identity: link %s: too much contention", link.Key())
}

// attachLink 把 link 写入已存在主体；使用 CAS 重试避免并发更新互相覆盖。
func (g *StoreGraph) attachLink(ctx context.Context, userID string, link Link) (User, error) {
	for range linkAttempts {
		raw, err := g.store.Get(ctx, namespace, userKey(userID))
		if errors.Is(err, state.ErrNotFound) {
			return User{}, fmt.Errorf("%w: %s", ErrUserNotFound, userID)
		}
		if err != nil {
			return User{}, err
		}
		var user User
		if err := jsonx.Unmarshal(raw, &user); err != nil {
			return User{}, fmt.Errorf("identity: decode user %q: %w", userID, err)
		}
		if !sameTenant(user, g.tenant) {
			return User{}, fmt.Errorf("%w: %s", ErrUserNotFound, userID)
		}
		if hasLink(user.Links, link) {
			return normalizeUser(user, g.tenant), nil
		}
		user.Links = append(user.Links, link)
		user = normalizeUser(user, g.tenant)
		next, err := jsonx.Marshal(user)
		if err != nil {
			return User{}, err
		}
		ok, err := g.store.CAS(ctx, namespace, userKey(userID), raw, next)
		if err != nil {
			return User{}, err
		}
		if ok {
			return user, nil
		}
	}
	return User{}, fmt.Errorf("identity: link %s: too much contention", userID)
}

// Unlink 实现 Graph。
func (g *StoreGraph) Unlink(ctx context.Context, tenant, userID string, link Link) (User, error) {
	if err := g.checkTenant(tenant); err != nil {
		return User{}, err
	}
	for range linkAttempts {
		raw, err := g.store.Get(ctx, namespace, userKey(userID))
		if errors.Is(err, state.ErrNotFound) {
			return User{}, fmt.Errorf("%w: %s", ErrUserNotFound, userID)
		}
		if err != nil {
			return User{}, err
		}
		var user User
		if err := jsonx.Unmarshal(raw, &user); err != nil {
			return User{}, fmt.Errorf("identity: decode user %q: %w", userID, err)
		}
		if !sameTenant(user, g.tenant) {
			return User{}, fmt.Errorf("%w: %s", ErrUserNotFound, userID)
		}
		next, ok := removeLink(user.Links, link)
		if !ok {
			return User{}, fmt.Errorf("%w: %s", ErrLinkNotFound, link.Key())
		}
		// 解除关联前撤销该身份尚未使用的关联码（#379），避免旧码把身份重新关联。
		if err := g.revokeLinkCodes(ctx, []Link{link}); err != nil {
			return User{}, err
		}
		user.Links = next
		user = normalizeUser(user, g.tenant)
		encoded, err := jsonx.Marshal(user)
		if err != nil {
			return User{}, err
		}
		ok, err = g.store.CAS(ctx, namespace, userKey(userID), raw, encoded)
		if err != nil {
			return User{}, err
		}
		if !ok {
			continue
		}
		// 索引只在仍指向本主体时删除；其他主体的同键索引不应被误删。
		if _, err := state.DeleteIf(ctx, g.store, namespace, linkKey(link), []byte(userID)); err != nil {
			// 回滚刚提交的主体更新，避免出现“主体已不含该身份但反向索引仍指向它”
			// 的半提交状态；管理员/用户可以重试 Unlink。
			if _, rollbackErr := g.Link(ctx, tenant, userID, link); rollbackErr != nil {
				return User{}, errors.Join(err, fmt.Errorf("identity: rollback unlink %s: %w", link.Key(), rollbackErr))
			}
			return User{}, err
		}
		return user, nil
	}
	return User{}, fmt.Errorf("identity: unlink %s: too much contention", userID)
}

// Bind 实现 Graph：把 source 的身份逐个并入 target。
//
// 合并是显式管理员操作；任何一步失败都会返回错误，已完成的部分保留（不会
// 回滚已经写入的关联），管理员可以重试。
func (g *StoreGraph) Bind(ctx context.Context, tenant, targetID, sourceID string) (User, error) {
	if err := g.checkTenant(tenant); err != nil {
		return User{}, err
	}
	if targetID == "" || sourceID == "" {
		return User{}, fmt.Errorf("%w: target and source are required", ErrUserNotFound)
	}
	if targetID == sourceID {
		user, ok, err := g.Get(ctx, tenant, targetID)
		if err != nil {
			return User{}, err
		}
		if !ok {
			return User{}, fmt.Errorf("%w: %s", ErrUserNotFound, targetID)
		}
		return user, nil
	}
	source, ok, err := g.Get(ctx, tenant, sourceID)
	if err != nil {
		return User{}, err
	}
	if !ok {
		return User{}, fmt.Errorf("%w: %s", ErrUserNotFound, sourceID)
	}
	if _, ok, err := g.Get(ctx, tenant, targetID); err != nil {
		return User{}, err
	} else if !ok {
		return User{}, fmt.Errorf("%w: %s", ErrUserNotFound, targetID)
	}
	for _, link := range source.Links {
		target, ok, err := g.Get(ctx, tenant, targetID)
		if err != nil {
			return User{}, err
		}
		if !ok {
			return User{}, fmt.Errorf("%w: %s", ErrUserNotFound, targetID)
		}
		if !hasLink(target.Links, link) {
			if _, err := g.Unlink(ctx, tenant, sourceID, link); err != nil && !errors.Is(err, ErrLinkNotFound) {
				return User{}, err
			}
			if _, err := g.Link(ctx, tenant, targetID, link); err != nil {
				// 搬迁失败时尽力把身份恢复回 source，避免两边都不再拥有该身份；
				// 管理员可在存储恢复后重试整个 Bind。
				if _, rollbackErr := g.Link(ctx, tenant, sourceID, link); rollbackErr != nil {
					return User{}, errors.Join(err, fmt.Errorf("identity: rollback bind link %s: %w", link.Key(), rollbackErr))
				}
				return User{}, err
			}
			continue
		}
		// 两侧都有的身份（历史异常数据）直接从 source 移除。
		if _, err := g.Unlink(ctx, tenant, sourceID, link); err != nil && !errors.Is(err, ErrLinkNotFound) {
			return User{}, err
		}
	}
	if err := g.Erase(ctx, tenant, sourceID); err != nil {
		return User{}, err
	}
	user, ok, err := g.Get(ctx, tenant, targetID)
	if err != nil {
		return User{}, err
	}
	if !ok {
		return User{}, fmt.Errorf("%w: %s", ErrUserNotFound, targetID)
	}
	return user, nil
}

// Get 实现 Graph。
func (g *StoreGraph) Get(ctx context.Context, tenant, userID string) (User, bool, error) {
	if err := g.checkTenant(tenant); err != nil {
		return User{}, false, err
	}
	return g.get(ctx, userID)
}

func (g *StoreGraph) get(ctx context.Context, userID string) (User, bool, error) {
	if userID == "" {
		return User{}, false, nil
	}
	raw, err := g.store.Get(ctx, namespace, userKey(userID))
	if errors.Is(err, state.ErrNotFound) {
		return User{}, false, nil
	}
	if err != nil {
		return User{}, false, err
	}
	var user User
	if err := jsonx.Unmarshal(raw, &user); err != nil {
		return User{}, false, fmt.Errorf("identity: decode user %q: %w", userID, err)
	}
	if !sameTenant(user, g.tenant) {
		return User{}, false, nil
	}
	return normalizeUser(user, g.tenant), true, nil
}

// Erase 实现 Graph。只删除身份图数据，不触碰权限、警告等平台本地状态。
func (g *StoreGraph) Erase(ctx context.Context, tenant, userID string) error {
	if err := g.checkTenant(tenant); err != nil {
		return err
	}
	for range linkAttempts {
		raw, err := g.store.Get(ctx, namespace, userKey(userID))
		if errors.Is(err, state.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		var user User
		if err := jsonx.Unmarshal(raw, &user); err != nil {
			return fmt.Errorf("identity: decode user %q: %w", userID, err)
		}
		if !sameTenant(user, g.tenant) {
			return nil
		}
		// 擦除主体前撤销由其全部身份签发的关联码（#379）；
		// 否则遗留关联码可在擦除后重新创建该身份。
		if err := g.revokeLinkCodes(ctx, user.Links); err != nil {
			return err
		}
		for _, link := range user.Links {
			if _, err := state.DeleteIf(ctx, g.store, namespace, linkKey(link), []byte(userID)); err != nil {
				return err
			}
		}
		// 条件删除：若期间有并发 Link 改写了主体，重新读取并清理新增身份。
		ok, err := state.DeleteIf(ctx, g.store, namespace, userKey(userID), raw)
		if err != nil {
			return err
		}
		if ok {
			return nil
		}
	}
	return fmt.Errorf("identity: erase %s: too much contention", userID)
}

// List 实现 Graph。
//
// limit 在过滤损坏记录与其他租户记录之后应用，避免排序靠前的坏记录占满
// 查询上限导致合法用户被漏掉。
func (g *StoreGraph) List(ctx context.Context, tenant string, limit int) ([]User, error) {
	if err := g.checkTenant(tenant); err != nil {
		return nil, err
	}
	items, err := g.store.List(ctx, namespace, "user:", 0)
	if err != nil {
		return nil, err
	}
	out := make([]User, 0, len(items))
	for _, item := range items {
		var user User
		if err := jsonx.Unmarshal(item.Value, &user); err != nil {
			continue
		}
		if !sameTenant(user, g.tenant) {
			continue
		}
		out = append(out, normalizeUser(user, g.tenant))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (g *StoreGraph) checkTenant(tenant string) error {
	if g == nil || g.store == nil {
		return ErrDisabled
	}
	if err := ValidateTenant(g.tenant); err != nil {
		return err
	}
	if err := ValidateTenant(tenant); err != nil {
		return err
	}
	if tenant != g.tenant {
		return fmt.Errorf("%w: graph tenant %q, caller tenant %q", ErrTenantMismatch, g.tenant, tenant)
	}
	return nil
}

func (g *StoreGraph) indexOwner(ctx context.Context, link Link) (string, bool, error) {
	raw, err := g.store.Get(ctx, namespace, linkKey(link))
	if errors.Is(err, state.ErrNotFound) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return string(raw), true, nil
}

func (g *StoreGraph) stampLink(link Link) Link {
	if link.LinkedAt.IsZero() {
		link.LinkedAt = g.now().UTC()
	}
	return link
}

func sameTenant(user User, tenant string) bool {
	return user.Tenant == "" || user.Tenant == tenant
}

func normalizeUser(user User, tenant string) User {
	if user.Tenant == "" {
		user.Tenant = tenant
	}
	if user.Links == nil {
		user.Links = []Link{}
	}
	if user.CreatedAt.IsZero() && len(user.Links) > 0 {
		user.CreatedAt = user.Links[0].LinkedAt
	}
	return user
}

func hasLink(links []Link, target Link) bool {
	for _, link := range links {
		if link.SameIdentity(target) {
			return true
		}
	}
	return false
}

func removeLink(links []Link, target Link) ([]Link, bool) {
	out := make([]Link, 0, len(links))
	removed := false
	for _, link := range links {
		if !removed && link.SameIdentity(target) {
			removed = true
			continue
		}
		out = append(out, link)
	}
	return out, removed
}

func userKey(userID string) string { return "user:" + userID }

func linkKey(link Link) string { return "link:" + link.Key() }

func newUserID() (string, error) {
	var buf [12]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", fmt.Errorf("identity: generate user id: %w", err)
	}
	return UserIDPrefix + hex.EncodeToString(buf[:]), nil
}
