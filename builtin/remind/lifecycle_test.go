package remind

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/scheduler"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/state/filestore"
)

// remindClock 是可控时钟，避免测试依赖真实时间或 sleep。
type remindClock struct {
	mu sync.Mutex
	t  time.Time
}

func newRemindClock() *remindClock {
	return &remindClock{t: time.Date(2026, 12, 18, 9, 0, 0, 0, time.UTC)}
}

func (c *remindClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *remindClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

type remindEmitter struct {
	mu      sync.Mutex
	effects []effect.Effect
	fail    error
}

func (e *remindEmitter) Emit(_ context.Context, eff effect.Effect) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.fail != nil {
		return e.fail
	}
	e.effects = append(e.effects, eff)
	return nil
}

func (e *remindEmitter) setFail(err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.fail = err
}

func (e *remindEmitter) take() []effect.Effect {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := append([]effect.Effect(nil), e.effects...)
	e.effects = nil
	return out
}

type remindEnv struct {
	account identity.AccountRef
	eng     *engine.Engine
	host    *plugin.Host
	sched   *scheduler.Scheduler
	em      *remindEmitter
	store   state.Store
	clock   *remindClock
	p       *Plugin
	seq     int
}

func newRemindEnv(t *testing.T, st state.Store, clk *remindClock) *remindEnv {
	t.Helper()
	if st == nil {
		st = state.NewMemory()
	}
	if clk == nil {
		clk = newRemindClock()
	}
	reg := plugin.NewRegistry()
	if err := reg.Register(New); err != nil {
		t.Fatalf("Register: %v", err)
	}
	eng := engine.New()
	em := &remindEmitter{}
	sched := scheduler.New(scheduler.WithClock(clk.Now))
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	host, err := plugin.NewHost(plugin.HostConfig{
		Scope:     plugin.ScopeAccount,
		Account:   &account,
		Registry:  reg,
		Engine:    eng,
		State:     st,
		Emitter:   em,
		Scheduler: sched,
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := host.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() {
		if err := host.Stop(context.Background()); err != nil {
			t.Errorf("Stop: %v", err)
		}
	})
	inst, ok := host.Get("remind")
	if !ok {
		t.Fatal("remind plugin instance missing")
	}
	p, ok := inst.(*Plugin)
	if !ok {
		t.Fatalf("remind instance type = %T", inst)
	}
	// 通过已有的 now 字段注入可控时钟，不改变生产默认值 time.Now。
	p.now = clk.Now
	return &remindEnv{
		account: account, eng: eng, host: host, sched: sched,
		em: em, store: st, clock: clk, p: p,
	}
}

func (e *remindEnv) stop(t *testing.T) {
	t.Helper()
	if err := e.host.Stop(context.Background()); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}

func (e *remindEnv) command(t *testing.T, kind event.Kind, chatID string, group bool, user, text string) string {
	t.Helper()
	e.em.take()
	e.seq++
	ev := event.Event{
		ID:       fmt.Sprintf("remind-ev-%d", e.seq),
		DedupKey: fmt.Sprintf("remind-dedup-%d", e.seq),
		Kind:     kind,
		Seq:      uint64(e.seq),
		Tenant:   "t",
		Platform: "p",
		Account:  "a",
		Chat:     event.Chat{ID: chatID, IsGroup: group},
		Sender:   event.User{ID: user},
		Segments: []event.Segment{{Type: event.SegmentText, Text: text}},
	}
	if err := e.eng.Process(engine.WithEmitter(context.Background(), e.em), ev); err != nil {
		t.Fatalf("Process(%q): %v", text, err)
	}
	var b strings.Builder
	for _, eff := range e.em.take() {
		for _, seg := range eff.Message.Segments {
			if seg.Type == event.SegmentText {
				b.WriteString(seg.Text)
			}
		}
	}
	return b.String()
}

func (e *remindEnv) groupCommand(t *testing.T, chat, user, text string) string {
	t.Helper()
	return e.command(t, event.KindGroupMessage, chat, true, user, text)
}

func (e *remindEnv) privateCommand(t *testing.T, chat, user, text string) string {
	t.Helper()
	return e.command(t, event.KindPrivateMessage, chat, false, user, text)
}

func (e *remindEnv) listStored(t *testing.T) []reminder {
	t.Helper()
	items, err := e.store.List(context.Background(), namespace, "remind:", 0)
	if err != nil {
		t.Fatalf("List reminders: %v", err)
	}
	out := make([]reminder, 0, len(items))
	for _, item := range items {
		var r reminder
		if err := jsonx.Unmarshal(item.Value, &r); err != nil {
			t.Fatalf("unmarshal reminder %s: %v", item.Key, err)
		}
		out = append(out, r)
	}
	return out
}

func TestRemindCommandLifecycleAndOwnership(t *testing.T) {
	env := newRemindEnv(t, nil, nil)
	t0 := env.clock.Now()

	invalid := []struct {
		name string
		user string
		text string
		want string
	}{
		{"no args", "u1", "/remind", "用法：/remind <duration> <text>"},
		{"empty list", "u1", "/remind list", "暂无提醒。"},
		{"delete without id", "u1", "/remind del", "用法：/remind del <id>"},
		{"delete missing reminder", "u1", "/remind del missing", "提醒不存在"},
		{"invalid duration", "u1", "/remind nope text", "时间格式示例：10m、1h30m。"},
		{"zero duration", "u1", "/remind 0s text", "时间格式示例：10m、1h30m。"},
		{"negative duration", "u1", "/remind -5m text", "时间格式示例：10m、1h30m。"},
		{"empty text", "u1", "/remind 10m", "请提供提醒内容。"},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			got := env.groupCommand(t, "g1", tc.user, tc.text)
			if !strings.Contains(got, tc.want) {
				t.Fatalf("reply = %q, want contain %q", got, tc.want)
			}
		})
	}
	if stored := env.listStored(t); len(stored) != 0 {
		t.Fatalf("stored after invalid commands = %+v", stored)
	}

	addReply := env.groupCommand(t, "g1", "u1", "/remind 10m 喝水")
	if !strings.Contains(addReply, "已设置提醒") {
		t.Fatalf("add reply = %q", addReply)
	}
	stored := env.listStored(t)
	if len(stored) != 1 {
		t.Fatalf("stored reminders = %+v", stored)
	}
	r := stored[0]
	if r.ID == "" || r.ChatID != "g1" || !r.Group || r.UserID != "u1" || r.Text != "喝水" {
		t.Fatalf("stored reminder = %+v", r)
	}
	if want := t0.Add(10 * time.Minute); !r.FireAt.Equal(want) {
		t.Fatalf("fire_at = %v, want %v", r.FireAt, want)
	}
	if !strings.Contains(addReply, r.ID) {
		t.Fatalf("add reply %q missing reminder id %q", addReply, r.ID)
	}

	if got := env.groupCommand(t, "g1", "u1", "/remind list"); !strings.Contains(got, r.ID) || !strings.Contains(got, "喝水") {
		t.Fatalf("owner list = %q", got)
	}
	if got := env.groupCommand(t, "g1", "u2", "/remind list"); !strings.Contains(got, "暂无提醒。") {
		t.Fatalf("other user list = %q", got)
	}
	if got := env.groupCommand(t, "g1", "u2", "/remind del "+r.ID); !strings.Contains(got, "只能删除自己的提醒") {
		t.Fatalf("ownership reply = %q", got)
	}
	if stored = env.listStored(t); len(stored) != 1 || stored[0].ID != r.ID {
		t.Fatalf("non-owner deleted reminder: %+v", stored)
	}

	// 私聊路径独立验证私聊事件路由与 Group=false 持久化。
	env.clock.Advance(time.Second)
	privateReply := env.privateCommand(t, "p1", "u1", "/remind 5m 私聊提醒")
	if !strings.Contains(privateReply, "已设置提醒") {
		t.Fatalf("private add reply = %q", privateReply)
	}
	stored = env.listStored(t)
	if len(stored) != 2 {
		t.Fatalf("stored after private add = %+v", stored)
	}
	var privateReminder reminder
	for _, item := range stored {
		if item.Text == "私聊提醒" {
			privateReminder = item
			if item.ChatID != "p1" || item.Group || item.UserID != "u1" {
				t.Fatalf("private reminder = %+v", item)
			}
		}
	}
	if privateReminder.ID == "" {
		t.Fatalf("private reminder missing: %+v", stored)
	}

	if got := env.groupCommand(t, "g1", "u1", "/remind del "+r.ID); !strings.Contains(got, "已删除提醒。") {
		t.Fatalf("delete reply = %q", got)
	}
	stored = env.listStored(t)
	if len(stored) != 1 || stored[0].ID != privateReminder.ID {
		t.Fatalf("stored after group delete = %+v", stored)
	}
	if got := env.privateCommand(t, "p1", "u1", "/remind list"); !strings.Contains(got, "私聊提醒") {
		t.Fatalf("private list = %q", got)
	}
	if got := env.privateCommand(t, "p1", "u1", "/remind del "+privateReminder.ID); !strings.Contains(got, "已删除提醒。") {
		t.Fatalf("private delete reply = %q", got)
	}
	if stored = env.listStored(t); len(stored) != 0 {
		t.Fatalf("stored final = %+v", stored)
	}
}

func TestRemindSchedulerFiresOnlyDueReminders(t *testing.T) {
	env := newRemindEnv(t, nil, nil)
	t0 := env.clock.Now()

	status, ok := env.sched.Status("remind/due")
	if !ok {
		t.Fatalf("scheduler jobs = %v, missing remind/due", env.sched.Jobs())
	}
	if status.Kind != "every" || status.Interval != 5*time.Second || !status.Next.Equal(t0.Add(5*time.Second)) {
		t.Fatalf("remind/due status = %+v", status)
	}

	if got := env.groupCommand(t, "g1", "u1", "/remind 10m due-group"); !strings.Contains(got, "已设置提醒") {
		t.Fatalf("group add reply = %q", got)
	}
	env.clock.Advance(2 * time.Minute)
	if got := env.privateCommand(t, "p2", "u1", "/remind 10m due-private"); !strings.Contains(got, "已设置提醒") {
		t.Fatalf("private add reply = %q", got)
	}

	stored := env.listStored(t)
	if len(stored) != 2 {
		t.Fatalf("stored reminders = %+v", stored)
	}
	var dueGroup, duePrivate reminder
	for _, r := range stored {
		switch r.Text {
		case "due-group":
			dueGroup = r
		case "due-private":
			duePrivate = r
		}
	}
	if dueGroup.ID == "" || duePrivate.ID == "" || dueGroup.ID == duePrivate.ID {
		t.Fatalf("reminder ids not distinct: group=%+v private=%+v", dueGroup, duePrivate)
	}

	ctx := context.Background()
	env.em.take()
	// t0+9m：两条提醒都未到期。
	env.clock.Advance(7 * time.Minute)
	if err := env.sched.RunNow(ctx, "remind/due"); err != nil {
		t.Fatalf("RunNow before due: %v", err)
	}
	if effects := env.em.take(); len(effects) != 0 {
		t.Fatalf("early effects = %+v", effects)
	}
	if stored = env.listStored(t); len(stored) != 2 {
		t.Fatalf("early run deleted reminders = %+v", stored)
	}

	// t0+10m：恰好到达 FireAt 边界，仅群提醒触发并被删除。
	env.clock.Advance(time.Minute)
	if err := env.sched.RunNow(ctx, "remind/due"); err != nil {
		t.Fatalf("RunNow at due: %v", err)
	}
	effects := env.em.take()
	if len(effects) != 1 {
		t.Fatalf("effects at first due = %+v", effects)
	}
	eff := effects[0]
	if eff.ID != "remind:"+dueGroup.ID {
		t.Fatalf("effect ID = %q, want %q", eff.ID, "remind:"+dueGroup.ID)
	}
	if want := effect.MakeDedupKey("remind:"+dueGroup.ID, "remind/fire", 0); eff.DedupKey != want {
		t.Fatalf("effect DedupKey = %q, want %q", eff.DedupKey, want)
	}
	if want := effect.MakeShardKey(env.account, dueGroup.ChatID); eff.ShardKey != want {
		t.Fatalf("effect ShardKey = %q, want %q", eff.ShardKey, want)
	}
	if eff.Action != effect.ActionSend || eff.Chat.ID != "g1" || !eff.Chat.IsGroup {
		t.Fatalf("effect = %+v", eff)
	}
	if len(eff.Message.Segments) != 1 || eff.Message.Segments[0].Type != event.SegmentText || eff.Message.Segments[0].Text != "due-group" {
		t.Fatalf("effect message = %+v", eff.Message.Segments)
	}
	stored = env.listStored(t)
	if len(stored) != 1 || stored[0].ID != duePrivate.ID {
		t.Fatalf("remaining after first due = %+v", stored)
	}

	// t0+12m：私聊提醒到期，验证私聊会话/非群标记/幂等键。
	env.clock.Advance(2 * time.Minute)
	if err := env.sched.RunNow(ctx, "remind/due"); err != nil {
		t.Fatalf("RunNow at private due: %v", err)
	}
	effects = env.em.take()
	if len(effects) != 1 {
		t.Fatalf("effects at private due = %+v", effects)
	}
	eff = effects[0]
	if eff.ID != "remind:"+duePrivate.ID {
		t.Fatalf("private effect ID = %q, want %q", eff.ID, "remind:"+duePrivate.ID)
	}
	if want := effect.MakeDedupKey("remind:"+duePrivate.ID, "remind/fire", 0); eff.DedupKey != want {
		t.Fatalf("private effect DedupKey = %q, want %q", eff.DedupKey, want)
	}
	if want := effect.MakeShardKey(env.account, "p2"); eff.ShardKey != want {
		t.Fatalf("private effect ShardKey = %q, want %q", eff.ShardKey, want)
	}
	if eff.Chat.ID != "p2" || eff.Chat.IsGroup {
		t.Fatalf("private effect chat = %+v", eff.Chat)
	}
	if len(eff.Message.Segments) != 1 || eff.Message.Segments[0].Text != "due-private" {
		t.Fatalf("private effect message = %+v", eff.Message.Segments)
	}
	if stored = env.listStored(t); len(stored) != 0 {
		t.Fatalf("remaining after all due = %+v", stored)
	}

	// 再次触发不应重复发送。
	env.clock.Advance(10 * time.Minute)
	if err := env.sched.RunNow(ctx, "remind/due"); err != nil {
		t.Fatalf("RunNow repeated: %v", err)
	}
	if effects = env.em.take(); len(effects) != 0 {
		t.Fatalf("repeated fire effects = %+v", effects)
	}
	status, _ = env.sched.Status("remind/due")
	if status.Runs != 4 || status.Failures != 0 || !status.LastSuccess {
		t.Fatalf("scheduler status = %+v", status)
	}
}

func TestRemindEmitterFailureKeepsReminderForRetry(t *testing.T) {
	env := newRemindEnv(t, nil, nil)
	if got := env.groupCommand(t, "g1", "u1", "/remind 5m retry-me"); !strings.Contains(got, "已设置提醒") {
		t.Fatalf("add reply = %q", got)
	}
	stored := env.listStored(t)
	if len(stored) != 1 {
		t.Fatalf("stored reminders = %+v", stored)
	}
	r := stored[0]
	env.clock.Advance(5 * time.Minute)
	env.em.take()

	boom := errors.New("emit unavailable")
	env.em.setFail(boom)
	ctx := context.Background()
	if err := env.sched.RunNow(ctx, "remind/due"); !errors.Is(err, boom) {
		t.Fatalf("RunNow error = %v, want %v", err, boom)
	}
	if effects := env.em.take(); len(effects) != 0 {
		t.Fatalf("effects on emit failure = %+v", effects)
	}
	stored = env.listStored(t)
	if len(stored) != 1 || stored[0].ID != r.ID {
		t.Fatalf("reminder lost after emit failure: %+v", stored)
	}
	status, _ := env.sched.Status("remind/due")
	if status.Runs != 1 || status.Failures != 1 || status.LastSuccess || !strings.Contains(status.LastError, "emit unavailable") {
		t.Fatalf("status after emit failure = %+v", status)
	}

	env.em.setFail(nil)
	if err := env.sched.RunNow(ctx, "remind/due"); err != nil {
		t.Fatalf("retry RunNow: %v", err)
	}
	effects := env.em.take()
	if len(effects) != 1 || effects[0].ID != "remind:"+r.ID || len(effects[0].Message.Segments) != 1 || effects[0].Message.Segments[0].Text != "retry-me" {
		t.Fatalf("retry effects = %+v", effects)
	}
	if stored = env.listStored(t); len(stored) != 0 {
		t.Fatalf("reminders after retry = %+v", stored)
	}
	status, _ = env.sched.Status("remind/due")
	if status.Runs != 2 || status.Failures != 1 || !status.LastSuccess {
		t.Fatalf("status after retry = %+v", status)
	}
}

func TestRemindMalformedStoredReminderIsSkipped(t *testing.T) {
	env := newRemindEnv(t, nil, nil)
	ctx := context.Background()
	if err := env.store.Put(ctx, namespace, "remind:broken", []byte("{not-json")); err != nil {
		t.Fatalf("seed malformed reminder: %v", err)
	}
	if got := env.groupCommand(t, "g1", "u1", "/remind 10m valid"); !strings.Contains(got, "已设置提醒") {
		t.Fatalf("add reply = %q", got)
	}
	listReply := env.groupCommand(t, "g1", "u1", "/remind list")
	if lines := strings.Split(strings.TrimSpace(listReply), "\n"); len(lines) != 1 || !strings.Contains(lines[0], "valid") {
		t.Fatalf("list with malformed state = %q", listReply)
	}

	env.clock.Advance(10 * time.Minute)
	env.em.take()
	if err := env.sched.RunNow(ctx, "remind/due"); err != nil {
		t.Fatalf("due with malformed state: %v", err)
	}
	effects := env.em.take()
	if len(effects) != 1 || len(effects[0].Message.Segments) != 1 || effects[0].Message.Segments[0].Text != "valid" {
		t.Fatalf("effects with malformed state = %+v", effects)
	}
	items, err := env.store.List(ctx, namespace, "remind:", 0)
	if err != nil {
		t.Fatalf("List after due: %v", err)
	}
	for _, item := range items {
		if item.Key != "remind:broken" {
			t.Fatalf("valid reminder not deleted, remaining key = %q", item.Key)
		}
	}
}

func TestRemindPersistenceAcrossReopen(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	st1, err := filestore.Open(filestore.Config{Dir: dir})
	if err != nil {
		t.Fatalf("filestore.Open first: %v", err)
	}
	clk := newRemindClock()
	t0 := clk.Now()
	env1 := newRemindEnv(t, st1, clk)
	if got := env1.groupCommand(t, "g1", "u1", "/remind 30m survive-restart"); !strings.Contains(got, "已设置提醒") {
		t.Fatalf("add reply = %q", got)
	}
	stored := env1.listStored(t)
	if len(stored) != 1 {
		t.Fatalf("stored reminders = %+v", stored)
	}
	rem := stored[0]
	env1.stop(t)

	// 模拟进程重启：重新打开同一状态目录并启动全新的 Host/Engine/Scheduler。
	st2, err := filestore.Open(filestore.Config{Dir: dir})
	if err != nil {
		t.Fatalf("filestore.Open second: %v", err)
	}
	env2 := newRemindEnv(t, st2, clk)
	if got := env2.groupCommand(t, "g1", "u1", "/remind list"); !strings.Contains(got, rem.ID) || !strings.Contains(got, "survive-restart") {
		t.Fatalf("list after reopen = %q", got)
	}
	reopened := env2.listStored(t)
	if len(reopened) != 1 || reopened[0].ID != rem.ID || !reopened[0].FireAt.Equal(t0.Add(30*time.Minute)) {
		t.Fatalf("reminders after reopen = %+v", reopened)
	}

	ctx := context.Background()
	env2.em.take()
	env2.clock.Advance(29 * time.Minute)
	if err := env2.sched.RunNow(ctx, "remind/due"); err != nil {
		t.Fatalf("RunNow before due after reopen: %v", err)
	}
	if effects := env2.em.take(); len(effects) != 0 {
		t.Fatalf("early effects after reopen = %+v", effects)
	}
	env2.clock.Advance(time.Minute)
	if err := env2.sched.RunNow(ctx, "remind/due"); err != nil {
		t.Fatalf("RunNow at due after reopen: %v", err)
	}
	effects := env2.em.take()
	if len(effects) != 1 || effects[0].ID != "remind:"+rem.ID || len(effects[0].Message.Segments) != 1 || effects[0].Message.Segments[0].Text != "survive-restart" {
		t.Fatalf("effects after reopen due = %+v", effects)
	}
	if stored = env2.listStored(t); len(stored) != 0 {
		t.Fatalf("reminders after fire = %+v", stored)
	}
	env2.stop(t)

	// 再次重开确认触发后的删除也已持久化。
	st3, err := filestore.Open(filestore.Config{Dir: dir})
	if err != nil {
		t.Fatalf("filestore.Open third: %v", err)
	}
	items, err := st3.List(ctx, namespace, "remind:", 0)
	if err != nil {
		t.Fatalf("List after reopen: %v", err)
	}
	if len(items) != 0 {
		t.Fatalf("reminders persisted after fire = %+v", items)
	}
}
