// Package fsm 提供 v2 的多步会话（有限状态）管理。
//
// 会话按 machine + chat/user 存储到 state.Store，并在引擎中注册一个高优先级
// matcher：存在活动会话时接管非命令消息，交给插件注册的 Handler 处理。
package fsm

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

const (
	namespace = "fsm"
	// endNamespace 存放 End 墓碑，与 session namespace 分开，避免出现在 Sessions 列表里。
	endNamespace = "fsm-end"
	// defaultSessionTTL 与 Definition.TTL 的默认值保持一致。
	defaultSessionTTL = 10 * time.Minute
	// cacheRevalidate 是本地会话缓存的最长未校验时间。
	// 修复 #203：缓存不再持有到 TTL 结束，而是定期回查 store，保证共享 store 的
	// 多个 Manager 能在一个较小窗口内观察到其它 Manager 的 End。
	cacheRevalidate = 5 * time.Second
	// casRetries 是 Begin/Save 在 CAS 冲突时的最大重试次数。
	casRetries = 4
	// sessionLockBuckets 是会话级互斥锁的分片数，避免为每个会话维护可增长的锁表。
	sessionLockBuckets = 64
)

// errSessionConflict 表示会话在多次 CAS 重试内持续被并发修改。
var errSessionConflict = errors.New("fsm: session changed concurrently")

// ErrUnknownMachine 表示会话机未注册（admin 写 API 用它映射 404，#187）。
var ErrUnknownMachine = errors.New("fsm: unknown machine")

// ErrInvalidSessionRef 表示取消会话时 machine/chat/user 组合非法（映射 400）。
var ErrInvalidSessionRef = errors.New("fsm: invalid session ref")

// Scope 决定会话按用户还是按会话（群/频道）隔离。
type Scope string

const (
	ScopeUser Scope = "user"
	ScopeChat Scope = "chat"
)

// SessionSchemaVersion 是 fsm 会话 JSON 记录当前 schema 版本。
const SessionSchemaVersion = 1

// ErrSessionIncompatible 表示会话记录 schema 版本高于当前二进制支持。
var ErrSessionIncompatible = errors.New("fsm: session schema incompatible")

// ErrSessionCorrupt 表示会话记录 JSON 损坏。
var ErrSessionCorrupt = errors.New("fsm: session record corrupt")

// Session 是一次多步会话。
type Session struct {
	SchemaVersion int            `json:"schema_version,omitempty"`
	Machine       string         `json:"machine"`
	Scope         Scope          `json:"scope"`
	ChatID        string         `json:"chat_id"`
	UserID        string         `json:"user_id"`
	State         string         `json:"state"`
	Data          map[string]any `json:"data,omitempty"`
	CreatedAt     time.Time      `json:"created_at"`
	UpdatedAt     time.Time      `json:"updated_at"`
	// Generation 是会话实例的代数：Begin 时单调递增，End/Save 用它做 CAS，
	// 过期句柄不能结束或覆盖更新代数的会话（修复 #279）。
	Generation uint64 `json:"generation,omitempty"`

	ended bool
	// baseHash 记录句柄加载或上次保存时 store 中原始记录的摘要；同代数保存
	// 发现内容已被其它并发更新时返回冲突，而不是静默覆盖（修复 #891）。
	// 不参与 JSON schema，旧数据与现有 API 保持不变。
	baseHash [sha256.Size]byte
	hasBase  bool
}

func (s *Session) markBase(raw []byte) {
	if s == nil {
		return
	}
	s.baseHash = sha256.Sum256(raw)
	s.hasBase = true
}

// baseMatches 校验句柄基线是否仍等于 store 原始内容。
//
// 通过 Manager 的 Begin/Get/Reload/AllSessions 获得的句柄都带有基线并参与
// 同代数冲突检测；外部手动构造、未经 Manager 读取的 Session 没有基线
// （hasBase=false），保持按代数 CAS 的旧行为（fail-open）以兼容既有直接
// 构造 Session 调用 Save 的用法。
func (s *Session) baseMatches(raw []byte) bool {
	return s == nil || !s.hasBase || s.baseHash == sha256.Sum256(raw)
}

// Set 写入会话数据。
func (s *Session) Set(key string, value any) {
	if s.Data == nil {
		s.Data = make(map[string]any)
	}
	s.Data[key] = value
}

// Get 读取会话数据。
func (s *Session) Get(key string) (any, bool) {
	v, ok := s.Data[key]
	return v, ok
}

// Handler 处理会话中的一条输入。
type Handler func(*engine.Context, *Session) error

// Definition 描述一个会话机。
type Definition struct {
	// Name 在账号内唯一。
	Name string
	// Initial 是 Begin 后的初始状态。
	Initial string
	// TTL 是会话空闲过期时间；默认 10 分钟。
	TTL time.Duration
	// Scope 默认 ScopeUser。
	Scope Scope
	// Handler 处理非命令输入。
	Handler Handler
}

type cachedSession struct {
	session *Session
	expires time.Time
}

// routeHandle 跟踪正在执行 route 的会话句柄（#364）。
// Begin 成功覆盖同一 key 时把旧句柄标记为 superseded，route 随后跳过 save。
type routeHandle struct {
	key        string
	superseded bool
}

// Manager 管理账号内的会话机与会话。
//
// Manager 的本地缓存只为降低读放大，允许与其它 Manager 共享同一个 state.Store：
//   - 缓存条目最长 cacheRevalidate 后会重新校验 store；
//   - End 会删除 session 记录并写入墓碑，其它 Manager 在重新校验时丢弃旧缓存；
//   - Save 不会重新创建已结束/已不存在于 store 的会话。
//
// 因此共享 store 时最多存在一个 cacheRevalidate 窗口的旧视图；跨进程读取仍应
// 接受该有界一致性，而不是假设缓存与 store 强同步。
type Manager struct {
	store state.Store

	mu     sync.RWMutex
	defs   map[string]Definition
	order  []string
	now    func() time.Time
	engine *engine.Engine

	cacheMu    sync.Mutex
	cache      map[string]cachedSession
	nextSweep  time.Time
	revalidate time.Duration

	// routeMu 保护 routeHandles，仅用于识别 handler 内的 Begin 重启（#364）。
	routeMu      sync.Mutex
	routeHandles map[*Session]*routeHandle

	// sessionLocks 按会话键分片串行化“读取-校验-保存”组合操作（#538）。
	// 不同会话可并行；固定分片保证锁表有界。
	sessionLocks [sessionLockBuckets]sync.Mutex
}

// New 创建 Manager；store 为 nil 时退化为内存。
func New(store state.Store) *Manager {
	if store == nil {
		store = state.NewMemory()
	}
	return &Manager{
		store:      store,
		defs:       make(map[string]Definition),
		now:        time.Now,
		cache:      make(map[string]cachedSession),
		revalidate: cacheRevalidate,
	}
}

// SetClock 注入会话时间/TTL 判定时钟（#231 离线回放/测试用）。
//
// 需要在注册会话机或处理事件之前调用；nil 表示保持默认 time.Now。
func (m *Manager) SetClock(now func() time.Time) *Manager {
	if m != nil && now != nil {
		m.now = now
	}
	return m
}

// Register 注册会话机定义。
func (m *Manager) Register(def Definition) error {
	if def.Name == "" {
		return errors.New("fsm: machine name is required")
	}
	if def.Handler == nil {
		return fmt.Errorf("fsm: machine %s: handler is required", def.Name)
	}
	if def.TTL <= 0 {
		def.TTL = 10 * time.Minute
	}
	if def.Scope == "" {
		def.Scope = ScopeUser
	}
	switch def.Scope {
	case ScopeUser, ScopeChat:
	default:
		return fmt.Errorf("fsm: machine %s: invalid scope %q", def.Name, def.Scope)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, exists := m.defs[def.Name]; exists {
		return fmt.Errorf("fsm: machine %s already registered", def.Name)
	}
	m.defs[def.Name] = def
	m.order = append(m.order, def.Name)
	return nil
}

// Attach 在引擎上注册会话路由 matcher；重复调用无副作用。
func (m *Manager) Attach(eng *engine.Engine) error {
	if eng == nil {
		return errors.New("fsm: engine is required")
	}
	m.mu.Lock()
	if m.engine == eng {
		m.mu.Unlock()
		return nil
	}
	m.engine = eng
	m.mu.Unlock()
	for _, kind := range []event.Kind{event.KindGroupMessage, event.KindPrivateMessage, event.KindGuildMessage} {
		// 只有存在活动会话时才命中；退出命令需要拦截以结束会话。
		rule := func(c *engine.Context) bool {
			if isExit(event.Content(c.Event())) {
				return m.hasAny(c)
			}
			_, ok := m.active(c)
			return ok
		}
		eng.On(kind, rule).
			ID("fsm/router/" + string(kind)).
			Priority(-1000).
			Block().
			Handle(m.route)
	}
	return nil
}

// route 处理会话中的输入。
func (m *Manager) route(c *engine.Context) error {
	text := strings.TrimSpace(event.Content(c.Event()))
	if isExit(text) {
		if err := m.endAll(c); err != nil {
			return err
		}
		return c.Reply(event.Segment{Type: event.SegmentText, Text: "已退出当前会话。"})
	}
	def, session, ok := m.activeSession(c)
	if !ok {
		return nil
	}
	m.trackRouteHandle(session)
	defer m.untrackRouteHandle(session)
	if err := def.Handler(c, session); err != nil {
		return err
	}
	// 修复 #364：handler 通过 Begin 重启会话后，旧句柄已被新代数替代，
	// 跳过旧句柄的 save，避免 stale-generation 错误或覆盖新会话。
	if m.routeHandleSuperseded(session) {
		return nil
	}
	session.UpdatedAt = m.now()
	// 只更新 store 中代数仍然匹配的会话（修复 #203/#279）。
	return m.save(c.Context(), session, def.TTL)
}

func (m *Manager) trackRouteHandle(s *Session) {
	m.routeMu.Lock()
	if m.routeHandles == nil {
		m.routeHandles = make(map[*Session]*routeHandle)
	}
	m.routeHandles[s] = &routeHandle{key: key(s)}
	m.routeMu.Unlock()
}

func (m *Manager) untrackRouteHandle(s *Session) {
	m.routeMu.Lock()
	delete(m.routeHandles, s)
	m.routeMu.Unlock()
}

// markSuperseded 在 Begin 成功替换会话后标记同 key 的旧 route 句柄。
func (m *Manager) markSuperseded(k string) {
	m.routeMu.Lock()
	for _, h := range m.routeHandles {
		if h.key == k {
			h.superseded = true
		}
	}
	m.routeMu.Unlock()
}

func (m *Manager) routeHandleSuperseded(s *Session) bool {
	m.routeMu.Lock()
	defer m.routeMu.Unlock()
	h := m.routeHandles[s]
	return h != nil && h.superseded
}

func (m *Manager) active(c *engine.Context) (string, bool) {
	_, _, ok := m.activeSession(c)
	return "", ok
}

func (m *Manager) hasAny(c *engine.Context) bool {
	_, _, ok := m.activeSession(c)
	if ok {
		return true
	}
	m.mu.RLock()
	defs := make([]Definition, 0, len(m.order))
	for _, name := range m.order {
		defs = append(defs, m.defs[name])
	}
	m.mu.RUnlock()
	for _, def := range defs {
		if _, err := m.load(c.Context(), def, c.Event()); err == nil {
			return true
		}
	}
	return false
}

func (m *Manager) activeSession(c *engine.Context) (Definition, *Session, bool) {
	text := strings.TrimSpace(event.Content(c.Event()))
	if text == "" || isExit(text) {
		return Definition{}, nil, false
	}
	if strings.HasPrefix(text, "/") {
		return Definition{}, nil, false
	}
	m.mu.RLock()
	defs := make([]Definition, 0, len(m.order))
	for _, name := range m.order {
		defs = append(defs, m.defs[name])
	}
	m.mu.RUnlock()
	for _, def := range defs {
		s, err := m.load(c.Context(), def, c.Event())
		if err == nil {
			return def, s, true
		}
	}
	return Definition{}, nil, false
}

// Begin 创建（或覆盖）一个会话。
func (m *Manager) Begin(ctx context.Context, c *engine.Context, machine string) (*Session, error) {
	def, ok := m.definition(machine)
	if !ok {
		return nil, fmt.Errorf("fsm: unknown machine %q", machine)
	}
	now := m.now()
	s := &Session{
		SchemaVersion: SessionSchemaVersion,
		Machine:       def.Name,
		Scope:         def.Scope,
		ChatID:        c.Event().Chat.ID,
		UserID:        c.Event().Sender.ID,
		State:         def.Initial,
		Data:          make(map[string]any),
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	if err := m.begin(ctx, s, def.TTL); err != nil {
		return nil, err
	}
	m.markSuperseded(key(s))
	return s, nil
}

// begin 以单调代数创建（或覆盖）会话。
//
// 修复 #279：新代数取 store 中会话代数与 End 墓碑代数的最大值 + 1，并通过
// CAS 写入；并发到达的旧 End 只能写入更低代数的墓碑，无法遮蔽新会话。
func (m *Manager) begin(ctx context.Context, s *Session, ttl time.Duration) error {
	k := key(s)
	for range casRetries {
		old, gen, err := m.storedSession(ctx, k)
		if err != nil {
			return err
		}
		// 墓碑代数是新代数必须越过的下界（没有墓碑时为 0）。
		tomb, hasTomb, err := m.lookupTombstone(ctx, k)
		if err != nil {
			return err
		}
		if hasTomb && tomb > gen {
			gen = tomb
		}
		if gen == math.MaxUint64 {
			return fmt.Errorf("fsm: session %s generation exhausted", k)
		}
		s.SchemaVersion = SessionSchemaVersion
		s.Generation = gen + 1
		raw, err := jsonx.Marshal(s)
		if err != nil {
			return err
		}
		ok, err := state.CASWithTTL(ctx, m.store, namespace, k, old, raw, ttl)
		if err != nil {
			return err
		}
		if ok {
			s.ended = false
			s.markBase(raw)
			m.cachePut(k, s, ttl)
			return nil
		}
	}
	return fmt.Errorf("fsm: create session %s: %w", k, errSessionConflict)
}

// Get 读取当前事件对应的活动会话。
func (m *Manager) Get(ctx context.Context, c *engine.Context, machine string) (*Session, error) {
	def, ok := m.definition(machine)
	if !ok {
		return nil, fmt.Errorf("fsm: unknown machine %q", machine)
	}
	return m.load(ctx, def, c.Event())
}

// End 结束会话。
//
// 修复 #203：删除 session 后写入 End 墓碑（TTL 覆盖 revalidate + session TTL），
// 共享同一个 store 的其它 Manager 会在缓存重新校验时看到并丢弃旧会话。
// 修复 #279：墓碑带会话代数，删除前按代数与原始内容做 CAS；过期句柄既不能
// 删除也不能墓碑遮蔽 Begin 之后创建的新会话。
func (m *Manager) End(ctx context.Context, s *Session) error {
	if s == nil || s.ended {
		// 同一个句柄重复 End 是幂等的；跨代数的过期句柄在下面按 ErrNotFound 处理。
		return nil
	}
	k := key(s)
	old, gen, err := m.storedSession(ctx, k)
	if err != nil {
		m.cacheDelete(k)
		return err
	}
	if old == nil || gen != s.Generation {
		m.cacheDelete(k)
		return fmt.Errorf("fsm: session %s generation %d is stale (store has %d): %w",
			k, s.Generation, gen, state.ErrNotFound)
	}
	// 先写带代数的墓碑，再按原始内容条件删除。并发的 Begin 会读到墓碑并把新
	// 代数提升到墓碑之上，因此这个墓碑不会遮蔽新会话。
	tomb := []byte(strconv.FormatUint(s.Generation, 10))
	if err := m.store.Put(ctx, endNamespace, k, tomb, state.WithTTL(m.tombstoneTTL(s.Machine))); err != nil {
		m.cacheDelete(k)
		return err
	}
	for range casRetries {
		ok, err := state.DeleteIf(ctx, m.store, namespace, k, old)
		if err != nil {
			// 墓碑已写入：删除失败也要立即失效缓存，使 Get/Sessions/AllSessions
			// 与墓碑一致；不标记 ended，调用方可用同一句柄重试 End 清理残留记录。
			m.cacheDelete(k)
			return err
		}
		if ok {
			s.ended = true
			m.cacheDelete(k)
			return nil
		}
		// 代数相同但内容被并发 Save 更新：重新读取原始内容后重试删除。
		old, gen, err = m.storedSession(ctx, k)
		if err != nil {
			m.cacheDelete(k)
			return err
		}
		if old == nil || gen != s.Generation {
			// 其它 End 已删除会话，或 Begin 已创建新代数：当前句柄过期。
			s.ended = true
			m.cacheDelete(k)
			return fmt.Errorf("fsm: session %s changed during End: %w", k, state.ErrNotFound)
		}
	}
	// 重试耗尽：保留墓碑并失效缓存，但不标记 ended，以便稍后重试 End 清理。
	m.cacheDelete(k)
	return fmt.Errorf("fsm: session %s changed during End: %w", k, state.ErrNotFound)
}

// WithSessionLock 在会话键对应的互斥锁内执行 fn。
//
// 同一账号内同一 machine/chat/user 会话的选择推进等组合操作串行执行，保证
// 先读取并校验待选数据、再保存状态的过程不会被并发点击或新提示插入；不同
// 会话之间不互相阻塞（#538）。
func (m *Manager) WithSessionLock(c *engine.Context, machine string, fn func() error) error {
	if m == nil || c == nil {
		return errors.New("fsm: context is required")
	}
	def, ok := m.definition(machine)
	if !ok {
		return fmt.Errorf("fsm: unknown machine %q", machine)
	}
	k, err := sessionKey(def, c.Event())
	if err != nil {
		return err
	}
	return m.withSessionKeyLock(k, fn)
}

// WithSessionKeyLock 按已加载会话的键串行执行 fn（用于无事件上下文的会话更新）。
func (m *Manager) WithSessionKeyLock(s *Session, fn func() error) error {
	if m == nil || s == nil {
		return errors.New("fsm: session is required")
	}
	return m.withSessionKeyLock(key(s), fn)
}

func (m *Manager) withSessionKeyLock(k string, fn func() error) error {
	if fn == nil {
		return nil
	}
	lock := &m.sessionLocks[sessionLockIndex(k)]
	lock.Lock()
	defer lock.Unlock()
	return fn()
}

func sessionLockIndex(k string) uint64 {
	const (
		offset64 = 14695981039346656037
		prime64  = 1099511628211
	)
	h := uint64(offset64)
	for i := range len(k) {
		h ^= uint64(k[i])
		h *= prime64
	}
	return h % sessionLockBuckets
}

// Reload 按会话标识从 store 重新读取当前会话，不返回本地缓存中的旧视图。
//
// 交互回调等没有最新事件会话句柄的路径用它获取待选数据后再决定是否保存；
// 会话不存在、已结束或墓碑代数不低于会话代数时返回 state.ErrNotFound。
func (m *Manager) Reload(ctx context.Context, s *Session) (*Session, error) {
	if m == nil || s == nil {
		return nil, errors.New("fsm: session is required")
	}
	def, ok := m.definition(s.Machine)
	if !ok {
		return nil, fmt.Errorf("fsm: unknown machine %q", s.Machine)
	}
	k := key(s)
	raw, err := m.store.Get(ctx, namespace, k)
	if err != nil {
		return nil, err
	}
	latest, err := decodeSessionRecord(raw)
	if err != nil {
		return nil, fmt.Errorf("fsm: decode session: %w", err)
	}
	if latest.Machine != def.Name {
		return nil, errors.New("fsm: session machine mismatch")
	}
	tomb, hasTomb, err := m.lookupTombstone(ctx, k)
	if err != nil {
		return nil, err
	}
	if hasTomb && tomb >= latest.Generation {
		m.cacheDelete(k)
		return nil, state.ErrNotFound
	}
	// 修复 #573：Reload 同样按 UpdatedAt+TTL 判定过期，不返回 store 中残留的过期记录。
	now := m.now()
	remaining := sessionTTL(def)
	if !latest.UpdatedAt.IsZero() {
		remaining = latest.UpdatedAt.Add(remaining).Sub(now)
	}
	if remaining <= 0 {
		m.cacheDelete(k)
		return nil, state.ErrNotFound
	}
	latest.markBase(raw)
	m.cachePut(k, &latest, remaining)
	return cloneSession(&latest), nil
}

// sessionTTL 返回会话机有效 TTL；未注册/零值定义与 AllSessions 一致回退默认 TTL。
func sessionTTL(def Definition) time.Duration {
	if def.TTL > 0 {
		return def.TTL
	}
	return defaultSessionTTL
}

// sessionExpired 按 Manager 时钟判断会话是否到达或超过 UpdatedAt+TTL。
// UpdatedAt 为零的旧记录保持兼容，按未过期处理。
func (m *Manager) sessionExpired(def Definition, s *Session, now time.Time) bool {
	if s == nil || s.UpdatedAt.IsZero() {
		return false
	}
	return !now.Before(s.UpdatedAt.Add(sessionTTL(def)))
}

// Save 持久化会话（End 后调用无效）。
//
// 修复 #203：Save 不会重新创建 store 中已不存在的会话。
// 修复 #279：Save 以会话代数为条件做 CAS；过期句柄无法覆盖 Begin 之后的新会话，
// CAS 冲突时重新读取并校验代数，而不是直接 Put。
// 修复 #891：同一代数下若 store 内容已被其它并发 Save 修改，Save 返回冲突错误
// 而不是用旧句柄快照静默覆盖较新数据。
func (m *Manager) Save(ctx context.Context, s *Session) error {
	if s == nil || s.ended {
		return nil
	}
	def, ok := m.definition(s.Machine)
	if !ok {
		return fmt.Errorf("fsm: unknown machine %q", s.Machine)
	}
	s.SchemaVersion = SessionSchemaVersion
	s.UpdatedAt = m.now()
	return m.save(ctx, s, def.TTL)
}

// Reset 把会话恢复到初始状态。
func (m *Manager) Reset(ctx context.Context, s *Session) error {
	if s == nil {
		return nil
	}
	def, ok := m.definition(s.Machine)
	if !ok {
		return fmt.Errorf("fsm: unknown machine %q", s.Machine)
	}
	s.State = def.Initial
	s.Data = make(map[string]any)
	return m.Save(ctx, s)
}

// Machines 返回已注册会话机名。
func (m *Manager) Machines() []string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return append([]string(nil), m.order...)
}

func (m *Manager) definition(name string) (Definition, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	def, ok := m.defs[name]
	return def, ok
}

// load 从缓存或 store 加载会话；超过 UpdatedAt+TTL（按 Manager 时钟判定）的记录
// 视为不存在，即使 store 因时钟差异、保留策略或后端延迟尚未驱逐该 key。
func (m *Manager) load(ctx context.Context, def Definition, ev event.Event) (*Session, error) {
	key, err := sessionKey(def, ev)
	if err != nil {
		return nil, err
	}
	// 修复 #573：缓存命中前同样按当前定义 TTL 校验，避免 reload/时钟变化后缓存
	// 把已过期会话继续返回给活跃路由。
	if cached, ok := m.cacheGet(key); ok {
		if m.sessionExpired(def, cached, m.now()) {
			m.cacheDelete(key)
			return nil, state.ErrNotFound
		}
		// 修复 #891：缓存命中同样校验墓碑，避免 End 墓碑写入后本地缓存仍
		// 返回已结束会话。
		tomb, hasTomb, err := m.lookupTombstone(ctx, key)
		if err != nil {
			return nil, err
		}
		if hasTomb && tomb >= cached.Generation {
			m.cacheDelete(key)
			return nil, state.ErrNotFound
		}
		return cached, nil
	}
	// 缓存未命中：读 store，再用墓碑代数判断会话是否已被 End（修复 #203/#279）。
	raw, err := m.store.Get(ctx, namespace, key)
	if err != nil {
		return nil, err
	}
	s, err := decodeSessionRecord(raw)
	if err != nil {
		return nil, fmt.Errorf("fsm: decode session: %w", err)
	}
	if s.Machine != def.Name {
		return nil, errors.New("fsm: session machine mismatch")
	}
	tomb, hasTomb, err := m.lookupTombstone(ctx, key)
	if err != nil {
		return nil, err
	}
	// 墓碑只对代数不高于它的会话生效；旧版本墓碑 "1" 和写入代数 0 的
	// 墓碑 "0" 都能结束代数为 0 的旧记录。
	if hasTomb && tomb >= s.Generation {
		m.cacheDelete(key)
		return nil, state.ErrNotFound
	}
	now := m.now()
	// 修复 #573：Manager 时钟与 backend TTL 时钟可能不同，load/Get/AllSessions 必须
	// 统一按 UpdatedAt+def.TTL 判定过期；过期记录不得返回也不得写入缓存。
	if m.sessionExpired(def, &s, now) {
		m.cacheDelete(key)
		return nil, state.ErrNotFound
	}
	// 修复 #199：store 的 TTL 从最后一次 Save 的 UpdatedAt 起算，缓存只能用剩余 TTL，
	// 否则重新加载会把会话寿命再延长一个完整 TTL，超过 store 的实际过期时间。
	remaining := sessionTTL(def)
	if !s.UpdatedAt.IsZero() {
		remaining = s.UpdatedAt.Add(remaining).Sub(now)
	}
	s.markBase(raw)
	m.cachePut(key, &s, remaining)
	return cloneSession(&s), nil
}

// save 以会话代数为条件写入 store（修复 #279）。
func (m *Manager) save(ctx context.Context, s *Session, ttl time.Duration) error {
	if s == nil || s.ended {
		return nil
	}
	s.SchemaVersion = SessionSchemaVersion
	k := key(s)
	rawNew, err := jsonx.Marshal(s)
	if err != nil {
		return err
	}
	for range casRetries {
		old, gen, err := m.storedSession(ctx, k)
		if err != nil {
			m.cacheDelete(k)
			return err
		}
		if old == nil {
			m.cacheDelete(k)
			return fmt.Errorf("fsm: session %s no longer exists: %w", k, state.ErrNotFound)
		}
		tomb, hasTomb, err := m.lookupTombstone(ctx, k)
		if err != nil {
			m.cacheDelete(k)
			return err
		}
		if hasTomb && tomb >= s.Generation {
			m.cacheDelete(k)
			return fmt.Errorf("fsm: session %s already ended: %w", k, state.ErrNotFound)
		}
		if gen != s.Generation {
			m.cacheDelete(k)
			return fmt.Errorf("fsm: session %s generation %d is stale (store has %d): %w",
				k, s.Generation, gen, state.ErrNotFound)
		}
		// 修复 #891：代数相同但存储内容已变化，说明存在同代数的并发写入；
		// 返回冲突而不是用当前句柄覆盖更新后的数据。
		if !s.baseMatches(old) {
			m.cacheDelete(k)
			return fmt.Errorf("fsm: save session %s: %w", k, errSessionConflict)
		}
		ok, err := m.casWrite(ctx, k, old, rawNew, ttl)
		if err != nil {
			m.cacheDelete(k)
			return err
		}
		if ok {
			s.markBase(rawNew)
			m.cachePut(k, s, ttl)
			return nil
		}
		// CAS 冲突：重新读取并校验代数，避免覆盖 Begin 创建的新会话。
	}
	m.cacheDelete(k)
	return fmt.Errorf("fsm: save session %s: %w", k, errSessionConflict)
}

// casWrite 使用后端的原子 CAS+TTL 扩展刷新会话 TTL。
//
// 未实现 state.TTLCAS 的自定义 Store 只做普通 CAS（保留旧 TTL），不使用
// CAS + Put 组合，否则两步之间仍可能覆盖并发 Begin 创建的新会话（修复 #279）。
func (m *Manager) casWrite(ctx context.Context, k string, old, new []byte, ttl time.Duration) (bool, error) {
	if _, ok := m.store.(state.TTLCAS); ok {
		return state.CASWithTTL(ctx, m.store, namespace, k, old, new, ttl)
	}
	return m.store.CAS(ctx, namespace, k, old, new)
}

// sessionRecordGeneration 只解析记录中的 generation 字段，供列表过滤墓碑使用。
func sessionRecordGeneration(raw []byte) (uint64, bool) {
	var meta struct {
		Generation uint64 `json:"generation"`
	}
	if err := jsonx.Unmarshal(raw, &meta); err != nil {
		return 0, false
	}
	return meta.Generation, true
}

// storedSession 读取 store 中的原始记录与代数；不存在时返回 (nil, 0, nil)。
//
// 只解码 generation 字段，避免 Save 每次都比较整个会话 JSON（#181 基准）。
func (m *Manager) storedSession(ctx context.Context, k string) ([]byte, uint64, error) {
	raw, err := m.store.Get(ctx, namespace, k)
	if err != nil {
		if errors.Is(err, state.ErrNotFound) {
			return nil, 0, nil
		}
		return nil, 0, err
	}
	var meta struct {
		Generation    uint64 `json:"generation"`
		SchemaVersion int    `json:"schema_version,omitempty"`
	}
	if err := jsonx.Unmarshal(raw, &meta); err != nil {
		return nil, 0, fmt.Errorf("%w: decode stored session: %v", ErrSessionCorrupt, err)
	}
	switch {
	case meta.SchemaVersion == 0:
		return nil, 0, fmt.Errorf("%w: missing schema_version (pre-2.0 sessions are unsupported)", ErrSessionIncompatible)
	case meta.SchemaVersion > SessionSchemaVersion:
		return nil, 0, fmt.Errorf("%w: schema_version %d (want <= %d)", ErrSessionIncompatible, meta.SchemaVersion, SessionSchemaVersion)
	case meta.SchemaVersion < 0:
		return nil, 0, fmt.Errorf("%w: negative schema_version", ErrSessionCorrupt)
	}
	return raw, meta.Generation, nil
}

func decodeSessionRecord(raw []byte) (Session, error) {
	var s Session
	if err := jsonx.Unmarshal(raw, &s); err != nil {
		return Session{}, fmt.Errorf("%w: %v", ErrSessionCorrupt, err)
	}
	switch {
	case s.SchemaVersion == 0:
		return Session{}, fmt.Errorf("%w: missing schema_version (pre-2.0 sessions are unsupported)", ErrSessionIncompatible)
	case s.SchemaVersion > SessionSchemaVersion:
		return Session{}, fmt.Errorf("%w: schema_version %d (want <= %d)", ErrSessionIncompatible, s.SchemaVersion, SessionSchemaVersion)
	case s.SchemaVersion < 0:
		return Session{}, fmt.Errorf("%w: negative schema_version", ErrSessionCorrupt)
	}
	return s, nil
}

// lookupTombstone 返回 End 墓碑记录的会话代数以及墓碑是否存在。
//
// 修复 #891 复审：墓碑代数 0（记录内容 "0"）与“没有墓碑”必须区分；前者
// 应结束代数为 0 的旧 schema v1 会话。旧版本墓碑写的是 "1"，可以正常解析；
// 无法解析的值按“已结束”处理，返回最大代数，让旧数据仍然生效。
func (m *Manager) lookupTombstone(ctx context.Context, k string) (uint64, bool, error) {
	raw, err := m.store.Get(ctx, endNamespace, k)
	switch {
	case err == nil:
		gen, parseErr := strconv.ParseUint(strings.TrimSpace(string(raw)), 10, 64)
		if parseErr != nil {
			return math.MaxUint64, true, nil
		}
		return gen, true, nil
	case errors.Is(err, state.ErrNotFound):
		return 0, false, nil
	default:
		return 0, false, err
	}
}

// tombstoneGen 返回 End 墓碑记录的会话代数；不存在时返回 0。
func (m *Manager) tombstoneGen(ctx context.Context, k string) (uint64, error) {
	gen, _, err := m.lookupTombstone(ctx, k)
	return gen, err
}

// tombstoneTTL 保证墓碑比任何缓存视图活得更久（revalidation + session TTL）。
func (m *Manager) tombstoneTTL(machine string) time.Duration {
	ttl := defaultSessionTTL
	if def, ok := m.definition(machine); ok && def.TTL > 0 {
		ttl = def.TTL
	}
	if m.revalidate > 0 {
		ttl += m.revalidate
	}
	return ttl
}

func (m *Manager) cacheGet(key string) (*Session, bool) {
	m.cacheMu.Lock()
	defer m.cacheMu.Unlock()
	entry, ok := m.cache[key]
	if !ok {
		return nil, false
	}
	if !entry.expires.IsZero() && !m.now().Before(entry.expires) {
		delete(m.cache, key)
		return nil, false
	}
	return cloneSession(entry.session), true
}

func (m *Manager) cachePut(key string, s *Session, ttl time.Duration) {
	if s == nil {
		return
	}
	now := m.now()
	// 修复 #203：缓存存活时间不超过 revalidation 间隔，保证共享 store 的
	// 其它 Manager 能在一个小窗口内观察到 End；#199 的剩余 TTL 仍作为上限。
	life := ttl
	if life > 0 && m.revalidate > 0 && life > m.revalidate {
		life = m.revalidate
	}
	expires := time.Time{}
	if life > 0 {
		expires = now.Add(life)
	}
	m.cacheMu.Lock()
	if m.nextSweep.IsZero() || !now.Before(m.nextSweep) {
		for k, entry := range m.cache {
			if !entry.expires.IsZero() && !now.Before(entry.expires) {
				delete(m.cache, k)
			}
		}
		m.nextSweep = now.Add(time.Minute)
	}
	m.cache[key] = cachedSession{session: cloneSession(s), expires: expires}
	m.cacheMu.Unlock()
}

func (m *Manager) cacheDelete(key string) {
	m.cacheMu.Lock()
	delete(m.cache, key)
	m.cacheMu.Unlock()
}

func (m *Manager) endAll(c *engine.Context) error {
	m.mu.RLock()
	defs := make([]Definition, 0, len(m.order))
	for _, name := range m.order {
		defs = append(defs, m.defs[name])
	}
	m.mu.RUnlock()
	var errs []error
	for _, def := range defs {
		s, err := m.load(c.Context(), def, c.Event())
		if err != nil {
			continue
		}
		if err := m.End(c.Context(), s); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// Sessions 返回某会话机的活动会话 key（用于诊断/管理）。
//
// 修复 #891：即使 End 写入墓碑后条件删除失败导致 store 仍保留会话记录，
// 墓碑代数不高于会话代数的记录也不再出现在活动会话列表中。
func (m *Manager) Sessions(ctx context.Context, machine string) ([]string, error) {
	items, err := m.store.List(ctx, namespace, machine+"/", 0)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		gen, ok := sessionRecordGeneration(item.Value)
		if ok {
			tomb, hasTomb, err := m.lookupTombstone(ctx, item.Key)
			if err != nil {
				return nil, err
			}
			if hasTomb && tomb >= gen {
				continue
			}
		}
		out = append(out, item.Key)
	}
	sort.Strings(out)
	return out, nil
}

// AllSessions 返回所有已注册会话机的活动会话快照（按 machine/chat/user 排序，#430）。
//
// 过期但尚未被清理的会话不会返回；调用方获得的是副本，修改不会影响 store。
func (m *Manager) AllSessions(ctx context.Context) ([]Session, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.mu.RLock()
	defs := make([]Definition, 0, len(m.order))
	for _, name := range m.order {
		if def, ok := m.defs[name]; ok {
			defs = append(defs, def)
		}
	}
	m.mu.RUnlock()
	now := m.now()
	out := make([]Session, 0)
	for _, def := range defs {
		items, err := m.store.List(ctx, namespace, machinePrefix(def.Name), 0)
		if err != nil {
			return nil, err
		}
		for _, item := range items {
			s, decErr := decodeSessionRecord(item.Value)
			if decErr != nil || s.Machine != def.Name {
				// 损坏或未来版本记录保留原字节，不在此处删除或覆盖。
				continue
			}
			if m.sessionExpired(def, &s, now) {
				continue
			}
			// 修复 #891：墓碑代数不高于会话代数时视为已结束，即使会话记录
			// 因 End 条件删除失败仍留在 store 中也不列出。
			tomb, hasTomb, tombErr := m.lookupTombstone(ctx, item.Key)
			if tombErr != nil {
				return nil, tombErr
			}
			if hasTomb && tomb >= s.Generation {
				continue
			}
			// 修复 #891 复审：AllSessions 返回的快照同样携带当前存储内容基线，
			// 防止基于旧快照的 Save 绕过同代数内容冲突检测静默覆盖新数据。
			s.markBase(item.Value)
			out = append(out, s)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Machine != out[j].Machine {
			return out[i].Machine < out[j].Machine
		}
		if out[i].ChatID != out[j].ChatID {
			return out[i].ChatID < out[j].ChatID
		}
		return out[i].UserID < out[j].UserID
	})
	return out, nil
}

func machinePrefix(machine string) string {
	return machine + "/"
}

// Cancel 结束指定 machine/chat/user 的活动会话（#187）。
//
// 它不走事件路径，而是直接读取 store 中的当前会话并按 Generation 做 CAS，
// 因此 admin 可以在没有 engine.Context 的情况下取消会话。返回 false 表示
// 没有活动会话（已结束、已过期或从未开始）；未知 machine 返回
// ErrUnknownMachine。userID 对 chat-scope 会话被忽略。
func (m *Manager) Cancel(ctx context.Context, machine, chatID, userID string) (bool, error) {
	def, ok := m.definition(machine)
	if !ok {
		return false, fmt.Errorf("%w: %q", ErrUnknownMachine, machine)
	}
	if strings.TrimSpace(chatID) == "" {
		return false, fmt.Errorf("%w: chat id is required", ErrInvalidSessionRef)
	}
	if def.Scope == ScopeUser && strings.TrimSpace(userID) == "" {
		return false, fmt.Errorf("%w: sender id is required", ErrInvalidSessionRef)
	}
	k := sessionKeyRaw(def.Name, def.Scope, chatID, userID)
	raw, err := m.store.Get(ctx, namespace, k)
	if err != nil {
		if errors.Is(err, state.ErrNotFound) {
			m.cacheDelete(k)
			return false, nil
		}
		return false, err
	}
	session, err := decodeSessionRecord(raw)
	if err != nil {
		return false, fmt.Errorf("fsm: decode session: %w", err)
	}
	if session.Machine != def.Name {
		return false, errors.New("fsm: session machine mismatch")
	}
	if m.sessionExpired(def, &session, m.now()) {
		m.cacheDelete(k)
		return false, nil
	}
	tomb, hasTomb, err := m.lookupTombstone(ctx, k)
	if err != nil {
		return false, err
	}
	// 墓碑代数不低于当前会话时，会话已经结束（可能是另一个 Manager 写的）。
	if hasTomb && tomb >= session.Generation {
		m.cacheDelete(k)
		return false, nil
	}
	if err := m.End(ctx, &session); err != nil {
		if errors.Is(err, state.ErrNotFound) {
			// 并发 End/过期：目标状态已达成。
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func key(s *Session) string { return sessionKeyRaw(s.Machine, s.Scope, s.ChatID, s.UserID) }

func sessionKey(def Definition, ev event.Event) (string, error) {
	if ev.Chat.ID == "" {
		return "", errors.New("fsm: chat id is required")
	}
	if def.Scope == ScopeUser && ev.Sender.ID == "" {
		return "", errors.New("fsm: sender id is required")
	}
	return sessionKeyRaw(def.Name, def.Scope, ev.Chat.ID, ev.Sender.ID), nil
}

func sessionKeyRaw(machine string, scope Scope, chatID, userID string) string {
	if scope == ScopeChat {
		return machine + "/" + chatID
	}
	return machine + "/" + chatID + "/" + userID
}

func isExit(text string) bool {
	switch strings.ToLower(strings.TrimSpace(text)) {
	case "/cancel", "/exit", "/quit", "取消", "退出":
		return true
	}
	return false
}
