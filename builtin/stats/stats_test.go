package stats

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/builtin/permission"
	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state/filestore"
)

type captureEmitter struct{ effects []effect.Effect }

func (e *captureEmitter) Emit(_ context.Context, eff effect.Effect) error {
	e.effects = append(e.effects, eff)
	return nil
}

func (e *captureEmitter) texts() []string {
	out := make([]string, 0, len(e.effects))
	for _, eff := range e.effects {
		for _, seg := range eff.Message.Segments {
			out = append(out, seg.Text)
		}
	}
	return out
}

func ev(chat, user string) event.Event {
	return event.Event{
		ID: "e", DedupKey: "d", Kind: event.KindGroupMessage, Seq: 1,
		Tenant: "t", Platform: "p", Account: "a",
		Chat: event.Chat{ID: chat, IsGroup: true}, Sender: event.User{ID: user},
		Segments: []event.Segment{{Type: event.SegmentText, Text: "hi"}},
	}
}

func newHost(t *testing.T, st *filestore.Store) (*engine.Engine, *plugin.Host) {
	t.Helper()
	reg := plugin.NewRegistry()
	if err := reg.Register(permission.New); err != nil {
		t.Fatalf("Register permission: %v", err)
	}
	if err := reg.Register(New); err != nil {
		t.Fatalf("Register: %v", err)
	}
	eng := engine.New()
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	h, err := plugin.NewHost(plugin.HostConfig{
		Scope: plugin.ScopeAccount, Account: &account, Registry: reg, Engine: eng, State: st,
		// #260：账号级 /stats 全景视图只对配置的 admin 开放。
		Config: map[string]map[string]any{"permission": {"admins": []any{"boss"}}},
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = h.Stop(context.Background()) })
	return eng, h
}

func evAt(kind event.Kind, chat, user string) event.Event {
	return event.Event{
		ID: "e", DedupKey: "d", Kind: kind, Seq: 1,
		Tenant: "t", Platform: "p", Account: "a",
		Chat:     event.Chat{ID: chat, IsGroup: kind == event.KindGroupMessage, IsDM: kind == event.KindPrivateMessage},
		Sender:   event.User{ID: user},
		Segments: []event.Segment{{Type: event.SegmentText, Text: "hi"}},
	}
}

func commandEv(kind event.Kind, chat, user, text string, role event.GroupRole) event.Event {
	ev := evAt(kind, chat, user)
	ev.Sender.GroupRole = role
	ev.Segments = []event.Segment{{Type: event.SegmentText, Text: text}}
	return ev
}

// TestStatsReportScopesToCurrentChat 覆盖 #260：群管理员只能看到当前会话，
// 账号级全景（含其它群/私聊 ID 与总数）只对账号 admin 开放。
func TestStatsReportScopesToCurrentChat(t *testing.T) {
	st, err := filestore.Open(filestore.Config{Dir: filepath.Join(t.TempDir(), "s")})
	if err != nil {
		t.Fatalf("filestore: %v", err)
	}
	eng, _ := newHost(t, st)
	ctx := context.Background()
	for range 3 {
		if err := eng.Process(ctx, evAt(event.KindGroupMessage, "g1", "u1")); err != nil {
			t.Fatalf("seed g1: %v", err)
		}
	}
	for range 2 {
		if err := eng.Process(ctx, evAt(event.KindGroupMessage, "g2", "u2")); err != nil {
			t.Fatalf("seed g2: %v", err)
		}
	}
	if err := eng.Process(ctx, evAt(event.KindPrivateMessage, "dm1", "u3")); err != nil {
		t.Fatalf("seed dm1: %v", err)
	}

	em := &captureEmitter{}
	if err := eng.Process(engine.WithEmitter(ctx, em),
		commandEv(event.KindGroupMessage, "g1", "gadmin", "/stats", event.GroupRoleAdmin)); err != nil {
		t.Fatalf("stats group admin: %v", err)
	}
	texts := em.texts()
	if len(texts) != 1 {
		t.Fatalf("group admin replies = %v", texts)
	}
	current := texts[0]
	if strings.HasPrefix(current, "今日消息：") {
		t.Fatalf("chat-admin received account-wide totals: %q", current)
	}
	if !strings.Contains(current, "本会话今日消息：3") {
		t.Fatalf("current chat stats = %q", current)
	}
	for _, leaked := range []string{"g2", "dm1", "u2"} {
		if strings.Contains(current, leaked) {
			t.Fatalf("chat-admin stats leaked %q: %q", leaked, current)
		}
	}

	em = &captureEmitter{}
	if err := eng.Process(engine.WithEmitter(ctx, em),
		commandEv(event.KindPrivateMessage, "dm1", "boss", "/stats", event.GroupRoleMember)); err != nil {
		t.Fatalf("stats account admin: %v", err)
	}
	texts = em.texts()
	if len(texts) != 1 {
		t.Fatalf("admin replies = %v", texts)
	}
	global := texts[0]
	if !strings.HasPrefix(global, "今日消息：") {
		t.Fatalf("account admin missing global totals: %q", global)
	}
	// 第一条 /stats 命令本身也被计数（g1 从 3 变 4），全局视图应包含它。
	for _, want := range []string{"g1: 4", "g2: 2", "dm1: 1"} {
		if !strings.Contains(global, want) {
			t.Fatalf("global stats %q missing %q", global, want)
		}
	}
}

func TestStatsCountFlushAndReload(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "s")
	st, err := filestore.Open(filestore.Config{Dir: dir})
	if err != nil {
		t.Fatalf("filestore: %v", err)
	}
	eng, h := newHost(t, st)
	ctx := context.Background()
	for range 3 {
		if err := eng.Process(ctx, ev("g1", "u1")); err != nil {
			t.Fatalf("Process: %v", err)
		}
	}
	if err := eng.Process(ctx, ev("g2", "u2")); err != nil {
		t.Fatalf("Process: %v", err)
	}
	inst, _ := h.Get("stats")
	p := inst.(*Plugin)
	if p.Total() != 4 {
		t.Fatalf("total = %d", p.Total())
	}
	snap := p.Snapshot()
	if snap.Chats["g1"] != 3 || snap.Users["g1"]["u1"] != 3 {
		t.Fatalf("snapshot = %+v", snap)
	}
	if err := p.flush(ctx); err != nil {
		t.Fatalf("flush: %v", err)
	}

	st2, err := filestore.Open(filestore.Config{Dir: dir})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	reg := plugin.NewRegistry()
	_ = reg.Register(New)
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	h2, err := plugin.NewHost(plugin.HostConfig{Scope: plugin.ScopeAccount, Account: &account, Registry: reg, Engine: engine.New(), State: st2})
	if err != nil {
		t.Fatalf("NewHost2: %v", err)
	}
	if err := h2.Start(ctx); err != nil {
		t.Fatalf("Start2: %v", err)
	}
	defer h2.Stop(ctx)
	inst2, _ := h2.Get("stats")
	if got := inst2.(*Plugin).Total(); got != 4 {
		t.Fatalf("reloaded total = %d", got)
	}
}

func mustDayRecord(t *testing.T, st *filestore.Store, day string) dayRecord {
	t.Helper()
	raw, err := st.Get(context.Background(), namespace, "day:"+day)
	if err != nil {
		t.Fatalf("get day:%s: %v", day, err)
	}
	var rec dayRecord
	if err := jsonx.Unmarshal(raw, &rec); err != nil {
		t.Fatalf("unmarshal day:%s: %v", day, err)
	}
	return rec
}

// TestStatsRolloverFlushesPreviousDay 覆盖 #367：跨午夜时必须先把前一日尚未
// 落盘的计数写入 day:<previous>，再清空内存中的当日状态。
func TestStatsRolloverFlushesPreviousDay(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "s")
	st, err := filestore.Open(filestore.Config{Dir: dir})
	if err != nil {
		t.Fatalf("filestore: %v", err)
	}
	eng, h := newHost(t, st)
	p := mustPlugin(t, h)
	now := time.Date(2026, 12, 17, 23, 59, 0, 0, time.UTC)
	p.mu.Lock()
	p.now = func() time.Time { return now }
	p.mu.Unlock()
	ctx := context.Background()

	for range 5 {
		if err := eng.Process(ctx, ev("g1", "u1")); err != nil {
			t.Fatalf("Process: %v", err)
		}
	}
	if err := p.flush(ctx); err != nil {
		t.Fatalf("flush day 1: %v", err)
	}
	if rec := mustDayRecord(t, st, "2026-12-17"); rec.Total != 5 {
		t.Fatalf("flushed day 1 total = %d, want 5", rec.Total)
	}

	for range 5 {
		if err := eng.Process(ctx, ev("g1", "u1")); err != nil {
			t.Fatalf("Process: %v", err)
		}
	}
	now = time.Date(2026, 12, 18, 0, 0, 1, 0, time.UTC)
	if err := eng.Process(ctx, ev("g2", "u2")); err != nil {
		t.Fatalf("Process new day: %v", err)
	}
	if err := p.flush(ctx); err != nil {
		t.Fatalf("flush day 2: %v", err)
	}

	prev := mustDayRecord(t, st, "2026-12-17")
	if prev.Total != 10 {
		t.Fatalf("previous day total = %d, want 10", prev.Total)
	}
	if prev.Chats["g1"] != 10 || prev.Users["g1"]["u1"] != 10 {
		t.Fatalf("previous day chats/users = %+v %+v", prev.Chats, prev.Users)
	}
	next := mustDayRecord(t, st, "2026-12-18")
	if next.Total != 1 || next.Chats["g2"] != 1 || next.Users["g2"]["u2"] != 1 {
		t.Fatalf("new day record = %+v", next)
	}
}

func mustPlugin(t *testing.T, h *plugin.Host) *Plugin {
	t.Helper()
	inst, ok := h.Get("stats")
	if !ok {
		t.Fatal("stats instance missing")
	}
	return inst.(*Plugin)
}

// loadPluginWithClock 模拟进程重启后从同一 filestore 重新载入指定日期的统计。
func loadPluginWithClock(t *testing.T, st *filestore.Store, day string) *Plugin {
	t.Helper()
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	if day != "" {
		parsed, err := time.Parse("2006-01-02", day)
		if err != nil {
			t.Fatalf("parse day %q: %v", day, err)
		}
		now = parsed.Add(12 * time.Hour)
	}
	p := &Plugin{
		store: st,
		now:   func() time.Time { return now },
		chats: make(map[string]int),
		users: make(map[string]map[string]int),
	}
	p.day = p.today()
	if err := p.load(context.Background()); err != nil {
		t.Fatalf("load: %v", err)
	}
	return p
}

// TestStatsCloseFlushes 覆盖 #367：Host Stop 通过 io.Closer 调用 Close，
// 关闭前必须落盘尚未刷新的计数，重启后可恢复。
func TestStatsCloseFlushes(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "s")
	st, err := filestore.Open(filestore.Config{Dir: dir})
	if err != nil {
		t.Fatalf("filestore: %v", err)
	}
	eng, h := newHost(t, st)
	p := mustPlugin(t, h)
	now := time.Date(2026, 12, 17, 23, 59, 0, 0, time.UTC)
	p.mu.Lock()
	p.now = func() time.Time { return now }
	p.mu.Unlock()
	ctx := context.Background()
	for range 3 {
		if err := eng.Process(ctx, ev("g1", "u1")); err != nil {
			t.Fatalf("Process: %v", err)
		}
	}
	if err := eng.Process(ctx, ev("g2", "u2")); err != nil {
		t.Fatalf("Process: %v", err)
	}
	// 不显式调用 flush，直接通过 Host Stop 触发 Close。
	if err := h.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if rec := mustDayRecord(t, st, "2026-12-17"); rec.Total != 4 {
		t.Fatalf("closed day total = %d, want 4", rec.Total)
	}

	st2, err := filestore.Open(filestore.Config{Dir: dir})
	if err != nil {
		t.Fatalf("reopen filestore: %v", err)
	}
	p2 := loadPluginWithClock(t, st2, "2026-12-17")
	if p2.Total() != 4 {
		t.Fatalf("reloaded total = %d, want 4", p2.Total())
	}
	snap := p2.Snapshot()
	if snap.Chats["g1"] != 3 || snap.Chats["g2"] != 1 || snap.Users["g1"]["u1"] != 3 {
		t.Fatalf("reloaded snapshot = %+v", snap)
	}
}

// TestStatsConcurrentRolloverFlushAndClose 覆盖 #367 的并发/竞争探针：
// 并发 count、flush 与跨日切换后，各日记录之和不得丢失或重复计数，
// 且重启后可从 filestore 恢复当前日总数。
func TestStatsConcurrentRolloverFlushAndClose(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "s")
	st, err := filestore.Open(filestore.Config{Dir: dir})
	if err != nil {
		t.Fatalf("filestore: %v", err)
	}
	eng, h := newHost(t, st)
	p := mustPlugin(t, h)
	day1 := time.Date(2026, 12, 17, 23, 59, 0, 0, time.UTC)
	day2 := time.Date(2026, 12, 18, 0, 0, 1, 0, time.UTC)
	var clock atomic.Int64
	clock.Store(day1.UnixNano())
	p.mu.Lock()
	p.now = func() time.Time { return time.Unix(0, clock.Load()).UTC() }
	p.mu.Unlock()
	ctx := context.Background()

	const workers, perWorker = 8, 40
	const total = workers * perWorker
	var processed atomic.Int64
	done := make(chan struct{})
	var flushWG sync.WaitGroup
	flushWG.Add(1)
	go func() {
		defer flushWG.Done()
		ticker := time.NewTicker(200 * time.Microsecond)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				_ = p.flush(ctx)
			}
		}
	}()

	var wg sync.WaitGroup
	for w := range workers {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			chat := "g" + string(rune('a'+worker))
			user := "u" + string(rune('a'+worker))
			for range perWorker {
				// 在过半时切换日历，保证跨日逻辑与并发 count/flush 重叠。
				if processed.Add(1) == total/2 {
					clock.Store(day2.UnixNano())
				}
				if err := eng.Process(ctx, ev(chat, user)); err != nil {
					t.Errorf("Process: %v", err)
					return
				}
			}
		}(w)
	}
	wg.Wait()
	close(done)
	flushWG.Wait()
	if err := p.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	kvs, err := st.List(ctx, namespace, "day:", 0)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	sumTotal, sumChats, sumUsers := 0, 0, 0
	dayTotals := make(map[string]int, len(kvs))
	for _, kv := range kvs {
		var rec dayRecord
		if err := jsonx.Unmarshal(kv.Value, &rec); err != nil {
			t.Fatalf("unmarshal %s: %v", kv.Key, err)
		}
		dayTotals[rec.Day] = rec.Total
		sumTotal += rec.Total
		for _, n := range rec.Chats {
			sumChats += n
		}
		for _, users := range rec.Users {
			for _, n := range users {
				sumUsers += n
			}
		}
	}
	if sumTotal != total || sumChats != total || sumUsers != total {
		t.Fatalf("stored totals = total %d chats %d users %d, want %d (days=%v)",
			sumTotal, sumChats, sumUsers, total, dayTotals)
	}
	if dayTotals["2026-12-17"] == 0 || dayTotals["2026-12-18"] == 0 {
		t.Fatalf("rollover did not produce both day records: %v", dayTotals)
	}

	st2, err := filestore.Open(filestore.Config{Dir: dir})
	if err != nil {
		t.Fatalf("reopen filestore: %v", err)
	}
	p2 := loadPluginWithClock(t, st2, "2026-12-18")
	if got := p2.Total(); got != dayTotals["2026-12-18"] {
		t.Fatalf("reloaded day 2 total = %d, want %d", got, dayTotals["2026-12-18"])
	}
}
