// Package workflow 提供 v2 的声明式自动化规则引擎。
//
// 该包是框架级公共 API：负责版本化规则文档的严格校验、受限模板与表达式求值、
// 条件/动作执行、隔离的 dry-run 计划、状态预览、审计/指标统计与热替换语义。
// 内置插件 builtin/workflow 负责把引擎接入 engine.Host、scheduler、state、
// 插件生命周期与配置校验。
//
// 安全边界：
//   - 不支持任意脚本/反射/文件系统/环境变量访问；模板和表达式只能使用
//     显式白名单中的确定性纯函数；
//   - 配置校验严格拒绝未知字段/类型/动作并按路径报告错误；
//   - 秘密只通过 secret://<name> 引用在 HTTP 头发送边界解析，不进入模板数据、
//     审计、日志、指标或 dry-run 报告；
//   - 所有规则执行受文档/规则/动作大小、动作数量、并发、超时、步数与输出
//     大小限制约束。
package workflow

import (
	"context"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
)

// 版本与协议常量。规则文档 schema 只增不改；不支持的版本必须拒绝。
const (
	// SchemaVersion 是当前支持的规则文档版本。
	SchemaVersion = 1
	// DocumentSchema 是文档 schema 标识。
	DocumentSchema = "remilia.workflow/v1"
	// PlanSchema 是单事件计划 schema 标识。
	PlanSchema = "remilia.workflow.plan/v1"
	// ReportSchema 是 dry-run/回放报告 schema 标识。
	ReportSchema = "remilia.workflow.report/v1"
	// DefaultNamespace 是工作流持久状态的通用 namespace；实际键带版本前缀。
	DefaultNamespace = "workflow"
	// DedupNamespace 是 middleware.Dedup 使用的事件幂等 namespace。
	DedupNamespace = "workflow-dedup"
	// ServiceAIService 是可选 AI 服务在 plugin.Context.Services 中的键。
	ServiceAIService = "ai"
	// ServiceEgress 是可选出口发布器在 plugin.Context.Services 中的键。
	ServiceEgress = "egress"
)

// 支持的触发器、条件与动作类型。
const (
	TriggerEvent     = "event"
	TriggerCommand   = "command"
	TriggerTimer     = "timer"
	TriggerConnector = "connector"

	ConditionPlatform   = "platform"
	ConditionChat       = "chat"
	ConditionUser       = "user"
	ConditionRole       = "role"
	ConditionPermission = "permission"
	ConditionState      = "state"
	ConditionTime       = "time"
	ConditionRate       = "rate"
	ConditionText       = "text"
	ConditionExpression = "expression"

	ActionReply   = "reply"
	ActionSend    = "send"
	ActionCommand = "command"
	ActionFSM     = "fsm"
	ActionAI      = "ai"
	ActionHTTP    = "http"
	ActionState   = "state"
	ActionEgress  = "egress"
)

// 错误策略与状态常量。
const (
	OnErrorContinue = "continue"
	OnErrorStop     = "stop"

	ConditionModeAll = "all"
	ConditionModeAny = "any"
)

// 硬上限：配置可调低，但不能超过这些边界。
const (
	HardMaxDocumentBytes      = 1 << 20
	HardMaxRuleBytes          = 256 << 10
	HardMaxActionBytes        = 64 << 10
	HardMaxRules              = 1000
	HardMaxConditionsPerRule  = 64
	HardMaxActionsPerRule     = 128
	HardMaxActionsPerEvent    = 256
	HardMaxConcurrency        = 64
	HardMaxRuleTimeout        = 30 * time.Second
	HardMaxTemplateBytes      = 64 << 10
	HardMaxOutputBytes        = 1 << 20
	HardMaxExpressionSteps    = 100000
	HardMaxHTTPBodyBytes      = 4 << 20
	HardMaxArgs               = 32
	HardMaxHeaders            = 32
	HardMaxSecrets            = 64
	HardMaxExposedCommands    = 128
	HardMaxMachines           = 32
	HardMaxMachineTransitions = 256
	HardMaxTimerInterval      = 30 * 24 * time.Hour
	HardMaxStateKeyBytes      = 256
)

// DefaultLimits 返回默认执行上限。调用方获得副本后可调整，但必须通过
// [Limits.Validate] 的硬上限校验。
func DefaultLimits() Limits {
	return Limits{
		MaxDocumentBytes:     64 << 10,
		MaxRuleBytes:         16 << 10,
		MaxActionBytes:       4 << 10,
		MaxRules:             64,
		MaxConditionsPerRule: 16,
		MaxActionsPerRule:    16,
		MaxActionsPerEvent:   32,
		MaxConcurrency:       4,
		MaxDepth:             3,
		RuleTimeout:          5 * time.Second,
		MaxTemplateBytes:     4096,
		MaxOutputBytes:       8192,
		MaxExpressionSteps:   1000,
		MaxHTTPBodyBytes:     64 << 10,
		MaxRateKeys:          1024,
		DedupTTL:             24 * time.Hour,
		DeadLetterLimit:      64,
	}
}

// Limits 是文档与执行期的资源上限。
type Limits struct {
	MaxDocumentBytes     int           `json:"max_document_bytes"`
	MaxRuleBytes         int           `json:"max_rule_bytes"`
	MaxActionBytes       int           `json:"max_action_bytes"`
	MaxRules             int           `json:"max_rules"`
	MaxConditionsPerRule int           `json:"max_conditions_per_rule"`
	MaxActionsPerRule    int           `json:"max_actions_per_rule"`
	MaxActionsPerEvent   int           `json:"max_actions_per_event"`
	MaxConcurrency       int           `json:"max_concurrency"`
	MaxDepth             int           `json:"max_depth"`
	RuleTimeout          time.Duration `json:"rule_timeout"`
	MaxTemplateBytes     int           `json:"max_template_bytes"`
	MaxOutputBytes       int           `json:"max_output_bytes"`
	MaxExpressionSteps   int           `json:"max_expression_steps"`
	MaxHTTPBodyBytes     int           `json:"max_http_body_bytes"`
	MaxRateKeys          int           `json:"max_rate_keys"`
	DedupTTL             time.Duration `json:"dedup_ttl"`
	DeadLetterLimit      int           `json:"dead_letter_limit"`
}

// Document 是校验并编译后的规则文档。
type Document struct {
	Version         int
	DryRun          bool
	Priority        int
	DeadLetter      bool
	Limits          Limits
	Secrets         map[string]string
	Machines        []Machine
	ExposedCommands []ExposedCommand
	Rules           []Rule

	// compiled 是规则/模板/表达式的内部只读编译产物；对外不可变。
	compiled *compiledDocument
}

// Schema 返回文档 schema 标识。
func (d *Document) Schema() string {
	if d == nil {
		return DocumentSchema
	}
	return DocumentSchema
}

// RuleCount 返回规则数量。
func (d *Document) RuleCount() int {
	if d == nil {
		return 0
	}
	return len(d.Rules)
}

// Machine 声明工作流可用的 FSM 会话机。
//
// Name/Initial/States 为必填声明（States 至少一个状态）；Transitions 为可选
// 声明式迁移表（from -> to，可带 event 标签）。工作流 fsm 动作必须引用已声明
// machine，静态 state 必须属于 States 且在有迁移表时从 Initial 可达；模板化
// state 在运行期按声明状态/迁移表再次校验（#586）。
type Machine struct {
	Name        string              `json:"name"`
	Initial     string              `json:"initial"`
	States      []string            `json:"states"`
	Transitions []MachineTransition `json:"transitions,omitempty"`
}

// MachineTransition 是声明式 FSM 迁移边；From 为 "*" 表示任意当前状态。
type MachineTransition struct {
	From  string `json:"from"`
	To    string `json:"to"`
	Event string `json:"event,omitempty"`
}

// Machine 按名称返回文档中声明的 FSM 会话机。
func (d *Document) Machine(name string) (Machine, bool) {
	if d == nil {
		return Machine{}, false
	}
	for i := range d.Machines {
		if d.Machines[i].Name == name {
			return d.Machines[i], true
		}
	}
	return Machine{}, false
}

// ExposedCommand 是显式暴露给工作流 command 动作的命令元数据。
type ExposedCommand struct {
	Name        string   `json:"name"`
	Permissions []string `json:"permissions,omitempty"`
	Description string   `json:"description,omitempty"`
}

// Rule 是一条声明式规则。
type Rule struct {
	ID            string      `json:"id"`
	Description   string      `json:"description,omitempty"`
	Priority      int         `json:"priority"`
	Enabled       bool        `json:"enabled"`
	Trigger       Trigger     `json:"trigger"`
	Conditions    []Condition `json:"conditions,omitempty"`
	ConditionMode string      `json:"condition_mode,omitempty"`
	Actions       []Action    `json:"actions"`
}

// Trigger 描述规则触发源。
type Trigger struct {
	Type        string   `json:"type"`
	Kinds       []string `json:"kinds,omitempty"`
	Command     string   `json:"command,omitempty"`
	Prefix      string   `json:"prefix,omitempty"`
	Every       string   `json:"every,omitempty"`
	After       string   `json:"after,omitempty"`
	Cron        string   `json:"cron,omitempty"`
	Connector   string   `json:"connector,omitempty"`
	ChatID      string   `json:"chat_id,omitempty"`
	ChatIsGroup bool     `json:"chat_is_group,omitempty"`

	// chatIDSet 记录 timer trigger 的 chat_id 字段是否在配置中显式出现；
	// 显式空字符串仍须编译为空模板（#690）。
	chatIDSet bool
}

// Condition 描述规则条件。
type Condition struct {
	Type          string   `json:"type"`
	Negate        bool     `json:"negate,omitempty"`
	Values        []string `json:"values,omitempty"`
	IDs           []string `json:"ids,omitempty"`
	IsGroup       *bool    `json:"is_group,omitempty"`
	IsDM          *bool    `json:"is_dm,omitempty"`
	AnyOf         []string `json:"any_of,omitempty"`
	AllOf         []string `json:"all_of,omitempty"`
	Key           string   `json:"key,omitempty"`
	Scope         string   `json:"scope,omitempty"`
	Exists        *bool    `json:"exists,omitempty"`
	Equals        string   `json:"equals,omitempty"`
	NotEquals     string   `json:"not_equals,omitempty"`
	After         string   `json:"after,omitempty"`
	Before        string   `json:"before,omitempty"`
	Limit         int      `json:"limit,omitempty"`
	Window        string   `json:"window,omitempty"`
	RateKey       string   `json:"rate_key,omitempty"`
	Op            string   `json:"op,omitempty"`
	Value         string   `json:"value,omitempty"`
	Pattern       string   `json:"pattern,omitempty"`
	CaseSensitive *bool    `json:"case_sensitive,omitempty"`
	Expr          string   `json:"expr,omitempty"`

	// equalsSet/notEqualsSet/valueSet 记录字段是否在配置中显式出现；
	// Go 零值无法区分“省略”与“显式空字符串”，编译与互斥校验必须依赖显式存在性（#567/#690）。
	equalsSet    bool
	notEqualsSet bool
	valueSet     bool
}

// Action 描述一个动作。
type Action struct {
	Type       string            `json:"type"`
	OnError    string            `json:"on_error,omitempty"`
	Text       string            `json:"text,omitempty"`
	Markdown   bool              `json:"markdown,omitempty"`
	ChatID     string            `json:"chat_id,omitempty"`
	Command    string            `json:"command,omitempty"`
	Args       []string          `json:"args,omitempty"`
	Machine    string            `json:"machine,omitempty"`
	State      string            `json:"state,omitempty"`
	Data       map[string]string `json:"data,omitempty"`
	Prompt     string            `json:"prompt,omitempty"`
	System     string            `json:"system,omitempty"`
	Model      string            `json:"model,omitempty"`
	MaxTokens  int               `json:"max_tokens,omitempty"`
	Permission string            `json:"permission,omitempty"`
	Reply      *bool             `json:"reply,omitempty"`
	URL        string            `json:"url,omitempty"`
	Method     string            `json:"method,omitempty"`
	Headers    map[string]string `json:"headers,omitempty"`
	Body       string            `json:"body,omitempty"`
	Timeout    string            `json:"timeout,omitempty"`
	Op         string            `json:"op,omitempty"`
	Scope      string            `json:"scope,omitempty"`
	Key        string            `json:"key,omitempty"`
	Value      string            `json:"value,omitempty"`
	Delta      int               `json:"delta,omitempty"`
	TTL        string            `json:"ttl,omitempty"`
	Kind       string            `json:"kind,omitempty"`
	UserID     string            `json:"user_id,omitempty"`

	// chatIDSet/userIDSet/systemSet/bodySet/valueSet 记录可选模板字段是否在配置中
	// 显式出现；显式空字符串必须编译为空模板并渲染为 ""，不能按未配置丢弃（#690）。
	chatIDSet bool
	userIDSet bool
	systemSet bool
	bodySet   bool
	valueSet  bool
}

// AIRequest 是工作流 AI 动作向 AI 服务发出的受限请求。
type AIRequest struct {
	Account   identity.AccountRef `json:"account"`
	ChatID    string              `json:"chat_id"`
	UserID    string              `json:"user_id"`
	EventID   string              `json:"event_id"`
	RuleID    string              `json:"rule_id"`
	System    string              `json:"system,omitempty"`
	Prompt    string              `json:"prompt"`
	Model     string              `json:"model,omitempty"`
	MaxTokens int                 `json:"max_tokens,omitempty"`
	MaxOutput int                 `json:"max_output_bytes"`
}

// AIService 是可选的 AI 完成服务接口（由 builtin/ai 或测试注入实现）。
type AIService interface {
	Complete(ctx context.Context, req AIRequest) (string, error)
}

// EgressPublisher 与节点级出口发布器契约一致；由 app 注入到 Services。
type EgressPublisher interface {
	PublishEvent(ctx context.Context, ev event.Event)
	PublishEffect(ctx context.Context, account identity.AccountRef, e effect.Effect)
}

// StateDiff 是 dry-run 状态预览中的一次未提交变更。
//
// PreviewStore 的变更日志按每次成功写入记录一条（重复写同值也会记录
// Before == After）；DiffsFrom(mark) 返回逐次写入快照，Diffs() 返回按 key
// 聚合、保留首次 Before 与最终 After/Op 的视图。
type StateDiff struct {
	Namespace string `json:"namespace"`
	Key       string `json:"key"`
	Op        string `json:"op"` // set | delete
	Before    string `json:"before,omitempty"`
	After     string `json:"after,omitempty"`
	Redacted  string `json:"redacted,omitempty"`
}

// PlannedAction 是 dry-run/回放中计划执行但未产生外部副作用的一个动作。
type PlannedAction struct {
	Index      int            `json:"index"`
	Type       string         `json:"type"`
	Status     string         `json:"status"` // planned | denied | invalid | limit | skipped
	Summary    string         `json:"summary,omitempty"`
	TargetChat string         `json:"target_chat,omitempty"`
	Permission string         `json:"permission,omitempty"`
	Detail     map[string]any `json:"detail,omitempty"`
	Error      string         `json:"error,omitempty"`
}

// PlanRecord 是某个事件/规则的一次 dry-run 计划结果。
type PlanRecord struct {
	Schema     string          `json:"schema"`
	EventID    string          `json:"event_id,omitempty"`
	DedupKey   string          `json:"dedup_key,omitempty"`
	EventKind  string          `json:"event_kind,omitempty"`
	RuleID     string          `json:"rule_id"`
	RuleOrder  int             `json:"rule_order"`
	Priority   int             `json:"priority"`
	Trigger    string          `json:"trigger_type"`
	Matched    bool            `json:"matched"`
	Conditions []ConditionPlan `json:"conditions,omitempty"`
	Actions    []PlannedAction `json:"actions,omitempty"`
	Diffs      []StateDiff     `json:"state_diffs,omitempty"`
	Errors     []string        `json:"errors,omitempty"`
	Status     string          `json:"status"` // planned | matched | skipped | denied | limited | error
	At         time.Time       `json:"at,omitzero"`
}

// ConditionPlan 记录单个条件在 dry-run 中的求值结果。
type ConditionPlan struct {
	Index  int    `json:"index"`
	Type   string `json:"type"`
	Result bool   `json:"result"`
	Error  string `json:"error,omitempty"`
}

// Report 是 dry-run/离线回放的汇总结果。
type Report struct {
	Schema           string       `json:"schema"`
	Rules            int          `json:"rules"`
	Plans            []PlanRecord `json:"plans"`
	ValidationErrors []string     `json:"validation_errors,omitempty"`
	Stats            Stats        `json:"stats"`
	DryRun           bool         `json:"dry_run"`
	Offline          bool         `json:"offline,omitempty"`
}

// Stats 是可观测的累计计数快照。
type Stats struct {
	Runs        map[string]int64 `json:"runs,omitempty"`
	Failures    map[string]int64 `json:"failures,omitempty"`
	Timeouts    map[string]int64 `json:"timeouts,omitempty"`
	Limits      map[string]int64 `json:"limits,omitempty"`
	Actions     map[string]int64 `json:"actions,omitempty"`
	Denied      map[string]int64 `json:"denied,omitempty"`
	DeadLetters int64            `json:"dead_letters,omitempty"`
	Planned     int64            `json:"planned,omitempty"`
	Executed    int64            `json:"executed,omitempty"`
}

// DeadLetter 是动作失败后记录的有界诊断条目（不含秘密或消息正文）。
type DeadLetter struct {
	Time       time.Time `json:"time"`
	RuleID     string    `json:"rule_id"`
	ActionType string    `json:"action_type"`
	Index      int       `json:"action_index"`
	EventID    string    `json:"event_id,omitempty"`
	DedupKey   string    `json:"dedup_key,omitempty"`
	Status     string    `json:"status"`
	Error      string    `json:"error,omitempty"`
}
