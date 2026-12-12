// Package fsm 提供 v2 的多步会话（有限状态）管理。
//
// 会话按 machine + chat/user 存储到 state.Store，并在引擎中注册一个高优先级
// matcher：存在活动会话时接管非命令消息，交给插件注册的 Handler 处理。
package fsm

import (
	"context"
	"errors"
	"fmt"
	"sort"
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
)

// Scope 决定会话按用户还是按会话（群/频道）隔离。
type Scope string

const (
	ScopeUser Scope = "user"
	ScopeChat Scope = "chat"
)

// Session 是一次多步会话。
type Session struct {
	Machine   string         `json:"machine"`
	Scope     Scope          `json:"scope"`
	ChatID    string         `json:"chat_id"`
	UserID    string         `json:"user_id"`
	State     string         `json:"state"`
	Data      map[string]any `json:"data,omitempty"`
	CreatedAt time.Time      `json:"created_at"`
	UpdatedAt time.Time      `json:"updated_at"`

	ended bool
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
	if err := def.Handler(c, session); err != nil {
		return err
	}
	session.UpdatedAt = m.now()
	// 只更新 store 中仍然存在且未被其它 Manager End 的会话（修复 #203）。
	return m.saveExisting(c.Context(), session, def.TTL)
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
		Machine:   def.Name,
		Scope:     def.Scope,
		ChatID:    c.Event().Chat.ID,
		UserID:    c.Event().Sender.ID,
		State:     def.Initial,
		Data:      make(map[string]any),
		CreatedAt: now,
		UpdatedAt: now,
	}
	// Begin 是合法的重新创建：先清除旧墓碑，避免新会话被其它 Manager 当成已结束。
	if err := m.store.Delete(ctx, endNamespace, key(s)); err != nil {
		return nil, err
	}
	if err := m.save(ctx, s, def.TTL); err != nil {
		return nil, err
	}
	return s, nil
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
func (m *Manager) End(ctx context.Context, s *Session) error {
	if s == nil {
		return nil
	}
	s.ended = true
	k := key(s)
	m.cacheDelete(k)
	if err := m.store.Delete(ctx, namespace, k); err != nil {
		return err
	}
	return m.store.Put(ctx, endNamespace, k, []byte("1"), state.WithTTL(m.tombstoneTTL(s.Machine)))
}

// Save 持久化会话（End 后调用无效）。
//
// 修复 #203：Save 不会重新创建 store 中已不存在的会话，避免第二个 Manager
// 用旧缓存把已 End 的会话写回。
func (m *Manager) Save(ctx context.Context, s *Session) error {
	if s == nil || s.ended {
		return nil
	}
	def, ok := m.definition(s.Machine)
	if !ok {
		return fmt.Errorf("fsm: unknown machine %q", s.Machine)
	}
	if err := m.ensureActive(ctx, s); err != nil {
		return err
	}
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

func (m *Manager) load(ctx context.Context, def Definition, ev event.Event) (*Session, error) {
	key, err := sessionKey(def, ev)
	if err != nil {
		return nil, err
	}
	if cached, ok := m.cacheGet(key); ok {
		return cached, nil
	}
	// 缓存未命中或已到重新校验时间：先看 End 墓碑，再看 store（修复 #203）。
	ended, err := m.ended(ctx, key)
	if err != nil {
		return nil, err
	}
	if ended {
		return nil, state.ErrNotFound
	}
	raw, err := m.store.Get(ctx, namespace, key)
	if err != nil {
		return nil, err
	}
	var s Session
	if err := jsonx.Unmarshal(raw, &s); err != nil {
		return nil, fmt.Errorf("fsm: decode session: %w", err)
	}
	if s.Machine != def.Name {
		return nil, errors.New("fsm: session machine mismatch")
	}
	// 修复 #199：store 的 TTL 从最后一次 Save 的 UpdatedAt 起算，缓存只能用剩余 TTL，
	// 否则重新加载会把会话寿命再延长一个完整 TTL，超过 store 的实际过期时间。
	remaining := def.TTL
	if !s.UpdatedAt.IsZero() {
		remaining = s.UpdatedAt.Add(def.TTL).Sub(m.now())
	}
	if remaining > 0 {
		m.cachePut(key, &s, remaining)
	}
	return cloneSession(&s), nil
}

func (m *Manager) save(ctx context.Context, s *Session, ttl time.Duration) error {
	if s == nil || s.ended {
		return nil
	}
	raw, err := jsonx.Marshal(s)
	if err != nil {
		return err
	}
	k := key(s)
	if err := m.store.Put(ctx, namespace, k, raw, state.WithTTL(ttl)); err != nil {
		m.cacheDelete(k)
		return err
	}
	m.cachePut(k, s, ttl)
	return nil
}

// saveExisting 只更新 store 中仍然存在的会话，避免旧缓存把已删除会话写回。
func (m *Manager) saveExisting(ctx context.Context, s *Session, ttl time.Duration) error {
	if s == nil || s.ended {
		return nil
	}
	if err := m.ensureActive(ctx, s); err != nil {
		return err
	}
	return m.save(ctx, s, ttl)
}

// ensureActive 校验会话未被 End 且仍存在于 store。
func (m *Manager) ensureActive(ctx context.Context, s *Session) error {
	k := key(s)
	ended, err := m.ended(ctx, k)
	if err != nil {
		return err
	}
	if ended {
		m.cacheDelete(k)
		return fmt.Errorf("fsm: session %s already ended: %w", k, state.ErrNotFound)
	}
	if _, err := m.store.Get(ctx, namespace, k); err != nil {
		m.cacheDelete(k)
		if errors.Is(err, state.ErrNotFound) {
			return fmt.Errorf("fsm: session %s no longer exists: %w", k, state.ErrNotFound)
		}
		return err
	}
	return nil
}

// ended 检查 End 墓碑是否存在。
func (m *Manager) ended(ctx context.Context, k string) (bool, error) {
	_, err := m.store.Get(ctx, endNamespace, k)
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, state.ErrNotFound):
		return false, nil
	default:
		return false, err
	}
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
func (m *Manager) Sessions(ctx context.Context, machine string) ([]string, error) {
	items, err := m.store.List(ctx, namespace, machine+"/", 0)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		out = append(out, item.Key)
	}
	sort.Strings(out)
	return out, nil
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
