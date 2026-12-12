package main

import (
	"fmt"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// roleDefinition 是 importer 写入 v2 state 的角色定义。
//
// JSON 字段与 builtin/permission.Role 保持一致，插件启动时会直接读取
// permission/role:<name>。
type roleDefinition struct {
	Name        string   `yaml:"name" json:"name"`
	Level       int      `yaml:"level" json:"level"`
	Permissions []string `yaml:"permissions" json:"permissions,omitempty"`
}

// roleLevelFlags 支持可重复的 -role-level name=level。
type roleLevelFlags map[string]int

func (f *roleLevelFlags) String() string {
	if f == nil || len(*f) == 0 {
		return ""
	}
	names := make([]string, 0, len(*f))
	for name := range *f {
		names = append(names, name)
	}
	sort.Strings(names)
	parts := make([]string, 0, len(names))
	for _, name := range names {
		parts = append(parts, fmt.Sprintf("%s=%d", name, (*f)[name]))
	}
	return strings.Join(parts, ",")
}

func (f *roleLevelFlags) Set(raw string) error {
	name, levelRaw, ok := strings.Cut(raw, "=")
	if !ok {
		return fmt.Errorf("want name=level, got %q", raw)
	}
	name = normalizeSourceRoleName(name)
	if name == "" {
		return fmt.Errorf("role name is required")
	}
	level, err := strconv.Atoi(strings.TrimSpace(levelRaw))
	if err != nil || level < 0 {
		return fmt.Errorf("role %q level must be a non-negative integer", name)
	}
	if *f == nil {
		*f = make(roleLevelFlags)
	}
	(*f)[name] = level
	return nil
}

// loadRoleDefinitions 读取 -roles 文件并合并 -role-level 覆盖项。
//
// 文件形状与 plugins.permission.roles 一致，支持 list 和 map 两种写法；
// 角色名统一转小写，与 v1 user_roles 的导入规则保持一致。
func loadRoleDefinitions(path string, levels roleLevelFlags) (map[string]roleDefinition, error) {
	defs := make(map[string]roleDefinition)
	if path != "" {
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("read roles file: %w", err)
		}
		parsed, err := parseRoleDefinitionsFile(raw)
		if err != nil {
			return nil, fmt.Errorf("roles file %s: %w", path, err)
		}
		defs = parsed
	}
	for name, level := range levels {
		def := defs[name]
		def.Name = name
		def.Level = level
		defs[name] = normalizeRoleDefinition(def)
	}
	for name, def := range defs {
		if err := validateRoleDefinition(name, def); err != nil {
			return nil, err
		}
		defs[name] = normalizeRoleDefinition(def)
	}
	return defs, nil
}

func parseRoleDefinitionsFile(raw []byte) (map[string]roleDefinition, error) {
	var value any
	if err := yaml.Unmarshal(raw, &value); err != nil {
		return nil, err
	}
	return parseRoleDefinitions(value)
}

func parseRoleDefinitions(raw any) (map[string]roleDefinition, error) {
	out := make(map[string]roleDefinition)
	if raw == nil {
		return out, nil
	}
	add := func(def roleDefinition) error {
		name := normalizeSourceRoleName(def.Name)
		if name == "" {
			return fmt.Errorf("role name is required")
		}
		def.Name = name
		if err := validateRoleDefinition(name, def); err != nil {
			return err
		}
		if _, exists := out[name]; exists {
			return fmt.Errorf("duplicate role %q", name)
		}
		out[name] = normalizeRoleDefinition(def)
		return nil
	}
	switch v := raw.(type) {
	case map[string]any:
		// 允许文件本身是完整配置片段：roles: {...}
		if nested, ok := v["roles"]; ok && len(v) == 1 {
			return parseRoleDefinitions(nested)
		}
		for name, item := range v {
			def, err := parseRoleDefinitionEntry(name, item)
			if err != nil {
				return nil, fmt.Errorf("role %s: %w", name, err)
			}
			if err := add(def); err != nil {
				return nil, err
			}
		}
	case []any:
		for i, item := range v {
			def, err := parseRoleDefinitionEntry("", item)
			if err != nil {
				return nil, fmt.Errorf("roles[%d]: %w", i, err)
			}
			if err := add(def); err != nil {
				return nil, err
			}
		}
	case roleDefinition:
		if err := add(v); err != nil {
			return nil, err
		}
	case []roleDefinition:
		for _, def := range v {
			if err := add(def); err != nil {
				return nil, err
			}
		}
	case map[string]roleDefinition:
		for name, def := range v {
			def.Name = name
			if err := add(def); err != nil {
				return nil, err
			}
		}
	default:
		return nil, fmt.Errorf("want a role list or map, got %T", raw)
	}
	return out, nil
}

func parseRoleDefinitionEntry(name string, raw any) (roleDefinition, error) {
	switch v := raw.(type) {
	case roleDefinition:
		if name != "" {
			v.Name = name
		}
		return v, nil
	case map[string]any:
		if name == "" {
			if embedded, ok := v["name"].(string); ok {
				name = normalizeSourceRoleName(embedded)
			}
		}
		if name == "" {
			return roleDefinition{}, fmt.Errorf("name is required")
		}
		levelRaw, ok := v["level"]
		if !ok {
			return roleDefinition{}, fmt.Errorf("level is required")
		}
		level, err := parseRoleLevel(levelRaw)
		if err != nil {
			return roleDefinition{}, err
		}
		perms, err := parseRolePermissionList(v["permissions"])
		if err != nil {
			return roleDefinition{}, err
		}
		return roleDefinition{Name: name, Level: level, Permissions: perms}, nil
	case int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, float32, float64, string:
		if name == "" {
			return roleDefinition{}, fmt.Errorf("name is required")
		}
		level, err := parseRoleLevel(v)
		if err != nil {
			return roleDefinition{}, err
		}
		return roleDefinition{Name: name, Level: level}, nil
	default:
		return roleDefinition{}, fmt.Errorf("unsupported definition %T", raw)
	}
}

func parseRoleLevel(raw any) (int, error) {
	switch v := raw.(type) {
	case int:
		return v, nil
	case int64:
		return int(v), nil
	case uint64:
		return int(v), nil
	case float64:
		if float64(int(v)) != v {
			return 0, fmt.Errorf("level must be an integer, got %v", v)
		}
		return int(v), nil
	case string:
		n, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil {
			return 0, fmt.Errorf("level must be an integer, got %q", v)
		}
		return n, nil
	default:
		// yaml.v3 通常解码为 int；其他整数类型走通用转换。
		if n, err := strconv.Atoi(fmt.Sprint(raw)); err == nil {
			return n, nil
		}
		return 0, fmt.Errorf("level must be an integer, got %T", raw)
	}
}

func parseRolePermissionList(raw any) ([]string, error) {
	switch v := raw.(type) {
	case nil:
		return nil, nil
	case string:
		return splitRolePermissions(v), nil
	case []string:
		return uniqueRolePermissions(v), nil
	case []any:
		out := make([]string, 0, len(v))
		for i, item := range v {
			s, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("permissions[%d] must be a string, got %T", i, item)
			}
			out = append(out, s)
		}
		return uniqueRolePermissions(out), nil
	default:
		return nil, fmt.Errorf("permissions must be a list or string, got %T", raw)
	}
}

func splitRolePermissions(raw string) []string {
	return strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ';' || r == ' ' || r == '\t' || r == '\r' || r == '\n'
	})
}

func uniqueRolePermissions(in []string) []string {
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

func normalizeSourceRoleName(name string) string {
	return strings.ToLower(strings.TrimSpace(name))
}

func normalizeRoleDefinition(def roleDefinition) roleDefinition {
	def.Name = normalizeSourceRoleName(def.Name)
	def.Permissions = uniqueRolePermissions(def.Permissions)
	return def
}

func validateRoleDefinition(name string, def roleDefinition) error {
	if name == "" || name == "*" || name == "*:*" || strings.ContainsAny(name, " \t\r\n/") {
		return fmt.Errorf("invalid role name %q", name)
	}
	if isV2BuiltinRole(name) {
		return fmt.Errorf("role %q is built in v2 and cannot be redefined", name)
	}
	if def.Level < 0 {
		return fmt.Errorf("role %q level must be >= 0", name)
	}
	return nil
}

func isV1BuiltinRole(name string) bool {
	switch name {
	case "superadmin", "admin", "user", "moderator", "guest":
		return true
	default:
		return false
	}
}

func isV2BuiltinRole(name string) bool {
	switch name {
	case "owner", "admin", "trusted":
		return true
	default:
		return false
	}
}

// roleReportLines 生成按角色分组的导入报告。
//
// mapped：已由 -roles/-role-level 提供定义；
// unmapped：未定义的自定义角色，或与 v2 内置名/通配冲突而无法安全映射。
func roleReportLines(plan *importPlan, defs map[string]roleDefinition) (lines []string, mapped, unmapped int) {
	if plan == nil {
		return nil, 0, 0
	}
	names := make([]string, 0, len(plan.customRoles))
	for name := range plan.customRoles {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		users := usersForRole(plan, name)
		def, defined := defs[name]
		switch {
		case plan.reservedRoles[name]:
			lines = append(lines, fmt.Sprintf(
				"role %s: unmapped (define it in plugins.permission.roles); v2 built-in name or wildcard cannot be imported safely (users: %s)",
				name, strings.Join(users, ", ")))
			unmapped++
		case defined:
			perms := strings.Join(def.Permissions, ", ")
			if perms == "" {
				perms = "(none; level only)"
			}
			lines = append(lines, fmt.Sprintf(
				"role %s: mapped to level %d (permissions: %s; users: %s)",
				name, def.Level, perms, strings.Join(users, ", ")))
			mapped++
		default:
			lines = append(lines, fmt.Sprintf(
				"role %s: unmapped (define it in plugins.permission.roles) (users: %s)",
				name, strings.Join(users, ", ")))
			unmapped++
		}
	}
	return lines, mapped, unmapped
}

func printRoleReport(w io.Writer, plan *importPlan, defs map[string]roleDefinition) (mapped, unmapped int) {
	lines, mapped, unmapped := roleReportLines(plan, defs)
	for _, line := range lines {
		fmt.Fprintln(w, line)
	}
	custom := 0
	if plan != nil {
		custom = len(plan.customRoles)
	}
	fmt.Fprintf(w, "role report: custom=%d mapped=%d unmapped=%d\n", custom, mapped, unmapped)
	return mapped, unmapped
}

func usersForRole(plan *importPlan, name string) []string {
	users := make([]string, 0)
	if plan.reservedRoles[name] {
		for user := range plan.reservedUsers[name] {
			users = append(users, user)
		}
		sort.Strings(users)
		return users
	}
	for user, set := range plan.userRoles {
		if set[name] {
			users = append(users, user)
		}
	}
	sort.Strings(users)
	return users
}

// safeImportedRoleName 拒绝会被权限匹配器或 state key 误用的角色名。
//
// v1 自定义角色名只作为角色分配保存；名称里出现 "*"、空白或 "/" 时
// 不再尝试映射，避免把角色名误当成通配权限。
func safeImportedRoleName(name string) bool {
	if name == "" || name == "*" || name == "*:*" {
		return false
	}
	return !strings.ContainsAny(name, " \t\r\n*/")
}
