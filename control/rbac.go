package control

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

// Role 是 admin API 的访问角色（#187）。
//
// 角色按能力单调递增排列：viewer < operator < owner。写端点默认要求
// operator，破坏性更强或影响节点级配置的端点显式要求 owner。
type Role string

const (
	// RoleViewer 只能读取账号/租约/分片/审计/指标。
	RoleViewer Role = "viewer"
	// RoleOperator 可以 reload/enable/disable 插件、cancel FSM、run/cancel 任务、drain 账号。
	RoleOperator Role = "operator"
	// RoleOwner 拥有全部权限（包括配置热重载与持久化配置写入）。
	RoleOwner Role = "owner"
)

// ParseRole 解析配置里的角色名；空值视为 viewer。
func ParseRole(raw string) (Role, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "":
		return RoleViewer, nil
	case string(RoleViewer):
		return RoleViewer, nil
	case string(RoleOperator):
		return RoleOperator, nil
	case string(RoleOwner):
		return RoleOwner, nil
	default:
		return "", fmt.Errorf("control: unsupported admin role %q (viewer|operator|owner)", raw)
	}
}

// Valid 报告角色是否已定义。
func (r Role) Valid() bool {
	switch r {
	case RoleViewer, RoleOperator, RoleOwner:
		return true
	default:
		return false
	}
}

// rank 返回角色的能力序号；未知角色低于 viewer。
func (r Role) rank() int {
	switch r {
	case RoleViewer:
		return 1
	case RoleOperator:
		return 2
	case RoleOwner:
		return 3
	default:
		return 0
	}
}

// Allows 报告当前角色是否满足 required。
func (r Role) Allows(required Role) bool {
	return r.rank() > 0 && r.rank() >= required.rank()
}

// String 返回配置/审计中使用的角色名。
func (r Role) String() string { return string(r) }

// TokenRule 是一条命名 token 规则（#187）。
//
// Name 只用于审计/日志，Token 永远不进入响应或日志。Role 为空时按 viewer 处理；
// 旧的 admin.token 会被规范化为 Name="admin"、Role=owner 的规则。
type TokenRule struct {
	Name  string `json:"name"`
	Token string `json:"-"`
	Role  Role   `json:"role"`
}

// Actor 是本次请求的鉴权主体。
type Actor struct {
	Name   string `json:"name"`
	Role   Role   `json:"role"`
	Source string `json:"source"` // token | loopback
}

type actorContextKey struct{}

// WithActor 把鉴权主体写入请求上下文。
func WithActor(ctx context.Context, actor Actor) context.Context {
	return context.WithValue(ctx, actorContextKey{}, actor)
}

// ActorFromContext 读取请求上下文中的鉴权主体。
func ActorFromContext(ctx context.Context) (Actor, bool) {
	actor, ok := ctx.Value(actorContextKey{}).(Actor)
	return actor, ok
}

// NormalizeTokenRules 校验并合并 token 规则；配置层与 control.New 共用同一套
// 校验，保证 --check 能在启动前发现空 token、重复名称/密钥和非法角色。
func NormalizeTokenRules(legacy string, extra []TokenRule) ([]TokenRule, error) {
	return normalizeTokenRules(legacy, extra)
}

// normalizeTokenRules 把旧 Token 与 Tokens 合并成唯一规则表。
//
// 旧 Token 等价于一个 owner 规则（Name="admin"）。重复的名称或 token 值会让
// 审计归属和角色判定产生歧义，因此直接拒绝。
func normalizeTokenRules(legacy string, extra []TokenRule) ([]TokenRule, error) {
	out := make([]TokenRule, 0, len(extra)+1)
	names := make(map[string]struct{}, len(extra)+1)
	tokens := make(map[[32]byte]string, len(extra)+1)

	add := func(rule TokenRule) error {
		rule.Name = strings.TrimSpace(rule.Name)
		rule.Token = strings.TrimSpace(rule.Token)
		if rule.Name == "" {
			return errors.New("control: admin token rule requires a name")
		}
		if rule.Token == "" {
			return fmt.Errorf("control: admin token %q is empty", rule.Name)
		}
		if strings.ContainsAny(rule.Token, " \t\r\n") {
			return fmt.Errorf("control: admin token %q contains whitespace", rule.Name)
		}
		role, err := ParseRole(string(rule.Role))
		if err != nil {
			return fmt.Errorf("control: admin token %q: %w", rule.Name, err)
		}
		rule.Role = role
		key := strings.ToLower(rule.Name)
		if _, exists := names[key]; exists {
			return fmt.Errorf("control: duplicate admin token name %q", rule.Name)
		}
		hash := sha256.Sum256([]byte(rule.Token))
		if other, exists := tokens[hash]; exists {
			return fmt.Errorf("control: admin tokens %q and %q share the same secret", other, rule.Name)
		}
		names[key] = struct{}{}
		tokens[hash] = rule.Name
		out = append(out, rule)
		return nil
	}

	if strings.TrimSpace(legacy) != "" {
		if err := add(TokenRule{Name: "admin", Token: legacy, Role: RoleOwner}); err != nil {
			return nil, err
		}
	}
	for _, rule := range extra {
		if err := add(rule); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// identify 解析 Authorization: Bearer <token>。
//
// 先对 token 做 SHA-256 再比较，避免长度差异泄露信息；所有规则都会遍历
// （命中后仍继续比较），匹配本身由 subtle.ConstantTimeCompare 完成。
func (s *Server) identify(r *http.Request) (Actor, bool) {
	raw := bearerToken(r.Header.Get("Authorization"))
	if raw == "" {
		return Actor{}, false
	}
	got := sha256.Sum256([]byte(raw))
	matched := -1
	for i, rule := range s.tokens {
		want := sha256.Sum256([]byte(rule.Token))
		if subtle.ConstantTimeCompare(got[:], want[:]) == 1 && matched < 0 {
			matched = i
		}
	}
	if matched < 0 {
		return Actor{}, false
	}
	rule := s.tokens[matched]
	return Actor{Name: rule.Name, Role: rule.Role, Source: "token"}, true
}

// bearerToken 提取 Bearer token；scheme 大小写不敏感。
func bearerToken(header string) string {
	scheme, token, ok := strings.Cut(strings.TrimSpace(header), " ")
	if !ok || !strings.EqualFold(strings.TrimSpace(scheme), "Bearer") {
		return ""
	}
	return strings.TrimSpace(token)
}

// isReadMethod 报告请求是否属于只读方法。
func isReadMethod(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return true
	default:
		return false
	}
}
