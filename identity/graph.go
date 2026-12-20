package identity

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/state"
)

// UserIDPrefix 是跨平台主体 ID 的前缀。
//
// 主体 ID 与平台 UID 完全分离：管理员命令通过前缀区分「身份图中的主体」
// 和「某个账号内的平台 UID」。
const UserIDPrefix = "usr_"

// User 是平台中立的用户主体。
//
// 一个 User 至少包含一个 Link；同一主体的多个 Link 表示同一个自然人在不同
// 账号/平台上的身份。User 只保存身份关系，不保存权限、警告或 AI 记忆：
// 这些数据由各自的插件按 User.ID 索引，从而在关联后共享。
type User struct {
	ID        string    `json:"id"`
	Tenant    string    `json:"tenant"`
	CreatedAt time.Time `json:"created_at"`
	Links     []Link    `json:"links"`
}

// Link 是一个平台账号内的身份锚点。
type Link struct {
	Platform string    `json:"platform"`
	Account  string    `json:"account"`
	UID      string    `json:"uid"`
	LinkedAt time.Time `json:"linked_at"`
	LinkedBy string    `json:"linked_by,omitempty"`
}

// ErrInvalidLink 表示 Link 缺字段或包含非法字符。
var ErrInvalidLink = errors.New("identity: invalid link")

// ErrInvalidTenant 表示租户标识为空或包含非法字符。
var ErrInvalidTenant = errors.New("identity: invalid tenant")

// ErrTenantMismatch 表示调用方传入的租户与图实例绑定的租户不一致。
var ErrTenantMismatch = errors.New("identity: tenant mismatch")

// ErrUserNotFound 表示主体不存在。
var ErrUserNotFound = errors.New("identity: user not found")

// ErrLinkConflict 表示这个平台身份已经属于另一个主体。
//
// 出现冲突时绝不自动合并：必须由管理员显式执行 /link bind。
var ErrLinkConflict = errors.New("identity: link already belongs to another user")

// ErrLinkNotFound 表示主体没有这个平台身份。
var ErrLinkNotFound = errors.New("identity: link not found")

// ErrInvalidCode 表示关联码无效、过期或已使用。
var ErrInvalidCode = errors.New("identity: invalid or expired link code")

// ErrSelfLink 表示关联码的签发者和兑换者是同一个平台身份。
var ErrSelfLink = errors.New("identity: cannot link an identity to itself")

// ErrDisabled 表示 identity 功能未启用（所有图操作都是空操作）。
var ErrDisabled = errors.New("identity: disabled")

// Validate 校验租户标识：非空、不包含 '/' 或 NUL，且不是保留的
// @node/@cluster node/cluster 插件作用域根（#702）。
func ValidateTenant(tenant string) error {
	if strings.TrimSpace(tenant) == "" {
		return fmt.Errorf("%w: tenant is empty", ErrInvalidTenant)
	}
	if strings.ContainsAny(tenant, "/\x00") {
		return fmt.Errorf("%w: tenant contains '/' or NUL", ErrInvalidTenant)
	}
	if isReservedAccountTenant(tenant) {
		return fmt.Errorf("%w: tenant %q is reserved for node/cluster plugin-scope state namespaces; choose a different tenant name such as \"default\"", ErrInvalidTenant, tenant)
	}
	return nil
}

// Validate 校验 Link 的平台、账号和 UID。
func (l Link) Validate() error {
	for name, value := range map[string]string{
		"platform": l.Platform,
		"account":  l.Account,
		"uid":      l.UID,
	} {
		if strings.TrimSpace(value) == "" {
			return fmt.Errorf("%w: %s is empty", ErrInvalidLink, name)
		}
		if strings.ContainsAny(value, "/\x00") {
			return fmt.Errorf("%w: %s contains '/' or NUL", ErrInvalidLink, name)
		}
	}
	return nil
}

// Key 返回稳定的平台身份键；调用前应 Validate。
func (l Link) Key() string {
	return l.Platform + "/" + l.Account + "/" + l.UID
}

// SameIdentity 判断两个 Link 是否指向同一个平台身份（忽略关联时间与操作者）。
func (l Link) SameIdentity(other Link) bool {
	return l.Platform == other.Platform && l.Account == other.Account && l.UID == other.UID
}

// IsUserID 报告字符串是否是身份图生成的主体 ID。
func IsUserID(value string) bool {
	return strings.HasPrefix(strings.TrimSpace(value), UserIDPrefix) && len(value) > len(UserIDPrefix)
}

// Graph 是跨平台身份图。
//
// 实现必须按租户隔离：图实例绑定一个租户，调用方传入的 tenant 只用于
// 双重校验，绝不能返回其他租户的主体。所有写操作必须使用 state.Store 的
// CAS 语义，避免并发关联覆盖。
type Graph interface {
	// Resolve 返回账号内某个平台 UID 所属的主体。
	Resolve(ctx context.Context, tenant, platform, account, uid string) (User, bool, error)
	// Link 把 link 关联到 userID；userID 为空时创建新主体。
	Link(ctx context.Context, tenant, userID string, link Link) (User, error)
	// Unlink 从 userID 移除 link，并清理反向索引。
	Unlink(ctx context.Context, tenant, userID string, link Link) (User, error)
	// Bind 把 sourceID 的全部身份并入 targetID 后删除 sourceID。
	Bind(ctx context.Context, tenant, targetID, sourceID string) (User, error)
	// Get 返回主体；不存在时 ok=false。
	Get(ctx context.Context, tenant, userID string) (User, bool, error)
	// Erase 删除主体及其全部反向索引；不存在时是空操作。
	Erase(ctx context.Context, tenant, userID string) error
	// List 返回租户内全部主体，按 ID 升序；limit<=0 表示不限制。
	List(ctx context.Context, tenant string, limit int) ([]User, error)
	// CreateLinkCode 签发一个绑定 creator 的一次性关联码。
	CreateLinkCode(ctx context.Context, tenant string, creator Link, createdBy string, ttl time.Duration) (LinkCode, error)
	// RedeemLinkCode 在 redeemer 上兑换关联码；冲突时返回 ErrLinkConflict。
	RedeemLinkCode(ctx context.Context, tenant string, redeemer Link, code string) (User, error)
}

// Resolver 是插件可用的只读解析器。
//
// 插件通过 Context.Services["identity"] 拿到该接口，不需要依赖具体的图实现。
// 未启用 identity 时 Host 不注入该服务，调用方必须按“无解析器”降级。
type Resolver interface {
	ResolveUser(ctx context.Context, account AccountRef, platformUID string) (userID string, ok bool)
}

// ResolverFunc 让测试或上层用函数实现 Resolver。
type ResolverFunc func(ctx context.Context, account AccountRef, platformUID string) (string, bool)

// ResolveUser 实现 Resolver。
func (f ResolverFunc) ResolveUser(ctx context.Context, account AccountRef, platformUID string) (string, bool) {
	if f == nil {
		return "", false
	}
	return f(ctx, account, platformUID)
}

// Manager 是节点级 identity 服务：按租户返回图，并实现 Resolver。
//
// 生产环境由 internal/app 构造唯一实例并注入所有账号插件 Host；插件不得
// 自行构造图或持有可变包级状态。
type Manager interface {
	Resolver
	// Graph 返回租户的图；租户非法时返回的图会对所有操作报 ErrInvalidTenant。
	Graph(tenant string) Graph
	// SharedStore 返回租户级共享状态视图（与身份图同一后端、独立 namespace），
	// 供 permission/moderation 保存按主体 ID 索引的跨账号数据；未启用时 ok=false。
	// 调用方只能把 identity.IsUserID 的数据写入该视图，平台本地状态仍写入
	// 账号级 state.Store。
	SharedStore(tenant string) (state.Store, bool)
	// Enabled 报告 identity 功能是否启用。
	Enabled() bool
}
