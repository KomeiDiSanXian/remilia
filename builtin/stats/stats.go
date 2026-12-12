// Package stats 统计消息量并持久化到 state。
package stats

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/command"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

const namespace = "stats"

// Plugin 维护当日计数。
type Plugin struct {
	mu     sync.Mutex
	store  state.Store
	engine *engine.Engine
	day    string
	total  int
	chats  map[string]int
	users  map[string]map[string]int
	now    func() time.Time
}

type dayRecord struct {
	Day   string                    `json:"day"`
	Total int                       `json:"total"`
	Chats map[string]int            `json:"chats,omitempty"`
	Users map[string]map[string]int `json:"users,omitempty"`
}

// New 返回插件工厂描述符。
func New() *plugin.Descriptor {
	return &plugin.Descriptor{
		Manifest: plugin.Manifest{
			APIVersion:  "v2",
			Name:        "stats",
			Version:     "2.0.0",
			Description: "消息统计（按日持久化 + /stats）",
			Scope:       plugin.ScopeAccount,
			Source:      plugin.SourceBuiltin,
			Isolation:   plugin.IsolationInProc,
		},
		Setup: setup,
	}
}

func setup(pctx *plugin.Context) (any, error) {
	if pctx.Engine == nil {
		return nil, fmt.Errorf("stats: engine is required")
	}
	st := pctx.State
	if st == nil {
		st = state.NewMemory()
	}
	p := &Plugin{
		store: st, engine: pctx.Engine, now: time.Now,
		chats: make(map[string]int),
		users: make(map[string]map[string]int),
	}
	p.day = p.today()
	if err := p.load(pctx.Ctx); err != nil {
		return nil, err
	}
	for _, kind := range []event.Kind{event.KindGroupMessage, event.KindPrivateMessage, event.KindGuildMessage} {
		pctx.Engine.On(kind).
			ID("stats/" + string(kind)).
			Priority(2000).
			Handle(p.count)
	}
	if pctx.Scheduler != nil {
		if err := pctx.Scheduler.Every("stats/flush", 30*time.Second, p.flush); err != nil {
			return nil, err
		}
	}
	p.registerCommand()
	return p, nil
}

func (p *Plugin) today() string {
	return p.now().Format("2006-01-02")
}

func (p *Plugin) count(c *engine.Context) error {
	chatID := c.Event().Chat.ID
	userID := c.Event().Sender.ID
	if chatID == "" || userID == "" || c.Event().Sender.IsSelf {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if day := p.today(); day != p.day {
		p.day = day
		p.total = 0
		p.chats = make(map[string]int)
		p.users = make(map[string]map[string]int)
	}
	p.total++
	p.chats[chatID]++
	if p.users[chatID] == nil {
		p.users[chatID] = make(map[string]int)
	}
	p.users[chatID][userID]++
	return nil
}

func (p *Plugin) flush(ctx context.Context) error {
	p.mu.Lock()
	rec := dayRecord{Day: p.day, Total: p.total, Chats: cloneIntMap(p.chats), Users: cloneUsers(p.users)}
	p.mu.Unlock()
	raw, err := jsonx.Marshal(rec)
	if err != nil {
		return err
	}
	return p.store.Put(ctx, namespace, "day:"+rec.Day, raw)
}

func (p *Plugin) load(ctx context.Context) error {
	raw, err := p.store.Get(ctx, namespace, "day:"+p.day)
	if err != nil {
		return nil
	}
	var rec dayRecord
	if err := jsonx.Unmarshal(raw, &rec); err != nil {
		return nil
	}
	p.total = rec.Total
	if rec.Chats != nil {
		p.chats = rec.Chats
	}
	if rec.Users != nil {
		p.users = rec.Users
	}
	return nil
}

func (p *Plugin) registerCommand() {
	def := command.Definition{
		Name:     "stats",
		Usage:    "/stats",
		Summary:  "查看今日消息统计（chat-admin 仅当前会话）",
		Category: "管理",
		// #260：chat-admin 只能看到当前会话；账号级全景视图需要在 handler
		// 里用同一 Authorizer 再判定 admin，绝不把其他会话 ID 暴露给群管理员。
		Permissions: []string{"chat-admin"},
	}
	for _, kind := range []event.Kind{event.KindGroupMessage, event.KindPrivateMessage} {
		p.engine.OnDefinition(kind, def).
			ID("stats/cmd/" + string(kind)).
			OnDenied(func(c *engine.Context) error {
				return c.Reply(event.Segment{Type: event.SegmentText, Text: "权限不足：需要 chat-admin 权限。"})
			}).
			Handle(func(c *engine.Context) error {
				if p.engine.Authorize(c.Context(), c.Event(), "admin") {
					return c.Reply(event.Segment{Type: event.SegmentText, Text: p.reportGlobal()})
				}
				return c.Reply(event.Segment{Type: event.SegmentText, Text: p.reportCurrent(c.Event().Chat.ID)})
			})
	}
}

// reportCurrent 只报告当前会话的消息量，供 chat-admin 使用（#260）。
func (p *Plugin) reportCurrent(chatID string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var b strings.Builder
	fmt.Fprintf(&b, "本会话今日消息：%d\n", p.chats[chatID])
	if users := p.users[chatID]; len(users) > 0 {
		list := sortedUsers(users)
		b.WriteString("本会话活跃用户：\n")
		for i, item := range list {
			if i >= 5 {
				break
			}
			fmt.Fprintf(&b, "  %s: %d\n", item.key, item.n)
		}
	}
	return strings.TrimSpace(b.String())
}

// reportGlobal 是账号级视图，只允许账号 admin 调用（#260）。
func (p *Plugin) reportGlobal() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var b strings.Builder
	fmt.Fprintf(&b, "今日消息：%d\n", p.total)
	chats := make([]kv, 0, len(p.chats))
	for id, n := range p.chats {
		chats = append(chats, kv{id, n})
	}
	sort.Slice(chats, func(i, j int) bool { return chats[i].n > chats[j].n })
	b.WriteString("活跃会话：\n")
	for i, item := range chats {
		if i >= 5 {
			break
		}
		fmt.Fprintf(&b, "  %s: %d\n", item.key, item.n)
	}
	return strings.TrimSpace(b.String())
}

type kv struct {
	key string
	n   int
}

func sortedUsers(users map[string]int) []kv {
	list := make([]kv, 0, len(users))
	for id, n := range users {
		list = append(list, kv{id, n})
	}
	sort.Slice(list, func(i, j int) bool { return list[i].n > list[j].n })
	return list
}

func cloneIntMap(src map[string]int) map[string]int {
	out := make(map[string]int, len(src))
	for k, v := range src {
		out[k] = v
	}
	return out
}

func cloneUsers(src map[string]map[string]int) map[string]map[string]int {
	out := make(map[string]map[string]int, len(src))
	for chat, users := range src {
		m := make(map[string]int, len(users))
		for user, n := range users {
			m[user] = n
		}
		out[chat] = m
	}
	return out
}

// Total 返回当日总数（测试/诊断）。
func (p *Plugin) Total() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.total
}

// Day 返回当前统计日。
func (p *Plugin) Day() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.day
}

// Snapshot 返回当日快照。
func (p *Plugin) Snapshot() dayRecord {
	p.mu.Lock()
	defer p.mu.Unlock()
	return dayRecord{Day: p.day, Total: p.total, Chats: cloneIntMap(p.chats), Users: cloneUsers(p.users)}
}
