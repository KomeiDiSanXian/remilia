package middleware

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

// ErrCircuitOpen 是 circuit breaker 拒绝请求时的哨兵错误。
var ErrCircuitOpen = errors.New("middleware: circuit breaker open")

// ErrCircuitStateNotFound 由 CircuitStatePersister.Load 返回，表示尚未持久化过状态。
var ErrCircuitStateNotFound = errors.New("middleware: circuit state not found")

// CircuitStateVersion 是持久化熔断状态 JSON 的 schema 版本。
const CircuitStateVersion = 1

// CircuitBreakerState 是熔断器状态。
type CircuitBreakerState string

const (
	CircuitClosed   CircuitBreakerState = "closed"
	CircuitOpen     CircuitBreakerState = "open"
	CircuitHalfOpen CircuitBreakerState = "half-open"
)

// Valid 报告状态值是否合法。
func (s CircuitBreakerState) Valid() bool {
	switch s {
	case CircuitClosed, CircuitOpen, CircuitHalfOpen:
		return true
	default:
		return false
	}
}

// CircuitBreakerConfig 配置 CircuitBreaker。
type CircuitBreakerConfig struct {
	// FailureThreshold 是 Closed 状态下连续失败达到该次数后转为 Open，必须 > 0。
	FailureThreshold int
	// SuccessThreshold 是 HalfOpen 状态下连续成功达到该次数后转为 Closed，必须 > 0。
	SuccessThreshold int
	// ResetTimeout 是 Open 状态经过多久后允许进入 HalfOpen 探测，必须 > 0。
	ResetTimeout time.Duration
	// HalfOpenMaxRequests 是 HalfOpen 状态同时允许的在途探测请求上限，必须 > 0。
	HalfOpenMaxRequests int
	// HalfOpenTimeout 是 HalfOpen 状态最长持续时间；超过后重新 Open。0 表示不超时。
	HalfOpenTimeout time.Duration
	// IsFailure 可选；自定义哪些 error 计为失败。nil 时默认所有非 nil 且非
	// context.Canceled 的错误计为失败；err == nil 始终计为成功。
	IsFailure func(error) bool
}

// CircuitBreakerSnapshot 是熔断器状态快照与持久化格式。
type CircuitBreakerSnapshot struct {
	Version          int                 `json:"version"`
	State            CircuitBreakerState `json:"state"`
	Failures         int                 `json:"failures"`
	Successes        int                 `json:"successes"`
	LastFailure      time.Time           `json:"last_failure,omitzero"`
	HalfOpenInFlight int                 `json:"half_open_in_flight"`
	HalfOpenStarted  time.Time           `json:"half_open_started,omitzero"`
}

// CircuitStateChange 描述一次状态转换。
type CircuitStateChange struct {
	From CircuitBreakerState
	To   CircuitBreakerState
	At   time.Time
}

// CircuitRejectEvent 是熔断器拒绝请求时传给 hook 的低基数事件。
type CircuitRejectEvent struct {
	HandlerID    string
	MatcherGroup string
	EventKind    string
	State        CircuitBreakerState
	RetryAfter   time.Duration
}

// CircuitHooks 是熔断器可观测性回调集合；所有回调 panic 均被隔离。
type CircuitHooks struct {
	OnStateChange  func(CircuitStateChange)
	OnReject       func(CircuitRejectEvent)
	OnPersistError func(error)
}

// CircuitBreakerOption 配置 CircuitBreaker。
type CircuitBreakerOption func(*circuitBreakerOptions)

type circuitBreakerOptions struct {
	now        func() time.Time
	hooks      CircuitHooks
	persister  CircuitStatePersister
	hasPersist bool
}

// WithCircuitClock 注入时钟（测试/确定性场景）。
func WithCircuitClock(now func() time.Time) CircuitBreakerOption {
	return func(o *circuitBreakerOptions) {
		if now != nil {
			o.now = now
		}
	}
}

// WithCircuitHooks 设置可观测性回调。
func WithCircuitHooks(hooks CircuitHooks) CircuitBreakerOption {
	return func(o *circuitBreakerOptions) {
		o.hooks = hooks
	}
}

// WithCircuitStatePersister 启用状态持久化。
func WithCircuitStatePersister(persister CircuitStatePersister) CircuitBreakerOption {
	return func(o *circuitBreakerOptions) {
		o.persister = persister
		o.hasPersist = persister != nil
	}
}

// CircuitStatePersister 是熔断器状态持久化接口。
//
// Load 在尚无记录时返回 ErrCircuitStateNotFound；其它错误、损坏 JSON 或未来
// schema 版本会让 NewCircuitBreaker 失败（fail-closed），不会静默重置熔断状态。
// 实现必须按账号/租户/处理器键隔离；中间件自身在 JSON 中带 schema_version。
// Load/Save 不应回调同一个 CircuitBreaker 实例，避免重入死锁。
type CircuitStatePersister interface {
	Load(ctx context.Context) ([]byte, error)
	Save(ctx context.Context, data []byte) error
}

// StateCircuitPersister 是基于 state.Store 的 CircuitStatePersister。
// 调用方应传入已通过 state.Scoped 限定账号的 Store，并为每个 handler 使用唯一 Key。
type StateCircuitPersister struct {
	Store     state.Store
	Namespace string
	Key       string
}

func (p StateCircuitPersister) namespace() string {
	if p.Namespace == "" {
		return "circuit"
	}
	return p.Namespace
}

func (p StateCircuitPersister) validate() error {
	if p.Store == nil {
		return errors.New("middleware: circuit state store is nil")
	}
	if p.Key == "" {
		return errors.New("middleware: circuit state key is required")
	}
	return nil
}

// Load 实现 CircuitStatePersister。
func (p StateCircuitPersister) Load(ctx context.Context) ([]byte, error) {
	if err := p.validate(); err != nil {
		return nil, err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	data, err := p.Store.Get(ctx, p.namespace(), p.Key)
	if err != nil {
		if errors.Is(err, state.ErrNotFound) {
			return nil, ErrCircuitStateNotFound
		}
		return nil, err
	}
	return append([]byte(nil), data...), nil
}

// Save 实现 CircuitStatePersister。
func (p StateCircuitPersister) Save(ctx context.Context, data []byte) error {
	if err := p.validate(); err != nil {
		return err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return p.Store.Put(ctx, p.namespace(), p.Key, append([]byte(nil), data...))
}

// CircuitOpenError 是熔断器拒绝请求时的 typed error。
type CircuitOpenError struct {
	State      CircuitBreakerState
	RetryAfter time.Duration
}

// Error 实现 error。
func (e *CircuitOpenError) Error() string {
	if e == nil {
		return ErrCircuitOpen.Error()
	}
	if e.RetryAfter > 0 {
		return fmt.Sprintf("middleware: circuit breaker %s (retry after %s)", e.State, e.RetryAfter)
	}
	return fmt.Sprintf("middleware: circuit breaker %s", e.State)
}

// Unwrap 让 errors.Is(err, ErrCircuitOpen) 生效。
func (e *CircuitOpenError) Unwrap() error { return ErrCircuitOpen }

// CircuitBreaker 是带显式状态机、可选持久化和低基数 hooks 的熔断器（#710）。
type CircuitBreaker struct {
	cfg       CircuitBreakerConfig
	now       func() time.Time
	hooks     CircuitHooks
	persister CircuitStatePersister

	mu               sync.Mutex
	state            CircuitBreakerState
	failures         int
	successes        int
	lastFailure      time.Time
	halfOpenInFlight int
	halfOpenStarted  time.Time
}

// NewCircuitBreaker 构造熔断器并验证配置；启用持久化时加载并校验旧状态。
func NewCircuitBreaker(cfg CircuitBreakerConfig, opts ...CircuitBreakerOption) (*CircuitBreaker, error) {
	if cfg.FailureThreshold <= 0 {
		return nil, errors.New("middleware: circuit breaker FailureThreshold must be > 0")
	}
	if cfg.SuccessThreshold <= 0 {
		return nil, errors.New("middleware: circuit breaker SuccessThreshold must be > 0")
	}
	if cfg.ResetTimeout <= 0 {
		return nil, errors.New("middleware: circuit breaker ResetTimeout must be > 0")
	}
	if cfg.HalfOpenMaxRequests <= 0 {
		return nil, errors.New("middleware: circuit breaker HalfOpenMaxRequests must be > 0")
	}
	if cfg.HalfOpenTimeout < 0 {
		return nil, errors.New("middleware: circuit breaker HalfOpenTimeout must be >= 0")
	}
	o := circuitBreakerOptions{now: time.Now}
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}
	if o.now == nil {
		o.now = time.Now
	}
	cb := &CircuitBreaker{
		cfg:       cfg,
		now:       o.now,
		hooks:     o.hooks,
		persister: o.persister,
		state:     CircuitClosed,
	}
	if cb.persister != nil {
		data, err := cb.persister.Load(context.Background())
		switch {
		case err == nil:
			snap, err := decodeCircuitSnapshot(data, cfg)
			if err != nil {
				return nil, err
			}
			cb.restoreSnapshot(snap)
		case errors.Is(err, ErrCircuitStateNotFound):
			// 首次启动：保持 closed 初始状态。
		default:
			return nil, fmt.Errorf("middleware: circuit breaker load state: %w", err)
		}
	}
	return cb, nil
}

func decodeCircuitSnapshot(data []byte, cfg CircuitBreakerConfig) (CircuitBreakerSnapshot, error) {
	if len(data) == 0 {
		return CircuitBreakerSnapshot{}, errors.New("middleware: corrupt circuit state: empty record")
	}
	var snap CircuitBreakerSnapshot
	if err := jsonx.Unmarshal(data, &snap); err != nil {
		return CircuitBreakerSnapshot{}, fmt.Errorf("middleware: corrupt circuit state: %w", err)
	}
	if snap.Version != CircuitStateVersion {
		if snap.Version > CircuitStateVersion {
			return CircuitBreakerSnapshot{}, fmt.Errorf("middleware: unsupported future circuit state version %d", snap.Version)
		}
		return CircuitBreakerSnapshot{}, fmt.Errorf("middleware: invalid circuit state version %d", snap.Version)
	}
	if !snap.State.Valid() {
		return CircuitBreakerSnapshot{}, fmt.Errorf("middleware: invalid circuit state %q", snap.State)
	}
	if snap.Failures < 0 || snap.Successes < 0 || snap.HalfOpenInFlight < 0 {
		return CircuitBreakerSnapshot{}, errors.New("middleware: corrupt circuit state: negative counters")
	}
	if snap.HalfOpenInFlight > cfg.HalfOpenMaxRequests {
		return CircuitBreakerSnapshot{}, errors.New("middleware: corrupt circuit state: half-open probes exceed limit")
	}
	if snap.State == CircuitOpen && snap.LastFailure.IsZero() {
		return CircuitBreakerSnapshot{}, errors.New("middleware: corrupt circuit state: open without last_failure")
	}
	if snap.State == CircuitHalfOpen && snap.HalfOpenStarted.IsZero() {
		return CircuitBreakerSnapshot{}, errors.New("middleware: corrupt circuit state: half-open without start time")
	}
	return snap, nil
}

func (cb *CircuitBreaker) restoreSnapshot(snap CircuitBreakerSnapshot) {
	cb.state = snap.State
	cb.failures = snap.Failures
	cb.successes = snap.Successes
	cb.lastFailure = snap.LastFailure
	// #893：持久化快照中的在途半开探测属于已退出或崩溃的旧进程，恢复后没有
	// 对应的 handler 会调用 record 递减计数。若原样恢复，HalfOpenMaxRequests
	// 槽位会被永久占用（尤其 HalfOpenTimeout=0 时所有探测都会被拒绝）。
	// 因此把这些探测视为已死亡，恢复后从 0 重新计数。
	cb.halfOpenInFlight = 0
	cb.halfOpenStarted = snap.HalfOpenStarted
}

// State 返回当前状态（并发安全）。
func (cb *CircuitBreaker) State() CircuitBreakerState {
	if cb == nil {
		return CircuitOpen
	}
	cb.mu.Lock()
	defer cb.mu.Unlock()
	return cb.state
}

// Snapshot 返回当前状态快照（并发安全）。
func (cb *CircuitBreaker) Snapshot() CircuitBreakerSnapshot {
	if cb == nil {
		return CircuitBreakerSnapshot{}
	}
	cb.mu.Lock()
	defer cb.mu.Unlock()
	return cb.snapshotLocked()
}

func (cb *CircuitBreaker) snapshotLocked() CircuitBreakerSnapshot {
	return CircuitBreakerSnapshot{
		Version:          CircuitStateVersion,
		State:            cb.state,
		Failures:         cb.failures,
		Successes:        cb.successes,
		LastFailure:      cb.lastFailure,
		HalfOpenInFlight: cb.halfOpenInFlight,
		HalfOpenStarted:  cb.halfOpenStarted,
	}
}

// Middleware 返回包装 handler 的 engine.Middleware。
func (cb *CircuitBreaker) Middleware() engine.Middleware {
	return func(next engine.Handler) engine.Handler {
		return func(c *engine.Context) error {
			if cb == nil {
				return next(c)
			}
			return cb.handle(c, next)
		}
	}
}

type circuitAdmission struct {
	allowed     bool
	startState  CircuitBreakerState
	reject      *CircuitOpenError
	rejectEvent *CircuitRejectEvent
	transition  *CircuitStateChange
	persistErr  error
}

func (cb *CircuitBreaker) handle(c *engine.Context, next engine.Handler) (err error) {
	admission := cb.admit(c)
	emitCircuitAdmission(cb.hooks, admission)
	if !admission.allowed {
		return admission.reject
	}
	defer func() {
		if r := recover(); r != nil {
			// #893：handler panic 也必须先完成在途探测递减与失败计数再向外传播，
			// 否则上层 Engine.invoke recover 时熔断器会漏记失败或永久占用半开槽位。
			recordErr := fmt.Errorf("middleware: handler panic: %v", r)
			outcome := cb.record(c, admission.startState, recordErr, true)
			emitCircuitOutcome(cb.hooks, outcome)
			panic(r)
		}
		outcome := cb.record(c, admission.startState, err, false)
		emitCircuitOutcome(cb.hooks, outcome)
	}()
	err = next(c)
	return err
}

type circuitEffects struct {
	transitions []CircuitStateChange
	persistErrs []error
}

func emitCircuitAdmission(hooks CircuitHooks, admission circuitAdmission) {
	if admission.transition != nil {
		ev := *admission.transition
		invokeHook(func() {
			if hooks.OnStateChange != nil {
				hooks.OnStateChange(ev)
			}
		})
	}
	if admission.persistErr != nil {
		perr := admission.persistErr
		invokeHook(func() {
			if hooks.OnPersistError != nil {
				hooks.OnPersistError(perr)
			}
		})
	}
	if admission.reject != nil {
		if admission.rejectEvent != nil {
			ev := *admission.rejectEvent
			invokeHook(func() {
				if hooks.OnReject != nil {
					hooks.OnReject(ev)
				}
			})
		} else {
			invokeHook(func() {
				if hooks.OnReject != nil {
					hooks.OnReject(CircuitRejectEvent{
						State:      admission.reject.State,
						RetryAfter: admission.reject.RetryAfter,
					})
				}
			})
		}
	}
}

func emitCircuitOutcome(hooks CircuitHooks, outcome circuitEffects) {
	for _, transition := range outcome.transitions {
		ev := transition
		invokeHook(func() {
			if hooks.OnStateChange != nil {
				hooks.OnStateChange(ev)
			}
		})
	}
	for _, perr := range outcome.persistErrs {
		err := perr
		invokeHook(func() {
			if hooks.OnPersistError != nil {
				hooks.OnPersistError(err)
			}
		})
	}
}

func (cb *CircuitBreaker) admit(c *engine.Context) circuitAdmission {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	now := cb.now()
	admission := circuitAdmission{startState: cb.state}
	switch cb.state {
	case CircuitClosed:
		admission.allowed = true
		return admission
	case CircuitOpen:
		elapsed := now.Sub(cb.lastFailure)
		if elapsed < cb.cfg.ResetTimeout {
			remaining := cb.cfg.ResetTimeout - elapsed
			admission.reject = &CircuitOpenError{State: CircuitOpen, RetryAfter: remaining}
			admission.rejectEvent = cb.rejectEvent(c, CircuitOpen, remaining)
			return admission
		}
		from := cb.state
		cb.state = CircuitHalfOpen
		cb.successes = 0
		cb.halfOpenInFlight = 0
		cb.halfOpenStarted = now
		admission.startState = CircuitHalfOpen
		admission.transition = &CircuitStateChange{From: from, To: CircuitHalfOpen, At: now}
		// 进入 HalfOpen 后继续尝试占用一个探测槽。
		fallthrough
	case CircuitHalfOpen:
		if admission.startState == "" {
			admission.startState = CircuitHalfOpen
		}
		if cb.cfg.HalfOpenTimeout > 0 && now.Sub(cb.halfOpenStarted) >= cb.cfg.HalfOpenTimeout {
			from := cb.state
			cb.state = CircuitOpen
			cb.lastFailure = now
			cb.successes = 0
			cb.halfOpenInFlight = 0
			cb.halfOpenStarted = time.Time{}
			if admission.transition == nil {
				admission.transition = &CircuitStateChange{From: from, To: CircuitOpen, At: now}
			}
			admission.persistErr = cb.saveLocked()
			admission.reject = &CircuitOpenError{State: CircuitOpen, RetryAfter: cb.cfg.ResetTimeout}
			admission.rejectEvent = cb.rejectEvent(c, CircuitOpen, cb.cfg.ResetTimeout)
			return admission
		}
		if cb.halfOpenInFlight >= cb.cfg.HalfOpenMaxRequests {
			retryAfter := time.Duration(0)
			if cb.cfg.HalfOpenTimeout > 0 {
				retryAfter = max(cb.cfg.HalfOpenTimeout-now.Sub(cb.halfOpenStarted), 0)
			}
			admission.persistErr = cb.saveLocked()
			admission.reject = &CircuitOpenError{State: CircuitHalfOpen, RetryAfter: retryAfter}
			admission.rejectEvent = cb.rejectEvent(c, CircuitHalfOpen, retryAfter)
			return admission
		}
		cb.halfOpenInFlight++
		admission.allowed = true
		admission.persistErr = cb.saveLocked()
		return admission
	default:
		// 防御未知内部状态：fail closed。
		admission.reject = &CircuitOpenError{State: cb.state}
		admission.rejectEvent = cb.rejectEvent(c, cb.state, 0)
		return admission
	}
}

func (cb *CircuitBreaker) rejectEvent(c *engine.Context, state CircuitBreakerState, retryAfter time.Duration) *CircuitRejectEvent {
	return &CircuitRejectEvent{
		HandlerID:    c.HandlerID(),
		MatcherGroup: c.MatcherGroup(),
		EventKind:    string(c.Event().Kind),
		State:        state,
		RetryAfter:   retryAfter,
	}
}

func (cb *CircuitBreaker) record(c *engine.Context, startState CircuitBreakerState, err error, forcedFailure bool) circuitEffects {
	var effects circuitEffects
	isFailure := forcedFailure
	canceled := errors.Is(err, context.Canceled)
	if !isFailure && err != nil && !canceled {
		if cb.cfg.IsFailure != nil {
			isFailure = cb.cfg.IsFailure(err)
		} else {
			isFailure = true
		}
	}
	cb.mu.Lock()
	now := cb.now()
	dirty := false
	switch startState {
	case CircuitClosed:
		switch {
		case err == nil:
			if cb.state == CircuitClosed && cb.failures != 0 {
				cb.failures = 0
				dirty = true
			}
		case isFailure:
			if cb.state == CircuitClosed {
				cb.failures++
				dirty = true
				if cb.failures >= cb.cfg.FailureThreshold {
					from := cb.state
					cb.state = CircuitOpen
					cb.lastFailure = now
					cb.successes = 0
					cb.halfOpenInFlight = 0
					cb.halfOpenStarted = time.Time{}
					effects.transitions = append(effects.transitions, CircuitStateChange{From: from, To: CircuitOpen, At: now})
				}
			}
		}
	case CircuitHalfOpen:
		if cb.state == CircuitHalfOpen {
			if cb.halfOpenInFlight > 0 {
				cb.halfOpenInFlight--
				dirty = true
			}
			switch {
			case err == nil:
				cb.successes++
				dirty = true
				if cb.successes >= cb.cfg.SuccessThreshold {
					from := cb.state
					cb.state = CircuitClosed
					cb.failures = 0
					cb.successes = 0
					cb.halfOpenInFlight = 0
					cb.lastFailure = time.Time{}
					cb.halfOpenStarted = time.Time{}
					effects.transitions = append(effects.transitions, CircuitStateChange{From: from, To: CircuitClosed, At: now})
				}
			case isFailure:
				from := cb.state
				cb.state = CircuitOpen
				cb.failures = max(cb.failures, cb.cfg.FailureThreshold)
				cb.successes = 0
				cb.halfOpenInFlight = 0
				cb.lastFailure = now
				cb.halfOpenStarted = time.Time{}
				effects.transitions = append(effects.transitions, CircuitStateChange{From: from, To: CircuitOpen, At: now})
			}
		} else if isFailure && cb.state != CircuitOpen {
			// 迟到的半开探测失败：即使其它探测已把状态关闭，也重新打开。
			from := cb.state
			cb.state = CircuitOpen
			cb.failures = max(cb.failures, cb.cfg.FailureThreshold)
			cb.successes = 0
			cb.halfOpenInFlight = 0
			cb.lastFailure = now
			cb.halfOpenStarted = time.Time{}
			effects.transitions = append(effects.transitions, CircuitStateChange{From: from, To: CircuitOpen, At: now})
			dirty = true
		}
	}
	if dirty {
		if perr := cb.saveLocked(); perr != nil {
			effects.persistErrs = append(effects.persistErrs, perr)
		}
	}
	cb.mu.Unlock()
	return effects
}

func (cb *CircuitBreaker) saveLocked() error {
	if cb.persister == nil {
		return nil
	}
	data, err := jsonx.Marshal(cb.snapshotLocked())
	if err != nil {
		return fmt.Errorf("middleware: encode circuit state: %w", err)
	}
	if err := cb.persister.Save(context.Background(), data); err != nil {
		return fmt.Errorf("middleware: persist circuit state: %w", err)
	}
	return nil
}
