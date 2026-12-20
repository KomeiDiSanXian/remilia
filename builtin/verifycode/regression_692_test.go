package verifycode

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

// TestVerifyCodeNormalFlowAcrossBackends692 覆盖 #692：memory/file/sqlite
// (+Redis env-gated) 上正常入群、错误计数、达到上限惩罚并条件清空、正确验证码
// 一次性验证与清除后放行语义不变；正常路径不产生 fail-closed 指标/审计。
func TestVerifyCodeNormalFlowAcrossBackends692(t *testing.T) {
	for _, backend := range vcBackends(t) {
		t.Run(backend.name, func(t *testing.T) {
			base, _ := backend.newStore(t)
			clk := newVCClock()
			em := &vcTestEmitter{}
			h := newVCHarness(t, vcConfig(2), vcHarnessConfig{store: base, emitter: em, clock: clk})
			downstream := vcHasDownstreamMatcher(t, h, "verifycode/test-normal-downstream-692")

			ch := h.join(t, "g", "u692")
			joinEffects := em.takeDelivered()
			if len(joinEffects) != 1 || joinEffects[0].Action != effect.ActionSend {
				t.Fatalf("join effects = %+v, want one send", joinEffects)
			}
			if !strings.Contains(vcReplyText(joinEffects), ch.Code) {
				t.Fatalf("join reply %q missing code %q", vcReplyText(joinEffects), ch.Code)
			}
			if raw, ok := vcRaw(t, h.base, "g", "u692"); !ok || bytes.Contains(raw, []byte(`"punished"`)) {
				t.Fatalf("fresh challenge raw = %q, %v; want no optional punished field", raw, ok)
			}

			wrong := wrongCode(ch.Code)
			if err := h.process(h.newEvent(event.KindGroupMessage, "g", "u692", wrong)); err != nil {
				t.Fatalf("first wrong answer: %v", err)
			}
			effects := em.takeDelivered()
			if len(effects) != 1 || vcReplyText(effects) != "验证码错误，还可尝试 1 次。" {
				t.Fatalf("first wrong effects = %+v", effects)
			}
			got, _, ok := vcStoredChallenge(t, h.base, "g", "u692")
			if !ok || got.Attempts != 1 || got.Code != ch.Code || !got.Expires.Equal(ch.Expires) {
				t.Fatalf("challenge after first wrong = (%+v, %v)", got, ok)
			}
			if downstream.Load() != 0 {
				t.Fatalf("downstream runs during gated wrong answer = %d, want 0", downstream.Load())
			}

			if err := h.process(h.newEvent(event.KindGroupMessage, "g", "u692", wrong)); err != nil {
				t.Fatalf("max attempts wrong answer: %v", err)
			}
			effects = em.takeDelivered()
			if len(effects) != 2 || vcCountAction(effects, effect.ActionMute) != 1 ||
				vcReplyText(effects) != "验证失败次数过多，已处理。" {
				t.Fatalf("max attempts effects = %+v, want mute + failure reply", effects)
			}
			if _, _, ok := vcStoredChallenge(t, h.base, "g", "u692"); ok {
				t.Fatal("challenge still present after successful punishment")
			}
			if err := h.process(h.newEvent(event.KindGroupMessage, "g", "u692", "hello")); err != nil {
				t.Fatalf("post-punish message: %v", err)
			}
			if got := downstream.Load(); got != 1 {
				t.Fatalf("downstream after punishment = %d, want 1", got)
			}
			if effects := em.takeDelivered(); len(effects) != 0 {
				t.Fatalf("post-punish effects = %+v, want none", effects)
			}

			ch2 := h.join(t, "g", "u692-ok")
			em.takeDelivered()
			if err := h.process(h.newEvent(event.KindGroupMessage, "g", "u692-ok", ch2.Code)); err != nil {
				t.Fatalf("correct answer: %v", err)
			}
			effects = em.takeDelivered()
			if len(effects) != 1 || vcReplyText(effects) != "验证通过。" {
				t.Fatalf("correct answer effects = %+v", effects)
			}
			if _, _, ok := vcStoredChallenge(t, h.base, "g", "u692-ok"); ok {
				t.Fatal("challenge still present after correct verification")
			}
			if got := h.metricsValue(t, "gate_failures_total"); got != 0 {
				t.Fatalf("normal flow gate_failures_total = %v, want 0", got)
			}
			if recs := h.audit.snapshot(); len(recs) != 0 {
				t.Fatalf("normal flow audit records = %+v, want none", recs)
			}
		})
	}
}

// TestVerifyCodePunishFailureKeepsChallengeAndRetries692 覆盖 #692：
// 达到上限时 Attempts 先持久化，惩罚 EmitToTarget 失败后挑战仍 pending 且保持
// 上限计数（不会越过上限继续累加或删除），重试失败仍被拦截；故障恢复后重试
// 成功只惩罚一次、删除挑战并清理门禁。
func TestVerifyCodePunishFailureKeepsChallengeAndRetries692(t *testing.T) {
	for _, backend := range vcBackends(t) {
		t.Run(backend.name, func(t *testing.T) {
			base, _ := backend.newStore(t)
			clk := newVCClock()
			em := &vcTestEmitter{}
			h := newVCHarness(t, vcConfig(2), vcHarnessConfig{store: base, emitter: em, clock: clk})
			downstream := vcHasDownstreamMatcher(t, h, "verifycode/test-punish-fail-692")
			code := "7392"
			expires := clk.Now().Add(2 * time.Minute)
			vcSeedChallenge(t, base, "g", "u692", code, 1, expires)
			wrong := wrongCode(code)
			em.setFail(func(eff effect.Effect) error {
				if eff.Action == effect.ActionMute {
					return errVCEmit
				}
				return nil
			})

			err := h.process(h.newEvent(event.KindGroupMessage, "g", "u692", wrong))
			if err == nil {
				t.Fatal("punishment emitter failure returned nil")
			}
			if !errors.Is(err, ErrPunish) || !errors.Is(err, errVCEmit) {
				t.Fatalf("punish failure error = %v, want ErrPunish wrapping emit failure", err)
			}
			if errors.Is(err, ErrStorage) || errors.Is(err, state.ErrNotFound) {
				t.Fatalf("punish failure error = %v, misclassified", err)
			}
			var classified interface{ Retryable() bool }
			if !errors.As(err, &classified) || !classified.Retryable() {
				t.Fatalf("punish failure error = %v, want retryable", err)
			}
			if strings.Contains(err.Error(), code) {
				t.Fatalf("punish failure leaked code: %v", err)
			}
			if downstream.Load() != 0 {
				t.Fatalf("downstream after failed punish = %d, want 0", downstream.Load())
			}
			stored, _, ok := vcStoredChallenge(t, h.base, "g", "u692")
			if !ok {
				t.Fatal("challenge was deleted despite punishment emitter failure")
			}
			if stored.Attempts != 2 || stored.Punished || stored.Code != code || !stored.Expires.Equal(expires) {
				t.Fatalf("stored challenge after emit failure = %+v, want attempts=2 unpunished unchanged", stored)
			}
			if got := em.deliveredSnapshot(); len(got) != 0 {
				t.Fatalf("delivered effects after emit failure = %+v, want none", got)
			}
			if got := em.attemptedSnapshot(); len(got) != 1 || got[0].Action != effect.ActionMute {
				t.Fatalf("attempted effects after emit failure = %+v, want one muted attempt", got)
			}
			if got := h.metricsValue(t, "gate_failures_total"); got != 1 {
				t.Fatalf("gate_failures_total after emit failure = %v, want 1", got)
			}
			recs := h.audit.snapshot()
			if len(recs) != 1 || recs[0].Meta["phase"] != "punish" ||
				recs[0].Meta["reason"] != "punish_failed" || recs[0].Meta["retryable"] != true {
				t.Fatalf("punish failure audit = %+v", recs)
			}
			if strings.Contains(h.logs.String(), `"reason":"punish_failed"`) == false ||
				strings.Contains(h.logs.String(), code) {
				t.Fatalf("punish failure log = %s", h.logs.String())
			}

			// 惩罚发送仍失败时重复消息必须继续被门禁拦截，Attempts 不超过上限。
			if err := h.process(h.newEvent(event.KindGroupMessage, "g", "u692", wrong)); !errors.Is(err, ErrPunish) {
				t.Fatalf("second failed punish error = %v, want ErrPunish", err)
			}
			stored, _, ok = vcStoredChallenge(t, h.base, "g", "u692")
			if !ok || stored.Attempts != 2 || stored.Punished {
				t.Fatalf("challenge after repeated emit failure = (%+v, %v)", stored, ok)
			}
			if got := em.deliveredSnapshot(); len(got) != 0 {
				t.Fatalf("effects delivered during repeated emit failure = %+v, want none", got)
			}
			if got := h.metricsValue(t, "gate_failures_total"); got != 2 {
				t.Fatalf("gate_failures_total after repeated emit failure = %v, want 2", got)
			}

			em.setFail(nil)
			if err := h.process(h.newEvent(event.KindGroupMessage, "g", "u692", wrong)); err != nil {
				t.Fatalf("retry punish after emitter recovery: %v", err)
			}
			effects := em.takeDelivered()
			if len(effects) != 2 || vcCountAction(effects, effect.ActionMute) != 1 ||
				vcReplyText(effects) != "验证失败次数过多，已处理。" {
				t.Fatalf("recovery punish effects = %+v, want one mute + failure reply", effects)
			}
			if _, _, ok := vcStoredChallenge(t, h.base, "g", "u692"); ok {
				t.Fatal("challenge still present after retried punishment success")
			}
			if err := h.process(h.newEvent(event.KindGroupMessage, "g", "u692", "hello")); err != nil {
				t.Fatalf("message after recovered punishment: %v", err)
			}
			if downstream.Load() != 1 {
				t.Fatalf("downstream after recovered punishment = %d, want 1", downstream.Load())
			}
			if effects := em.takeDelivered(); len(effects) != 0 {
				t.Fatalf("extra effects after recovered punishment = %+v, want none", effects)
			}
			if recs := h.audit.snapshot(); len(recs) != 2 {
				t.Fatalf("audit records after recovery = %+v, want only 2 prior failures", recs)
			}
		})
	}
}

// TestVerifyCodePunishFailurePersistsAcrossRestart692 覆盖 #692 恢复：
// 惩罚失败后关闭 Host 并重新打开持久化后端（memory 模拟宿主重启），新实例读取
// 到 Attempts=上限且未惩罚的挑战，仍拦截用户并补发惩罚后清理；即使发送正确
// 验证码也不能绕过已达上限的惩罚。
func TestVerifyCodePunishFailurePersistsAcrossRestart692(t *testing.T) {
	for _, backend := range vcBackends(t) {
		t.Run(backend.name, func(t *testing.T) {
			base, reopen := backend.newStore(t)
			clk := newVCClock()
			em1 := &vcTestEmitter{}
			h1 := newVCHarness(t, vcConfig(2), vcHarnessConfig{store: base, emitter: em1, clock: clk})
			code := "7392"
			vcSeedChallenge(t, base, "g", "u692", code, 1, clk.Now().Add(2*time.Minute))
			em1.setFail(func(eff effect.Effect) error {
				if eff.Action == effect.ActionMute {
					return errVCEmit
				}
				return nil
			})
			if err := h1.process(h1.newEvent(event.KindGroupMessage, "g", "u692", wrongCode(code))); !errors.Is(err, ErrPunish) {
				t.Fatalf("restart setup punish error = %v, want ErrPunish", err)
			}
			stored, _, ok := vcStoredChallenge(t, h1.base, "g", "u692")
			if !ok || stored.Attempts != 2 || stored.Punished {
				t.Fatalf("state before restart = (%+v, %v), want attempts=2 unpunished", stored, ok)
			}
			h1.stop(t)

			base2 := reopen(t)
			em2 := &vcTestEmitter{}
			h2 := newVCHarness(t, vcConfig(2), vcHarnessConfig{store: base2, emitter: em2, clock: clk})
			downstream := vcHasDownstreamMatcher(t, h2, "verifycode/test-restart-downstream-692")
			if err := h2.process(h2.newEvent(event.KindGroupMessage, "g", "u692", code)); err != nil {
				t.Fatalf("restart retry with correct code: %v", err)
			}
			effects := em2.takeDelivered()
			if len(effects) != 2 || vcCountAction(effects, effect.ActionMute) != 1 ||
				vcReplyText(effects) != "验证失败次数过多，已处理。" {
				t.Fatalf("restart punish effects = %+v, want mute + failure reply (not verification success)", effects)
			}
			if _, _, ok := vcStoredChallenge(t, h2.base, "g", "u692"); ok {
				t.Fatal("challenge still present after restart punishment")
			}
			if downstream.Load() != 0 {
				t.Fatalf("downstream runs on restart blocked message = %d, want 0", downstream.Load())
			}
			if err := h2.process(h2.newEvent(event.KindGroupMessage, "g", "u692", "hello")); err != nil {
				t.Fatalf("post-restart message: %v", err)
			}
			if downstream.Load() != 1 {
				t.Fatalf("downstream after restart recovery = %d, want 1", downstream.Load())
			}
		})
	}
}

// TestVerifyCodeWrongAttemptPersistFailure692 覆盖 #692：
// 未达上限时 CAS 写入尝试次数失败必须返回可重试错误、不发送“还可尝试”回复、
// 不改变存储的 Attempts/raw；故障恢复后重试从旧计数继续，上限始终可被正确执行。
func TestVerifyCodeWrongAttemptPersistFailure692(t *testing.T) {
	for _, backend := range vcBackends(t) {
		t.Run(backend.name, func(t *testing.T) {
			base, _ := backend.newStore(t)
			faults := &vcFaultStore{Store: base}
			clk := newVCClock()
			em := &vcTestEmitter{}
			h := newVCHarness(t, vcConfig(3), vcHarnessConfig{store: faults, base: base, emitter: em, clock: clk})
			downstream := vcHasDownstreamMatcher(t, h, "verifycode/test-attempt-fail-692")
			code := "7392"
			rawBefore := vcSeedChallenge(t, base, "g", "u692", code, 0, clk.Now().Add(2*time.Minute))
			wrong := wrongCode(code)
			faults.setFailCAS(func(_ context.Context, ns, k string, _, _ []byte) error {
				if ns == namespace && k == key("g", "u692") {
					return errVCBackend
				}
				return nil
			})

			for round := 1; round <= 2; round++ {
				err := h.process(h.newEvent(event.KindGroupMessage, "g", "u692", wrong))
				if !errors.Is(err, ErrStorage) || !errors.Is(err, errVCBackend) {
					t.Fatalf("round %d attempt persist error = %v, want ErrStorage wrapping cause", round, err)
				}
				if errors.Is(err, state.ErrNotFound) {
					t.Fatalf("round %d error = %v, must not be ErrNotFound", round, err)
				}
				var classified interface{ Retryable() bool }
				if !errors.As(err, &classified) || !classified.Retryable() {
					t.Fatalf("round %d error = %v, want retryable", round, err)
				}
				if got, ok := vcRaw(t, h.base, "g", "u692"); !ok || !bytes.Equal(got, rawBefore) {
					t.Fatalf("round %d raw after failed CAS = %q, want %q", round, got, rawBefore)
				}
				if got := em.deliveredSnapshot(); len(got) != 0 {
					t.Fatalf("round %d delivered effects = %+v, want none", round, got)
				}
				if downstream.Load() != 0 {
					t.Fatalf("round %d downstream = %d, want 0", round, downstream.Load())
				}
				if got := h.metricsValue(t, "gate_failures_total"); got != float64(round) {
					t.Fatalf("round %d gate_failures_total = %v, want %d", round, got, round)
				}
				recs := h.audit.snapshot()
				if len(recs) != round || recs[round-1].Meta["phase"] != "attempt_persist" ||
					recs[round-1].Meta["reason"] != "storage_unavailable" {
					t.Fatalf("round %d audit records = %+v", round, recs)
				}
			}

			faults.clearFaults()
			if err := h.process(h.newEvent(event.KindGroupMessage, "g", "u692", wrong)); err != nil {
				t.Fatalf("wrong answer after store recovery: %v", err)
			}
			effects := em.takeDelivered()
			if len(effects) != 1 || vcReplyText(effects) != "验证码错误，还可尝试 2 次。" {
				t.Fatalf("first persisted wrong effects = %+v", effects)
			}
			stored, _, ok := vcStoredChallenge(t, h.base, "g", "u692")
			if !ok || stored.Attempts != 1 {
				t.Fatalf("stored challenge after recovery = (%+v, %v), want attempts=1", stored, ok)
			}
			if err := h.process(h.newEvent(event.KindGroupMessage, "g", "u692", wrong)); err != nil {
				t.Fatalf("second persisted wrong: %v", err)
			}
			effects = em.takeDelivered()
			if len(effects) != 1 || vcReplyText(effects) != "验证码错误，还可尝试 1 次。" {
				t.Fatalf("second persisted wrong effects = %+v", effects)
			}
			if err := h.process(h.newEvent(event.KindGroupMessage, "g", "u692", wrong)); err != nil {
				t.Fatalf("third persisted wrong: %v", err)
			}
			effects = em.takeDelivered()
			if len(effects) != 2 || vcCountAction(effects, effect.ActionMute) != 1 ||
				vcReplyText(effects) != "验证失败次数过多，已处理。" {
				t.Fatalf("max attempts after recovery effects = %+v", effects)
			}
			if _, _, ok := vcStoredChallenge(t, h.base, "g", "u692"); ok {
				t.Fatal("challenge still present after recovered max attempts")
			}
			if got := h.metricsValue(t, "gate_failures_total"); got != 2 {
				t.Fatalf("gate_failures_total after recovery = %v, want 2 (no new failures)", got)
			}
		})
	}
}

// TestVerifyCodeMaxAttemptPersistFailureNoPunish692 覆盖 #692：
// 触发上限的尝试次数 CAS 失败时，挑战保持原上限-1 状态，不发送惩罚、不删除、
// 不回复；恢复后重试先持久化 Attempts=上限，再执行惩罚并条件删除。
func TestVerifyCodeMaxAttemptPersistFailureNoPunish692(t *testing.T) {
	for _, backend := range vcBackends(t) {
		t.Run(backend.name, func(t *testing.T) {
			base, _ := backend.newStore(t)
			faults := &vcFaultStore{Store: base}
			clk := newVCClock()
			em := &vcTestEmitter{}
			h := newVCHarness(t, vcConfig(2), vcHarnessConfig{store: faults, base: base, emitter: em, clock: clk})
			downstream := vcHasDownstreamMatcher(t, h, "verifycode/test-max-cas-fail-692")
			code := "7392"
			rawBefore := vcSeedChallenge(t, base, "g", "u692", code, 1, clk.Now().Add(2*time.Minute))
			faults.setFailCAS(func(_ context.Context, ns, k string, _, _ []byte) error {
				if ns == namespace && k == key("g", "u692") {
					return errVCBackend
				}
				return nil
			})

			err := h.process(h.newEvent(event.KindGroupMessage, "g", "u692", wrongCode(code)))
			if !errors.Is(err, ErrStorage) || !errors.Is(err, errVCBackend) {
				t.Fatalf("max-attempt CAS failure error = %v, want ErrStorage wrapping cause", err)
			}
			if got, ok := vcRaw(t, h.base, "g", "u692"); !ok || !bytes.Equal(got, rawBefore) {
				t.Fatalf("raw after failed max-attempt CAS = %q, want %q", got, rawBefore)
			}
			if got := em.attemptedSnapshot(); len(got) != 0 {
				t.Fatalf("attempted effects after failed max CAS = %+v, want none (no punishment)", got)
			}
			if got := em.deliveredSnapshot(); len(got) != 0 {
				t.Fatalf("delivered effects after failed max CAS = %+v, want none", got)
			}
			if downstream.Load() != 0 {
				t.Fatalf("downstream after failed max CAS = %d, want 0", downstream.Load())
			}
			if got := h.metricsValue(t, "gate_failures_total"); got != 1 {
				t.Fatalf("gate_failures_total = %v, want 1", got)
			}
			recs := h.audit.snapshot()
			if len(recs) != 1 || recs[0].Meta["phase"] != "attempt_persist" {
				t.Fatalf("max CAS failure audit = %+v", recs)
			}

			faults.clearFaults()
			if err := h.process(h.newEvent(event.KindGroupMessage, "g", "u692", wrongCode(code))); err != nil {
				t.Fatalf("retry max attempt after recovery: %v", err)
			}
			effects := em.takeDelivered()
			if len(effects) != 2 || vcCountAction(effects, effect.ActionMute) != 1 ||
				vcReplyText(effects) != "验证失败次数过多，已处理。" {
				t.Fatalf("recovered max effects = %+v, want mute + failure reply", effects)
			}
			if _, _, ok := vcStoredChallenge(t, h.base, "g", "u692"); ok {
				t.Fatal("challenge still present after recovered max attempts")
			}
		})
	}
}

// TestVerifyCodePunishMarkFailureStaysGated692 覆盖 #692：
// 惩罚效果发送成功但 punished 标记 CAS 失败时必须返回持久化错误、不删除挑战、
// 不回复成功；重试仍被门禁拦截并可完成标记/删除。外部 effect 与状态写入无法
// 原子提交，此窗口重试可能再次发送惩罚（at-least-once），但绝不放行用户。
func TestVerifyCodePunishMarkFailureStaysGated692(t *testing.T) {
	for _, backend := range vcBackends(t) {
		t.Run(backend.name, func(t *testing.T) {
			base, _ := backend.newStore(t)
			faults := &vcFaultStore{Store: base}
			clk := newVCClock()
			em := &vcTestEmitter{}
			h := newVCHarness(t, vcConfig(1), vcHarnessConfig{store: faults, base: base, emitter: em, clock: clk})
			downstream := vcHasDownstreamMatcher(t, h, "verifycode/test-mark-fail-692")
			code := "7392"
			vcSeedChallenge(t, base, "g", "u692", code, 0, clk.Now().Add(2*time.Minute))
			faults.setFailCAS(func(_ context.Context, ns, k string, _, newRaw []byte) error {
				if ns == namespace && k == key("g", "u692") && bytes.Contains(newRaw, []byte(`"punished":true`)) {
					return errVCBackend
				}
				return nil
			})

			err := h.process(h.newEvent(event.KindGroupMessage, "g", "u692", wrongCode(code)))
			if !errors.Is(err, ErrStorage) || !errors.Is(err, errVCBackend) {
				t.Fatalf("punish mark failure error = %v, want ErrStorage wrapping cause", err)
			}
			if downstream.Load() != 0 {
				t.Fatalf("downstream after mark failure = %d, want 0", downstream.Load())
			}
			stored, _, ok := vcStoredChallenge(t, h.base, "g", "u692")
			if !ok || stored.Attempts != 1 || stored.Punished {
				t.Fatalf("stored challenge after mark failure = (%+v, %v), want attempts=1 unpunished retained", stored, ok)
			}
			first := em.takeDelivered()
			if len(first) != 1 || first[0].Action != effect.ActionMute {
				t.Fatalf("effects after mark failure = %+v, want only emitted mute (no reply)", first)
			}
			if got := h.metricsValue(t, "gate_failures_total"); got != 1 {
				t.Fatalf("gate_failures_total = %v, want 1", got)
			}
			recs := h.audit.snapshot()
			if len(recs) != 1 || recs[0].Meta["phase"] != "punish_mark" ||
				recs[0].Meta["reason"] != "storage_unavailable" {
				t.Fatalf("mark failure audit = %+v", recs)
			}

			faults.clearFaults()
			if err := h.process(h.newEvent(event.KindGroupMessage, "g", "u692", wrongCode(code))); err != nil {
				t.Fatalf("retry after mark failure recovery: %v", err)
			}
			second := em.takeDelivered()
			if len(second) != 2 || vcCountAction(second, effect.ActionMute) != 1 ||
				vcReplyText(second) != "验证失败次数过多，已处理。" {
				t.Fatalf("retry effects after mark failure = %+v, want retried punish + failure reply", second)
			}
			if _, _, ok := vcStoredChallenge(t, h.base, "g", "u692"); ok {
				t.Fatal("challenge still present after retried punishment completion")
			}
		})
	}
}

// TestVerifyCodePunishDeleteFailureNoDoublePunish692 覆盖 #692：
// 惩罚成功并持久化 punished 标记后条件删除失败，挑战保留且 retry 只完成删除/
// 回复，不再重复发送惩罚；用户在整个失败期间仍被门禁阻塞。
func TestVerifyCodePunishDeleteFailureNoDoublePunish692(t *testing.T) {
	for _, backend := range vcBackends(t) {
		t.Run(backend.name, func(t *testing.T) {
			base, _ := backend.newStore(t)
			faults := &vcFaultStore{Store: base}
			clk := newVCClock()
			em := &vcTestEmitter{}
			h := newVCHarness(t, vcConfig(1), vcHarnessConfig{store: faults, base: base, emitter: em, clock: clk})
			downstream := vcHasDownstreamMatcher(t, h, "verifycode/test-consume-fail-692")
			code := "7392"
			vcSeedChallenge(t, base, "g", "u692", code, 0, clk.Now().Add(2*time.Minute))
			faults.setFailDeleteIf(func(_ context.Context, ns, k string, _ []byte) error {
				if ns == namespace && k == key("g", "u692") {
					return errVCBackend
				}
				return nil
			})

			err := h.process(h.newEvent(event.KindGroupMessage, "g", "u692", wrongCode(code)))
			if !errors.Is(err, ErrStorage) || !errors.Is(err, errVCBackend) {
				t.Fatalf("punish consume failure error = %v, want ErrStorage wrapping cause", err)
			}
			if downstream.Load() != 0 {
				t.Fatalf("downstream after consume failure = %d, want 0", downstream.Load())
			}
			stored, raw, ok := vcStoredChallenge(t, h.base, "g", "u692")
			if !ok || stored.Attempts != 1 || !stored.Punished || !bytes.Contains(raw, []byte(`"punished":true`)) {
				t.Fatalf("stored challenge after consume failure = (%+v, raw=%s, %v), want punished marker retained", stored, raw, ok)
			}
			first := em.takeDelivered()
			if len(first) != 1 || first[0].Action != effect.ActionMute {
				t.Fatalf("effects after consume failure = %+v, want only mute (no reply/delete success)", first)
			}
			if got := h.metricsValue(t, "gate_failures_total"); got != 1 {
				t.Fatalf("gate_failures_total = %v, want 1", got)
			}
			recs := h.audit.snapshot()
			if len(recs) != 1 || recs[0].Meta["phase"] != "punish_consume" {
				t.Fatalf("consume failure audit = %+v", recs)
			}

			faults.clearFaults()
			if err := h.process(h.newEvent(event.KindGroupMessage, "g", "u692", wrongCode(code))); err != nil {
				t.Fatalf("retry after consume failure recovery: %v", err)
			}
			second := em.takeDelivered()
			if len(second) != 1 || second[0].Action != effect.ActionSend ||
				vcReplyText(second) != "验证失败次数过多，已处理。" {
				t.Fatalf("retry after consume failure effects = %+v, want failure reply only (no second punish)", second)
			}
			if _, _, ok := vcStoredChallenge(t, h.base, "g", "u692"); ok {
				t.Fatal("challenge still present after recovered consume delete")
			}
			if err := h.process(h.newEvent(event.KindGroupMessage, "g", "u692", "hello")); err != nil {
				t.Fatalf("post-consume message: %v", err)
			}
			if downstream.Load() != 1 {
				t.Fatalf("downstream after consume recovery = %d, want 1", downstream.Load())
			}
		})
	}
}

// TestVerifyCodeVerifyDeleteFailure692 覆盖 #692：正确验证码必须等待条件删除
// 成功后才回复“验证通过。”；删除失败返回持久化错误、不虚报成功、挑战保留且
// 字节不变；故障恢复后同进程重试或重启后重试均成功并清理挑战。
func TestVerifyCodeVerifyDeleteFailure692(t *testing.T) {
	for _, backend := range vcBackends(t) {
		t.Run(backend.name+"/retry_same_process", func(t *testing.T) {
			// 每个子测试使用独立 store，避免共享状态。
			faultsBase, _ := backend.newStore(t)
			faults := &vcFaultStore{Store: faultsBase}
			clk := newVCClock()
			em := &vcTestEmitter{}
			h := newVCHarness(t, vcConfig(3), vcHarnessConfig{store: faults, base: faultsBase, emitter: em, clock: clk})
			downstream := vcHasDownstreamMatcher(t, h, "verifycode/test-delete-fail-692")
			code := "7392"
			rawBefore := vcSeedChallenge(t, faultsBase, "g", "u692", code, 0, clk.Now().Add(2*time.Minute))
			faults.setFailDeleteIf(func(_ context.Context, ns, k string, _ []byte) error {
				if ns == namespace && k == key("g", "u692") {
					return errVCBackend
				}
				return nil
			})

			for round := 1; round <= 2; round++ {
				err := h.process(h.newEvent(event.KindGroupMessage, "g", "u692", code))
				if !errors.Is(err, ErrStorage) || !errors.Is(err, errVCBackend) {
					t.Fatalf("round %d verify delete error = %v, want ErrStorage wrapping cause", round, err)
				}
				if errors.Is(err, state.ErrNotFound) {
					t.Fatalf("round %d error = %v, must not be ErrNotFound", round, err)
				}
				var classified interface{ Retryable() bool }
				if !errors.As(err, &classified) || !classified.Retryable() {
					t.Fatalf("round %d error = %v, want retryable", round, err)
				}
				if strings.Contains(err.Error(), code) {
					t.Fatalf("round %d verify delete error leaked code: %v", round, err)
				}
				if got, ok := vcRaw(t, h.base, "g", "u692"); !ok || !bytes.Equal(got, rawBefore) {
					t.Fatalf("round %d raw after delete failure = %q, want %q", round, got, rawBefore)
				}
				if got := em.deliveredSnapshot(); len(got) != 0 {
					t.Fatalf("round %d delivered effects = %+v, want none (no false success reply)", round, got)
				}
				if downstream.Load() != 0 {
					t.Fatalf("round %d downstream = %d, want 0", round, downstream.Load())
				}
				if got := h.metricsValue(t, "gate_failures_total"); got != float64(round) {
					t.Fatalf("round %d gate_failures_total = %v, want %d", round, got, round)
				}
				recs := h.audit.snapshot()
				if len(recs) != round {
					t.Fatalf("round %d audit records = %+v", round, recs)
				}
				rec := recs[round-1]
				if rec.Meta["phase"] != "verify_consume" || rec.Meta["reason"] != "storage_unavailable" ||
					rec.Meta["retryable"] != true {
					t.Fatalf("round %d audit record = %+v", round, rec)
				}
				if strings.Contains(strings.Join([]string{rec.Content, rec.Action}, " "), code) ||
					strings.Contains(h.logs.String(), code) {
					t.Fatalf("round %d logs/audit leaked code", round)
				}
			}
			if !strings.Contains(h.logs.String(), `"phase":"verify_consume"`) ||
				!strings.Contains(h.logs.String(), `"reason":"storage_unavailable"`) {
				t.Fatalf("verify delete failure log missing fields: %s", h.logs.String())
			}

			faults.clearFaults()
			if err := h.process(h.newEvent(event.KindGroupMessage, "g", "u692", code)); err != nil {
				t.Fatalf("retry after delete fault cleared: %v", err)
			}
			effects := em.takeDelivered()
			if len(effects) != 1 || effects[0].Action != effect.ActionSend || vcReplyText(effects) != "验证通过。" {
				t.Fatalf("recovered delete effects = %+v, want success reply", effects)
			}
			if _, _, ok := vcStoredChallenge(t, h.base, "g", "u692"); ok {
				t.Fatal("challenge still present after recovered verification")
			}
		})

		t.Run(backend.name+"/restart_recovery", func(t *testing.T) {
			restartBase, reopenRestart := backend.newStore(t)
			faults := &vcFaultStore{Store: restartBase}
			clk := newVCClock()
			em1 := &vcTestEmitter{}
			h1 := newVCHarness(t, vcConfig(3), vcHarnessConfig{store: faults, base: restartBase, emitter: em1, clock: clk})
			code := "7392"
			rawBefore := vcSeedChallenge(t, restartBase, "g", "u692r", code, 0, clk.Now().Add(2*time.Minute))
			faults.setFailDeleteIf(func(_ context.Context, ns, k string, _ []byte) error {
				if ns == namespace && k == key("g", "u692r") {
					return errVCBackend
				}
				return nil
			})
			if err := h1.process(h1.newEvent(event.KindGroupMessage, "g", "u692r", code)); !errors.Is(err, ErrStorage) {
				t.Fatalf("restart setup verify delete error = %v, want ErrStorage", err)
			}
			if got, ok := vcRaw(t, restartBase, "g", "u692r"); !ok || !bytes.Equal(got, rawBefore) {
				t.Fatalf("challenge after delete failure before restart = %q, want %q", got, rawBefore)
			}
			h1.stop(t)

			base2 := reopenRestart(t)
			em2 := &vcTestEmitter{}
			h2 := newVCHarness(t, vcConfig(3), vcHarnessConfig{store: base2, emitter: em2, clock: clk})
			downstream := vcHasDownstreamMatcher(t, h2, "verifycode/test-restart-delete-downstream-692")
			if err := h2.process(h2.newEvent(event.KindGroupMessage, "g", "u692r", code)); err != nil {
				t.Fatalf("restart verify retry: %v", err)
			}
			effects := em2.takeDelivered()
			if len(effects) != 1 || vcReplyText(effects) != "验证通过。" {
				t.Fatalf("restart verify effects = %+v, want success reply", effects)
			}
			if _, _, ok := vcStoredChallenge(t, h2.base, "g", "u692r"); ok {
				t.Fatal("challenge still present after restart verification")
			}
			if downstream.Load() != 0 {
				t.Fatalf("downstream on handled restarted verification = %d, want 0", downstream.Load())
			}
			if err := h2.process(h2.newEvent(event.KindGroupMessage, "g", "u692r", "hello")); err != nil {
				t.Fatalf("post-restart verified message: %v", err)
			}
			if downstream.Load() != 1 {
				t.Fatalf("downstream after restart verification = %d, want 1", downstream.Load())
			}
		})
	}
}

// TestVerifyCodeJoinPutFailure692 覆盖 #692 持久化失败步骤：入群挑战 Put 失败
// 返回可重试 storage 错误、不留下部分挑战/回复；恢复后重新入群可正常创建挑战。
func TestVerifyCodeJoinPutFailure692(t *testing.T) {
	for _, backend := range vcBackends(t) {
		t.Run(backend.name, func(t *testing.T) {
			base, _ := backend.newStore(t)
			faults := &vcFaultStore{Store: base}
			clk := newVCClock()
			em := &vcTestEmitter{}
			h := newVCHarness(t, vcConfig(3), vcHarnessConfig{store: faults, base: base, emitter: em, clock: clk})
			faults.setFailPut(func(_ context.Context, ns, k string, _ []byte) error {
				if ns == namespace && k == key("g", "ujoin") {
					return errVCBackend
				}
				return nil
			})
			err := h.process(h.newEvent(event.KindMemberJoin, "g", "ujoin", ""))
			if !errors.Is(err, ErrStorage) || !errors.Is(err, errVCBackend) {
				t.Fatalf("join Put failure error = %v, want ErrStorage wrapping cause", err)
			}
			if _, ok := vcRaw(t, h.base, "g", "ujoin"); ok {
				t.Fatal("join Put failure left a challenge record")
			}
			if got := em.deliveredSnapshot(); len(got) != 0 {
				t.Fatalf("join Put failure delivered effects = %+v, want none", got)
			}

			faults.clearFaults()
			if err := h.process(h.newEvent(event.KindMemberJoin, "g", "ujoin", "")); err != nil {
				t.Fatalf("join retry after Put recovery: %v", err)
			}
			ch, _, ok := vcStoredChallenge(t, h.base, "g", "ujoin")
			if !ok || ch.Code == "" {
				t.Fatalf("join retry challenge = (%+v, %v), want stored challenge", ch, ok)
			}
			effects := em.takeDelivered()
			if len(effects) != 1 || !strings.Contains(vcReplyText(effects), ch.Code) {
				t.Fatalf("join retry effects = %+v, want prompt with code", effects)
			}
		})
	}
}

// TestVerifyCodeConcurrentDuplicateAnswersSingleOutcome692 覆盖 #692 并发：
// 同一用户并发重复正确验证码只产生一次成功回复/删除；达到上限时的并发错误答案
// 只产生一次惩罚与失败回复，不重复惩罚、不超过上限或误放行（-race）。
func TestVerifyCodeConcurrentDuplicateAnswersSingleOutcome692(t *testing.T) {
	for _, backend := range vcBackends(t) {
		t.Run(backend.name+"/correct_duplicate", func(t *testing.T) {
			base, _ := backend.newStore(t)
			clk := newVCClock()
			em := &vcTestEmitter{}
			h := newVCHarness(t, vcConfig(2), vcHarnessConfig{store: base, emitter: em, clock: clk})
			downstream := vcHasHelloDownstreamMatcher(t, h, "verifycode/test-dup-correct-692")
			code := "7392"
			vcSeedChallenge(t, base, "g", "u692", code, 0, clk.Now().Add(2*time.Minute))

			const workers = 8
			errs := make([]error, workers)
			start := make(chan struct{})
			var wg sync.WaitGroup
			for i := range workers {
				wg.Add(1)
				go func(i int) {
					defer wg.Done()
					<-start
					errs[i] = h.process(h.newEvent(event.KindGroupMessage, "g", "u692", code))
				}(i)
			}
			close(start)
			wg.Wait()
			for i, err := range errs {
				if err != nil {
					t.Fatalf("correct duplicate worker %d error = %v, want nil", i, err)
				}
			}
			effects := em.takeDelivered()
			if len(effects) != 1 || effects[0].Action != effect.ActionSend || vcReplyText(effects) != "验证通过。" {
				t.Fatalf("concurrent correct effects = %+v, want exactly one success reply", effects)
			}
			if _, _, ok := vcStoredChallenge(t, h.base, "g", "u692"); ok {
				t.Fatal("challenge still present after concurrent correct verification")
			}
			if downstream.Load() != 0 {
				t.Fatalf("downstream on concurrent correct answers = %d, want 0", downstream.Load())
			}
			if err := h.process(h.newEvent(event.KindGroupMessage, "g", "u692", "hello")); err != nil {
				t.Fatalf("post-duplicate message: %v", err)
			}
			if downstream.Load() != 1 {
				t.Fatalf("downstream after concurrent verification = %d, want 1", downstream.Load())
			}
			if got := h.metricsValue(t, "gate_failures_total"); got != 0 {
				t.Fatalf("gate_failures_total = %v, want 0", got)
			}
			if recs := h.audit.snapshot(); len(recs) != 0 {
				t.Fatalf("audit records = %+v, want none", recs)
			}
		})

		t.Run(backend.name+"/max_attempt_duplicate", func(t *testing.T) {
			base, _ := backend.newStore(t)
			clk := newVCClock()
			em := &vcTestEmitter{}
			h := newVCHarness(t, vcConfig(2), vcHarnessConfig{store: base, emitter: em, clock: clk})
			downstream := vcHasHelloDownstreamMatcher(t, h, "verifycode/test-dup-max-692")
			code := "7392"
			raw := vcSeedChallenge(t, base, "g", "u692max", code, 1, clk.Now().Add(2*time.Minute))
			if bytes.Contains(raw, []byte(`"punished"`)) {
				t.Fatalf("legacy seed unexpectedly contains punished field: %s", raw)
			}
			wrong := wrongCode(code)

			const workers = 8
			errs := make([]error, workers)
			start := make(chan struct{})
			var wg sync.WaitGroup
			for i := range workers {
				wg.Add(1)
				go func(i int) {
					defer wg.Done()
					<-start
					errs[i] = h.process(h.newEvent(event.KindGroupMessage, "g", "u692max", wrong))
				}(i)
			}
			close(start)
			wg.Wait()
			for i, err := range errs {
				if err != nil {
					t.Fatalf("max duplicate worker %d error = %v, want nil", i, err)
				}
			}
			effects := em.takeDelivered()
			if len(effects) != 2 || vcCountAction(effects, effect.ActionMute) != 1 ||
				vcReplyText(effects) != "验证失败次数过多，已处理。" {
				t.Fatalf("concurrent max effects = %+v, want exactly one mute + failure reply", effects)
			}
			if strings.Contains(vcReplyText(effects), "还可尝试") {
				t.Fatalf("concurrent max effects included remaining-attempt reply: %+v", effects)
			}
			if _, _, ok := vcStoredChallenge(t, h.base, "g", "u692max"); ok {
				t.Fatal("challenge still present after concurrent max punishment")
			}
			if downstream.Load() != 0 {
				t.Fatalf("downstream on concurrent max wrong answers = %d, want 0", downstream.Load())
			}
			if err := h.process(h.newEvent(event.KindGroupMessage, "g", "u692max", "hello")); err != nil {
				t.Fatalf("post-max-duplicate message: %v", err)
			}
			if downstream.Load() != 1 {
				t.Fatalf("downstream after concurrent max punishment = %d, want 1", downstream.Load())
			}
			if got := h.metricsValue(t, "gate_failures_total"); got != 0 {
				t.Fatalf("gate_failures_total = %v, want 0", got)
			}
		})
	}
}

// TestVerifyCodeFallbackDeleteWithoutCondDelete692 覆盖 #692：自定义/包装后端
// 未实现 CondDelete 时，state.DeleteIf 的 Get+比较+Delete 回退路径同样在删除
// 失败时保留挑战并返回错误，恢复后正确验证成功。
func TestVerifyCodeFallbackDeleteWithoutCondDelete692(t *testing.T) {
	base := state.NewMemory()
	inner := &vcFaultStore{Store: base}
	fallback := &vcNoCondFaultStore{inner: inner}
	clk := newVCClock()
	em := &vcTestEmitter{}
	h := newVCHarness(t, vcConfig(3), vcHarnessConfig{store: fallback, base: base, emitter: em, clock: clk})
	downstream := vcHasDownstreamMatcher(t, h, "verifycode/test-fallback-delete-692")
	code := "7392"
	rawBefore := vcSeedChallenge(t, base, "g", "u692fb", code, 0, clk.Now().Add(2*time.Minute))
	inner.setFailDelete(func(_ context.Context, ns, k string) error {
		if ns == namespace && k == key("g", "u692fb") {
			return errVCBackend
		}
		return nil
	})

	err := h.process(h.newEvent(event.KindGroupMessage, "g", "u692fb", code))
	if !errors.Is(err, ErrStorage) || !errors.Is(err, errVCBackend) {
		t.Fatalf("fallback delete error = %v, want ErrStorage wrapping cause", err)
	}
	if got, ok := vcRaw(t, h.base, "g", "u692fb"); !ok || !bytes.Equal(got, rawBefore) {
		t.Fatalf("fallback challenge after delete failure = (%q, %v), want preserved raw", got, ok)
	}
	if got := em.deliveredSnapshot(); len(got) != 0 {
		t.Fatalf("fallback delete failure effects = %+v, want none", got)
	}
	if downstream.Load() != 0 {
		t.Fatalf("fallback downstream = %d, want 0", downstream.Load())
	}

	inner.clearFaults()
	if err := h.process(h.newEvent(event.KindGroupMessage, "g", "u692fb", code)); err != nil {
		t.Fatalf("fallback verify retry: %v", err)
	}
	effects := em.takeDelivered()
	if len(effects) != 1 || vcReplyText(effects) != "验证通过。" {
		t.Fatalf("fallback retry effects = %+v, want success reply", effects)
	}
	if _, _, ok := vcStoredChallenge(t, h.base, "g", "u692fb"); ok {
		t.Fatal("fallback challenge still present after retry verification")
	}
}
