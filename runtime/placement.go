package runtime

import (
	"errors"
	"fmt"
	"slices"
	"sort"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
)

// placement 的 skip 原因，写入 AccountStatus.Placement 与日志（#236）。
const (
	PlacementReasonAffinity     = "affinity"
	PlacementReasonAntiAffinity = "anti_affinity"
	PlacementReasonCapacity     = "capacity"
)

// PlacementPolicy 决定本节点参与哪些账号的租约竞争（#236）。
//
// 语义：
//   - NodeLabels 是本节点的标签池（如 zone=edge-a）；只用于匹配，不单独限制账号。
//   - AccountLabels 按账号 key（tenant/platform/account）提供账号标签。
//   - Affinity 中的所有 selector 都必须匹配；AntiAffinity 中任意一个匹配即拒绝。
//   - 一个 selector 内的字段是 AND：tenants/platforms/accounts 命中其一即可，
//     match_node_labels 与 match_account_labels 的每个键都必须存在且相等。
//   - 空 selector 匹配一切；用它做 anti-affinity 会拒绝全部账号，配置校验应拦住。
//   - Capacity > 0 时，本节点最多放置该数量的账号；已持有的账号不受影响，
//     也不会被驱逐。容量是“参与竞争的软上限”，不是强一致性配额。
//
// 零值 PlacementPolicy 允许所有账号。被策略跳过的账号只跳过、不报错，
// 由 OnPlacementSkip 记录日志，并在 AccountStatus.Placement 中可见。
type PlacementPolicy struct {
	NodeLabels map[string]string `json:"node_labels,omitempty"`
	// Capacity 是本节点最多放置的账号数；0 表示不限制。
	Capacity int `json:"capacity,omitempty"`
	// AccountLabels 是账号标签，key 为 tenant/platform/account。
	AccountLabels map[string]map[string]string `json:"account_labels,omitempty"`
	// Affinity 是必须全部匹配的 selector。
	Affinity []PlacementSelector `json:"affinity,omitempty"`
	// AntiAffinity 是任意一个匹配就拒绝的 selector。
	AntiAffinity []PlacementSelector `json:"anti_affinity,omitempty"`
}

// PlacementSelector 是一个账号/节点标签选择器。
type PlacementSelector struct {
	Tenants   []string `json:"tenants,omitempty"`
	Platforms []string `json:"platforms,omitempty"`
	// Accounts 是 tenant/platform/account 形式的账号 key 列表。
	Accounts           []string          `json:"accounts,omitempty"`
	MatchNodeLabels    map[string]string `json:"match_node_labels,omitempty"`
	MatchAccountLabels map[string]string `json:"match_account_labels,omitempty"`
}

// PlacementDecision 是单个账号的放置判定。
type PlacementDecision struct {
	Allowed bool   `json:"allowed"`
	Reason  string `json:"reason,omitempty"`
}

// PlacementSkip 记录一个被放置策略跳过的账号。
type PlacementSkip struct {
	Account identity.AccountRef `json:"account"`
	Reason  string              `json:"reason"`
}

// PlacementStatus 是 admin/metrics 可见的账号放置状态。
type PlacementStatus struct {
	Allowed bool              `json:"allowed"`
	Reason  string            `json:"reason,omitempty"`
	Labels  map[string]string `json:"labels,omitempty"`
}

// Empty 报告策略是否允许所有账号。
func (p PlacementPolicy) Empty() bool {
	return len(p.Affinity) == 0 && len(p.AntiAffinity) == 0 && p.Capacity <= 0
}

// Validate 校验运行时 placement 策略（#430 热重载/再平衡使用）。
func (p PlacementPolicy) Validate() error {
	if p.Capacity < 0 {
		return errors.New("runtime: placement capacity must be >= 0")
	}
	for _, group := range []struct {
		name      string
		selectors []PlacementSelector
	}{
		{"affinity", p.Affinity},
		{"anti_affinity", p.AntiAffinity},
	} {
		for i, selector := range group.selectors {
			if len(selector.Tenants) == 0 && len(selector.Platforms) == 0 && len(selector.Accounts) == 0 &&
				len(selector.MatchNodeLabels) == 0 && len(selector.MatchAccountLabels) == 0 {
				return fmt.Errorf("runtime: placement.%s[%d] is empty; an empty selector matches every account", group.name, i)
			}
		}
	}
	return nil
}

// Labels 返回账号标签；没有配置时返回 nil。
func (p PlacementPolicy) Labels(account identity.AccountRef) map[string]string {
	return p.AccountLabels[account.Key()]
}

// Decide 判定单个账号是否允许在本节点参与租约竞争。
func (p PlacementPolicy) Decide(account identity.AccountRef) PlacementDecision {
	labels := p.Labels(account)
	for _, selector := range p.AntiAffinity {
		if selector.Matches(account, p.NodeLabels, labels) {
			return PlacementDecision{Allowed: false, Reason: PlacementReasonAntiAffinity}
		}
	}
	for _, selector := range p.Affinity {
		if !selector.Matches(account, p.NodeLabels, labels) {
			return PlacementDecision{Allowed: false, Reason: PlacementReasonAffinity}
		}
	}
	return PlacementDecision{Allowed: true}
}

// Status 返回账号的放置视图，供 AccountStatus 使用。
func (p PlacementPolicy) Status(account identity.AccountRef) PlacementStatus {
	decision := p.Decide(account)
	return PlacementStatus{
		Allowed: decision.Allowed,
		Reason:  decision.Reason,
		Labels:  p.Labels(account),
	}
}

// Matches 报告账号是否命中 selector；空 selector 匹配一切。
func (s PlacementSelector) Matches(account identity.AccountRef, nodeLabels, accountLabels map[string]string) bool {
	if len(s.Tenants) > 0 && !containsString(s.Tenants, account.Tenant) {
		return false
	}
	if len(s.Platforms) > 0 && !containsString(s.Platforms, account.Platform) {
		return false
	}
	if len(s.Accounts) > 0 && !containsString(s.Accounts, account.Key()) {
		return false
	}
	if !labelsMatch(s.MatchNodeLabels, nodeLabels) {
		return false
	}
	return labelsMatch(s.MatchAccountLabels, accountLabels)
}

// Select 对候选账号应用放置策略与容量上限，返回允许的账号与被跳过的原因。
//
// owned 中的账号即使策略不再匹配也保持 selected（放置策略不驱逐正在运行的
// 账号），并占用容量；新账号按 key 排序后依次填充剩余容量。这样同一组候选
// 在多次 Reconcile 中结果稳定。
func (p PlacementPolicy) Select(accounts []identity.AccountRef, owned map[string]bool) ([]identity.AccountRef, []PlacementSkip) {
	sorted := append([]identity.AccountRef(nil), accounts...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Key() < sorted[j].Key() })

	selected := make([]identity.AccountRef, 0, len(sorted))
	var skipped []PlacementSkip
	used := 0
	for _, account := range sorted {
		key := account.Key()
		if owned[key] {
			selected = append(selected, account)
			used++
		}
	}
	for _, account := range sorted {
		key := account.Key()
		if owned[key] {
			continue
		}
		if decision := p.Decide(account); !decision.Allowed {
			skipped = append(skipped, PlacementSkip{Account: account, Reason: decision.Reason})
			continue
		}
		if p.Capacity > 0 && used >= p.Capacity {
			skipped = append(skipped, PlacementSkip{Account: account, Reason: PlacementReasonCapacity})
			continue
		}
		selected = append(selected, account)
		used++
	}
	sort.Slice(selected, func(i, j int) bool { return selected[i].Key() < selected[j].Key() })
	return selected, skipped
}

// labelsMatch 要求 required 中的每个键在 labels 中都存在且相等。
// nil/空 required 视为匹配。
func labelsMatch(required, labels map[string]string) bool {
	for key, want := range required {
		got, ok := labels[key]
		if !ok || got != want {
			return false
		}
	}
	return true
}

func containsString(values []string, want string) bool {
	return slices.Contains(values, want)
}
