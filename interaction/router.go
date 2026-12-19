package interaction

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"sync"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/fsm"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

const (
	// DefaultDedupTTL 是平台交互 ID 去重窗口。
	DefaultDedupTTL = 15 * time.Minute
	// MaxDedupEntries 是去重表的硬上限；超过后清理过期项，仍满则整体重置。
	MaxDedupEntries = 4096
	// sweepInterval 是 handler/去重表的清理间隔。
	sweepInterval = time.Minute
)

// Handler 处理一次已校验的交互点击。
//
// c 是交互事件（KindInteraction）的执行上下文：c.Event() 是点击事件，
// c.Emit/Reply 会回复到点击发生的会话，c.Event().Sender 是点击者。value 是
// Record.Payload；记录未设置 Payload 时等于 token 本身。
type Handler func(c *engine.Context, value string) error

// Options 是 Router 的构造参数。
type Options struct {
	// Store 是持久化后端；nil 时使用内存后端（仅测试）。
	Store state.Store
	// Registry 可复用已有注册表；nil 时按 Store 创建。
	Registry *Registry
	// Engine 可选地提供跨 Router 生命周期共享的可恢复 handler kind 解析工厂（#559）。
	Engine *engine.Engine
	// FSM 是 AwaitChoice 持久化 token 跨重启重建 handler 时使用的会话管理器（#559）。
	FSM *fsm.Manager
	// Logger 是诊断日志器；nil 时丢弃日志。
	Logger *slog.Logger
	// Tenant/Platform/Account 是账号标识，写入记录用于审计。
	Tenant   string
	Platform string
	Account  string
	// Now 覆盖时间源（测试用）。
	Now func() time.Time
	// DedupTTL 是交互 ID 去重窗口；<=0 时使用 DefaultDedupTTL。
	DedupTTL time.Duration
	// MaxDedup 是去重表上限；<=0 时使用 MaxDedupEntries。
	MaxDedup int
}

type handlerEntry struct {
	handler Handler
	expires time.Time
}

// Router 把 KindInteraction 事件按 token 路由到进程内 handler。
//
// 记录校验/消费由 Registry 完成（持久化、TTL、单次使用、绑定），Router 只
// 维护 token → handler 的进程内映射和平台交互 ID 去重。handler 是进程内的，
// 重启后不会自动恢复；记录本身仍然保留。
type Router struct {
	registry *Registry
	engine   *engine.Engine
	fsm      *fsm.Manager
	log      *slog.Logger
	now      func() time.Time
	tenant   string
	platform string
	account  string

	dedupTTL time.Duration
	maxDedup int

	mu        sync.Mutex
	handlers  map[string]handlerEntry
	resumable map[string]engine.ResumableInteractionHandlerFactory
	seen      map[string]time.Time
	nextSweep time.Time
	closed    bool
}

// NewRouter 创建 Router。
func NewRouter(opts Options) *Router {
	registry := opts.Registry
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	if registry == nil {
		registry = NewRegistry(opts.Store)
		if opts.Now != nil {
			// Router 以注入时钟计算 Record.Expires，内部 Registry 必须使用同一时钟，
			// 否则持久化 TTL 校验会与真实时间比较而提前过期（#624）。
			registry.SetClock(now)
		}
	}
	log := opts.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	dedupTTL := opts.DedupTTL
	if dedupTTL <= 0 {
		dedupTTL = DefaultDedupTTL
	}
	maxDedup := opts.MaxDedup
	if maxDedup <= 0 {
		maxDedup = MaxDedupEntries
	}
	return &Router{
		registry:  registry,
		engine:    opts.Engine,
		fsm:       opts.FSM,
		log:       log,
		now:       now,
		tenant:    opts.Tenant,
		platform:  opts.Platform,
		account:   opts.Account,
		dedupTTL:  dedupTTL,
		maxDedup:  maxDedup,
		handlers:  make(map[string]handlerEntry),
		resumable: make(map[string]engine.ResumableInteractionHandlerFactory),
		seen:      make(map[string]time.Time),
	}
}

// SetFSM 设置用于重建持久化 AwaitChoice handler 的 FSM 管理器（#559）。
// 可在 Router 创建后由 Host/interactions 插件注入；nil 清除。
func (r *Router) SetFSM(mgr *fsm.Manager) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.fsm = mgr
	r.mu.Unlock()
}

// RegisterResumableHandler 在 Router 本地注册 kind 的恢复工厂（#559）。
// 查找顺序为 Router 本地工厂优先、其次 Engine 共享工厂；传 nil factory 移除。
func (r *Router) RegisterResumableHandler(kind string, factory engine.ResumableInteractionHandlerFactory) error {
	if r == nil {
		return errors.New("interaction: router is nil")
	}
	if kind == HandlerKindChoice {
		return fmt.Errorf("%w: choice handler is built in", ErrInvalidHandlerDescriptor)
	}
	desc := HandlerDescriptor{Version: HandlerDescriptorVersion, Kind: kind}
	if err := desc.Validate(); err != nil {
		return err
	}
	r.mu.Lock()
	if factory == nil {
		delete(r.resumable, kind)
	} else {
		if r.resumable == nil {
			r.resumable = make(map[string]engine.ResumableInteractionHandlerFactory)
		}
		r.resumable[kind] = factory
	}
	r.mu.Unlock()
	return nil
}

// Registry 返回底层注册表。
func (r *Router) Registry() *Registry { return r.registry }

// Logger 返回诊断日志器。
func (r *Router) Logger() *slog.Logger { return r.log }

// Register 把 handler 绑定到已注册的 token；handler 为 nil 时解除绑定。
//
// 低层 API 不写记录：token 必须已经由 Registry.Register 或 RegisterInteraction
// 持久化。handler 的进程内生命周期由调用方负责（Unregister/Close），
// RegisterInteraction 会自动按记录 TTL 清理。
func (r *Router) Register(token string, h Handler) {
	if r == nil || token == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if h == nil {
		delete(r.handlers, token)
		return
	}
	r.handlers[token] = handlerEntry{handler: h}
}

// Unregister 解除 token 的 handler 绑定。
func (r *Router) Unregister(token string) {
	if r == nil || token == "" {
		return
	}
	r.mu.Lock()
	delete(r.handlers, token)
	r.mu.Unlock()
}

// Close 释放全部 handler 与去重状态；之后的 Route 不再命中任何 token。
func (r *Router) Close() {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.closed = true
	r.handlers = make(map[string]handlerEntry)
	r.seen = make(map[string]time.Time)
	r.mu.Unlock()
}

// RegisterInteraction 持久化一条记录并绑定 handler，返回按钮使用的 token。
//
// 实现 engine.InteractionService；插件通常通过 engine.Context.OnInteraction
// 间接调用。spec.Chat/User 为空时使用 ev 中的会话/发送者，保证按钮只能由
// 发起人点击。
func (r *Router) RegisterInteraction(ctx context.Context, ev event.Event, spec engine.InteractionSpec, h engine.InteractionHandler) (string, error) {
	return r.registerInteraction(ctx, ev, spec, h, "", "", "", 0)
}

// registerInteraction 是 RegisterInteraction 的内部实现；token/generation/index/label
// 参数用于 AwaitChoice 的 token 绑定持久化代次、选项与显示文字。
func (r *Router) registerInteraction(ctx context.Context, ev event.Event, spec engine.InteractionSpec, h engine.InteractionHandler, token, choiceGeneration, choiceLabel string, choiceIndex int) (string, error) {
	if r == nil {
		return "", errors.New("interaction: router is nil")
	}
	if h == nil {
		return "", errors.New("interaction: handler is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ttl := spec.TTL
	if ttl <= 0 {
		ttl = DefaultTTL
	}
	var descriptor *HandlerDescriptor
	if spec.HandlerDescriptor != nil {
		if err := spec.HandlerDescriptor.Validate(); err != nil {
			return "", err
		}
		cloned := *spec.HandlerDescriptor
		if spec.HandlerDescriptor.Params != nil {
			cloned.Params = make(map[string]string, len(spec.HandlerDescriptor.Params))
			maps.Copy(cloned.Params, spec.HandlerDescriptor.Params)
		}
		descriptor = &cloned
	}
	rec := Record{
		Token:             token,
		Tenant:            firstNonEmpty(r.tenant, ev.Tenant),
		Platform:          firstNonEmpty(r.platform, ev.Platform),
		Account:           firstNonEmpty(r.account, ev.Account),
		Chat:              firstNonEmpty(spec.Chat, ev.Chat.ID),
		User:              firstNonEmpty(spec.User, ev.Sender.ID),
		Handler:           spec.Handler,
		Payload:           spec.Payload,
		Expires:           r.now().Add(ttl),
		SingleUse:         spec.SingleUse,
		ChoiceGeneration:  choiceGeneration,
		ChoiceIndex:       choiceIndex,
		ChoiceLabel:       choiceLabel,
		HandlerDescriptor: descriptor,
	}
	r.mu.Lock()
	closed := r.closed
	r.mu.Unlock()
	if closed {
		return "", errors.New("interaction: router is closed")
	}
	stored, err := r.registry.Register(ctx, rec)
	if err != nil {
		return "", err
	}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		// 持久化期间 Router 被关闭：回滚已写入的 token，避免留下无 handler 的孤儿记录。
		rollbackErr := r.registry.Delete(context.WithoutCancel(ctx), stored.Token)
		if rollbackErr != nil {
			return "", errors.Join(errors.New("interaction: router is closed"),
				fmt.Errorf("interaction: rollback closed registration: %w", rollbackErr))
		}
		return "", errors.New("interaction: router is closed")
	}
	r.handlers[stored.Token] = handlerEntry{handler: Handler(h), expires: stored.Expires}
	r.sweepLocked(r.now())
	r.mu.Unlock()
	return stored.Token, nil
}

// rollbackTokens 撤销一组刚注册但尚未对外发出的交互 token：同时移除进程内
// handler 并删除持久化记录，避免失败路径留下可被命中的孤儿回调。
func (r *Router) rollbackTokens(ctx context.Context, tokens []string) error {
	if r == nil || len(tokens) == 0 {
		return nil
	}
	cleanupCtx := context.WithoutCancel(ctx)
	var errs []error
	for _, token := range tokens {
		r.Unregister(token)
		if err := r.registry.Delete(cleanupCtx, token); err != nil {
			errs = append(errs, fmt.Errorf("interaction: rollback token %s: %w", token, err))
		}
	}
	return errors.Join(errs...)
}

// revokeTokens 尽力撤销旧提示的按钮 token：删除持久化记录并移除进程内 handler。
//
// 删除失败时保留 handler，让 generation 校验继续把残留旧 token 拒绝为
// ErrChoiceStale；清理失败只记录诊断日志，不影响已经发送的新提示。
func (r *Router) revokeTokens(ctx context.Context, tokens []string, keep map[string]struct{}) {
	if r == nil || len(tokens) == 0 {
		return
	}
	cleanupCtx := context.WithoutCancel(ctx)
	for _, token := range tokens {
		if token == "" {
			continue
		}
		if _, ok := keep[token]; ok {
			continue
		}
		if err := r.registry.Delete(cleanupCtx, token); err != nil {
			if r.log != nil {
				r.log.Warn("interaction: revoke stale choice token failed", "token", token, "error", err)
			}
			continue
		}
		r.Unregister(token)
	}
}

// DispatchInteraction 实现 engine.InteractionService。
func (r *Router) DispatchInteraction(c *engine.Context) (bool, error) {
	res, err := r.Route(c)
	return res.Handled, err
}

// Route 路由一次交互事件并返回结构化结果。
//
// 未知/过期/错用户/错会话/重放/重复投递都只体现在 Result.Outcome 里，
// 返回的 error 只表示 handler 失败或存储故障——调用方不应把“用户点错”当成
// 事件处理失败。
func (r *Router) Route(c *engine.Context) (Result, error) {
	if r == nil || c == nil {
		return Result{Outcome: OutcomeIgnored}, nil
	}
	ev := c.Event()
	if ev.Kind != event.KindInteraction {
		return Result{Outcome: OutcomeIgnored}, nil
	}
	token := TokenFromEvent(ev)
	if token == "" {
		return Result{Outcome: OutcomeNoToken}, nil
	}
	ctx := c.Context()
	rec, err := r.registry.Get(ctx, token)
	if err != nil {
		res := Result{Outcome: outcomeOf(err), Token: token, Err: err}
		if isDomainError(err) {
			return res, nil
		}
		// #385：存储故障必须返回 error，由调用方重试/DLQ，而不是当作未知 token 吞掉。
		return res, err
	}
	r.mu.Lock()
	closed := r.closed
	r.mu.Unlock()
	if closed {
		return Result{Outcome: OutcomeNoHandler, Token: token, Record: rec, Err: ErrNoHandler}, nil
	}
	id := InteractionID(ev)
	if !r.claim(id) {
		return Result{Outcome: OutcomeDuplicate, Token: token, Record: rec}, nil
	}
	claim := Claim{Chat: ev.Chat.ID, User: ev.Sender.ID, InteractionID: id}
	r.mu.Lock()
	entry, ok := r.handlers[token]
	if ok && !entry.expires.IsZero() && !r.now().Before(entry.expires) {
		delete(r.handlers, token)
		ok = false
	}
	r.mu.Unlock()
	if !ok {
		// 记录有效但当前进程没有闭包（重启/其它实例/并发消费后已被移除）：
		// 重读记录再校验，避免把“刚被并发消费”误报成 no_handler。
		fresh, freshErr := r.registry.Get(ctx, token)
		switch {
		case freshErr == nil:
			rec = fresh
		case !isDomainError(freshErr):
			r.unclaim(id)
			res := Result{Outcome: outcomeOf(freshErr), Token: token, Record: rec, Err: freshErr}
			return res, freshErr
		}
		if err := r.registry.Check(rec, claim); err != nil {
			return Result{Outcome: outcomeOf(err), Token: token, Record: rec, Err: err}, nil
		}
		// #559：尝试从持久化 handler 描述符重建可恢复 handler（choice/审批等）。
		rehydrated, resolveErr := r.resolveResumable(ctx, rec)
		if resolveErr != nil {
			if errors.Is(resolveErr, ErrNoHandler) || isDomainError(resolveErr) {
				r.log.Warn("interaction: no handler available for token",
					"token", token, "handler", rec.Handler, "kind", descriptorKind(rec.HandlerDescriptor), "error", resolveErr)
				return Result{Outcome: OutcomeNoHandler, Token: token, Record: rec, Err: resolveErr}, nil
			}
			// 恢复工厂的存储/系统失败必须释放平台交互 ID claim，允许重试。
			r.unclaim(id)
			res := Result{Outcome: OutcomeNoHandler, Token: token, Record: rec, Err: resolveErr}
			return res, resolveErr
		}
		entry.handler = rehydrated
	}
	consumed, err := r.registry.Consume(ctx, token, claim)
	if err != nil {
		res := Result{Outcome: outcomeOf(err), Token: token, Record: consumed, Err: err}
		if isDomainError(err) {
			return res, nil
		}
		// #385：消费阶段的存储故障不能留下 InteractionID claim，否则重试会被
		// 当成重复投递丢弃。
		r.unclaim(id)
		return res, err
	}
	if consumed.SingleUse {
		r.Unregister(token)
	}
	value := consumed.Payload
	if value == "" {
		value = token
	}
	result := Result{Handled: true, Outcome: OutcomeHandled, Token: token, Value: value, Record: consumed}
	if err := entry.handler(c, value); err != nil {
		if errors.Is(err, ErrChoiceStale) {
			// 旧提示按钮等业务域拒绝：不执行状态推进，也不当作存储/业务错误重试。
			result.Handled = false
			result.Value = ""
			result.Outcome = OutcomeStale
			result.Err = err
			return result, nil
		}
		result.Outcome = OutcomeFailed
		result.Err = err
		return result, fmt.Errorf("interaction: handler for token %s: %w", token, err)
	}
	return result, nil
}

// resolveResumable 按持久化描述符重建可恢复 handler（#559）。
//
// 旧记录/无描述符 token 返回 ErrNoHandler；描述符损坏/版本不支持返回 join 了
// ErrNoHandler 的 typed error；未注册 kind 返回 ErrNoHandler + Engine 类型的
// ErrInteractionHandlerNotRegistered；存储/系统错误原样返回以触发重试。
func (r *Router) resolveResumable(ctx context.Context, rec Record) (Handler, error) {
	if rec.descriptorErr != nil {
		return nil, errors.Join(ErrNoHandler, rec.descriptorErr)
	}
	desc := rec.HandlerDescriptor
	if desc == nil {
		return nil, ErrNoHandler
	}
	if err := desc.Validate(); err != nil {
		return nil, errors.Join(ErrNoHandler, err)
	}
	if desc.Kind == HandlerKindChoice {
		return r.resolveChoiceHandler(*desc, rec)
	}
	var factory engine.ResumableInteractionHandlerFactory
	r.mu.Lock()
	factory = r.resumable[desc.Kind]
	r.mu.Unlock()
	if factory == nil && r.engine != nil {
		factory, _ = r.engine.ResumableInteractionHandler(desc.Kind)
	}
	if factory == nil {
		return nil, errors.Join(ErrNoHandler, ErrHandlerKindUnregistered)
	}
	handler, err := factory(ctx, *desc)
	if err != nil {
		if errors.Is(err, ErrInvalidHandlerDescriptor) ||
			errors.Is(err, ErrUnsupportedHandlerDescriptor) ||
			errors.Is(err, ErrHandlerKindUnregistered) {
			return nil, errors.Join(ErrNoHandler, err)
		}
		if errors.Is(err, engine.ErrInteractionDescriptorInvalid) ||
			errors.Is(err, engine.ErrInteractionDescriptorUnsupported) ||
			errors.Is(err, engine.ErrInteractionHandlerNotRegistered) {
			return nil, errors.Join(ErrNoHandler, err)
		}
		return nil, err
	}
	if handler == nil {
		return nil, errors.Join(ErrNoHandler, ErrInvalidHandlerDescriptor)
	}
	return Handler(handler), nil
}

// resolveChoiceHandler 从描述符与持久化记录重建 AwaitChoice 回调（#559）。
func (r *Router) resolveChoiceHandler(desc HandlerDescriptor, rec Record) (Handler, error) {
	machine := desc.Params["machine"]
	if machine == "" || rec.Token == "" || rec.ChoiceGeneration == "" || rec.Payload == "" {
		return nil, errors.Join(ErrNoHandler, ErrInvalidHandlerDescriptor)
	}
	r.mu.Lock()
	mgr := r.fsm
	r.mu.Unlock()
	if mgr == nil {
		return nil, errors.Join(ErrNoHandler, ErrHandlerKindUnregistered)
	}
	binding := choiceBinding{
		Generation: rec.ChoiceGeneration,
		Index:      rec.ChoiceIndex,
		Token:      rec.Token,
		Value:      rec.Payload,
		Label:      rec.ChoiceLabel,
	}
	if binding.Label == "" {
		binding.Label = binding.Value
	}
	return func(ic *engine.Context, chosen string) error {
		return applyChoice(ic, mgr, machine, binding, chosen)
	}, nil
}

func descriptorKind(desc *HandlerDescriptor) string {
	if desc == nil {
		return ""
	}
	return desc.Kind
}

// claim 记录平台交互 ID；重复投递返回 false。
func (r *Router) claim(id string) bool {
	if id == "" {
		return true
	}
	now := r.now()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return false
	}
	if at, ok := r.seen[id]; ok && now.Sub(at) < r.dedupTTL {
		return false
	}
	if len(r.seen) >= r.maxDedup {
		r.sweepLocked(now)
	}
	if len(r.seen) >= r.maxDedup {
		// 仍然满：整体重建，宁可漏掉一次去重也不能无界增长。
		r.seen = make(map[string]time.Time)
	}
	r.seen[id] = now
	return true
}

// unclaim 撤销尚未形成确定消费/拒绝结果的 InteractionID 去重标记（#385）。
func (r *Router) unclaim(id string) {
	if id == "" {
		return
	}
	r.mu.Lock()
	delete(r.seen, id)
	r.mu.Unlock()
}

// isDomainError 报告 error 是否属于可转成非错误 Outcome 的业务拒绝域错误。
func isDomainError(err error) bool {
	return errors.Is(err, ErrUnknown) ||
		errors.Is(err, ErrExpired) ||
		errors.Is(err, ErrWrongUser) ||
		errors.Is(err, ErrWrongChat) ||
		errors.Is(err, ErrReplayed) ||
		errors.Is(err, ErrNoHandler) ||
		errors.Is(err, ErrInvalidHandlerDescriptor) ||
		errors.Is(err, ErrUnsupportedHandlerDescriptor) ||
		errors.Is(err, ErrHandlerKindUnregistered)
}

// sweepLocked 清理过期的 handler 与去重项；调用方必须持有 r.mu。
func (r *Router) sweepLocked(now time.Time) {
	if !r.nextSweep.IsZero() && now.Before(r.nextSweep) {
		return
	}
	r.nextSweep = now.Add(sweepInterval)
	for token, entry := range r.handlers {
		if !entry.expires.IsZero() && !now.Before(entry.expires) {
			delete(r.handlers, token)
		}
	}
	for id, at := range r.seen {
		if now.Sub(at) >= r.dedupTTL {
			delete(r.seen, id)
		}
	}
}

func outcomeOf(err error) Outcome {
	switch {
	case errors.Is(err, ErrExpired):
		return OutcomeExpired
	case errors.Is(err, ErrWrongUser):
		return OutcomeWrongUser
	case errors.Is(err, ErrWrongChat):
		return OutcomeWrongChat
	case errors.Is(err, ErrReplayed):
		return OutcomeReplayed
	case errors.Is(err, ErrNoHandler):
		return OutcomeNoHandler
	default:
		return OutcomeUnknown
	}
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}
