// Package replay 实现 #231 的离线回放/影子执行报告。
//
// 它只消费 spool 的历史记录（只读），用账号 Codec 解码后交给 engine.Process，
// 效果进入内存 Recorder 而不是 outbox/sink。报告是机器可读 JSON，可用于
// 生产切换前验证（#171）或插件升级后的行为 diff。
package replay

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
	"github.com/KomeiDiSanXian/remilia/v2/workflow"
)

const (
	// Schema 是回放报告 schema；只增不改。
	Schema = "remilia.replay/v1"
	// DiffSchema 是基线 diff 报告 schema。
	DiffSchema = "remilia.replay-diff/v1"
)

// Report 是一次离线回放的完整结果。
type Report struct {
	Schema      string              `json:"schema"`
	Account     identity.AccountRef `json:"account"`
	From        time.Time           `json:"from,omitzero"`
	To          time.Time           `json:"to,omitzero"`
	GeneratedAt time.Time           `json:"generated_at"`
	// DistributionVersion/FrameworkVersion 记录生成报告的构建版本（#345）；
	// 属于报告元数据，不参与 diff。
	DistributionVersion string `json:"distribution_version,omitempty"`
	FrameworkVersion    string `json:"framework_version,omitempty"`
	// Determinism 是 #441 确定性回放模式元数据；非确定性回放省略。
	Determinism *Determinism `json:"determinism,omitempty"`
	// Nondeterminism 明确列出未录制外部调用、未虚拟化边界与非确定性限制（#441）。
	Nondeterminism []NondeterminismRecord `json:"nondeterminism,omitempty"`
	// ScheduledEffects 是确定性回放期间由虚拟时间触发的定时任务效果（#441）。
	ScheduledEffects []ScheduledEffectRecord `json:"scheduled_effects,omitempty"`
	// Workflow 是工作流插件在 dry-run/离线模式下的计划报告（#440）；未配置
	// workflow 规则时省略，保持既有报告字节兼容。
	Workflow *workflow.Report `json:"workflow,omitempty"`
	Summary  Summary          `json:"summary"`
	Events   []EventRecord    `json:"events"`
}

// Determinism 描述确定性回放模式（#441）。
type Determinism struct {
	Enabled      bool      `json:"enabled"`
	Seed         string    `json:"seed,omitempty"`
	VirtualClock bool      `json:"virtual_clock,omitempty"`
	VirtualStart time.Time `json:"virtual_start,omitzero"`
	VirtualEnd   time.Time `json:"virtual_end,omitzero"`
	Normalized   bool      `json:"normalized,omitempty"`
}

// NondeterminismRecord 描述一个未录制/非确定性交互或虚拟化边界（#441）。
type NondeterminismRecord struct {
	Kind     string `json:"kind"`
	Boundary string `json:"boundary,omitempty"`
	Detail   string `json:"detail,omitempty"`
	Count    int    `json:"count,omitzero"`
}

// ScheduledEffectRecord 是虚拟时间触发的定时任务效果。
type ScheduledEffectRecord struct {
	Seq    int          `json:"seq"`
	At     time.Time    `json:"at"`
	Effect EffectRecord `json:"effect"`
}

// Summary 是回放聚合计数。
type Summary struct {
	// Events 是回放的事件数。
	Events int `json:"events"`
	// Handled 是 engine.Process 返回 nil 的事件数。
	Handled int `json:"handled"`
	// Matched 是至少命中一个 handler 的事件数。
	Matched int `json:"matched"`
	// Errors 是 engine.Process 返回错误（含 panic）的事件数。
	Errors int `json:"errors"`
	// Effects 是记录到的效果总数。
	Effects int `json:"effects"`
	// ScheduledEffects 是虚拟时间触发的定时任务效果数（#441）。
	ScheduledEffects int `json:"scheduled_effects,omitzero"`
	// DurationMS 是回放墙钟耗时（报告元数据，不参与 diff）；确定性模式固定为 0。
	DurationMS int64 `json:"duration_ms"`
}

// EventRecord 是单条事件的处理结果。
type EventRecord struct {
	Seq        uint64            `json:"seq"`
	Receipt    transport.Receipt `json:"receipt"`
	EventID    string            `json:"event_id"`
	DedupKey   string            `json:"dedup_key"`
	Kind       event.Kind        `json:"kind"`
	ChatID     string            `json:"chat_id"`
	UserID     string            `json:"user_id"`
	OccurredAt time.Time         `json:"occurred_at,omitzero"`
	ReceivedAt time.Time         `json:"received_at,omitzero"`
	// Handlers 是按执行顺序去重的 matcher ID。
	Handlers []string `json:"handlers"`
	// Effects 是 handler 产出的效果序列。
	Effects []EffectRecord `json:"effects"`
	// Error 是 engine.Process 返回的错误文本（空表示成功）。
	Error string `json:"error,omitempty"`
	// LatencyMS 是单条事件的墙钟处理耗时（报告元数据，不参与 diff）；
	// 确定性模式固定为 0。
	LatencyMS int64 `json:"latency_ms"`
}

// EffectRecord 是回放期间记录的效果摘要；消息体只保留稳定摘要。
type EffectRecord struct {
	Action        effect.Action `json:"action"`
	ChatID        string        `json:"chat_id"`
	Target        string        `json:"target,omitempty"`
	MessageDigest string        `json:"message_digest"`
	DedupKey      string        `json:"dedup_key"`
}

// MessageDigest 返回消息的稳定摘要：sha256(canonical JSON)。
//
// 使用 internal/jsonx 的确定性编码，确保 map/struct 字段顺序跨运行、跨
// 构建一致；Digest 不包含 Effect 的 ID/Epoch/ShardKey 等运行时字段。
func MessageDigest(msg effect.Message) (string, error) {
	canonical, err := jsonx.Marshal(msg)
	if err != nil {
		return "", fmt.Errorf("replay: encode message: %w", err)
	}
	sum := sha256.Sum256(canonical)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

// EventKey 返回报告中用于基线匹配的稳定键。
func (e EventRecord) EventKey() string {
	if e.Receipt != "" {
		return "receipt:" + string(e.Receipt)
	}
	if e.DedupKey != "" {
		return "dedup:" + e.DedupKey
	}
	return fmt.Sprintf("seq:%d", e.Seq)
}

// Validate 校验报告的最小结构。
func (r Report) Validate() error {
	if r.Schema != Schema {
		return fmt.Errorf("replay: unsupported report schema %q", r.Schema)
	}
	if err := r.Account.Validate(); err != nil {
		return err
	}
	return nil
}

// ParseReport 解析并校验回放报告。
func ParseReport(data []byte) (*Report, error) {
	var r Report
	if err := jsonx.Unmarshal(data, &r); err != nil {
		return nil, fmt.Errorf("replay: decode report: %w", err)
	}
	if err := r.Validate(); err != nil {
		return nil, err
	}
	return &r, nil
}

// MarshalReport 编码回放报告（确定性 JSON）。
func MarshalReport(r *Report) ([]byte, error) {
	if r == nil {
		return nil, errors.New("replay: nil report")
	}
	return jsonx.Marshal(r)
}

// MarshalDiff 编码 diff 报告（确定性 JSON）。
func MarshalDiff(d *DiffReport) ([]byte, error) {
	if d == nil {
		return nil, errors.New("replay: nil diff report")
	}
	return jsonx.Marshal(d)
}

// DiffChangeKind 是 diff 的变更类型。
type DiffChangeKind string

const (
	ChangeEventAdded      DiffChangeKind = "event_added"
	ChangeEventRemoved    DiffChangeKind = "event_removed"
	ChangeEffectAdded     DiffChangeKind = "effect_added"
	ChangeEffectRemoved   DiffChangeKind = "effect_removed"
	ChangeEffectChanged   DiffChangeKind = "effect_changed"
	ChangeHandlersChanged DiffChangeKind = "handlers_changed"
	ChangeErrorChanged    DiffChangeKind = "error_changed"
)

// DiffChange 是一条具体变化。
type DiffChange struct {
	Kind  DiffChangeKind `json:"kind"`
	Index int            `json:"index,omitempty"`

	Before *EffectRecord `json:"before,omitempty"`
	After  *EffectRecord `json:"after,omitempty"`

	BeforeHandlers []string `json:"before_handlers,omitempty"`
	AfterHandlers  []string `json:"after_handlers,omitempty"`

	BeforeError string `json:"before_error,omitempty"`
	AfterError  string `json:"after_error,omitempty"`
}

// EventDiff 是单条事件的变更集合；没有变化的事件不会出现在报告里。
type EventDiff struct {
	Receipt string       `json:"receipt"`
	EventID string       `json:"event_id,omitempty"`
	Changes []DiffChange `json:"changes"`
}

// DiffSummary 是 diff 聚合计数。
type DiffSummary struct {
	BaselineEvents  int `json:"baseline_events"`
	CandidateEvents int `json:"candidate_events"`
	// ChangedEvents 是存在差异的事件数（即 DiffReport.Events 的长度）。
	ChangedEvents   int `json:"changed_events"`
	Added           int `json:"added"`
	Removed         int `json:"removed"`
	EffectsAdded    int `json:"effects_added"`
	EffectsRemoved  int `json:"effects_removed"`
	EffectsChanged  int `json:"effects_changed"`
	HandlersChanged int `json:"handlers_changed"`
	ErrorsChanged   int `json:"errors_changed"`
}

// DiffReport 是基线报告与候选报告的对比结果。
type DiffReport struct {
	Schema      string              `json:"schema"`
	Account     identity.AccountRef `json:"account"`
	From        time.Time           `json:"from,omitzero"`
	To          time.Time           `json:"to,omitzero"`
	GeneratedAt time.Time           `json:"generated_at"`
	Baseline    string              `json:"baseline,omitempty"`
	Candidate   string              `json:"candidate,omitempty"`
	Summary     DiffSummary         `json:"summary"`
	Events      []EventDiff         `json:"events"`
}

// HasChanges 报告 diff 是否发现任何差异。
func (d DiffReport) HasChanges() bool {
	return len(d.Events) > 0
}

// formatWindowBound 把零值时间格式化为 "-" 便于错误提示。
func formatWindowBound(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	return t.UTC().Format(time.RFC3339Nano)
}

// Diff 比较基线与候选报告；baselineLabel/candidateLabel 只用于展示。
func Diff(baseline, candidate *Report, baselineLabel, candidateLabel string, generatedAt time.Time) (*DiffReport, error) {
	if baseline == nil || candidate == nil {
		return nil, errors.New("replay: diff requires two reports")
	}
	if err := baseline.Validate(); err != nil {
		return nil, err
	}
	if err := candidate.Validate(); err != nil {
		return nil, err
	}
	// #345：不同账号或不同时间窗口的报告不可比较，否则会把错误账号的基线
	// 误报为“无变化”。
	if baseline.Account != candidate.Account {
		return nil, fmt.Errorf("replay: diff account mismatch: baseline=%s candidate=%s",
			baseline.Account.Key(), candidate.Account.Key())
	}
	if !baseline.From.Equal(candidate.From) || !baseline.To.Equal(candidate.To) {
		return nil, fmt.Errorf("replay: diff window mismatch: baseline=[%s,%s] candidate=[%s,%s]",
			formatWindowBound(baseline.From), formatWindowBound(baseline.To),
			formatWindowBound(candidate.From), formatWindowBound(candidate.To))
	}
	d := &DiffReport{
		Schema:      DiffSchema,
		Account:     candidate.Account,
		From:        candidate.From,
		To:          candidate.To,
		GeneratedAt: generatedAt.UTC(),
		Baseline:    baselineLabel,
		Candidate:   candidateLabel,
		Events:      []EventDiff{},
		Summary: DiffSummary{
			BaselineEvents:  len(baseline.Events),
			CandidateEvents: len(candidate.Events),
		},
	}
	baseByKey := make(map[string]EventRecord, len(baseline.Events))
	for _, ev := range baseline.Events {
		baseByKey[ev.EventKey()] = ev
	}
	candByKey := make(map[string]EventRecord, len(candidate.Events))
	order := make([]string, 0, len(candidate.Events))
	for _, ev := range candidate.Events {
		key := ev.EventKey()
		candByKey[key] = ev
		order = append(order, key)
	}
	seen := make(map[string]bool, len(order))
	appendDiff := func(key string, changes []DiffChange) {
		if len(changes) == 0 {
			return
		}
		ev, ok := candByKey[key]
		if !ok {
			ev = baseByKey[key]
		}
		d.Events = append(d.Events, EventDiff{Receipt: string(ev.Receipt), EventID: ev.EventID, Changes: changes})
		for _, c := range changes {
			switch c.Kind {
			case ChangeEventAdded:
				d.Summary.Added++
			case ChangeEventRemoved:
				d.Summary.Removed++
			case ChangeEffectAdded:
				d.Summary.EffectsAdded++
			case ChangeEffectRemoved:
				d.Summary.EffectsRemoved++
			case ChangeEffectChanged:
				d.Summary.EffectsChanged++
			case ChangeHandlersChanged:
				d.Summary.HandlersChanged++
			case ChangeErrorChanged:
				d.Summary.ErrorsChanged++
			}
		}
	}
	for _, key := range order {
		seen[key] = true
		cand := candByKey[key]
		base, ok := baseByKey[key]
		if !ok {
			appendDiff(key, []DiffChange{{Kind: ChangeEventAdded}})
			continue
		}
		appendDiff(key, diffEvent(base, cand))
	}
	// 只在基线里出现的事件（按基线顺序输出）。
	for _, ev := range baseline.Events {
		key := ev.EventKey()
		if seen[key] {
			continue
		}
		seen[key] = true
		appendDiff(key, []DiffChange{{Kind: ChangeEventRemoved}})
	}
	d.Summary.ChangedEvents = len(d.Events)
	return d, nil
}

func diffEvent(base, cand EventRecord) []DiffChange {
	var changes []DiffChange
	if !equalStrings(sortedCopy(base.Handlers), sortedCopy(cand.Handlers)) {
		changes = append(changes, DiffChange{
			Kind:           ChangeHandlersChanged,
			BeforeHandlers: sortedCopy(base.Handlers),
			AfterHandlers:  sortedCopy(cand.Handlers),
		})
	}
	n := max(len(cand.Effects), len(base.Effects))
	for i := range n {
		switch {
		case i >= len(base.Effects):
			after := cand.Effects[i]
			changes = append(changes, DiffChange{Kind: ChangeEffectAdded, Index: i, After: &after})
		case i >= len(cand.Effects):
			before := base.Effects[i]
			changes = append(changes, DiffChange{Kind: ChangeEffectRemoved, Index: i, Before: &before})
		case !equalEffect(base.Effects[i], cand.Effects[i]):
			before, after := base.Effects[i], cand.Effects[i]
			changes = append(changes, DiffChange{Kind: ChangeEffectChanged, Index: i, Before: &before, After: &after})
		}
	}
	if base.Error != cand.Error {
		changes = append(changes, DiffChange{Kind: ChangeErrorChanged, BeforeError: base.Error, AfterError: cand.Error})
	}
	return changes
}

func equalEffect(a, b EffectRecord) bool {
	return a.Action == b.Action &&
		a.ChatID == b.ChatID &&
		a.Target == b.Target &&
		a.MessageDigest == b.MessageDigest &&
		a.DedupKey == b.DedupKey
}

func sortedCopy(in []string) []string {
	out := append([]string(nil), in...)
	sort.Strings(out)
	return out
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
