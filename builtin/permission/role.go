package permission

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

// Role 是 v2 的自定义角色定义。
//
// 内置的 owner/admin/trusted 固定为等级 3/2/1，不写入 role 状态；
// 自定义角色使用任意非负等级。Permissions 使用 v1 风格的权限串：
// "resource:action"、"resource:*" 或全局 "*"。
//
// 用户的有效等级 = max(内置配置等级, 已分配角色的最高 Level)；
// 有效权限 = 等级对应的 rank 权限 + 所有已分配角色的 Permissions 并集
// + /perm grant 的直接授权。
type Role struct {
	Name        string   `json:"name"`
	Level       int      `json:"level"`
	Permissions []string `json:"permissions,omitempty"`
}

const (
	roleKeyPrefix  = "role:"
	rolesKeyPrefix = "roles:"
)

// roleOrigin 标识自定义角色定义的来源与优先级（#687）。
//
// 优先级：config > shared > local。
//   - config：来自 plugins.permission.roles，始终优先，共享刷新不得覆盖或删除；
//   - shared：来自租户共享存储（或运行时定义并写入共享存储），可被共享刷新
//     降级/覆盖，共享缺失或损坏时 fail closed 移除；
//   - local：仅来自账号本地持久化，共享记录存在时可由 shared 覆盖，共享缺失
//     时保留本地定义。
type roleOrigin uint8

const (
	roleOriginConfig roleOrigin = iota + 1
	roleOriginLocal
	roleOriginShared
)

// roleOriginLocked 返回角色来源；调用方持有 p.mu。手工构造/旧缓存中已存在但
// 未登记来源的角色按 config 处理，确保不会被共享刷新误删（#687）。
func (p *Plugin) roleOriginLocked(name string) roleOrigin {
	if origin, ok := p.roleOrigins[name]; ok {
		return origin
	}
	if _, ok := p.roles[name]; ok {
		return roleOriginConfig
	}
	return 0
}

var (
	// ErrRoleNotFound 表示角色未定义。
	ErrRoleNotFound = errors.New("permission: role not found")
	// ErrRoleReserved 表示试图定义或删除内置角色。
	ErrRoleReserved = errors.New("permission: built-in role cannot be redefined or deleted")
	// ErrRoleName 表示角色名非法。
	ErrRoleName = errors.New("permission: invalid role name")
	// ErrRoleLevel 表示操作者等级不足以管理该角色。
	ErrRoleLevel = errors.New("permission: role level exceeds actor level")
	// ErrRolePermission 表示角色权限超出操作者可管理的范围。
	ErrRolePermission = errors.New("permission: role permissions exceed actor permissions")
)

// builtinRole 返回 v2 内置角色定义。
//
// 使用 switch 而不是包级 map，避免原生插件的可变包级状态
// （见 tools/pluginlint）。
func builtinRole(name string) (Role, bool) {
	switch name {
	case "owner":
		return Role{Name: "owner", Level: rankOwner, Permissions: []string{"owner"}}, true
	case "admin":
		return Role{Name: "admin", Level: rankAdmin, Permissions: []string{"admin"}}, true
	case "trusted":
		return Role{Name: "trusted", Level: rankTrusted, Permissions: []string{"trusted"}}, true
	default:
		return Role{}, false
	}
}

func isBuiltinRole(name string) bool {
	_, ok := builtinRole(name)
	return ok
}

// builtinRoleList 返回内置角色（按名称排序）。
func builtinRoleList() []Role {
	out := make([]Role, 0, 3)
	for _, name := range []string{"admin", "owner", "trusted"} {
		if role, ok := builtinRole(name); ok {
			out = append(out, role)
		}
	}
	return out
}

func normalizeRole(role Role) Role {
	role.Name = strings.TrimSpace(role.Name)
	role.Permissions = uniqueStrings(role.Permissions)
	return role
}

func cloneRole(role Role) Role {
	role.Permissions = append([]string(nil), role.Permissions...)
	return role
}

func validateRoleName(name string) error {
	if name == "" || name == "*" || name == "*:*" || strings.ContainsAny(name, " \t\r\n") {
		return fmt.Errorf("%w: %q", ErrRoleName, name)
	}
	if isBuiltinRole(name) {
		return fmt.Errorf("%w: %s", ErrRoleReserved, name)
	}
	return nil
}

func validateRole(role Role) error {
	if err := validateRoleName(role.Name); err != nil {
		return err
	}
	if role.Level < 0 {
		return fmt.Errorf("%w: level must be >= 0", ErrRoleLevel)
	}
	return nil
}

// parseRolesConfig 解析 plugins.permission.roles。
//
// 同时接受两种 YAML 形状：
//
//	roles:
//	  - name: moderator
//	    level: 1
//	    permissions: [chat-admin, message:delete]
//
//	roles:
//	  moderator:
//	    level: 1
//	    permissions: [chat-admin, message:delete]
func parseRolesConfig(raw any) (map[string]Role, error) {
	if raw == nil {
		return nil, nil
	}
	out := make(map[string]Role)
	add := func(role Role) error {
		role = normalizeRole(role)
		if err := validateRole(role); err != nil {
			return err
		}
		if _, exists := out[role.Name]; exists {
			return fmt.Errorf("permission: duplicate role %q", role.Name)
		}
		out[role.Name] = role
		return nil
	}
	switch v := raw.(type) {
	case []Role:
		for _, role := range v {
			if err := add(role); err != nil {
				return nil, err
			}
		}
	case map[string]Role:
		for name, role := range v {
			role.Name = name
			if err := add(role); err != nil {
				return nil, err
			}
		}
	case Role:
		if err := add(v); err != nil {
			return nil, err
		}
	case []any:
		for i, item := range v {
			role, err := parseRoleEntry("", item)
			if err != nil {
				return nil, fmt.Errorf("roles[%d]: %w", i, err)
			}
			if err := add(role); err != nil {
				return nil, err
			}
		}
	case []map[string]any:
		for i, item := range v {
			role, err := parseRoleEntry("", item)
			if err != nil {
				return nil, fmt.Errorf("roles[%d]: %w", i, err)
			}
			if err := add(role); err != nil {
				return nil, err
			}
		}
	case map[string]any:
		for name, item := range v {
			role, err := parseRoleEntry(name, item)
			if err != nil {
				return nil, fmt.Errorf("roles.%s: %w", name, err)
			}
			if err := add(role); err != nil {
				return nil, err
			}
		}
	case map[string]map[string]any:
		for name, item := range v {
			role, err := parseRoleEntry(name, item)
			if err != nil {
				return nil, fmt.Errorf("roles.%s: %w", name, err)
			}
			if err := add(role); err != nil {
				return nil, err
			}
		}
	default:
		return nil, fmt.Errorf("permission: roles must be a list or map, got %T", raw)
	}
	return out, nil
}

func parseRoleEntry(name string, raw any) (Role, error) {
	switch v := raw.(type) {
	case Role:
		if name != "" {
			v.Name = name
		}
		return normalizeRole(v), nil
	case map[string]any:
		if name == "" {
			if embedded, ok := v["name"].(string); ok {
				name = strings.TrimSpace(embedded)
			}
		}
		if name == "" {
			return Role{}, fmt.Errorf("%w: name is required", ErrRoleName)
		}
		levelRaw, ok := v["level"]
		if !ok {
			return Role{}, fmt.Errorf("%w: level is required for role %q", ErrRoleLevel, name)
		}
		level, err := parseRoleInt(levelRaw)
		if err != nil {
			return Role{}, fmt.Errorf("role %q level: %w", name, err)
		}
		perms, err := parseRolePermissions(v["permissions"])
		if err != nil {
			return Role{}, fmt.Errorf("role %q permissions: %w", name, err)
		}
		return Role{Name: name, Level: level, Permissions: perms}, nil
	case int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, float32, float64, string:
		if name == "" {
			return Role{}, fmt.Errorf("%w: name is required", ErrRoleName)
		}
		level, err := parseRoleInt(v)
		if err != nil {
			return Role{}, fmt.Errorf("role %q level: %w", name, err)
		}
		return Role{Name: name, Level: level}, nil
	default:
		return Role{}, fmt.Errorf("role %q: unsupported definition %T", name, raw)
	}
}

func parseRolePermissions(raw any) ([]string, error) {
	switch v := raw.(type) {
	case nil:
		return nil, nil
	case string:
		return splitPermissionList(v), nil
	case []string:
		return uniqueStrings(v), nil
	case []any:
		out := make([]string, 0, len(v))
		for i, item := range v {
			s, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("permission[%d] must be a string, got %T", i, item)
			}
			out = append(out, s)
		}
		return uniqueStrings(out), nil
	default:
		return nil, fmt.Errorf("must be a list or string, got %T", raw)
	}
}

func splitPermissionList(raw string) []string {
	return strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ';' || r == ' ' || r == '\t' || r == '\r' || r == '\n'
	})
}

func parseRoleInt(raw any) (int, error) {
	switch v := raw.(type) {
	case int:
		return v, nil
	case int8:
		return int(v), nil
	case int16:
		return int(v), nil
	case int32:
		return int(v), nil
	case int64:
		return int(v), nil
	case uint:
		return int(v), nil
	case uint8:
		return int(v), nil
	case uint16:
		return int(v), nil
	case uint32:
		return int(v), nil
	case uint64:
		return int(v), nil
	case float32:
		if float32(int(v)) != v {
			return 0, fmt.Errorf("must be an integer, got %v", v)
		}
		return int(v), nil
	case float64:
		if float64(int(v)) != v {
			return 0, fmt.Errorf("must be an integer, got %v", v)
		}
		return int(v), nil
	case string:
		n, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil {
			return 0, fmt.Errorf("must be an integer, got %q", v)
		}
		return n, nil
	default:
		return 0, fmt.Errorf("must be an integer, got %T", raw)
	}
}

func uniqueStrings(in []string) []string {
	set := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, raw := range in {
		s := strings.TrimSpace(raw)
		if s == "" || set[s] {
			continue
		}
		set[s] = true
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}

// ListRoles 返回内置角色与自定义角色（按名称排序）。
func (p *Plugin) ListRoles() []Role {
	p.refreshAllKnownRoles(context.Background())
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := builtinRoleList()
	for _, role := range p.roles {
		out = append(out, cloneRole(role))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// RoleLevel 返回角色的等级；角色未定义时返回 false。
func (p *Plugin) RoleLevel(name string) (int, bool) {
	p.refreshRole(context.Background(), name)
	p.mu.RLock()
	defer p.mu.RUnlock()
	role, ok := p.roleLocked(name)
	if !ok {
		return 0, false
	}
	return role.Level, true
}

// UserRoles 返回用户被分配的角色名（排序）。
func (p *Plugin) UserRoles(userID string) []string {
	if identity.IsUserID(userID) {
		p.syncSubject(context.Background(), userID)
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	return sortedKeys(p.userRoles[userID])
}

// HasRole 判断用户是否被分配了指定角色。
func (p *Plugin) HasRole(userID, roleName string) bool {
	if identity.IsUserID(userID) {
		p.syncSubject(context.Background(), userID)
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.userRoles[userID][roleName]
}

// DescribeRoles 返回面向聊天命令的角色清单。
func (p *Plugin) DescribeRoles() string {
	roles := p.ListRoles()
	var b strings.Builder
	b.WriteString("内置角色：")
	for i, role := range builtinRoleList() {
		if i > 0 {
			b.WriteString(", ")
		}
		fmt.Fprintf(&b, "%s(%d)", role.Name, role.Level)
	}
	custom := make([]Role, 0, len(roles))
	for _, role := range roles {
		if !isBuiltinRole(role.Name) {
			custom = append(custom, role)
		}
	}
	if len(custom) == 0 {
		b.WriteString("\n自定义角色：无")
		return b.String()
	}
	b.WriteString("\n自定义角色：")
	for _, role := range custom {
		perms := "无权限（仅等级）"
		if len(role.Permissions) > 0 {
			perms = strings.Join(role.Permissions, ", ")
		}
		fmt.Fprintf(&b, "\n%s(等级 %d)：%s", role.Name, role.Level, perms)
	}
	return b.String()
}

// DefineRole 定义或替换一个自定义角色并持久化。
//
// 不做操作者等级检查；聊天命令应使用 DefineRoleChecked。
func (p *Plugin) DefineRole(ctx context.Context, role Role) error {
	role = normalizeRole(role)
	if err := validateRole(role); err != nil {
		return err
	}
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	return p.defineRole(ctx, role)
}

// DefineRoleChecked 在等级与权限约束下定义角色。
//
// 操作者等级只能定义不高于自身等级的角色；等级 >= owner 或权限包含
// owner/全局通配的角色只有 owner 级操作者可以定义。
func (p *Plugin) DefineRoleChecked(ctx context.Context, actor string, role Role) error {
	role = normalizeRole(role)
	if err := validateRole(role); err != nil {
		return err
	}
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	// 已存在的角色也必须受操作者等级/权限约束：不能把 owner 定义的
	// 高权限角色改写成自己的低权限同名角色。
	if _, ok := p.lookupRole(role.Name); ok {
		existing, err := p.checkManagedRole(actor, role.Name)
		if err != nil {
			return err
		}
		if err := p.checkRolePermissions(actor, existing); err != nil {
			return err
		}
	}
	if err := p.checkDefineRole(actor, role); err != nil {
		return err
	}
	return p.defineRole(ctx, role)
}

// defineRole 先持久化再发布到内存（#357）：写入失败时内存角色表保持不变。
// persistMu 串行化共享角色定义的写入与跨账号刷新/删除（#598）。
//
// 来源规则（#687）：运行时改写 config 角色时仍保留 config 来源，避免后续
// 共享刷新用其他账号的共享记录覆盖本实例的配置优先角色；非 config 角色在
// 启用身份共享时记为 shared，否则记为 local。重启后 config 定义重新优先。
func (p *Plugin) defineRole(ctx context.Context, role Role) error {
	defer p.lockPersist()()
	if err := p.saveRole(ctx, role); err != nil {
		return err
	}
	p.mu.Lock()
	if p.roles == nil {
		p.roles = make(map[string]Role)
	}
	if p.roleOrigins == nil {
		p.roleOrigins = make(map[string]roleOrigin)
	}
	origin := p.roleOriginLocked(role.Name)
	if origin != roleOriginConfig {
		if p.subjectStore != nil {
			origin = roleOriginShared
		} else {
			origin = roleOriginLocal
		}
	}
	p.roles[role.Name] = role
	p.roleOrigins[role.Name] = origin
	p.mu.Unlock()
	return nil
}

// DeleteRole 删除自定义角色并移除所有用户的该角色分配。
//
// 不做操作者等级检查；聊天命令应使用 DeleteRoleChecked。
func (p *Plugin) DeleteRole(ctx context.Context, name string) error {
	if err := validateRoleName(name); err != nil {
		return err
	}
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	p.refreshRole(ctx, name)
	return p.deleteRole(ctx, name)
}

// DeleteRoleChecked 在等级与权限约束下删除角色。
func (p *Plugin) DeleteRoleChecked(ctx context.Context, actor, name string) error {
	if err := validateRoleName(name); err != nil {
		return err
	}
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	p.refreshRole(ctx, name)
	role, err := p.checkManagedRole(actor, name)
	if err != nil {
		return err
	}
	if err := p.checkRolePermissions(actor, role); err != nil {
		return err
	}
	return p.deleteRole(ctx, name)
}

// deleteRole 删除共享/本地角色定义，并清理租户内所有持有该角色的分配。
//
// #598：不仅清理本账号 p.userRoles 中已知的用户，还扫描租户共享存储的
// roles:<subject> 分配（包括尚未在本账号缓存的主体），确保关联账号不会继续
// 持有已删除角色。先删定义（失败时保留原状态/尽量回滚本地副本），随后立即
// 从内存移除定义并写回受影响用户的分配；任何存储失败都返回错误且不保留旧
// 角色权限（fail closed）。
func (p *Plugin) deleteRole(ctx context.Context, name string) error {
	defer p.lockPersist()()
	p.mu.Lock()
	role, ok := p.roles[name]
	if !ok {
		p.mu.Unlock()
		return fmt.Errorf("%w: %s", ErrRoleNotFound, name)
	}
	localHolders := make(map[string][]string)
	for user, set := range p.userRoles {
		if set[name] {
			localHolders[user] = sortedKeys(set)
		}
	}
	p.mu.Unlock()

	roleRaw, err := jsonx.Marshal(role)
	if err != nil {
		return err
	}

	// 收集租户共享存储中所有持有该角色的主体及分配。
	sharedHolders := make(map[string][]string)
	if p.subjectStore != nil {
		items, err := p.subjectStore.List(ctx, namespace, rolesKeyPrefix, 0)
		if err != nil {
			return fmt.Errorf("permission: list shared role assignments: %w", err)
		}
		for _, item := range items {
			user := strings.TrimPrefix(item.Key, rolesKeyPrefix)
			if user == "" || !identity.IsUserID(user) {
				continue
			}
			var names []string
			if jsonx.Unmarshal(item.Value, &names) != nil {
				continue
			}
			sharedHolders[user] = names
		}
	}

	updates := make(map[string][]string)
	var sharedUsers []string
	for user, names := range sharedHolders {
		if roleNameInList(names, name) && identity.IsUserID(user) {
			sharedUsers = append(sharedUsers, user)
		}
	}
	sort.Strings(sharedUsers)
	for user, names := range localHolders {
		if p.subjectStore != nil && identity.IsUserID(user) {
			// 主体分配持久化在共享存储：由下面的 CAS 读改写清理；若共享无此
			// 角色则仅清理本地内存缓存，不覆盖共享数据。
			continue
		}
		updates[user] = removeRoleFromList(names, name)
	}

	// 先删本地副本，再删共享权威副本；共享删除失败时尽量回滚本地副本，
	// 保持角色仍可用且内存一致。
	if p.store != nil {
		if err := p.store.Delete(ctx, namespace, roleKeyPrefix+name); err != nil && !errors.Is(err, state.ErrNotFound) {
			return fmt.Errorf("permission: delete role %q: %w", name, err)
		}
	}
	if p.subjectStore != nil {
		if err := p.subjectStore.Delete(ctx, namespace, roleKeyPrefix+name); err != nil && !errors.Is(err, state.ErrNotFound) {
			if p.store != nil {
				if restoreErr := p.store.Put(ctx, namespace, roleKeyPrefix+name, roleRaw); restoreErr != nil {
					p.removeRoleFromMemory(name)
					return errors.Join(
						fmt.Errorf("permission: delete shared role %q: %w", name, err),
						fmt.Errorf("permission: restore local role %q: %w", name, restoreErr),
					)
				}
			}
			return fmt.Errorf("permission: delete shared role %q: %w", name, err)
		}
	}

	// 定义已从持久化删除：立即从本账号内存移除，避免任何并发授权继续使用。
	p.removeRoleFromMemory(name)

	var errs []error
	// #686：共享主体分配逐个走权威读改写 CAS，移除目标角色同时保留并发写入
	// 的其他角色分配，且空集合才条件删除。
	for _, user := range sharedUsers {
		if err := p.mutateSharedSet(ctx, rolesKeyPrefix+user, func(set map[string]bool) bool {
			if !set[name] {
				return false
			}
			delete(set, name)
			return true
		}, func(set map[string]bool) { p.applySharedUserRoles(user, set) }); err != nil {
			errs = append(errs, fmt.Errorf("permission: update roles for %q: %w", user, err))
		}
	}
	for user, names := range updates {
		if err := p.persistUserRoles(ctx, user, names); err != nil {
			errs = append(errs, fmt.Errorf("permission: update roles for %q: %w", user, err))
		}
	}
	// 持久化结果无论是否全部成功都先清理内存缓存，保证 fail closed；持久化
	// 失败会通过返回值显式暴露，重启/重试前也不会继续授予已删除角色。
	p.mu.Lock()
	for user, names := range updates {
		if len(names) == 0 {
			delete(p.userRoles, user)
			continue
		}
		set := make(map[string]bool, len(names))
		for _, name := range names {
			if name != "" {
				set[name] = true
			}
		}
		p.userRoles[user] = set
	}
	for _, user := range sharedUsers {
		set := p.userRoles[user]
		if set == nil {
			continue
		}
		delete(set, name)
		if len(set) == 0 {
			delete(p.userRoles, user)
		}
	}
	for user := range localHolders {
		set := p.userRoles[user]
		if set == nil {
			continue
		}
		delete(set, name)
		if len(set) == 0 {
			delete(p.userRoles, user)
		}
	}
	p.mu.Unlock()
	return errors.Join(errs...)
}

func (p *Plugin) removeRoleFromMemory(name string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.roles, name)
	delete(p.roleOrigins, name)
}

func roleNameInList(names []string, target string) bool {
	return slices.Contains(names, target)
}

func removeRoleFromList(names []string, target string) []string {
	set := make(map[string]bool, len(names))
	for _, name := range names {
		if name != "" && name != target {
			set[name] = true
		}
	}
	return sortedKeys(set)
}

// AssignRole 给用户分配角色并持久化。
//
// 不做操作者等级检查；聊天命令应使用 AssignRoleChecked。
func (p *Plugin) AssignRole(ctx context.Context, userID, roleName string) error {
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	p.refreshRole(ctx, roleName)
	return p.assignRole(ctx, userID, roleName)
}

// AssignRoleChecked 在等级与权限约束下分配角色。
//
// 与 v1 AssignRoleChecked 对齐：
//   - 不能分配高于自己等级的角色；
//   - 不能修改等级高于自己的用户（owner 级可管理任意目标）；
//   - 角色权限不能超过自己可授予的范围（admin 不能分配含 owner/"*" 的角色）。
func (p *Plugin) AssignRoleChecked(ctx context.Context, actor, target, roleName string) error {
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	p.refreshRole(ctx, roleName)
	role, err := p.checkAssignableRole(actor, target, roleName)
	if err != nil {
		return err
	}
	if err := p.checkRolePermissions(actor, role); err != nil {
		return err
	}
	return p.assignRole(ctx, target, roleName)
}

// assignRole 先持久化新的角色集合，再更新内存（#357）。
//
// 持久化失败时 HasRole/Authorize 看不到未落盘的授权，重试可在后端恢复后成功。
// #686：usr_ 主体先读取共享权威角色集合合并目标角色并 CAS 写回，避免覆盖
// 其他账号写入的角色分配；成功后才更新本地缓存。
func (p *Plugin) assignRole(ctx context.Context, userID, roleName string) error {
	defer p.lockPersist()()
	p.mu.Lock()
	_, exists := p.roleLocked(roleName)
	p.mu.Unlock()
	if !exists {
		return fmt.Errorf("%w: %s", ErrRoleNotFound, roleName)
	}
	if p.isSharedSubject(userID) {
		err := p.mutateSharedSet(ctx, rolesKeyPrefix+userID, func(set map[string]bool) bool {
			if set[roleName] {
				return false
			}
			set[roleName] = true
			return true
		}, func(set map[string]bool) { p.applySharedUserRoles(userID, set) })
		if err != nil {
			return fmt.Errorf("permission: persist role %q for %q: %w", roleName, userID, err)
		}
		return nil
	}
	p.mu.Lock()
	nextSet := make(map[string]bool, len(p.userRoles[userID])+1)
	for name := range p.userRoles[userID] {
		nextSet[name] = true
	}
	nextSet[roleName] = true
	next := sortedKeys(nextSet)
	p.mu.Unlock()
	if err := p.persistUserRoles(ctx, userID, next); err != nil {
		return err
	}
	p.mu.Lock()
	if p.userRoles == nil {
		p.userRoles = make(map[string]map[string]bool)
	}
	if p.userRoles[userID] == nil {
		p.userRoles[userID] = make(map[string]bool)
	}
	p.userRoles[userID][roleName] = true
	p.mu.Unlock()
	return nil
}

// RevokeRole 撤销用户的角色分配并持久化。
//
// 不做操作者等级检查；聊天命令应使用 RevokeRoleChecked。
func (p *Plugin) RevokeRole(ctx context.Context, userID, roleName string) error {
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	return p.revokeRole(ctx, userID, roleName)
}

// RevokeRoleChecked 在等级与权限约束下撤销角色。
func (p *Plugin) RevokeRoleChecked(ctx context.Context, actor, target, roleName string) error {
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	_, ok := p.lookupRole(roleName)
	if !ok {
		// 允许管理员清理导入的未知角色名；未知角色不附带等级或权限。
		if p.rank(actor) < rankAdmin {
			return fmt.Errorf("%w: %s", ErrRoleNotFound, roleName)
		}
		return p.revokeRole(ctx, target, roleName)
	}
	checked, err := p.checkAssignableRole(actor, target, roleName)
	if err != nil {
		return err
	}
	if err := p.checkRolePermissions(actor, checked); err != nil {
		return err
	}
	return p.revokeRole(ctx, target, roleName)
}

// revokeRole 先持久化撤销后的角色集合并检查删除/写入结果，再更新内存（#357）。
//
// #686：usr_ 主体在共享权威角色集合上移除目标角色并 CAS 写回，仅当权威集合
// 为空时才条件删除，避免陈旧本地快照删除其他账号的角色分配。
func (p *Plugin) revokeRole(ctx context.Context, userID, roleName string) error {
	defer p.lockPersist()()
	if p.isSharedSubject(userID) {
		err := p.mutateSharedSet(ctx, rolesKeyPrefix+userID, func(set map[string]bool) bool {
			if !set[roleName] {
				return false
			}
			delete(set, roleName)
			return true
		}, func(set map[string]bool) { p.applySharedUserRoles(userID, set) })
		if err != nil {
			return fmt.Errorf("permission: persist role %q for %q: %w", roleName, userID, err)
		}
		return nil
	}
	p.mu.Lock()
	nextSet := make(map[string]bool, len(p.userRoles[userID]))
	for name := range p.userRoles[userID] {
		if name != roleName {
			nextSet[name] = true
		}
	}
	next := sortedKeys(nextSet)
	p.mu.Unlock()
	if err := p.persistUserRoles(ctx, userID, next); err != nil {
		return err
	}
	p.mu.Lock()
	if p.userRoles[userID] != nil {
		delete(p.userRoles[userID], roleName)
		if len(p.userRoles[userID]) == 0 {
			delete(p.userRoles, userID)
		}
	}
	p.mu.Unlock()
	return nil
}

func (p *Plugin) roleLocked(name string) (Role, bool) {
	if role, ok := p.roles[name]; ok {
		return role, true
	}
	return builtinRole(name)
}

func (p *Plugin) lookupRole(name string) (Role, bool) {
	p.refreshRole(context.Background(), name)
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.roleLocked(name)
}

func (p *Plugin) rankLocked(userID string) int {
	rank := 0
	if p.builtinRanks != nil {
		if len(p.builtinRanks) > 0 {
			rank = p.builtinRanks[userID]
		}
	} else {
		switch {
		case p.owners[userID]:
			rank = rankOwner
		case p.admins[userID]:
			rank = rankAdmin
		case p.trusted[userID]:
			rank = rankTrusted
		}
	}
	if len(p.userRoles) > 0 {
		for name := range p.userRoles[userID] {
			if role, ok := p.roleLocked(name); ok && role.Level > rank {
				rank = role.Level
			}
		}
	}
	return rank
}

func (p *Plugin) rank(userID string) int {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.rankLocked(userID)
}

// canManageLevel 判断操作者等级能否管理目标角色等级。
//
// owner 级可以定义/分配更高的自定义等级（等级 >= owner），
// 其他操作者只能管理不高于自身的等级。
func canManageLevel(actorRank, roleLevel int) bool {
	if roleLevel <= actorRank {
		return true
	}
	return actorRank >= rankOwner && roleLevel >= rankOwner
}

func (p *Plugin) checkDefineRole(actor string, role Role) error {
	p.mu.RLock()
	defer p.mu.RUnlock()
	actorRank := p.rankLocked(actor)
	if !canManageLevel(actorRank, role.Level) {
		return fmt.Errorf("%w：角色 %s 等级 %d 高于操作者等级 %d", ErrRoleLevel, role.Name, role.Level, actorRank)
	}
	for _, perm := range role.Permissions {
		if !p.canManagePermissionLocked(actor, perm) {
			return fmt.Errorf("%w：权限 %q", ErrRolePermission, perm)
		}
	}
	return nil
}

func (p *Plugin) checkManagedRole(actor, name string) (Role, error) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	role, ok := p.roleLocked(name)
	if !ok {
		return Role{}, fmt.Errorf("%w: %s", ErrRoleNotFound, name)
	}
	if isBuiltinRole(name) {
		return Role{}, fmt.Errorf("%w: %s", ErrRoleReserved, name)
	}
	actorRank := p.rankLocked(actor)
	if !canManageLevel(actorRank, role.Level) {
		return Role{}, fmt.Errorf("%w：角色 %s 等级 %d 高于操作者等级 %d", ErrRoleLevel, name, role.Level, actorRank)
	}
	return role, nil
}

func (p *Plugin) checkAssignableRole(actor, target, roleName string) (Role, error) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	role, ok := p.roleLocked(roleName)
	if !ok {
		return Role{}, fmt.Errorf("%w: %s", ErrRoleNotFound, roleName)
	}
	actorRank := p.rankLocked(actor)
	if !canManageLevel(actorRank, role.Level) {
		return Role{}, fmt.Errorf("%w：角色 %s 等级 %d 高于操作者等级 %d", ErrRoleLevel, roleName, role.Level, actorRank)
	}
	targetRank := p.rankLocked(target)
	if targetRank > actorRank && actorRank < rankOwner {
		return Role{}, fmt.Errorf("%w：目标用户等级 %d 高于操作者等级 %d", ErrRoleLevel, targetRank, actorRank)
	}
	return role, nil
}

func (p *Plugin) checkRolePermissions(actor string, role Role) error {
	p.mu.RLock()
	defer p.mu.RUnlock()
	for _, perm := range role.Permissions {
		if !p.canManagePermissionLocked(actor, perm) {
			return fmt.Errorf("%w：角色 %s 的权限 %q", ErrRolePermission, role.Name, perm)
		}
	}
	return nil
}

func (p *Plugin) canManagePermissionLocked(actor, permission string) bool {
	rank := p.rankLocked(actor)
	// 任何能覆盖 owner 的权限串（owner、owner:*、*、*:*）都只有 owner 级
	// 可以授予；仅比较 permissionRank 会漏掉 "owner:*" 这类通配。
	if permissionAllows(permission, "owner") {
		return rank >= rankOwner
	}
	required := permissionRank(permission)
	if required == 0 {
		return rank >= rankAdmin
	}
	return rank >= required
}

func (p *Plugin) saveRole(ctx context.Context, role Role) error {
	if p.store == nil && p.subjectStore == nil {
		return nil
	}
	raw, err := jsonx.Marshal(role)
	if err != nil {
		return err
	}
	if p.store == nil {
		return p.subjectStore.Put(ctx, namespace, roleKeyPrefix+role.Name, raw)
	}
	old, oldErr := p.store.Get(ctx, namespace, roleKeyPrefix+role.Name)
	hadOld := oldErr == nil
	if oldErr != nil && !errors.Is(oldErr, state.ErrNotFound) {
		return oldErr
	}
	// 本地副本保证关闭 identity 后自定义角色仍可加载；共享副本让同租户
	// 其他账号实例看到同一份定义（#598）。共享写入失败时回滚本地副本，
	// 避免定义只在单账号持久化造成跨账号不一致。
	if err := p.store.Put(ctx, namespace, roleKeyPrefix+role.Name, raw); err != nil {
		return err
	}
	if p.subjectStore != nil {
		if err := p.subjectStore.Put(ctx, namespace, roleKeyPrefix+role.Name, raw); err != nil {
			var restoreErr error
			if hadOld {
				restoreErr = p.store.Put(ctx, namespace, roleKeyPrefix+role.Name, old)
			} else {
				restoreErr = p.store.Delete(ctx, namespace, roleKeyPrefix+role.Name)
			}
			if restoreErr != nil {
				return errors.Join(err, fmt.Errorf("permission: restore local role %q: %w", role.Name, restoreErr))
			}
			return err
		}
	}
	return nil
}

// persistUserRoles 写入一份已排序的角色名集合；空集合删除持久化键（#357）。
func (p *Plugin) persistUserRoles(ctx context.Context, userID string, names []string) error {
	if p.store == nil {
		return nil
	}
	persist := p.storeFor(userID)
	if len(names) == 0 {
		if err := persist.Delete(ctx, namespace, rolesKeyPrefix+userID); err != nil && !errors.Is(err, state.ErrNotFound) {
			return err
		}
		return nil
	}
	raw, err := jsonx.Marshal(names)
	if err != nil {
		return err
	}
	return persist.Put(ctx, namespace, rolesKeyPrefix+userID, raw)
}

func sortedKeys(set map[string]bool) []string {
	out := make([]string, 0, len(set))
	for key := range set {
		out = append(out, key)
	}
	sort.Strings(out)
	return out
}
