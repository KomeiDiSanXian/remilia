package verifycode

import (
	"context"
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
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/state/filestore"
)

// vcClock 是可控时钟，覆盖验证码过期与 TTL 计算而不依赖 sleep。
type vcClock struct {
	mu sync.Mutex
	t  time.Time
}

func newVCClock() *vcClock {
	return &vcClock{t: time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)}
}

func (c *vcClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *vcClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

type vcEmitter struct {
	mu      sync.Mutex
	effects []effect.Effect
}

func (e *vcEmitter) Emit(_ context.Context, eff effect.Effect) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.effects = append(e.effects, eff)
	return nil
}

func (e *vcEmitter) take() []effect.Effect {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := append([]effect.Effect(nil), e.effects...)
	e.effects = nil
	return out
}

type vcAllowAll struct{}

func (vcAllowAll) Authorize(context.Context, event.Event, ...string) bool { return true }

type vcEnv struct {
	eng   *engine.Engine
	host  *plugin.Host
	p     *Plugin
	em    *vcEmitter
	store state.Store
	clock *vcClock
	seq   int
}

func newVCEnv(t *testing.T, cfg map[string]any, st state.Store, clk *vcClock) *vcEnv {
	t.Helper()
	if st == nil {
		st = state.NewMemory()
	}
	if clk == nil {
		clk = newVCClock()
	}
	if cfg == nil {
		cfg = map[string]any{}
	}
	reg := plugin.NewRegistry()
	if err := reg.Register(New); err != nil {
		t.Fatalf("Register: %v", err)
	}
	eng := engine.New()
	eng.SetAuthorizer(vcAllowAll{})
	em := &vcEmitter{}
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	host, err := plugin.NewHost(plugin.HostConfig{
		Scope:    plugin.ScopeAccount,
		Account:  &account,
		Registry: reg,
		Engine:   eng,
		State:    st,
		Emitter:  em,
		Config:   map[string]map[string]any{"verifycode": cfg},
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
	inst, ok := host.Get("verifycode")
	if !ok {
		t.Fatal("verifycode plugin instance missing")
	}
	p, ok := inst.(*Plugin)
	if !ok {
		t.Fatalf("verifycode instance type = %T", inst)
	}
	// 注入可控时钟，验证过期与 TTL 语义而不依赖真实时间。
	p.now = clk.Now
	return &vcEnv{eng: eng, host: host, p: p, em: em, store: st, clock: clk}
}

func (e *vcEnv) stop(t *testing.T) {
	t.Helper()
	if err := e.host.Stop(context.Background()); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}

func (e *vcEnv) nextEvent(kind event.Kind, chat, user, text string) event.Event {
	e.seq++
	ev := event.Event{
		ID:       fmt.Sprintf("vc-ev-%d", e.seq),
		DedupKey: fmt.Sprintf("vc-dedup-%d", e.seq),
		Kind:     kind,
		Seq:      uint64(e.seq),
		Tenant:   "t",
		Platform: "p",
		Account:  "a",
		Chat:     event.Chat{ID: chat, IsGroup: true},
		Sender:   event.User{ID: user},
	}
	if text != "" {
		ev.Segments = []event.Segment{{Type: event.SegmentText, Text: text}}
	}
	return ev
}

func (e *vcEnv) process(ev event.Event) error {
	return e.eng.Process(engine.WithEmitter(context.Background(), e.em), ev)
}

func (e *vcEnv) challenge(chat, user string) (challenge, bool) {
	raw, err := e.store.Get(context.Background(), namespace, key(chat, user))
	if err != nil {
		return challenge{}, false
	}
	var ch challenge
	if err := jsonx.Unmarshal(raw, &ch); err != nil {
		return challenge{}, false
	}
	return ch, true
}

func (e *vcEnv) requireChallenge(t *testing.T, chat, user string) challenge {
	t.Helper()
	ch, ok := e.challenge(chat, user)
	if !ok {
		t.Fatalf("challenge %s/%s missing", chat, user)
	}
	return ch
}

func (e *vcEnv) requireNoChallenge(t *testing.T, chat, user string) {
	t.Helper()
	if ch, ok := e.challenge(chat, user); ok {
		t.Fatalf("challenge %s/%s still present: %+v", chat, user, ch)
	}
}

func (e *vcEnv) join(t *testing.T, chat, user string) (string, challenge) {
	t.Helper()
	e.em.take()
	ev := e.nextEvent(event.KindMemberJoin, chat, user, "")
	if err := e.process(ev); err != nil {
		t.Fatalf("join Process: %v", err)
	}
	effects := e.em.take()
	if len(effects) != 1 || effects[0].Action != effect.ActionSend || effects[0].Chat.ID != chat {
		t.Fatalf("join effects = %+v", effects)
	}
	ch := e.requireChallenge(t, chat, user)
	var mentionOK, codeOK bool
	for _, seg := range effects[0].Message.Segments {
		if seg.Type == event.SegmentMention && seg.UserID == user {
			mentionOK = true
		}
		if seg.Type == event.SegmentText && strings.Contains(seg.Text, ch.Code) {
			codeOK = true
		}
	}
	if !mentionOK || !codeOK {
		t.Fatalf("join reply segments = %+v, code = %q", effects[0].Message.Segments, ch.Code)
	}
	if want := e.clock.Now().Add(e.p.timeout); !ch.Expires.Equal(want) {
		t.Fatalf("challenge expires = %v, want %v", ch.Expires, want)
	}
	return ch.Code, ch
}

func (e *vcEnv) message(t *testing.T, chat, user, text string) []effect.Effect {
	t.Helper()
	ev := e.nextEvent(event.KindGroupMessage, chat, user, text)
	if err := e.process(ev); err != nil {
		t.Fatalf("message Process(%q): %v", text, err)
	}
	return e.em.take()
}

func vcReplyText(effects []effect.Effect) string {
	var b strings.Builder
	for _, eff := range effects {
		if eff.Action != effect.ActionSend {
			continue
		}
		for _, seg := range eff.Message.Segments {
			if seg.Type == event.SegmentText {
				b.WriteString(seg.Text)
			}
		}
	}
	return b.String()
}

func wrongCode(code string) string {
	if code == "0000" {
		return "1111"
	}
	return "0000"
}

func TestVerifyExpiryRemovesChallengeWithoutEffects(t *testing.T) {
	env := newVCEnv(t, map[string]any{"max_attempts": 2, "action": "mute", "mute_duration": "5m", "timeout": "2m"}, nil, nil)
	t0 := env.clock.Now()
	code, ch := env.join(t, "g", "u2")
	if !ch.Expires.Equal(t0.Add(2 * time.Minute)) {
		t.Fatalf("challenge expires = %v, want %v", ch.Expires, t0.Add(2*time.Minute))
	}

	var laterRuns int
	env.eng.On(event.KindGroupMessage).ID("verifycode/test-later").Priority(1000).Handle(func(*engine.Context) error {
		laterRuns++
		return nil
	})

	// 超过过期时间后，即使发送正确验证码也不通过、不惩罚，并清理挑战状态。
	env.clock.Advance(2*time.Minute + time.Nanosecond)
	if effects := env.message(t, "g", "u2", code); len(effects) != 0 {
		t.Fatalf("expired answer effects = %+v", effects)
	}
	env.requireNoChallenge(t, "g", "u2")

	// 状态清理后后续消息不再被 pending/answer 拦截，也不再产生惩罚效果。
	if effects := env.message(t, "g", "u2", wrongCode(code)); len(effects) != 0 {
		t.Fatalf("post-expiry effects = %+v", effects)
	}
	if laterRuns != 1 {
		t.Fatalf("later handler runs after cleanup = %d, want 1", laterRuns)
	}
	env.requireNoChallenge(t, "g", "u2")
}

func TestVerifyCodeOneTimeUseAndSupersede(t *testing.T) {
	env := newVCEnv(t, map[string]any{"max_attempts": 3, "action": "mute", "mute_duration": "5m", "timeout": "2m"}, nil, nil)

	code, _ := env.join(t, "g", "u2")
	effects := env.message(t, "g", "u2", code)
	if len(effects) != 1 || vcReplyText(effects) != "验证通过。" {
		t.Fatalf("success effects = %+v", effects)
	}
	env.requireNoChallenge(t, "g", "u2")

	// 一次性验证码：成功后再次发送同一验证码不再进入验证器。
	effects = env.message(t, "g", "u2", code)
	if len(effects) != 0 {
		t.Fatalf("reused code effects = %+v", effects)
	}
	env.requireNoChallenge(t, "g", "u2")

	// 新验证码覆盖旧验证码：重复入群生成新码，旧码失败、新码通过。
	oldCode, _ := env.join(t, "g", "u3")
	var newCode string
	for range 32 {
		newCode, _ = env.join(t, "g", "u3")
		if newCode != oldCode {
			break
		}
	}
	if newCode == oldCode {
		t.Fatalf("random join codes did not differ: %q", newCode)
	}
	superseded := env.requireChallenge(t, "g", "u3")
	if superseded.Code != newCode || superseded.Attempts != 0 {
		t.Fatalf("superseding challenge = %+v, want code %q attempts 0", superseded, newCode)
	}

	effects = env.message(t, "g", "u3", oldCode)
	if len(effects) != 1 || vcReplyText(effects) != "验证码错误，还可尝试 2 次。" {
		t.Fatalf("stale code effects = %+v", effects)
	}
	afterStale := env.requireChallenge(t, "g", "u3")
	if afterStale.Code != newCode || afterStale.Attempts != 1 {
		t.Fatalf("challenge after stale code = %+v", afterStale)
	}

	effects = env.message(t, "g", "u3", newCode)
	if len(effects) != 1 || vcReplyText(effects) != "验证通过。" {
		t.Fatalf("new code effects = %+v", effects)
	}
	env.requireNoChallenge(t, "g", "u3")
}

func TestVerifyMaxAttemptsMuteEmitsEffectAndCleansState(t *testing.T) {
	env := newVCEnv(t, map[string]any{
		"max_attempts": 3, "action": "mute", "mute_duration": "5m", "timeout": "2m",
	}, nil, nil)
	code, ch := env.join(t, "g", "u2")
	wrong := wrongCode(code)

	for attempt := 1; attempt <= 2; attempt++ {
		effects := env.message(t, "g", "u2", wrong)
		want := fmt.Sprintf("验证码错误，还可尝试 %d 次。", 3-attempt)
		if len(effects) != 1 || vcReplyText(effects) != want {
			t.Fatalf("attempt %d effects = %+v, want %q", attempt, effects, want)
		}
		if effects[0].Action != effect.ActionSend {
			t.Fatalf("attempt %d emitted non-reply effect: %+v", attempt, effects)
		}
		got := env.requireChallenge(t, "g", "u2")
		if got.Attempts != attempt || got.Code != code || !got.Expires.Equal(ch.Expires) {
			t.Fatalf("challenge after attempt %d = %+v", attempt, got)
		}
	}

	effects := env.message(t, "g", "u2", wrong)
	if len(effects) != 2 {
		t.Fatalf("max attempts effects = %+v, want mute + reply", effects)
	}
	var mute *effect.Effect
	var reply string
	for i := range effects {
		eff := effects[i]
		switch eff.Action {
		case effect.ActionMute:
			effCopy := eff
			mute = &effCopy
		case effect.ActionKick:
			t.Fatalf("mute action emitted kick: %+v", effects)
		case effect.ActionSend:
			reply += vcReplyText([]effect.Effect{eff})
		default:
			t.Fatalf("unexpected max attempts effect: %+v", eff)
		}
	}
	if mute == nil {
		t.Fatalf("max attempts effects missing mute: %+v", effects)
	}
	if mute.Target != "u2" || mute.Chat.ID != "g" || !mute.Chat.IsGroup || mute.Message.Duration != 5*time.Minute {
		t.Fatalf("mute effect = %+v", mute)
	}
	if reply != "验证失败次数过多，已处理。" {
		t.Fatalf("max attempts reply = %q", reply)
	}
	env.requireNoChallenge(t, "g", "u2")

	// 达到上限后状态已清空，后续消息不会再次触发惩罚。
	effects = env.message(t, "g", "u2", wrong)
	if len(effects) != 0 {
		t.Fatalf("post-punish effects = %+v", effects)
	}
	env.requireNoChallenge(t, "g", "u2")
}

func TestVerifyMaxAttemptsKickEmitsKickAndCleansState(t *testing.T) {
	env := newVCEnv(t, map[string]any{
		"max_attempts": 2, "action": "kick", "timeout": "2m",
	}, nil, nil)
	code, _ := env.join(t, "g", "u3")
	wrong := wrongCode(code)

	effects := env.message(t, "g", "u3", wrong)
	if len(effects) != 1 || vcReplyText(effects) != "验证码错误，还可尝试 1 次。" {
		t.Fatalf("first wrong effects = %+v", effects)
	}
	if effects[0].Action != effect.ActionSend {
		t.Fatalf("first wrong emitted non-reply effect: %+v", effects)
	}
	if got := env.requireChallenge(t, "g", "u3"); got.Attempts != 1 || got.Code != code {
		t.Fatalf("challenge after first wrong = %+v", got)
	}

	effects = env.message(t, "g", "u3", wrong)
	if len(effects) != 2 {
		t.Fatalf("max attempts kick effects = %+v, want kick + reply", effects)
	}
	var kick *effect.Effect
	var reply string
	for i := range effects {
		eff := effects[i]
		switch eff.Action {
		case effect.ActionKick:
			effCopy := eff
			kick = &effCopy
		case effect.ActionMute:
			t.Fatalf("kick action emitted mute: %+v", effects)
		case effect.ActionSend:
			reply += vcReplyText([]effect.Effect{eff})
		default:
			t.Fatalf("unexpected max attempts effect: %+v", eff)
		}
	}
	if kick == nil {
		t.Fatalf("max attempts effects missing kick: %+v", effects)
	}
	if kick.Target != "u3" || kick.Chat.ID != "g" || !kick.Chat.IsGroup {
		t.Fatalf("kick effect = %+v", kick)
	}
	if reply != "验证失败次数过多，已处理。" {
		t.Fatalf("max attempts kick reply = %q", reply)
	}
	env.requireNoChallenge(t, "g", "u3")

	effects = env.message(t, "g", "u3", wrong)
	if len(effects) != 0 {
		t.Fatalf("post-kick effects = %+v", effects)
	}
	env.requireNoChallenge(t, "g", "u3")
}

func TestVerifyFailureActionNoneDeletesWithoutPunishment(t *testing.T) {
	env := newVCEnv(t, map[string]any{
		"max_attempts": 1, "action": "none", "timeout": "2m",
	}, nil, nil)
	code, _ := env.join(t, "g", "u4")

	effects := env.message(t, "g", "u4", wrongCode(code))
	if len(effects) != 1 || effects[0].Action != effect.ActionSend || vcReplyText(effects) != "验证失败次数过多，已处理。" {
		t.Fatalf("action none effects = %+v", effects)
	}
	env.requireNoChallenge(t, "g", "u4")
}

func TestVerifyEnabledStatePersistsAcrossReopen(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	st1, err := filestore.Open(filestore.Config{Dir: dir})
	if err != nil {
		t.Fatalf("filestore.Open first: %v", err)
	}
	env1 := newVCEnv(t, nil, st1, nil)
	effects := env1.message(t, "g", "admin", "/verify off")
	if vcReplyText(effects) != "入群验证已关闭。" {
		t.Fatalf("off reply = %+v", effects)
	}
	raw, err := st1.Get(context.Background(), namespace, "enabled")
	if err != nil || string(raw) != "false" {
		t.Fatalf("persisted enabled = %q, %v; want false", raw, err)
	}

	enabledJoin := env1.nextEvent(event.KindMemberJoin, "g", "u5", "")
	env1.em.take()
	if err := env1.process(enabledJoin); err != nil {
		t.Fatalf("join while disabled: %v", err)
	}
	if effects = env1.em.take(); len(effects) != 0 {
		t.Fatalf("disabled join effects = %+v", effects)
	}
	env1.requireNoChallenge(t, "g", "u5")
	env1.stop(t)

	// 重开持久化后端后保持关闭状态；重新开启后恢复入群挑战。
	st2, err := filestore.Open(filestore.Config{Dir: dir})
	if err != nil {
		t.Fatalf("filestore.Open second: %v", err)
	}
	env2 := newVCEnv(t, nil, st2, nil)
	reopenedJoin := env2.nextEvent(event.KindMemberJoin, "g", "u5", "")
	env2.em.take()
	if err := env2.process(reopenedJoin); err != nil {
		t.Fatalf("join after reopen while disabled: %v", err)
	}
	if effects = env2.em.take(); len(effects) != 0 {
		t.Fatalf("disabled join after reopen effects = %+v", effects)
	}
	env2.requireNoChallenge(t, "g", "u5")

	effects = env2.message(t, "g", "admin", "/verify on")
	if vcReplyText(effects) != "入群验证已开启。" {
		t.Fatalf("on reply = %+v", effects)
	}
	code, _ := env2.join(t, "g", "u5")
	if code == "" {
		t.Fatal("join after enable did not create code")
	}
	env2.stop(t)
}
