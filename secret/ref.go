// Package secret 提供配置密钥引用、Provider 抽象、解析器与脱敏原语（#429）。
//
// 引用语法：secret:<provider>/<name>[@<version>]。
//   - provider 为内置 env/file 或配置的外部 provider（如 vault）；
//   - name 支持用 / 分隔的层级路径，但禁止空段、"."、".." 与控制字符；
//   - version 可选，用于密钥轮换重叠期；具体映射由 provider 决定。
package secret

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// Prefix 是密钥引用的固定前缀。
const Prefix = "secret:"

var (
	reProvider = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)
	reVersion  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
)

// ErrMalformedRef 表示引用语法非法。
var ErrMalformedRef = errors.New("secret: malformed reference")

// Ref 是解析后的配置密钥引用；不包含密钥值。
type Ref struct {
	Provider string
	Name     string
	Version  string
}

// IsRef 报告字符串是否使用 secret: 引用前缀。
func IsRef(raw string) bool { return strings.HasPrefix(raw, Prefix) }

// IsRefCandidate 报告去除首尾空白后是否看起来像引用；用于拒绝带空白前缀的畸形引用。
func IsRefCandidate(raw string) bool { return strings.HasPrefix(strings.TrimSpace(raw), Prefix) }

// ParseRef 解析 secret:<provider>/<name>[@<version>]。
//
// 错误信息不包含原始字符串，避免畸形引用意外携带敏感内容。
func ParseRef(raw string) (Ref, error) {
	if !strings.HasPrefix(raw, Prefix) {
		return Ref{}, fmt.Errorf("%w: missing %q prefix", ErrMalformedRef, Prefix)
	}
	rest := strings.TrimPrefix(raw, Prefix)
	if rest == "" || strings.ContainsAny(rest, " \t\r\n") || hasControl(rest) {
		return Ref{}, fmt.Errorf("%w: reference contains empty or whitespace/control characters", ErrMalformedRef)
	}
	slash := strings.IndexByte(rest, '/')
	if slash <= 0 {
		return Ref{}, fmt.Errorf("%w: provider and name are required (secret:<provider>/<name>[@<version>])", ErrMalformedRef)
	}
	provider := rest[:slash]
	if !reProvider.MatchString(provider) {
		return Ref{}, fmt.Errorf("%w: invalid provider name", ErrMalformedRef)
	}
	tail := rest[slash+1:]
	if tail == "" {
		return Ref{}, fmt.Errorf("%w: name is required", ErrMalformedRef)
	}
	name := tail
	version := ""
	if at := strings.LastIndexByte(tail, '@'); at >= 0 {
		name = tail[:at]
		version = tail[at+1:]
		if version == "" || !reVersion.MatchString(version) {
			return Ref{}, fmt.Errorf("%w: invalid version", ErrMalformedRef)
		}
	}
	if err := validateRefName(name); err != nil {
		return Ref{}, err
	}
	return Ref{Provider: provider, Name: name, Version: version}, nil
}

func validateRefName(name string) error {
	if name == "" || len(name) > 256 {
		return fmt.Errorf("%w: name must be 1..256 bytes", ErrMalformedRef)
	}
	if strings.HasPrefix(name, "/") || strings.HasSuffix(name, "/") {
		return fmt.Errorf("%w: name must not start or end with '/'", ErrMalformedRef)
	}
	for segment := range strings.SplitSeq(name, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return fmt.Errorf("%w: empty or relative name segment", ErrMalformedRef)
		}
		for i := 0; i < len(segment); i++ {
			c := segment[i]
			if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
				c == '.' || c == '_' || c == '-' {
				continue
			}
			return fmt.Errorf("%w: invalid character in name", ErrMalformedRef)
		}
	}
	return nil
}

func hasControl(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}

// String 返回规范化引用文本（不含密钥值）。
func (r Ref) String() string {
	out := Prefix + r.Provider + "/" + r.Name
	if r.Version != "" {
		out += "@" + r.Version
	}
	return out
}

// Key 返回用于解析缓存与元数据的规范键。
func (r Ref) Key() string { return r.String() }

// Validate 校验引用字段。
func (r Ref) Validate() error {
	if !reProvider.MatchString(r.Provider) {
		return fmt.Errorf("%w: invalid provider name", ErrMalformedRef)
	}
	if err := validateRefName(r.Name); err != nil {
		return err
	}
	if r.Version != "" && !reVersion.MatchString(r.Version) {
		return fmt.Errorf("%w: invalid version", ErrMalformedRef)
	}
	return nil
}
