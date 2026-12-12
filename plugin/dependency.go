package plugin

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// Version 是一个语义化版本（兼容 semver 2.0.0 的比较规则）。
//
// 解析比 semver 宽松：允许 1~3 段数字（"2"、"2.1"、"2.1.0"）、允许可选的
// "v" 前缀与构建元数据（构建元数据不参与比较）。比较遵循 semver 优先级：
// 主/次/修订号逐段比较，预发布版本小于同号正式版，数字标识小于字母标识。
type Version struct {
	Major uint64
	Minor uint64
	Patch uint64
	// Pre 是预发布标识（如 "rc.1"），空表示正式版。
	Pre []string

	precision int // 原始版本写出的数字段数（1~3），供 ^ / ~ 计算上界
}

// ParseVersion 解析语义化版本。
func ParseVersion(s string) (Version, error) {
	raw := strings.TrimSpace(s)
	if raw == "" {
		return Version{}, errors.New("empty version")
	}
	if raw[0] == 'v' || raw[0] == 'V' {
		raw = raw[1:]
	}
	if i := strings.IndexByte(raw, '+'); i >= 0 {
		raw = raw[:i]
	}
	var pre string
	hasPre := false
	if i := strings.IndexByte(raw, '-'); i >= 0 {
		pre, hasPre = raw[i+1:], true
		raw = raw[:i]
	}
	parts := strings.Split(raw, ".")
	if len(parts) == 0 || len(parts) > 3 {
		return Version{}, fmt.Errorf("invalid version %q: want 1-3 dot-separated numbers", s)
	}
	var nums [3]uint64
	for i, part := range parts {
		if part == "" {
			return Version{}, fmt.Errorf("invalid version %q: empty numeric segment", s)
		}
		n, err := strconv.ParseUint(part, 10, 64)
		if err != nil {
			return Version{}, fmt.Errorf("invalid version %q: %q is not a number", s, part)
		}
		nums[i] = n
	}
	v := Version{Major: nums[0], Minor: nums[1], Patch: nums[2], precision: len(parts)}
	if hasPre {
		if pre == "" {
			return Version{}, fmt.Errorf("invalid version %q: empty pre-release identifier", s)
		}
		v.Pre = strings.Split(pre, ".")
		if slices.Contains(v.Pre, "") {
			return Version{}, fmt.Errorf("invalid version %q: empty pre-release identifier", s)
		}
	}
	return v, nil
}

// String 返回规范化的版本文本。
func (v Version) String() string {
	out := strconv.FormatUint(v.Major, 10) + "." + strconv.FormatUint(v.Minor, 10) + "." + strconv.FormatUint(v.Patch, 10)
	if len(v.Pre) > 0 {
		out += "-" + strings.Join(v.Pre, ".")
	}
	return out
}

// Compare 返回 -1、0、1，语义同 strings.Compare。
func (v Version) Compare(other Version) int {
	if c := compareUint(v.Major, other.Major); c != 0 {
		return c
	}
	if c := compareUint(v.Minor, other.Minor); c != 0 {
		return c
	}
	if c := compareUint(v.Patch, other.Patch); c != 0 {
		return c
	}
	return comparePrerelease(v.Pre, other.Pre)
}

func compareUint(a, b uint64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	default:
		return 0
	}
}

// comparePrerelease 比较预发布段：正式版大于任何预发布版；数字标识小于字母标识。
func comparePrerelease(a, b []string) int {
	switch {
	case len(a) == 0 && len(b) == 0:
		return 0
	case len(a) == 0:
		return 1
	case len(b) == 0:
		return -1
	}
	for i := 0; i < len(a) && i < len(b); i++ {
		aNum, bNum := isNumericIdent(a[i]), isNumericIdent(b[i])
		switch {
		case aNum && bNum:
			if c := compareNumericIdent(a[i], b[i]); c != 0 {
				return c
			}
		case aNum:
			return -1
		case bNum:
			return 1
		default:
			if c := strings.Compare(a[i], b[i]); c != 0 {
				return c
			}
		}
	}
	switch {
	case len(a) < len(b):
		return -1
	case len(a) > len(b):
		return 1
	default:
		return 0
	}
}

func isNumericIdent(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// compareNumericIdent 按数值比较数字标识，避免超长数字溢出。
func compareNumericIdent(a, b string) int {
	a = strings.TrimLeft(a, "0")
	b = strings.TrimLeft(b, "0")
	if len(a) != len(b) {
		if len(a) < len(b) {
			return -1
		}
		return 1
	}
	return strings.Compare(a, b)
}

// Constraint 是一条版本约束（操作符 + 版本）。
type Constraint struct {
	// Op 是 "="、">"、">="、"<"、"<=" 或 "!="。
	Op      string
	Version Version
}

// String 返回约束文本。
func (c Constraint) String() string { return c.Op + c.Version.String() }

func (c Constraint) match(v Version) bool {
	cmp := v.Compare(c.Version)
	switch c.Op {
	case "=", "==":
		return cmp == 0
	case "!=":
		return cmp != 0
	case ">":
		return cmp > 0
	case ">=":
		return cmp >= 0
	case "<":
		return cmp < 0
	case "<=":
		return cmp <= 0
	default:
		return false
	}
}

const (
	depVersionSeps = "@"
	// dependencyNameChars 允许的插件名字符（与 builtin 命名习惯一致）。
	dependencyNameChars = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_.-"
)

// Dependency 是插件依赖声明：插件名 + 可选版本约束。
//
// 声明语法：
//
//	"permission"            // 任意版本
//	"permission@2.1.0"      // 精确等于
//	"permission@>=2.1.0"    // 比较运算
//	"permission@^2.1.0"     // 兼容上界：>=2.1.0 <3.0.0
//	"permission@~2.1.0"     // 修订级上界：>=2.1.0 <2.2.0
//	"permission@>=2.0.0,<3.0.0" // 逗号分隔表示同时满足
type Dependency struct {
	// Name 是依赖的插件名。
	Name string

	constraints    []Constraint
	constraintText string
}

// ParseDependency 解析 "name[@constraint]" 形式的依赖声明。
func ParseDependency(spec string) (Dependency, error) {
	raw := strings.TrimSpace(spec)
	if raw == "" {
		return Dependency{}, errors.New("plugin: empty dependency")
	}
	name, constraintText, hasConstraint := strings.Cut(raw, depVersionSeps)
	name = strings.TrimSpace(name)
	if name == "" {
		return Dependency{}, fmt.Errorf("plugin: dependency %q has an empty name", raw)
	}
	if err := validateDependencyName(name); err != nil {
		return Dependency{}, err
	}
	dep := Dependency{Name: name}
	if !hasConstraint {
		return dep, nil
	}
	constraintText = strings.TrimSpace(constraintText)
	if constraintText == "" {
		return Dependency{}, fmt.Errorf("plugin: dependency %q has an empty version constraint", raw)
	}
	for part := range strings.SplitSeq(constraintText, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			return Dependency{}, fmt.Errorf("plugin: dependency %q has an empty version constraint", raw)
		}
		constraints, err := parseConstraint(part)
		if err != nil {
			return Dependency{}, fmt.Errorf("plugin: dependency %q: %w", raw, err)
		}
		dep.constraints = append(dep.constraints, constraints...)
	}
	dep.constraintText = constraintText
	return dep, nil
}

func validateDependencyName(name string) error {
	for _, r := range name {
		if !strings.ContainsRune(dependencyNameChars, r) {
			return fmt.Errorf("plugin: dependency name %q contains invalid character %q", name, r)
		}
	}
	return nil
}

func parseConstraint(text string) ([]Constraint, error) {
	op := "="
	for _, candidate := range []string{">=", "<=", "==", "!=", ">", "<", "=", "^", "~"} {
		if strings.HasPrefix(text, candidate) {
			op = candidate
			text = strings.TrimSpace(text[len(candidate):])
			break
		}
	}
	if text == "" {
		return nil, errors.New("missing version in constraint")
	}
	v, err := ParseVersion(text)
	if err != nil {
		return nil, err
	}
	switch op {
	case "==":
		return []Constraint{{Op: "=", Version: v}}, nil
	case "^":
		return []Constraint{{Op: ">=", Version: v}, {Op: "<", Version: caretUpper(v)}}, nil
	case "~":
		return []Constraint{{Op: ">=", Version: v}, {Op: "<", Version: tildeUpper(v)}}, nil
	default:
		return []Constraint{{Op: op, Version: v}}, nil
	}
}

// caretUpper 计算 ^ 约束的上界（不含）。
func caretUpper(v Version) Version {
	switch {
	case v.precision == 1, v.Major > 0:
		return Version{Major: v.Major + 1}
	case v.precision == 2, v.Minor > 0:
		return Version{Minor: v.Minor + 1}
	default:
		return Version{Patch: v.Patch + 1}
	}
}

// tildeUpper 计算 ~ 约束的上界（不含）。
func tildeUpper(v Version) Version {
	if v.precision == 1 {
		return Version{Major: v.Major + 1}
	}
	return Version{Major: v.Major, Minor: v.Minor + 1}
}

// String 返回规范化后的依赖声明（用于错误信息与日志）。
func (d Dependency) String() string {
	if d.constraintText == "" {
		return d.Name
	}
	return d.Name + depVersionSeps + d.constraintText
}

// Constraints 返回展开后的版本约束（^ / ~ 已展开为两条比较）。
func (d Dependency) Constraints() []Constraint {
	return append([]Constraint(nil), d.constraints...)
}

// Matches 报告版本是否满足全部约束。
func (d Dependency) Matches(v Version) bool {
	for _, c := range d.constraints {
		if !c.match(v) {
			return false
		}
	}
	return true
}

// SatisfiedBy 校验一个版本字符串是否满足依赖约束；无约束时总是满足。
func (d Dependency) SatisfiedBy(version string) error {
	if len(d.constraints) == 0 {
		return nil
	}
	if strings.TrimSpace(version) == "" {
		return fmt.Errorf("plugin %q has no version, want %q", d.Name, d.constraintText)
	}
	v, err := ParseVersion(version)
	if err != nil {
		return fmt.Errorf("plugin %q: %w", d.Name, err)
	}
	if !d.Matches(v) {
		return fmt.Errorf("plugin %q version %s does not satisfy %q", d.Name, version, d.constraintText)
	}
	return nil
}

// parseDependencyList 解析依赖声明列表，并拒绝重名与必选/可选重复。
func parseDependencyList(required, optional []string) ([]Dependency, []Dependency, error) {
	req, err := parseDependencies(required)
	if err != nil {
		return nil, nil, err
	}
	opt, err := parseDependencies(optional)
	if err != nil {
		return nil, nil, err
	}
	seen := make(map[string]bool, len(req))
	for _, dep := range req {
		if seen[dep.Name] {
			return nil, nil, fmt.Errorf("plugin: duplicate dependency %q", dep.Name)
		}
		seen[dep.Name] = true
	}
	for _, dep := range opt {
		if seen[dep.Name] {
			return nil, nil, fmt.Errorf("plugin: dependency %q is declared both required and optional", dep.Name)
		}
		seen[dep.Name] = true
	}
	return req, opt, nil
}

func parseDependencies(specs []string) ([]Dependency, error) {
	if len(specs) == 0 {
		return nil, nil
	}
	out := make([]Dependency, 0, len(specs))
	for _, spec := range specs {
		dep, err := ParseDependency(spec)
		if err != nil {
			return nil, err
		}
		out = append(out, dep)
	}
	return out, nil
}

// manifestDeps 是 Manifest 依赖声明解析后的缓存。
type manifestDeps struct {
	required []Dependency
	optional []Dependency
}

func (d manifestDeps) all() []Dependency {
	out := make([]Dependency, 0, len(d.required)+len(d.optional))
	out = append(out, d.required...)
	out = append(out, d.optional...)
	return out
}
