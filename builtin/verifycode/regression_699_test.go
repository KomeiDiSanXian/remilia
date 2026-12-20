package verifycode

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

// vc699HookStore 是带 DeleteIf 钩子的 Store 包装，用于在 List 快照与条件删除
// 之间确定性替换挑战记录，验证清理不会误删并发产生的新挑战。
type vc699HookStore struct {
	state.Store
	mu             sync.Mutex
	beforeDeleteIf func(context.Context, string, string, []byte)
}

func (s *vc699HookStore) setBeforeDeleteIf(fn func(context.Context, string, string, []byte)) {
	s.mu.Lock()
	s.beforeDeleteIf = fn
	s.mu.Unlock()
}

func (s *vc699HookStore) DeleteIf(ctx context.Context, namespace, key string, old []byte) (bool, error) {
	s.mu.Lock()
	hook := s.beforeDeleteIf
	s.beforeDeleteIf = nil
	s.mu.Unlock()
	if hook != nil {
		hook(ctx, namespace, key, old)
	}
	if cond, ok := s.Store.(state.CondDelete); ok {
		return cond.DeleteIf(ctx, namespace, key, old)
	}
	return state.DeleteIf(ctx, s.Store, namespace, key, old)
}

// TestVerifyCodeConfigDisabledIgnoresStaleChallengeAndStoreFault699 覆盖 #699：
// config enabled=false 时门禁不调用 store.Get、不拦截普通消息、不把已存在的
// 挑战作为答案累计尝试/惩罚/回复/指标/审计；store.Get 故障时普通消息仍到达
// 后续 handler，/verify status|off|on 仍可用，重新开启前清掉旧挑战且不再复活。
func TestVerifyCodeConfigDisabledIgnoresStaleChallengeAndStoreFault699(t *testing.T) {
	for _, backend := range vcBackends(t) {
		t.Run(backend.name, func(t *testing.T) {
			base, _ := backend.newStore(t)
			clk := newVCClock()
			code := "7399"
			rawBefore := vcSeedChallenge(t, base, "g", "u-old", code, 0, clk.Now().Add(2*time.Minute))
			faults := &vcFaultStore{Store: base}
			em := &vcTestEmitter{}
			cfg := vcConfig(3)
			cfg["enabled"] = false
			h := newVCHarness(t, cfg, vcHarnessConfig{store: faults, base: base, emitter: em, clock: clk})
			downstream := vcHasHelloDownstreamMatcher(t, h, "verifycode/test-disabled-downstream-699")
			baseGets := faults.getCalls.Load()

			// 关闭状态下的普通消息直接放行；遗留挑战不被读取、尝试或回复。
			if err := h.process(h.newEvent(event.KindGroupMessage, "g", "u-old", "hello")); err != nil {
				t.Fatalf("disabled stale message error = %v, want nil", err)
			}
			if got := downstream.Load(); got != 1 {
				t.Fatalf("disabled stale downstream runs = %d, want 1", got)
			}
			if got := faults.getCalls.Load() - baseGets; got != 0 {
				t.Fatalf("disabled stale store.Get calls = %d, want 0", got)
			}
			if got, ok := vcRaw(t, base, "g", "u-old"); !ok || !bytes.Equal(got, rawBefore) {
				t.Fatalf("disabled stale challenge mutated = (%q, %v), want %q", got, ok, rawBefore)
			}
			if effects := em.takeDelivered(); len(effects) != 0 {
				t.Fatalf("disabled stale delivered effects = %+v, want none", effects)
			}
			if attempted := em.attemptedSnapshot(); len(attempted) != 0 {
				t.Fatalf("disabled stale attempted effects = %+v, want none", attempted)
			}
			if got := h.metricsValue(t, "gate_failures_total"); got != 0 {
				t.Fatalf("disabled stale gate_failures_total = %v, want 0", got)
			}
			if recs := h.audit.snapshot(); len(recs) != 0 {
				t.Fatalf("disabled stale audit records = %+v, want none", recs)
			}
			if strings.Contains(h.logs.String(), "request failed closed") {
				t.Fatalf("disabled stale logged gate failure: %s", h.logs.String())
			}

			// 关闭期间入群不创建挑战。
			if err := h.process(h.newEvent(event.KindMemberJoin, "g", "u-disabled-join", "")); err != nil {
				t.Fatalf("disabled join error = %v, want nil", err)
			}
			if _, ok := vcRaw(t, base, "g", "u-disabled-join"); ok {
				t.Fatal("disabled join created a challenge")
			}

			// 状态后端 Get 故障时仍不读取、不阻塞普通消息。
			faults.setFailGet(func(context.Context, string, string) error { return errVCBackend })
			if err := h.process(h.newEvent(event.KindGroupMessage, "g", "u-old", "hello")); err != nil {
				t.Fatalf("disabled store-fault message error = %v, want nil", err)
			}
			if got := downstream.Load(); got != 2 {
				t.Fatalf("disabled store-fault downstream runs = %d, want 2", got)
			}
			if got := faults.getCalls.Load() - baseGets; got != 0 {
				t.Fatalf("disabled store-fault store.Get calls = %d, want 0", got)
			}
			if got, ok := vcRaw(t, base, "g", "u-old"); !ok || !bytes.Equal(got, rawBefore) {
				t.Fatalf("disabled store-fault challenge mutated = (%q, %v), want %q", got, ok, rawBefore)
			}
			if effects := em.takeDelivered(); len(effects) != 0 {
				t.Fatalf("disabled store-fault delivered effects = %+v, want none", effects)
			}
			if got := h.metricsValue(t, "gate_failures_total"); got != 0 {
				t.Fatalf("disabled store-fault gate_failures_total = %v, want 0", got)
			}
			if recs := h.audit.snapshot(); len(recs) != 0 {
				t.Fatalf("disabled store-fault audit records = %+v, want none", recs)
			}

			// /verify 管理命令在关闭且 Get 故障时保持可用。
			if err := h.process(h.newEvent(event.KindGroupMessage, "g", "admin", "/verify status")); err != nil {
				t.Fatalf("disabled /verify status error = %v", err)
			}
			if effects := em.takeDelivered(); len(effects) != 1 ||
				vcReplyText(effects) != "入群验证：false（失败动作：mute）" {
				t.Fatalf("/verify status effects = %+v", effects)
			}
			if err := h.process(h.newEvent(event.KindGroupMessage, "g", "admin", "/verify off")); err != nil {
				t.Fatalf("disabled /verify off error = %v", err)
			}
			if effects := em.takeDelivered(); len(effects) != 1 || vcReplyText(effects) != "入群验证已关闭。" {
				t.Fatalf("/verify off effects = %+v", effects)
			}
			if _, ok := vcRaw(t, base, "g", "u-old"); ok {
				t.Fatal("stale challenge survived /verify off cleanup")
			}
			if got := faults.getCalls.Load() - baseGets; got != 0 {
				t.Fatalf("disabled /verify off store.Get calls = %d, want 0", got)
			}
			if err := h.process(h.newEvent(event.KindGroupMessage, "g", "admin", "/verify on")); err != nil {
				t.Fatalf("disabled /verify on error = %v", err)
			}
			if effects := em.takeDelivered(); len(effects) != 1 || vcReplyText(effects) != "入群验证已开启。" {
				t.Fatalf("/verify on effects = %+v", effects)
			}
			if raw, err := base.Get(context.Background(), namespace, "enabled"); err != nil || string(raw) != "true" {
				t.Fatalf("persisted enabled after /verify on = (%q, %v), want true", raw, err)
			}
			if got := faults.getCalls.Load() - baseGets; got != 0 {
				t.Fatalf("disabled /verify on store.Get calls = %d, want 0", got)
			}

			// 恢复后端故障后旧挑战不会在启用后重新生效；新入群验证正常。
			faults.clearFaults()
			if err := h.process(h.newEvent(event.KindGroupMessage, "g", "u-old", "hello")); err != nil {
				t.Fatalf("re-enabled old user message error = %v", err)
			}
			if got := downstream.Load(); got != 3 {
				t.Fatalf("re-enabled old user downstream runs = %d, want 3", got)
			}
			if effects := em.takeDelivered(); len(effects) != 0 {
				t.Fatalf("re-enabled old user effects = %+v, want none", effects)
			}
			if _, ok := vcRaw(t, base, "g", "u-old"); ok {
				t.Fatal("old challenge resurrected after /verify on")
			}
			ch := h.join(t, "g", "u-new")
			_ = em.takeDelivered()
			if err := h.process(h.newEvent(event.KindGroupMessage, "g", "u-new", ch.Code)); err != nil {
				t.Fatalf("re-enabled new user answer error = %v", err)
			}
			if effects := em.takeDelivered(); len(effects) != 1 || vcReplyText(effects) != "验证通过。" {
				t.Fatalf("re-enabled new user answer effects = %+v", effects)
			}
		})
	}
}

// TestVerifyCodeVerifyOffClearsPendingChallenges699 覆盖 #699：/verify off 持久化
// enabled=false 后条件清理已有挑战，关闭期间旧用户消息直接放行且无尝试/惩罚/
// 指标/审计；重复 off 幂等；/verify on 后新入群验证正常且旧挑战不复活。
func TestVerifyCodeVerifyOffClearsPendingChallenges699(t *testing.T) {
	for _, backend := range vcBackends(t) {
		t.Run(backend.name, func(t *testing.T) {
			base, _ := backend.newStore(t)
			clk := newVCClock()
			em := &vcTestEmitter{}
			h := newVCHarness(t, vcConfig(3), vcHarnessConfig{store: base, base: base, emitter: em, clock: clk})
			downstream := vcHasHelloDownstreamMatcher(t, h, "verifycode/test-off-downstream-699")
			expires := clk.Now().Add(2 * time.Minute)
			vcSeedChallenge(t, base, "g", "u-off-a", "7399", 0, expires)
			vcSeedChallenge(t, base, "g", "u-off-b", "7398", 1, expires)
			vcSeedChallenge(t, base, "g2", "u-off-c", "7397", 0, expires)

			if err := h.process(h.newEvent(event.KindGroupMessage, "g", "admin", "/verify off")); err != nil {
				t.Fatalf("/verify off error = %v", err)
			}
			if effects := em.takeDelivered(); len(effects) != 1 || vcReplyText(effects) != "入群验证已关闭。" {
				t.Fatalf("/verify off effects = %+v", effects)
			}
			if raw, err := base.Get(context.Background(), namespace, "enabled"); err != nil || string(raw) != "false" {
				t.Fatalf("persisted enabled after off = (%q, %v), want false", raw, err)
			}
			for _, tc := range []struct{ chat, user string }{
				{"g", "u-off-a"}, {"g", "u-off-b"}, {"g2", "u-off-c"},
			} {
				if _, ok := vcRaw(t, base, tc.chat, tc.user); ok {
					t.Fatalf("challenge %s/%s survived /verify off", tc.chat, tc.user)
				}
			}

			// 关闭后旧挑战不会作为错误答案处理，也不会重新创建/惩罚。
			attemptedBeforeStale := len(em.attemptedSnapshot())
			if err := h.process(h.newEvent(event.KindGroupMessage, "g", "u-off-a", "hello")); err != nil {
				t.Fatalf("disabled stale message error = %v, want nil", err)
			}
			if got := downstream.Load(); got != 1 {
				t.Fatalf("disabled stale downstream runs = %d, want 1", got)
			}
			if effects := em.takeDelivered(); len(effects) != 0 {
				t.Fatalf("disabled stale effects = %+v, want none", effects)
			}
			if attempted := em.attemptedSnapshot(); len(attempted) != attemptedBeforeStale {
				t.Fatalf("disabled stale attempted effects = %+v, want none added", attempted)
			}
			if _, ok := vcRaw(t, base, "g", "u-off-a"); ok {
				t.Fatal("disabled stale message recreated challenge")
			}
			if got := h.metricsValue(t, "gate_failures_total"); got != 0 {
				t.Fatalf("disabled stale gate_failures_total = %v, want 0", got)
			}
			if recs := h.audit.snapshot(); len(recs) != 0 {
				t.Fatalf("disabled stale audit records = %+v, want none", recs)
			}

			// 重复 /verify off 幂等。
			if err := h.process(h.newEvent(event.KindGroupMessage, "g", "admin", "/verify off")); err != nil {
				t.Fatalf("repeated /verify off error = %v", err)
			}
			if effects := em.takeDelivered(); len(effects) != 1 || vcReplyText(effects) != "入群验证已关闭。" {
				t.Fatalf("repeated /verify off effects = %+v", effects)
			}
			if raw, err := base.Get(context.Background(), namespace, "enabled"); err != nil || string(raw) != "false" {
				t.Fatalf("persisted enabled after repeated off = (%q, %v), want false", raw, err)
			}

			if err := h.process(h.newEvent(event.KindGroupMessage, "g", "admin", "/verify status")); err != nil {
				t.Fatalf("/verify status error = %v", err)
			}
			if effects := em.takeDelivered(); len(effects) != 1 ||
				vcReplyText(effects) != "入群验证：false（失败动作：mute）" {
				t.Fatalf("/verify status effects = %+v", effects)
			}

			if err := h.process(h.newEvent(event.KindGroupMessage, "g", "admin", "/verify on")); err != nil {
				t.Fatalf("/verify on error = %v", err)
			}
			if effects := em.takeDelivered(); len(effects) != 1 || vcReplyText(effects) != "入群验证已开启。" {
				t.Fatalf("/verify on effects = %+v", effects)
			}
			if raw, err := base.Get(context.Background(), namespace, "enabled"); err != nil || string(raw) != "true" {
				t.Fatalf("persisted enabled after on = (%q, %v), want true", raw, err)
			}
			for _, tc := range []struct{ chat, user string }{
				{"g", "u-off-a"}, {"g", "u-off-b"}, {"g2", "u-off-c"},
			} {
				if _, ok := vcRaw(t, base, tc.chat, tc.user); ok {
					t.Fatalf("stale challenge %s/%s resurrected after /verify on", tc.chat, tc.user)
				}
			}
			ch := h.join(t, "g", "u-new")
			_ = em.takeDelivered()
			if err := h.process(h.newEvent(event.KindGroupMessage, "g", "u-new", ch.Code)); err != nil {
				t.Fatalf("new user answer after on error = %v", err)
			}
			if effects := em.takeDelivered(); len(effects) != 1 || vcReplyText(effects) != "验证通过。" {
				t.Fatalf("new user answer after on effects = %+v", effects)
			}
		})
	}
}

// TestVerifyCodeVerifyOffConcurrentAnswerDoesNotReplyStale699 覆盖 #699 并发：
// 答案处理暂停在尝试次数 CAS 前时 /verify off 完成并条件清理挑战；答案恢复后
// 因挑战已删除/CAS 失败重读 NotFound，不修改状态、不回复错误答案、不惩罚。
func TestVerifyCodeVerifyOffConcurrentAnswerDoesNotReplyStale699(t *testing.T) {
	base := state.NewMemory()
	faults := &vcFaultStore{Store: base}
	clk := newVCClock()
	em := &vcTestEmitter{}
	h := newVCHarness(t, vcConfig(3), vcHarnessConfig{store: faults, base: base, emitter: em, clock: clk})
	downstream := vcHasHelloDownstreamMatcher(t, h, "verifycode/test-concurrent-off-699")
	code := "7399"
	vcSeedChallenge(t, base, "g", "u-conc", code, 0, clk.Now().Add(2*time.Minute))

	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	faults.setBeforeCAS(func(_ context.Context, ns, k string) {
		if ns == namespace && k == key("g", "u-conc") {
			once.Do(func() {
				close(entered)
				<-release
			})
		}
	})
	answerDone := make(chan error, 1)
	go func() {
		answerDone <- h.process(h.newEvent(event.KindGroupMessage, "g", "u-conc", wrongCode(code)))
	}()
	<-entered
	offErr := h.process(h.newEvent(event.KindGroupMessage, "g", "admin", "/verify off"))
	offEffects := em.takeDelivered()
	attemptedAfterOff := len(em.attemptedSnapshot())
	close(release)
	answerErr := <-answerDone

	if offErr != nil {
		t.Fatalf("concurrent /verify off error = %v", offErr)
	}
	if len(offEffects) != 1 || vcReplyText(offEffects) != "入群验证已关闭。" {
		t.Fatalf("concurrent /verify off effects = %+v", offEffects)
	}
	if answerErr != nil {
		t.Fatalf("concurrent answer error = %v, want nil", answerErr)
	}
	if _, ok := vcRaw(t, base, "g", "u-conc"); ok {
		t.Fatal("challenge still present after concurrent off/answer")
	}
	if effects := em.takeDelivered(); len(effects) != 0 {
		t.Fatalf("concurrent answer delivered effects = %+v, want none", effects)
	}
	if attempted := em.attemptedSnapshot(); len(attempted) != attemptedAfterOff {
		t.Fatalf("concurrent answer attempted effects = %+v, want none added", attempted)
	}
	if got := downstream.Load(); got != 0 {
		t.Fatalf("concurrent answer downstream runs = %d, want 0", got)
	}
	if got := h.metricsValue(t, "gate_failures_total"); got != 0 {
		t.Fatalf("concurrent off/answer gate_failures_total = %v, want 0", got)
	}
	if recs := h.audit.snapshot(); len(recs) != 0 {
		t.Fatalf("concurrent off/answer audit records = %+v, want none", recs)
	}
}

// TestVerifyCodeVerifyOffPreservesNewerChallenge699 覆盖 #699 并发：/verify off
// 清理必须基于 List 快照使用 DeleteIf 条件删除；List 与 DeleteIf 之间被替换的
// 新挑战字节不同，不能被误删，关闭状态下也不会被继续修改或重罚。
func TestVerifyCodeVerifyOffPreservesNewerChallenge699(t *testing.T) {
	base := state.NewMemory()
	hooks := &vc699HookStore{Store: base}
	clk := newVCClock()
	em := &vcTestEmitter{}
	h := newVCHarness(t, vcConfig(3), vcHarnessConfig{store: hooks, base: base, emitter: em, clock: clk})
	downstream := vcHasHelloDownstreamMatcher(t, h, "verifycode/test-newer-challenge-699")
	oldRaw := vcSeedChallenge(t, base, "g", "u-newer", "7399", 0, clk.Now().Add(2*time.Minute))
	newRaw, err := jsonx.Marshal(challenge{
		ChatID: "g", UserID: "u-newer", Code: "8888", Attempts: 0,
		Expires: clk.Now().Add(2 * time.Minute),
	})
	if err != nil {
		t.Fatalf("marshal newer challenge: %v", err)
	}

	var hookCalled bool
	var hookErr error
	hooks.setBeforeDeleteIf(func(ctx context.Context, ns, k string, old []byte) {
		if ns != namespace || k != key("g", "u-newer") {
			return
		}
		hookCalled = true
		if !bytes.Equal(old, oldRaw) {
			hookErr = fmt.Errorf("DeleteIf old = %q, want seeded %q", old, oldRaw)
			return
		}
		if err := base.Put(ctx, namespace, k, newRaw, state.WithTTL(time.Hour)); err != nil {
			hookErr = err
		}
	})

	if err := h.process(h.newEvent(event.KindGroupMessage, "g", "admin", "/verify off")); err != nil {
		t.Fatalf("/verify off error = %v", err)
	}
	if effects := em.takeDelivered(); len(effects) != 1 || vcReplyText(effects) != "入群验证已关闭。" {
		t.Fatalf("/verify off effects = %+v", effects)
	}
	if hookErr != nil {
		t.Fatalf("DeleteIf hook error = %v", hookErr)
	}
	if got, ok := vcRaw(t, base, "g", "u-newer"); !ok || !bytes.Equal(got, newRaw) {
		t.Fatalf("newer challenge after cleanup = (%q, %v), want preserved %q", got, ok, newRaw)
	}
	if !hookCalled {
		t.Fatal("/verify off did not use DeleteIf for pending challenge cleanup")
	}

	// 关闭状态下新挑战记录保持不变且普通消息放行。
	if err := h.process(h.newEvent(event.KindGroupMessage, "g", "u-newer", "hello")); err != nil {
		t.Fatalf("disabled message after preserved challenge error = %v", err)
	}
	if got := downstream.Load(); got != 1 {
		t.Fatalf("disabled message downstream runs = %d, want 1", got)
	}
	if got, ok := vcRaw(t, base, "g", "u-newer"); !ok || !bytes.Equal(got, newRaw) {
		t.Fatalf("newer challenge after disabled message = (%q, %v), want unchanged", got, ok)
	}
	if effects := em.takeDelivered(); len(effects) != 0 {
		t.Fatalf("disabled message effects = %+v, want none", effects)
	}
	if got := h.metricsValue(t, "gate_failures_total"); got != 0 {
		t.Fatalf("preserved newer challenge gate_failures_total = %v, want 0", got)
	}
	if recs := h.audit.snapshot(); len(recs) != 0 {
		t.Fatalf("preserved newer challenge audit records = %+v, want none", recs)
	}
}

// TestVerifyCodeOffAndConfigDisabledPersistAcrossReopen699 覆盖 #699 恢复：
// /verify off 清理挑战并持久化关闭，重启（重新打开 memory/file/sqlite/Redis）
// 后旧挑战不复活；配置关闭时遗留挑战被忽略，/verify on 写入 true 并清理旧挑战，
// 重开（即使配置默认关闭）仍保持开启且旧挑战不生效。
func TestVerifyCodeOffAndConfigDisabledPersistAcrossReopen699(t *testing.T) {
	for _, backend := range vcBackends(t) {
		t.Run(backend.name+"/off_persists", func(t *testing.T) {
			base, reopen := backend.newStore(t)
			clk := newVCClock()
			em1 := &vcTestEmitter{}
			h1 := newVCHarness(t, vcConfig(3), vcHarnessConfig{store: base, base: base, emitter: em1, clock: clk})
			vcSeedChallenge(t, base, "g", "u-off", "7399", 0, clk.Now().Add(2*time.Minute))
			if err := h1.process(h1.newEvent(event.KindGroupMessage, "g", "admin", "/verify off")); err != nil {
				t.Fatalf("/verify off error = %v", err)
			}
			if effects := em1.takeDelivered(); len(effects) != 1 || vcReplyText(effects) != "入群验证已关闭。" {
				t.Fatalf("/verify off effects = %+v", effects)
			}
			h1.stop(t)

			base2 := reopen(t)
			em2 := &vcTestEmitter{}
			h2 := newVCHarness(t, vcConfig(3), vcHarnessConfig{store: base2, base: base2, emitter: em2, clock: clk})
			downstream := vcHasHelloDownstreamMatcher(t, h2, "verifycode/test-reopen-off-699")
			if err := h2.process(h2.newEvent(event.KindGroupMessage, "g", "admin", "/verify status")); err != nil {
				t.Fatalf("reopened /verify status error = %v", err)
			}
			if effects := em2.takeDelivered(); len(effects) != 1 ||
				vcReplyText(effects) != "入群验证：false（失败动作：mute）" {
				t.Fatalf("reopened status effects = %+v", effects)
			}
			if _, ok := vcRaw(t, base2, "g", "u-off"); ok {
				t.Fatal("challenge reappeared after reopen while disabled")
			}
			if err := h2.process(h2.newEvent(event.KindGroupMessage, "g", "u-off", "hello")); err != nil {
				t.Fatalf("reopened disabled message error = %v", err)
			}
			if got := downstream.Load(); got != 1 {
				t.Fatalf("reopened disabled downstream runs = %d, want 1", got)
			}
			if err := h2.process(h2.newEvent(event.KindMemberJoin, "g", "u-join", "")); err != nil {
				t.Fatalf("reopened disabled join error = %v", err)
			}
			if _, ok := vcRaw(t, base2, "g", "u-join"); ok {
				t.Fatal("reopened disabled join created a challenge")
			}
			h2.stop(t)
		})

		t.Run(backend.name+"/config_disabled_reenable", func(t *testing.T) {
			base, reopen := backend.newStore(t)
			clk := newVCClock()
			staleRaw := vcSeedChallenge(t, base, "g", "u-stale", "7399", 0, clk.Now().Add(2*time.Minute))
			cfg := vcConfig(3)
			cfg["enabled"] = false
			em1 := &vcTestEmitter{}
			h1 := newVCHarness(t, cfg, vcHarnessConfig{store: base, base: base, emitter: em1, clock: clk})
			downstream := vcHasHelloDownstreamMatcher(t, h1, "verifycode/test-config-disabled-699")
			if err := h1.process(h1.newEvent(event.KindGroupMessage, "g", "u-stale", "hello")); err != nil {
				t.Fatalf("config-disabled stale message error = %v", err)
			}
			if got := downstream.Load(); got != 1 {
				t.Fatalf("config-disabled stale downstream runs = %d, want 1", got)
			}
			if got, ok := vcRaw(t, base, "g", "u-stale"); !ok || !bytes.Equal(got, staleRaw) {
				t.Fatalf("config-disabled stale challenge mutated = (%q, %v)", got, ok)
			}
			if errors := em1.takeDelivered(); len(errors) != 0 {
				t.Fatalf("config-disabled stale effects = %+v, want none", errors)
			}
			if err := h1.process(h1.newEvent(event.KindMemberJoin, "g", "u-join-off", "")); err != nil {
				t.Fatalf("config-disabled join error = %v", err)
			}
			if _, ok := vcRaw(t, base, "g", "u-join-off"); ok {
				t.Fatal("config-disabled join created a challenge")
			}

			if err := h1.process(h1.newEvent(event.KindGroupMessage, "g", "admin", "/verify on")); err != nil {
				t.Fatalf("config-disabled /verify on error = %v", err)
			}
			if effects := em1.takeDelivered(); len(effects) != 1 || vcReplyText(effects) != "入群验证已开启。" {
				t.Fatalf("config-disabled /verify on effects = %+v", effects)
			}
			if raw, err := base.Get(context.Background(), namespace, "enabled"); err != nil || string(raw) != "true" {
				t.Fatalf("persisted enabled after config-disabled /verify on = (%q, %v), want true", raw, err)
			}
			if _, ok := vcRaw(t, base, "g", "u-stale"); ok {
				t.Fatal("config-disabled stale challenge not cleared before /verify on")
			}
			ch := h1.join(t, "g", "u-after-on")
			_ = em1.takeDelivered()
			if err := h1.process(h1.newEvent(event.KindGroupMessage, "g", "u-after-on", ch.Code)); err != nil {
				t.Fatalf("answer after config-disabled enable error = %v", err)
			}
			if effects := em1.takeDelivered(); len(effects) != 1 || vcReplyText(effects) != "验证通过。" {
				t.Fatalf("answer after config-disabled enable effects = %+v", effects)
			}
			h1.stop(t)

			base2 := reopen(t)
			em2 := &vcTestEmitter{}
			// 重开仍给 config enabled=false；持久化 true 必须覆盖配置默认并保持开启。
			h2 := newVCHarness(t, cfg, vcHarnessConfig{store: base2, base: base2, emitter: em2, clock: clk})
			if err := h2.process(h2.newEvent(event.KindGroupMessage, "g", "admin", "/verify status")); err != nil {
				t.Fatalf("reopened status error = %v", err)
			}
			if effects := em2.takeDelivered(); len(effects) != 1 ||
				vcReplyText(effects) != "入群验证：true（失败动作：mute）" {
				t.Fatalf("reopened status after config-disabled enable = %+v", effects)
			}
			if _, ok := vcRaw(t, base2, "g", "u-stale"); ok {
				t.Fatal("stale challenge reappeared after reopen")
			}
			ch2 := h2.join(t, "g", "u-reopened")
			if ch2.Code == "" {
				t.Fatal("reopened enabled join did not create code")
			}
			_ = em2.takeDelivered()
			if err := h2.process(h2.newEvent(event.KindGroupMessage, "g", "u-reopened", ch2.Code)); err != nil {
				t.Fatalf("reopened answer error = %v", err)
			}
			if effects := em2.takeDelivered(); len(effects) != 1 || vcReplyText(effects) != "验证通过。" {
				t.Fatalf("reopened answer effects = %+v", effects)
			}
			h2.stop(t)
		})
	}
}

// TestVerifyCodeDisabledCanceledContextIgnoresStore699 覆盖 #699 取消：关闭状态
// 下即使 context 已取消、后端 Get 故障，门禁也不读取状态、不返回存储错误，
// 不产生指标/审计。
func TestVerifyCodeDisabledCanceledContextIgnoresStore699(t *testing.T) {
	for _, backend := range vcBackends(t) {
		t.Run(backend.name, func(t *testing.T) {
			base, _ := backend.newStore(t)
			clk := newVCClock()
			rawBefore := vcSeedChallenge(t, base, "g", "u-cancel", "7399", 0, clk.Now().Add(2*time.Minute))
			faults := &vcFaultStore{Store: base}
			em := &vcTestEmitter{}
			cfg := vcConfig(3)
			cfg["enabled"] = false
			h := newVCHarness(t, cfg, vcHarnessConfig{store: faults, base: base, emitter: em, clock: clk})
			downstream := vcHasHelloDownstreamMatcher(t, h, "verifycode/test-cancel-disabled-699")
			baseGets := faults.getCalls.Load()
			faults.setFailGet(func(context.Context, string, string) error { return errVCBackend })
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			if err := h.processCtx(ctx, h.newEvent(event.KindGroupMessage, "g", "u-cancel", "hello")); err != nil {
				t.Fatalf("disabled canceled message error = %v, want nil", err)
			}
			if got := downstream.Load(); got != 1 {
				t.Fatalf("disabled canceled downstream runs = %d, want 1", got)
			}
			if got := faults.getCalls.Load() - baseGets; got != 0 {
				t.Fatalf("disabled canceled store.Get calls = %d, want 0", got)
			}
			if got, ok := vcRaw(t, base, "g", "u-cancel"); !ok || !bytes.Equal(got, rawBefore) {
				t.Fatalf("disabled canceled challenge mutated = (%q, %v)", got, ok)
			}
			if effects := em.takeDelivered(); len(effects) != 0 {
				t.Fatalf("disabled canceled effects = %+v, want none", effects)
			}
			if got := h.metricsValue(t, "gate_failures_total"); got != 0 {
				t.Fatalf("disabled canceled gate_failures_total = %v, want 0", got)
			}
			if recs := h.audit.snapshot(); len(recs) != 0 {
				t.Fatalf("disabled canceled audit records = %+v, want none", recs)
			}
		})
	}
}

// TestVerifyCodeEnabledFailClosedAndNormalFlowUnchanged699 覆盖 #699 兼容：
// 启用状态下的 fail-closed（存储读取故障阻塞后续 handler、返回 ErrStorage、
// 记录指标/审计）与正常入群/错误计数/正确验证流程保持 #691/#692 语义不变。
func TestVerifyCodeEnabledFailClosedAndNormalFlowUnchanged699(t *testing.T) {
	for _, backend := range vcBackends(t) {
		t.Run(backend.name+"/normal", func(t *testing.T) {
			base, _ := backend.newStore(t)
			clk := newVCClock()
			em := &vcTestEmitter{}
			h := newVCHarness(t, vcConfig(3), vcHarnessConfig{store: base, base: base, emitter: em, clock: clk})
			downstream := vcHasHelloDownstreamMatcher(t, h, "verifycode/test-enabled-normal-699")
			ch := h.join(t, "g", "u-en")
			_ = em.takeDelivered()
			if err := h.process(h.newEvent(event.KindGroupMessage, "g", "u-en", wrongCode(ch.Code))); err != nil {
				t.Fatalf("enabled wrong answer error = %v", err)
			}
			if effects := em.takeDelivered(); len(effects) != 1 ||
				vcReplyText(effects) != "验证码错误，还可尝试 2 次。" {
				t.Fatalf("enabled wrong answer effects = %+v", effects)
			}
			if stored, _, ok := vcStoredChallenge(t, base, "g", "u-en"); !ok || stored.Attempts != 1 {
				t.Fatalf("enabled challenge after wrong = (%+v, %v), want attempts 1", stored, ok)
			}
			if err := h.process(h.newEvent(event.KindGroupMessage, "g", "u-en", ch.Code)); err != nil {
				t.Fatalf("enabled correct answer error = %v", err)
			}
			if effects := em.takeDelivered(); len(effects) != 1 || vcReplyText(effects) != "验证通过。" {
				t.Fatalf("enabled correct answer effects = %+v", effects)
			}
			if _, _, ok := vcStoredChallenge(t, base, "g", "u-en"); ok {
				t.Fatal("enabled challenge still present after correct answer")
			}
			if err := h.process(h.newEvent(event.KindGroupMessage, "g", "u-en", "hello")); err != nil {
				t.Fatalf("enabled post-verify message error = %v", err)
			}
			if got := downstream.Load(); got != 1 {
				t.Fatalf("enabled post-verify downstream runs = %d, want 1", got)
			}
			if got := h.metricsValue(t, "gate_failures_total"); got != 0 {
				t.Fatalf("enabled normal gate_failures_total = %v, want 0", got)
			}
			if recs := h.audit.snapshot(); len(recs) != 0 {
				t.Fatalf("enabled normal audit records = %+v, want none", recs)
			}
		})

		t.Run(backend.name+"/fail_closed", func(t *testing.T) {
			base, _ := backend.newStore(t)
			faults := &vcFaultStore{Store: base}
			clk := newVCClock()
			em := &vcTestEmitter{}
			h := newVCHarness(t, vcConfig(3), vcHarnessConfig{store: faults, base: base, emitter: em, clock: clk})
			downstream := vcHasHelloDownstreamMatcher(t, h, "verifycode/test-enabled-fault-699")
			code := "7399"
			rawBefore := vcSeedChallenge(t, base, "g", "u-fault", code, 0, clk.Now().Add(2*time.Minute))
			faults.setFailGet(func(_ context.Context, ns, k string) error {
				if ns == namespace && k == key("g", "u-fault") {
					return errVCBackend
				}
				return nil
			})
			err := h.process(h.newEvent(event.KindGroupMessage, "g", "u-fault", "hello"))
			if !errors.Is(err, ErrStorage) {
				t.Fatalf("enabled store fault error = %v, want ErrStorage", err)
			}
			if got := downstream.Load(); got != 0 {
				t.Fatalf("enabled store fault downstream runs = %d, want 0", got)
			}
			if got, ok := vcRaw(t, base, "g", "u-fault"); !ok || !bytes.Equal(got, rawBefore) {
				t.Fatalf("enabled store fault challenge mutated = (%q, %v)", got, ok)
			}
			if got := h.metricsValue(t, "gate_failures_total"); got != 1 {
				t.Fatalf("enabled store fault gate_failures_total = %v, want 1", got)
			}
			if recs := h.audit.snapshot(); len(recs) != 1 || recs[0].Meta["phase"] != "gate_read" {
				t.Fatalf("enabled store fault audit records = %+v", recs)
			}
			faults.clearFaults()
			if err := h.process(h.newEvent(event.KindGroupMessage, "g", "u-fault", code)); err != nil {
				t.Fatalf("enabled recovery answer error = %v", err)
			}
			if effects := em.takeDelivered(); len(effects) != 1 || vcReplyText(effects) != "验证通过。" {
				t.Fatalf("enabled recovery answer effects = %+v", effects)
			}
		})
	}
}
