// Package verifycode 实现入群验证码：新成员需在窗口内发送正确验证码。
//
// 本包只负责“入群准入”：新成员入群时生成一次性数字验证码，超时或失败
// 次数过多时按配置禁言/踢出。
//
// 注意与 builtin/permission 的 /perm code 区分：
//   - 本包的验证码只验证“是不是新人本人”，不授予任何角色或权限，状态键为
//     pending:<chat>:<user>；
//   - /perm code 发放的是“角色邀请码”，任何用户可兑换并因此获得角色，
//     状态键为 permission 命名空间的 code:<CODE>；
//   - 两者互不复用状态，也不互相触发。
//
// 错误与状态语义（#691/#692）：
//   - 门禁读取失败（非 state.ErrNotFound）、记录损坏、上下文取消/超时一律
//     fail closed：matcher 保持阻塞，answer 返回 typed error 并记录指标/日志/
//     审计，其他命令/AI/自动回复 handler 不会在故障期间被触发。
//   - 尝试次数通过 CAS 持久化后才返回剩余次数或进入惩罚；清除挑战只使用
//     DeleteIf 条件删除，正确验证码仅在删除成功后回复成功。
//   - 达到上限时先持久化 Attempts=上限，再执行惩罚；惩罚成功后持久化
//     punished 标记，最后条件删除挑战。惩罚失败时挑战保持 pending，用户仍被
//     门禁拦截并可重试；外部 effect + 状态的跨系统提交只能保证 at-least-once，
//     若在 effect 成功与 punished 标记落盘之间崩溃/写入失败，重试可能再次发出
//     惩罚，但不会提前放行或删除挑战。
//
// 开关语义（#699）：
//   - 验证关闭（config enabled=false 或 /verify off）时 pending 直接放行且不
//     读取状态，不产生尝试/惩罚/错误/指标/审计；store 故障也不阻塞普通消息与
//     /verify 命令。
//   - /verify off 先持久化关闭，再对 pending 挑战快照逐条 DeleteIf 条件清理；
//     配置关闭或清理遗留的挑战在关闭期间被忽略，并在 /verify on 重新启用前
//     再次条件清理，绝不作为错误答案重罚或误删并发产生的新挑战。
package verifycode

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/command"
	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

const (
	namespace        = "verifycode"
	auditAction      = "verifycode.gate"
	maxAnswerRetries = 32
	answerLockShards = 64
)

var (
	// ErrStorage 表示验证码状态后端不可用（读取/写入/CAS/删除失败）；Error()
	// 只返回固定安全文本及安全上下文分类，不包含底层存储细节或验证码。
	ErrStorage = errors.New("verifycode: challenge storage unavailable")
	// ErrCorrupt 表示持久化挑战记录 JSON 畸形或字段非法；原字节保留供排查/修复。
	ErrCorrupt = errors.New("verifycode: challenge record corrupt")
	// ErrConflict 表示并发 CAS/条件删除冲突在有限重试后仍未完成。
	ErrConflict = errors.New("verifycode: challenge update conflict")
	// ErrPunish 表示惩罚效果发送失败；挑战保持 pending 以便重试。
	ErrPunish = errors.New("verifycode: punishment failed")
)

// challengeError 是带重试分类的安全错误：Error() 不回显底层错误原文，
// Unwrap 保留 cause 供 errors.Is/As 分类（如 context.Canceled）。
type challengeError struct {
	sentinel  error
	cause     error
	retryable bool
}

func (e *challengeError) Error() string {
	if e == nil || e.sentinel == nil {
		return "verifycode: challenge error"
	}
	if errors.Is(e.cause, context.Canceled) {
		return e.sentinel.Error() + ": context canceled"
	}
	if errors.Is(e.cause, context.DeadlineExceeded) {
		return e.sentinel.Error() + ": context deadline exceeded"
	}
	return e.sentinel.Error()
}

func (e *challengeError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

func (e *challengeError) Is(target error) bool {
	if e == nil {
		return false
	}
	if target == e.sentinel {
		return true
	}
	return e.cause != nil && errors.Is(e.cause, target)
}

// Retryable 报告该错误是否属于可重试的瞬态故障（存储/冲突/惩罚发送失败）。
func (e *challengeError) Retryable() bool {
	return e != nil && e.retryable
}

func storageFailure(err error) error {
	if err == nil {
		return nil
	}
	return &challengeError{sentinel: ErrStorage, cause: err, retryable: true}
}

func corruptFailure() error {
	return &challengeError{sentinel: ErrCorrupt, retryable: false}
}

func conflictFailure() error {
	return &challengeError{sentinel: ErrConflict, retryable: true}
}

func punishFailure(err error) error {
	return &challengeError{sentinel: ErrPunish, cause: err, retryable: true}
}

func failureReason(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline_exceeded"
	case errors.Is(err, ErrCorrupt):
		return "corrupt_record"
	case errors.Is(err, ErrConflict):
		return "update_conflict"
	case errors.Is(err, ErrPunish):
		return "punish_failed"
	case errors.Is(err, ErrStorage):
		return "storage_unavailable"
	default:
		return "error"
	}
}

func isRetryable(err error) bool {
	var classified interface{ Retryable() bool }
	return errors.As(err, &classified) && classified.Retryable()
}

type ruleMetrics struct {
	gateFailures atomic.Uint64
}

// Plugin 管理入群验证。
type Plugin struct {
	mu          sync.RWMutex
	toggleMu    sync.Mutex // 串行化 /verify on|off 的持久化与挑战清理（#699）
	store       state.Store
	engine      *engine.Engine
	enabled     bool
	timeout     time.Duration
	maxAttempts int
	action      string
	mute        time.Duration
	// now 返回当前时间；默认 time.Now，测试可注入可控时钟。
	now     func() time.Time
	logger  *slog.Logger
	audit   func(plugin.AuditRecord)
	metrics ruleMetrics
	// pendingKey 是本实例在 engine.Context 扩展值中缓存 pending 读取结果的私有键；
	// 避免 store 故障时 pending 与 answer 重复读取并重复报告。
	pendingKey string
	// answerLocks 按 chat/user 分片串行化同一用户答案处理，减少同一实例内并发
	// 重复答案导致的重复惩罚；跨实例/重启仍由 CAS/DeleteIf 保证状态线性一致。
	answerLocks [answerLockShards]sync.Mutex
}

type challenge struct {
	ChatID   string    `json:"chat_id"`
	UserID   string    `json:"user_id"`
	Code     string    `json:"code"`
	Attempts int       `json:"attempts"`
	Expires  time.Time `json:"expires"`
	// Punished 记录达到上限后的惩罚效果已成功发送；用于在惩罚后删除挑战失败
	// 时避免重试重复惩罚。旧记录缺少该字段时按 false 读取（仅增可选字段；
	// omitzero 使 false 不写入 JSON，保持与旧记录/旧读取方兼容）。
	Punished bool `json:"punished,omitzero"`
}

// pendingLookup 保存 pending matcher 在存储读取故障时分类出的错误，由 answer
// 报告并返回；正常命中不缓存记录原文，answer 在按用户分片锁内重新读取最新状态，
// 避免并发重读时用旧快照重复惩罚或覆盖新挑战（#692）。
type pendingLookup struct {
	err error
}

// Config 是 plugins.verifycode 的类型化配置，同时作为 ConfigSchema 的唯一来源。
type Config struct {
	Enabled      bool          `yaml:"enabled" plugin:"default=true;description=是否启用入群验证"`
	Timeout      time.Duration `yaml:"timeout" plugin:"default=2m;description=验证超时时间"`
	MaxAttempts  int           `yaml:"max_attempts" plugin:"default=3;description=允许的最大尝试次数"`
	Action       string        `yaml:"action" plugin:"default=mute;description=验证失败后的动作（mute|kick|none）"`
	MuteDuration time.Duration `yaml:"mute_duration" plugin:"default=10m;description=action=mute 时的禁言时长"`
}

// New 返回插件工厂描述符。
func New() *plugin.Descriptor {
	return &plugin.Descriptor{
		Manifest: plugin.Manifest{
			APIVersion:      "v2",
			Name:            "verifycode",
			Version:         "2.0.0",
			Description:     "入群验证码（超限禁言/踢出）",
			Scope:           plugin.ScopeAccount,
			Source:          plugin.SourceBuiltin,
			Isolation:       plugin.IsolationInProc,
			StateNamespaces: []string{"verifycode"},
		},
		ConfigSchema: plugin.MustSchemaFor[Config](),
		Setup:        setup,
	}
}

func setup(pctx *plugin.Context) (any, error) {
	if pctx.Engine == nil {
		return nil, fmt.Errorf("verifycode: engine is required")
	}
	cfg, err := plugin.DecodeConfig[Config](pctx.Config)
	if err != nil {
		return nil, fmt.Errorf("verifycode: %w", err)
	}
	st := pctx.State
	if st == nil {
		st = state.NewMemory()
	}
	logger := pctx.Logger
	if logger == nil {
		logger = slog.Default()
	}
	timeout := 2 * time.Minute
	if cfg.Timeout > 0 {
		timeout = cfg.Timeout
	}
	maxAttempts := 3
	if cfg.MaxAttempts > 0 {
		maxAttempts = cfg.MaxAttempts
	}
	action := "mute"
	if cfg.Action != "" {
		action = cfg.Action
	}
	mute := 10 * time.Minute
	if cfg.MuteDuration > 0 {
		mute = cfg.MuteDuration
	}
	p := &Plugin{
		store: st, engine: pctx.Engine, enabled: cfg.Enabled,
		timeout: timeout, maxAttempts: maxAttempts, action: action, mute: mute,
		now: pctx.Now, logger: logger, audit: pctx.Audit,
	}
	p.pendingKey = fmt.Sprintf("\x00verifycode.pending.%p", p)
	if p.now == nil {
		p.now = time.Now
	}
	if pctx.Metrics != nil {
		if err := p.registerMetrics(pctx.Metrics); err != nil && p.logger != nil {
			p.logger.Warn("verifycode: register metrics failed", "error", err)
		}
	}
	if err := p.load(pctx.Ctx); err != nil {
		return nil, err
	}
	pctx.Engine.On(event.KindMemberJoin).
		ID("verifycode/join").
		Handle(p.onJoin)
	pctx.Engine.On(event.KindGroupMessage, p.pending).
		ID("verifycode/answer").
		Priority(-700).
		Block().
		Handle(p.answer)
	if err := p.registerCommand(pctx); err != nil {
		return nil, err
	}
	return p, nil
}

func (p *Plugin) registerMetrics(reg *plugin.MetricsRegistrar) error {
	if reg == nil || p == nil {
		return nil
	}
	return reg.Add(plugin.MetricFamily{
		Name: "gate_failures_total",
		Help: "入群验证门禁 fail-closed 错误次数（读取/解析/持久化/惩罚失败）",
		Type: plugin.MetricCounter,
		Collect: func(context.Context) ([]plugin.MetricSample, error) {
			return []plugin.MetricSample{{Value: float64(p.metrics.gateFailures.Load())}}, nil
		},
	})
}

func (p *Plugin) isEnabled() bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.enabled
}

func (p *Plugin) onJoin(c *engine.Context) error {
	if !p.isEnabled() {
		return nil
	}
	chat := c.Event().Chat.ID
	user := c.Event().Sender.ID
	if chat == "" || user == "" {
		return nil
	}
	code, err := randomCode(4)
	if err != nil {
		return err
	}
	ch := challenge{ChatID: chat, UserID: user, Code: code, Expires: p.now().Add(p.timeout)}
	raw, err := jsonx.Marshal(ch)
	if err != nil {
		return err
	}
	if err := p.store.Put(c.Context(), namespace, key(chat, user), raw, state.WithTTL(p.timeout)); err != nil {
		return storageFailure(err)
	}
	return c.Reply(
		event.Segment{Type: event.SegmentMention, UserID: user},
		event.Segment{Type: event.SegmentText, Text: fmt.Sprintf(" 请在 %s 内发送验证码：%s", p.timeout, code)},
	)
}

// pending 是入群验证门禁 matcher。
//
// #691：只有 state.ErrNotFound 代表“没有待验证挑战”；任何其他读取错误都必须
// fail closed（返回 true 并缓存错误），让 Block matcher 进入 answer 报告错误并
// 终止后续 handler，绝不能被当作无挑战而放行命令/AI/自动回复。
//
// #699：验证关闭时门禁必须直接放行（返回 false），不得调用 store.Get，也不得
// 产生缓存错误/指标/审计/日志；普通消息与 /verify 管理命令不受状态后端故障影响。
func (p *Plugin) pending(c *engine.Context) bool {
	if !p.isEnabled() {
		return false
	}
	ev := c.Event()
	if ev.Sender.ID == "" || ev.Chat.ID == "" {
		return false
	}
	_, err := p.store.Get(c.Context(), namespace, key(ev.Chat.ID, ev.Sender.ID))
	if err == nil {
		return true
	}
	if errors.Is(err, state.ErrNotFound) {
		return false
	}
	c.Set(p.pendingKey, pendingLookup{err: storageFailure(err)})
	return true
}

func (p *Plugin) answer(c *engine.Context) error {
	if !p.isEnabled() {
		return nil
	}
	ev := c.Event()
	chat, user := ev.Chat.ID, ev.Sender.ID
	if chat == "" || user == "" {
		return nil
	}
	lock := p.answerLock(chat, user)
	lock.Lock()
	defer lock.Unlock()
	if !p.isEnabled() {
		return nil
	}

	ctx := c.Context()
	if ctx == nil {
		ctx = context.Background()
	}
	value, found := c.Get(p.pendingKey)
	lookup, ok := value.(pendingLookup)
	if found {
		c.Set(p.pendingKey, nil)
	}
	if ok && lookup.err != nil {
		return p.fail(c, "gate_read", lookup.err)
	}
	if err := ctx.Err(); err != nil {
		return p.fail(c, "canceled", storageFailure(err))
	}

	// 在分片锁内重新读取最新挑战：pending 规则命中后可能发生并发删除/新入群/
	// 尝试计数更新，必须基于最新字节做 CAS/DeleteIf，不能使用旧快照。
	ch, raw, err := p.loadChallenge(ctx, chat, user)
	if err != nil {
		if errors.Is(err, state.ErrNotFound) {
			// 挑战不存在/已过期清理：无副作用，且不会误判为验证通过。
			return nil
		}
		return p.fail(c, "load", err)
	}
	return p.resolveAnswer(c, ch, raw)
}

func (p *Plugin) resolveAnswer(c *engine.Context, ch challenge, raw []byte) error {
	ctx := c.Context()
	if ctx == nil {
		ctx = context.Background()
	}
	ev := c.Event()
	chat, user := ch.ChatID, ch.UserID
	content := strings.TrimSpace(event.Content(ev))
	for attempt := range maxAnswerRetries {
		if !p.isEnabled() {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return p.fail(c, "canceled", storageFailure(err))
		}
		if attempt > 0 {
			var err error
			ch, raw, err = p.loadChallenge(ctx, chat, user)
			if err != nil {
				if errors.Is(err, state.ErrNotFound) {
					return nil
				}
				return p.fail(c, "load", err)
			}
		}
		if ch.Attempts >= p.maxAttempts {
			retry, err := p.consumeMaxAttempts(c, ch, raw)
			if err != nil {
				return err
			}
			if retry {
				continue
			}
			return nil
		}
		if content == ch.Code {
			deleted, err := state.DeleteIf(ctx, p.store, namespace, key(chat, user), raw)
			if err != nil {
				return p.fail(c, "verify_consume", storageFailure(err))
			}
			if !deleted {
				// 挑战被并发修改/新入群覆盖/已被消费：重读后再决定，绝不删除新记录。
				continue
			}
			if !p.isEnabled() {
				return nil
			}
			return c.Reply(event.Segment{Type: event.SegmentText, Text: "验证通过。"})
		}

		updated := ch
		updated.Attempts = ch.Attempts + 1
		updatedRaw, err := jsonx.Marshal(updated)
		if err != nil {
			return p.fail(c, "attempt_encode", corruptFailure())
		}
		ok, err := p.store.CAS(ctx, namespace, key(chat, user), raw, updatedRaw)
		if err != nil {
			return p.fail(c, "attempt_persist", storageFailure(err))
		}
		if !ok {
			// 并发更新/覆盖：重读最新状态，避免丢失计数或覆盖新挑战。
			continue
		}
		if updated.Attempts >= p.maxAttempts {
			// Attempts=上限已持久化，随后才进入惩罚与条件删除；CAS 失败时不会惩罚。
			retry, err := p.consumeMaxAttempts(c, updated, updatedRaw)
			if err != nil {
				return err
			}
			if retry {
				continue
			}
			return nil
		}
		if !p.isEnabled() {
			return nil
		}
		return c.Reply(event.Segment{
			Type: event.SegmentText,
			Text: fmt.Sprintf("验证码错误，还可尝试 %d 次。", p.maxAttempts-updated.Attempts),
		})
	}
	return p.fail(c, "conflict", conflictFailure())
}

// consumeMaxAttempts 处理已达上限的挑战：先发送惩罚，再持久化 punished 标记，
// 最后条件删除挑战。返回 retry=true 表示 CAS/DeleteIf 因并发变化失败，需要重读。
//
// #692：惩罚发送失败时挑战保持 pending（Attempts 已持久化为上限），用户仍被
// 门禁拦截且下次消息可重试惩罚；删除永远发生在惩罚成功之后。
func (p *Plugin) consumeMaxAttempts(c *engine.Context, ch challenge, raw []byte) (bool, error) {
	if !p.isEnabled() {
		return false, nil
	}
	ctx := c.Context()
	if ctx == nil {
		ctx = context.Background()
	}
	k := key(ch.ChatID, ch.UserID)
	if !ch.Punished {
		if !p.isEnabled() {
			return false, nil
		}
		if err := p.punish(c, ch); err != nil {
			return false, p.fail(c, "punish", punishFailure(err))
		}
		marked := ch
		marked.Punished = true
		markedRaw, err := jsonx.Marshal(marked)
		if err != nil {
			return false, p.fail(c, "punish_mark_encode", corruptFailure())
		}
		ok, err := p.store.CAS(ctx, namespace, k, raw, markedRaw)
		if err != nil {
			return false, p.fail(c, "punish_mark", storageFailure(err))
		}
		if !ok {
			return true, nil
		}
		ch, raw = marked, markedRaw
	}
	deleted, err := state.DeleteIf(ctx, p.store, namespace, k, raw)
	if err != nil {
		return false, p.fail(c, "punish_consume", storageFailure(err))
	}
	if !deleted {
		return true, nil
	}
	if !p.isEnabled() {
		return false, nil
	}
	if err := c.Reply(event.Segment{Type: event.SegmentText, Text: "验证失败次数过多，已处理。"}); err != nil {
		return false, err
	}
	return false, nil
}

func (p *Plugin) punish(c *engine.Context, ch challenge) error {
	p.mu.RLock()
	action, d := p.action, p.mute
	p.mu.RUnlock()
	switch action {
	case "kick":
		return c.EmitToTarget(c.Event().Chat, ch.UserID, effect.ActionKick, effect.Message{})
	case "mute":
		return c.EmitToTarget(c.Event().Chat, ch.UserID, effect.ActionMute, effect.Message{Duration: d})
	default:
		return nil
	}
}

// loadChallenge 读取并校验挑战，区分三类结果：
//   - state.ErrNotFound：不存在或已过期并完成条件清理；
//   - ErrCorrupt：JSON 畸形/字段与 key 不匹配（原始字节保留，不删除、不放行）；
//   - ErrStorage：后端读取/过期清理失败或 context 取消/超时（fail closed）。
func (p *Plugin) loadChallenge(ctx context.Context, chat, user string) (challenge, []byte, error) {
	if err := ctx.Err(); err != nil {
		return challenge{}, nil, storageFailure(err)
	}
	raw, err := p.store.Get(ctx, namespace, key(chat, user))
	if err != nil {
		if errors.Is(err, state.ErrNotFound) {
			return challenge{}, nil, state.ErrNotFound
		}
		return challenge{}, nil, storageFailure(err)
	}
	return p.loadChallengeRaw(ctx, chat, user, raw)
}

func (p *Plugin) loadChallengeRaw(ctx context.Context, chat, user string, raw []byte) (challenge, []byte, error) {
	ch, err := decodeChallenge(raw, chat, user)
	if err != nil {
		return challenge{}, nil, err
	}
	if p.now().After(ch.Expires) {
		// 过期清理同样使用条件删除，避免误删并发产生的新挑战。
		if _, err := state.DeleteIf(ctx, p.store, namespace, key(chat, user), raw); err != nil {
			return challenge{}, nil, storageFailure(err)
		}
		return challenge{}, nil, state.ErrNotFound
	}
	return ch, raw, nil
}

func decodeChallenge(raw []byte, chat, user string) (challenge, error) {
	if len(raw) == 0 {
		return challenge{}, corruptFailure()
	}
	var ch challenge
	if err := jsonx.Unmarshal(raw, &ch); err != nil {
		return challenge{}, corruptFailure()
	}
	if ch.ChatID != chat || ch.UserID != user || ch.Code == "" || ch.Expires.IsZero() || ch.Attempts < 0 {
		return challenge{}, corruptFailure()
	}
	return ch, nil
}

// fail 统一记录 fail-closed 错误：指标计数、结构化日志、审计记录，并返回原
// typed error 给 engine（经 HandlerError 上报）。日志/审计仅含阶段与安全分类，
// 不包含验证码或记录原文。
func (p *Plugin) fail(c *engine.Context, phase string, err error) error {
	if err == nil {
		err = &challengeError{sentinel: ErrStorage, retryable: true}
	}
	p.metrics.gateFailures.Add(1)
	ev := c.Event()
	reason := failureReason(err)
	retryable := isRetryable(err)
	if p.logger != nil {
		p.logger.Warn("verifycode: request failed closed",
			"phase", phase,
			"reason", reason,
			"retryable", retryable,
			"chat_id", ev.Chat.ID,
			"user_id", ev.Sender.ID,
			"error", err,
		)
	}
	if p.audit != nil {
		p.audit(plugin.AuditRecord{
			Time:    p.now().UTC(),
			UserID:  ev.Sender.ID,
			ChatID:  ev.Chat.ID,
			Action:  auditAction,
			Account: ev.AccountRef().Key(),
			Meta: map[string]any{
				"status":    "error",
				"phase":     phase,
				"reason":    reason,
				"retryable": retryable,
			},
		})
	}
	return err
}

// answerLock 返回 chat/user 对应的分片锁（FNV-1a，无全局可变状态）。
func (p *Plugin) answerLock(chat, user string) *sync.Mutex {
	var h uint32 = 2166136261
	for i := 0; i < len(chat); i++ {
		h ^= uint32(chat[i])
		h *= 16777619
	}
	h ^= 0xff
	for i := 0; i < len(user); i++ {
		h ^= uint32(user[i])
		h *= 16777619
	}
	return &p.answerLocks[h%answerLockShards]
}

// setEnabled 串行化 /verify on|off 的持久化与挑战清理。
//
// 关闭先持久化 enabled=false 并更新内存标志，再对 pending 挑战快照逐条使用
// DeleteIf 条件删除（并发修改或替换后的新挑战字节不同，不会被误删）；重新开启
// 前先条件清理关闭期间可能遗留的挑战，确保旧验证码不会在启用后重新生效。
func (p *Plugin) setEnabled(ctx context.Context, enabled bool) error {
	if ctx == nil {
		ctx = context.Background()
	}
	p.toggleMu.Lock()
	defer p.toggleMu.Unlock()

	if enabled {
		if !p.isEnabled() {
			if err := p.clearPendingChallenges(ctx); err != nil {
				return err
			}
		}
		if err := p.store.Put(ctx, namespace, "enabled", []byte("true")); err != nil {
			return storageFailure(err)
		}
		p.mu.Lock()
		p.enabled = true
		p.mu.Unlock()
		return nil
	}

	if err := p.store.Put(ctx, namespace, "enabled", []byte("false")); err != nil {
		return storageFailure(err)
	}
	p.mu.Lock()
	p.enabled = false
	p.mu.Unlock()
	return p.clearPendingChallenges(ctx)
}

// clearPendingChallenges 仅删除当前快照中仍保持原字节的 pending 挑战；List 与
// DeleteIf 之间的并发更新/新入群记录会因条件不匹配而保留。
func (p *Plugin) clearPendingChallenges(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return storageFailure(err)
	}
	items, err := p.store.List(ctx, namespace, "pending:", 0)
	if err != nil {
		return storageFailure(err)
	}
	for _, item := range items {
		if err := ctx.Err(); err != nil {
			return storageFailure(err)
		}
		if !strings.HasPrefix(item.Key, "pending:") {
			continue
		}
		if _, err := state.DeleteIf(ctx, p.store, namespace, item.Key, item.Value); err != nil {
			return storageFailure(err)
		}
	}
	return nil
}

func (p *Plugin) registerCommand(pctx *plugin.Context) error {
	def := command.Definition{
		Name:     "verify",
		Usage:    "/verify <on|off|status>",
		Summary:  "管理入群验证",
		Category: "管理",
		// #259：验证开关持久化在账号级 key "enabled"，chat-admin 写入会关闭
		// 所有群的入群验证；在 per-chat state 落地前保持账号级 admin。
		Permissions: []string{"admin"},
	}
	handler := func(c *engine.Context) error {
		args := c.Args()
		if len(args) == 0 {
			return c.Reply(event.Segment{Type: event.SegmentText, Text: "用法：" + def.Usage})
		}
		switch args[0] {
		case "on", "off":
			enabled := args[0] == "on"
			if err := p.setEnabled(c.Context(), enabled); err != nil {
				return err
			}
			return c.Reply(event.Segment{Type: event.SegmentText, Text: "入群验证已" + map[bool]string{true: "开启", false: "关闭"}[enabled] + "。"})
		case "status":
			p.mu.RLock()
			enabled, action := p.enabled, p.action
			p.mu.RUnlock()
			return c.Reply(event.Segment{Type: event.SegmentText, Text: fmt.Sprintf("入群验证：%v（失败动作：%s）", enabled, action)})
		default:
			return c.Reply(event.Segment{Type: event.SegmentText, Text: "未知子命令：" + args[0]})
		}
	}
	return plugin.RegisterCommandWith(pctx, def, handler, plugin.CommandOptions{
		OnDenied: func(c *engine.Context) error {
			return c.Reply(event.Segment{Type: event.SegmentText, Text: "权限不足：需要 admin 权限。"})
		},
	}, event.KindGroupMessage, event.KindPrivateMessage)
}

func (p *Plugin) load(ctx context.Context) error {
	if raw, err := p.store.Get(ctx, namespace, "enabled"); err == nil {
		p.enabled = strings.TrimSpace(string(raw)) == "true"
	}
	return nil
}

func key(chat, user string) string { return "pending:" + chat + ":" + user }

func randomCode(n int) (string, error) {
	var b strings.Builder
	for range n {
		v, err := rand.Int(rand.Reader, big.NewInt(10))
		if err != nil {
			return "", err
		}
		b.WriteString(v.String())
	}
	return b.String(), nil
}
