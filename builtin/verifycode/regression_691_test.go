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

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

// TestVerifyCodeGateStoreReadErrorFailsClosedAndRecovers691 覆盖 #691：
// 非 ErrNotFound 的 state 读取错误必须 fail closed（门禁匹配并由 answer 返回
// typed error），后续 handler 不会运行；ErrNotFound 正常放行；故障清除后挑战
// 可正常验证；指标/审计/日志报告错误且不泄漏验证码。
func TestVerifyCodeGateStoreReadErrorFailsClosedAndRecovers691(t *testing.T) {
	for _, backend := range vcBackends(t) {
		t.Run(backend.name, func(t *testing.T) {
			base, _ := backend.newStore(t)
			faults := &vcFaultStore{Store: base}
			clk := newVCClock()
			em := &vcTestEmitter{}
			h := newVCHarness(t, vcConfig(3), vcHarnessConfig{store: faults, base: base, emitter: em, clock: clk})
			downstream := vcHasDownstreamMatcher(t, h, "verifycode/test-downstream-691")
			code := "7391"
			rawBefore := vcSeedChallenge(t, base, "g", "u691", code, 0, clk.Now().Add(2*time.Minute))

			// ErrNotFound 仍表示无挑战：普通消息继续流向后续 handler。
			if err := h.process(h.newEvent(event.KindGroupMessage, "g", "u-none-691", "hello")); err != nil {
				t.Fatalf("ErrNotFound message error = %v, want nil", err)
			}
			if got := downstream.Load(); got != 1 {
				t.Fatalf("downstream runs without challenge = %d, want 1", got)
			}
			downstream.Store(0)

			faults.setFailGet(func(_ context.Context, ns, k string) error {
				if ns == namespace && k == key("g", "u691") {
					return errVCBackend
				}
				return nil
			})
			err := h.process(h.newEvent(event.KindGroupMessage, "g", "u691", code))
			if err == nil {
				t.Fatal("store read failure allowed gated message through")
			}
			if !errors.Is(err, ErrStorage) {
				t.Fatalf("gate error = %v, want ErrStorage", err)
			}
			if !errors.Is(err, errVCBackend) {
				t.Fatalf("gate error = %v, want wrapped backend cause", err)
			}
			if errors.Is(err, state.ErrNotFound) {
				t.Fatalf("gate error = %v, must not be ErrNotFound", err)
			}
			var classified interface{ Retryable() bool }
			if !errors.As(err, &classified) || !classified.Retryable() {
				t.Fatalf("gate error = %v, want retryable classification", err)
			}
			if strings.Contains(err.Error(), code) {
				t.Fatalf("gate error leaked challenge code: %v", err)
			}
			if got := downstream.Load(); got != 0 {
				t.Fatalf("downstream runs during store failure = %d, want 0", got)
			}
			rawAfter, ok := vcRaw(t, h.base, "g", "u691")
			if !ok || !bytes.Equal(rawBefore, rawAfter) {
				t.Fatalf("challenge mutated during read failure: got %q, want %q", rawAfter, rawBefore)
			}
			if effects := em.deliveredSnapshot(); len(effects) != 0 {
				t.Fatalf("read failure delivered effects = %+v, want none", effects)
			}
			if got := h.metricsValue(t, "gate_failures_total"); got != 1 {
				t.Fatalf("gate_failures_total = %v, want 1", got)
			}
			recs := h.audit.snapshot()
			if len(recs) != 1 {
				t.Fatalf("audit records = %+v, want 1", recs)
			}
			rec := recs[0]
			if rec.Action != auditAction || rec.UserID != "u691" || rec.ChatID != "g" || rec.Content != "" {
				t.Fatalf("audit record = %+v", rec)
			}
			if rec.Meta["status"] != "error" || rec.Meta["phase"] != "gate_read" ||
				rec.Meta["reason"] != "storage_unavailable" || rec.Meta["retryable"] != true {
				t.Fatalf("audit meta = %+v", rec.Meta)
			}
			if strings.Contains(fmt.Sprint(rec.Content, rec.Meta), code) {
				t.Fatalf("audit record leaked challenge code: %+v", rec)
			}
			logs := h.logs.String()
			if !strings.Contains(logs, `"phase":"gate_read"`) ||
				!strings.Contains(logs, `"reason":"storage_unavailable"`) ||
				!strings.Contains(logs, `"retryable":true`) {
				t.Fatalf("structured log missing gate failure fields: %s", logs)
			}
			if strings.Contains(logs, code) {
				t.Fatalf("structured log leaked challenge code: %s", logs)
			}

			// 故障恢复后同一挑战仍可正常验证，成功回复只在条件删除成功后产生。
			faults.clearFaults()
			if err := h.process(h.newEvent(event.KindGroupMessage, "g", "u691", code)); err != nil {
				t.Fatalf("answer after recovery: %v", err)
			}
			effects := em.takeDelivered()
			if len(effects) != 1 || effects[0].Action != effect.ActionSend || vcReplyText(effects) != "验证通过。" {
				t.Fatalf("recovery effects = %+v, want success reply", effects)
			}
			if _, _, ok := vcStoredChallenge(t, h.base, "g", "u691"); ok {
				t.Fatal("challenge still present after verified answer")
			}
			if got := downstream.Load(); got != 0 {
				t.Fatalf("downstream ran during handled answer = %d, want 0", got)
			}
			if err := h.process(h.newEvent(event.KindGroupMessage, "g", "u691", "hello")); err != nil {
				t.Fatalf("post-verify message: %v", err)
			}
			if got := downstream.Load(); got != 1 {
				t.Fatalf("downstream runs after verification = %d, want 1", got)
			}
		})
	}
}

// TestVerifyCodePendingReadFaultCachesFailureSingleGet691 覆盖 #691：
// pending 读取失败后 answer 复用已分类错误，不重复读取/重复报告，也不再次
// 触发存储故障路径而放行。
func TestVerifyCodePendingReadFaultCachesFailureSingleGet691(t *testing.T) {
	base := state.NewMemory()
	faults := &vcFaultStore{Store: base}
	clk := newVCClock()
	h := newVCHarness(t, vcConfig(3), vcHarnessConfig{store: faults, base: base, clock: clk})
	downstream := vcHasDownstreamMatcher(t, h, "verifycode/test-cache-691")
	code := "7391"
	vcSeedChallenge(t, base, "g", "u691", code, 0, clk.Now().Add(2*time.Minute))

	faults.setFailGet(func(_ context.Context, ns, k string) error {
		if ns == namespace && k == key("g", "u691") {
			return errVCBackend
		}
		return nil
	})
	before := faults.getCalls.Load()
	err := h.process(h.newEvent(event.KindGroupMessage, "g", "u691", code))
	if !errors.Is(err, ErrStorage) {
		t.Fatalf("error = %v, want ErrStorage", err)
	}
	if delta := faults.getCalls.Load() - before; delta != 1 {
		t.Fatalf("store Get calls during gated failure = %d, want 1", delta)
	}
	if downstream.Load() != 0 {
		t.Fatalf("downstream runs = %d, want 0", downstream.Load())
	}
	if got := h.metricsValue(t, "gate_failures_total"); got != 1 {
		t.Fatalf("gate_failures_total = %v, want 1", got)
	}
	if recs := h.audit.snapshot(); len(recs) != 1 || recs[0].Meta["phase"] != "gate_read" {
		t.Fatalf("audit records = %+v, want one gate_read failure", recs)
	}

	faults.clearFaults()
	if err := h.process(h.newEvent(event.KindGroupMessage, "g", "u691", code)); err != nil {
		t.Fatalf("answer after recovery: %v", err)
	}
	if got := vcReplyText(h.em.takeDelivered()); got != "验证通过。" {
		t.Fatalf("recovery reply = %q", got)
	}
	if _, _, ok := vcStoredChallenge(t, h.base, "g", "u691"); ok {
		t.Fatal("challenge still present after recovery verification")
	}
}

// TestVerifyCodeLoadChallengeClassification691 覆盖 #691 loadChallenge 的
// ErrNotFound / ErrCorrupt / ErrStorage / context 取消与超时分类，以及过期挑战
// 条件清理失败时不误报 NotFound、不删除记录。
func TestVerifyCodeLoadChallengeClassification691(t *testing.T) {
	base := state.NewMemory()
	faults := &vcFaultStore{Store: base}
	clk := newVCClock()
	h := newVCHarness(t, vcConfig(3), vcHarnessConfig{store: faults, base: base, clock: clk})
	ctx := context.Background()

	t.Run("missing", func(t *testing.T) {
		ch, raw, err := h.p.loadChallenge(ctx, "g", "missing-691")
		if !errors.Is(err, state.ErrNotFound) || raw != nil || ch != (challenge{}) {
			t.Fatalf("load missing = (%+v, %v, %v), want ErrNotFound", ch, raw, err)
		}
	})

	t.Run("backend_error", func(t *testing.T) {
		vcSeedChallenge(t, base, "g", "u-backend", "7391", 0, clk.Now().Add(2*time.Minute))
		faults.setFailGet(func(_ context.Context, ns, k string) error {
			if ns == namespace && k == key("g", "u-backend") {
				return errVCBackend
			}
			return nil
		})
		defer faults.clearFaults()
		_, raw, err := h.p.loadChallenge(ctx, "g", "u-backend")
		if !errors.Is(err, ErrStorage) || !errors.Is(err, errVCBackend) || raw != nil {
			t.Fatalf("load backend error = (%v, %v), want ErrStorage+wrapped cause", raw, err)
		}
		if errors.Is(err, state.ErrNotFound) {
			t.Fatalf("backend error = %v, must not be ErrNotFound", err)
		}
		var classified interface{ Retryable() bool }
		if !errors.As(err, &classified) || !classified.Retryable() {
			t.Fatalf("backend error = %v, want retryable", err)
		}
		if strings.Contains(err.Error(), errVCBackend.Error()) {
			t.Fatalf("safe error leaked backend detail: %v", err)
		}
	})

	t.Run("context_canceled", func(t *testing.T) {
		vcSeedChallenge(t, base, "g", "u-cancel", "7391", 0, clk.Now().Add(2*time.Minute))
		cctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, _, err := h.p.loadChallenge(cctx, "g", "u-cancel")
		if !errors.Is(err, context.Canceled) || !errors.Is(err, ErrStorage) {
			t.Fatalf("load canceled = %v, want ErrStorage+context.Canceled", err)
		}
		if errors.Is(err, state.ErrNotFound) {
			t.Fatalf("load canceled = %v, must not be ErrNotFound", err)
		}
		if !strings.Contains(err.Error(), "context canceled") {
			t.Fatalf("canceled error text = %q, want distinguishable canceled text", err.Error())
		}
	})

	t.Run("context_deadline", func(t *testing.T) {
		vcSeedChallenge(t, base, "g", "u-deadline", "7391", 0, clk.Now().Add(2*time.Minute))
		dctx, cancel := context.WithDeadline(context.Background(), time.Time{})
		defer cancel()
		_, _, err := h.p.loadChallenge(dctx, "g", "u-deadline")
		if !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, ErrStorage) {
			t.Fatalf("load deadline = %v, want ErrStorage+context.DeadlineExceeded", err)
		}
		if errors.Is(err, state.ErrNotFound) {
			t.Fatalf("load deadline = %v, must not be ErrNotFound", err)
		}
	})

	t.Run("corrupt_json", func(t *testing.T) {
		raw := []byte(`{"chat_id":"g","user_id":"u-corrupt","code":"7391-SECRET"`)
		vcPutRaw(t, base, "g", "u-corrupt", raw)
		_, _, err := h.p.loadChallenge(ctx, "g", "u-corrupt")
		if !errors.Is(err, ErrCorrupt) || errors.Is(err, state.ErrNotFound) {
			t.Fatalf("load corrupt = %v, want ErrCorrupt", err)
		}
		if strings.Contains(err.Error(), "7391-SECRET") {
			t.Fatalf("corrupt error leaked record content: %v", err)
		}
		if got, ok := vcRaw(t, base, "g", "u-corrupt"); !ok || !bytes.Equal(got, raw) {
			t.Fatalf("corrupt record mutated = (%q, %v), want preserved raw", got, ok)
		}
	})

	t.Run("corrupt_mismatched_key", func(t *testing.T) {
		raw, err := jsonx.Marshal(challenge{
			ChatID: "g", UserID: "u-other", Code: "7391",
			Expires: clk.Now().Add(2 * time.Minute),
		})
		if err != nil {
			t.Fatalf("marshal mismatched challenge: %v", err)
		}
		vcPutRaw(t, base, "g", "u-mismatch", raw)
		_, _, err = h.p.loadChallenge(ctx, "g", "u-mismatch")
		if !errors.Is(err, ErrCorrupt) {
			t.Fatalf("load mismatched record = %v, want ErrCorrupt", err)
		}
		if got, ok := vcRaw(t, base, "g", "u-mismatch"); !ok || !bytes.Equal(got, raw) {
			t.Fatalf("mismatched record mutated = (%q, %v), want preserved raw", got, ok)
		}
	})

	t.Run("corrupt_missing_fields", func(t *testing.T) {
		raw := []byte(`{"chat_id":"g","user_id":"u-empty","code":"","expires":"2026-12-18T12:02:00Z"}`)
		vcPutRaw(t, base, "g", "u-empty", raw)
		_, _, err := h.p.loadChallenge(ctx, "g", "u-empty")
		if !errors.Is(err, ErrCorrupt) {
			t.Fatalf("load empty code record = %v, want ErrCorrupt", err)
		}
		if got, ok := vcRaw(t, base, "g", "u-empty"); !ok || !bytes.Equal(got, raw) {
			t.Fatalf("empty code record mutated = (%q, %v), want preserved raw", got, ok)
		}
	})

	t.Run("expired_cleanup", func(t *testing.T) {
		vcSeedChallenge(t, base, "g", "u-expired", "7391", 0, clk.Now().Add(-time.Second))
		_, _, err := h.p.loadChallenge(ctx, "g", "u-expired")
		if !errors.Is(err, state.ErrNotFound) {
			t.Fatalf("load expired = %v, want ErrNotFound", err)
		}
		if _, ok := vcRaw(t, base, "g", "u-expired"); ok {
			t.Fatal("expired challenge was not conditionally cleaned")
		}
	})

	t.Run("expired_cleanup_failure", func(t *testing.T) {
		raw := vcSeedChallenge(t, base, "g", "u-expirerr", "7391", 0, clk.Now().Add(-time.Second))
		faults.setFailDeleteIf(func(_ context.Context, ns, k string, _ []byte) error {
			if ns == namespace && k == key("g", "u-expirerr") {
				return errVCBackend
			}
			return nil
		})
		defer faults.clearFaults()
		_, _, err := h.p.loadChallenge(ctx, "g", "u-expirerr")
		if !errors.Is(err, ErrStorage) || !errors.Is(err, errVCBackend) {
			t.Fatalf("load expired cleanup error = %v, want ErrStorage+wrapped cause", err)
		}
		if errors.Is(err, state.ErrNotFound) {
			t.Fatalf("expired cleanup failure = %v, must not be ErrNotFound", err)
		}
		if got, ok := vcRaw(t, base, "g", "u-expirerr"); !ok || !bytes.Equal(got, raw) {
			t.Fatalf("expired record after failed cleanup = (%q, %v), want preserved raw", got, ok)
		}
		faults.clearFaults()
		if _, _, err := h.p.loadChallenge(ctx, "g", "u-expirerr"); !errors.Is(err, state.ErrNotFound) {
			t.Fatalf("load expired after cleanup recovery = %v, want ErrNotFound", err)
		}
		if _, ok := vcRaw(t, base, "g", "u-expirerr"); ok {
			t.Fatal("expired challenge not cleaned after recovery")
		}
	})

	t.Run("expired_fallback_delete_failure", func(t *testing.T) {
		fallbackBase := state.NewMemory()
		inner := &vcFaultStore{Store: fallbackBase}
		fallback := &vcNoCondFaultStore{inner: inner}
		h2 := newVCHarness(t, vcConfig(3), vcHarnessConfig{store: fallback, base: fallbackBase, clock: clk})
		raw := vcSeedChallenge(t, fallbackBase, "g", "u-expfb", "7391", 0, clk.Now().Add(-time.Second))
		inner.setFailDelete(func(_ context.Context, ns, k string) error {
			if ns == namespace && k == key("g", "u-expfb") {
				return errVCBackend
			}
			return nil
		})
		_, _, err := h2.p.loadChallenge(ctx, "g", "u-expfb")
		if !errors.Is(err, ErrStorage) {
			t.Fatalf("fallback expired cleanup error = %v, want ErrStorage", err)
		}
		if got, ok := vcRaw(t, fallbackBase, "g", "u-expfb"); !ok || !bytes.Equal(got, raw) {
			t.Fatalf("fallback expired raw mutated = (%q, %v), want preserved", got, ok)
		}
		inner.clearFaults()
		if _, _, err := h2.p.loadChallenge(ctx, "g", "u-expfb"); !errors.Is(err, state.ErrNotFound) {
			t.Fatalf("fallback load after recovery = %v, want ErrNotFound", err)
		}
	})

	t.Run("valid", func(t *testing.T) {
		wantRaw := vcSeedChallenge(t, base, "g", "u-valid", "7391", 1, clk.Now().Add(2*time.Minute))
		ch, raw, err := h.p.loadChallenge(ctx, "g", "u-valid")
		if err != nil {
			t.Fatalf("load valid: %v", err)
		}
		if ch.Code != "7391" || ch.Attempts != 1 || !bytes.Equal(raw, wantRaw) {
			t.Fatalf("load valid = (%+v, %q), want seed", ch, raw)
		}
	})
}

// TestVerifyCodeCorruptRecordFailsClosedAndPreservesBytes691 覆盖 #691：
// 损坏挑战记录经 engine 分发时阻塞后续 handler、返回 ErrCorrupt、记录审计/
// 日志/指标且不泄漏记录中的验证码，原始字节保留；清理后可恢复放行。
func TestVerifyCodeCorruptRecordFailsClosedAndPreservesBytes691(t *testing.T) {
	for _, backend := range vcBackends(t) {
		t.Run(backend.name, func(t *testing.T) {
			base, _ := backend.newStore(t)
			clk := newVCClock()
			em := &vcTestEmitter{}
			h := newVCHarness(t, vcConfig(3), vcHarnessConfig{store: base, emitter: em, clock: clk})
			downstream := vcHasDownstreamMatcher(t, h, "verifycode/test-corrupt-downstream-691")
			secret := "7391-SECRET"
			raw := []byte(`{"chat_id":"g","user_id":"u-corrupt","code":"` + secret + `"`)
			vcPutRaw(t, base, "g", "u-corrupt", raw)

			err := h.process(h.newEvent(event.KindGroupMessage, "g", "u-corrupt", secret))
			if !errors.Is(err, ErrCorrupt) {
				t.Fatalf("corrupt record error = %v, want ErrCorrupt", err)
			}
			if errors.Is(err, state.ErrNotFound) {
				t.Fatalf("corrupt record error = %v, must not be ErrNotFound", err)
			}
			var classified interface{ Retryable() bool }
			if errors.As(err, &classified) && classified.Retryable() {
				t.Fatalf("corrupt record error = %v, want non-retryable", err)
			}
			if strings.Contains(err.Error(), secret) {
				t.Fatalf("corrupt error leaked record content: %v", err)
			}
			if downstream.Load() != 0 {
				t.Fatalf("downstream runs on corrupt record = %d, want 0", downstream.Load())
			}
			if effects := em.deliveredSnapshot(); len(effects) != 0 {
				t.Fatalf("corrupt record delivered effects = %+v, want none", effects)
			}
			if got, ok := vcRaw(t, h.base, "g", "u-corrupt"); !ok || !bytes.Equal(got, raw) {
				t.Fatalf("corrupt raw changed = (%q, %v), want preserved original", got, ok)
			}
			if got := h.metricsValue(t, "gate_failures_total"); got != 1 {
				t.Fatalf("gate_failures_total = %v, want 1", got)
			}
			recs := h.audit.snapshot()
			if len(recs) != 1 {
				t.Fatalf("audit records = %+v, want 1", recs)
			}
			rec := recs[0]
			if rec.Action != auditAction || rec.Meta["phase"] != "load" ||
				rec.Meta["reason"] != "corrupt_record" || rec.Meta["retryable"] != false {
				t.Fatalf("corrupt audit record = %+v", rec)
			}
			if strings.Contains(fmt.Sprint(rec.Content, rec.Meta), secret) {
				t.Fatalf("audit record leaked corrupt content: %+v", rec)
			}
			logs := h.logs.String()
			if !strings.Contains(logs, `"reason":"corrupt_record"`) {
				t.Fatalf("log missing corrupt reason: %s", logs)
			}
			if strings.Contains(logs, secret) {
				t.Fatalf("log leaked corrupt record content: %s", logs)
			}

			// 修复/清理损坏记录后门禁恢复正常语义。
			if err := base.Delete(context.Background(), namespace, key("g", "u-corrupt")); err != nil {
				t.Fatalf("delete corrupt record: %v", err)
			}
			if err := h.process(h.newEvent(event.KindGroupMessage, "g", "u-corrupt", "hello")); err != nil {
				t.Fatalf("message after corrupt cleanup: %v", err)
			}
			if got := downstream.Load(); got != 1 {
				t.Fatalf("downstream after corrupt cleanup = %d, want 1", got)
			}
		})
	}
}

// TestVerifyCodeCanceledContextFailsClosed691 覆盖 #691：context 取消发生在
// pending 读取或尝试次数 CAS 写入时都必须 fail closed、返回可分类错误、不
// 误解为无挑战、不改变挑战字节，恢复后重试成功。
func TestVerifyCodeCanceledContextFailsClosed691(t *testing.T) {
	t.Run("pending_read_canceled", func(t *testing.T) {
		base := state.NewMemory()
		clk := newVCClock()
		em := &vcTestEmitter{}
		h := newVCHarness(t, vcConfig(3), vcHarnessConfig{store: base, emitter: em, clock: clk})
		downstream := vcHasDownstreamMatcher(t, h, "verifycode/test-cancel-read-691")
		code := "7391"
		rawBefore := vcSeedChallenge(t, base, "g", "ucancel", code, 0, clk.Now().Add(2*time.Minute))

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		err := h.processCtx(ctx, h.newEvent(event.KindGroupMessage, "g", "ucancel", code))
		if !errors.Is(err, context.Canceled) || !errors.Is(err, ErrStorage) {
			t.Fatalf("canceled pending error = %v, want ErrStorage+context.Canceled", err)
		}
		if errors.Is(err, state.ErrNotFound) {
			t.Fatalf("canceled pending error = %v, must not be ErrNotFound", err)
		}
		if downstream.Load() != 0 {
			t.Fatalf("downstream on canceled read = %d, want 0", downstream.Load())
		}
		if got, ok := vcRaw(t, h.base, "g", "ucancel"); !ok || !bytes.Equal(got, rawBefore) {
			t.Fatalf("challenge changed on canceled read = (%q, %v)", got, ok)
		}
		recs := h.audit.snapshot()
		if len(recs) != 1 || recs[0].Meta["phase"] != "gate_read" || recs[0].Meta["reason"] != "canceled" {
			t.Fatalf("canceled read audit = %+v", recs)
		}
		if got := h.metricsValue(t, "gate_failures_total"); got != 1 {
			t.Fatalf("gate_failures_total = %v, want 1", got)
		}
		if !strings.Contains(h.logs.String(), `"reason":"canceled"`) {
			t.Fatalf("log missing canceled reason: %s", h.logs.String())
		}

		// 取消不改变挑战，后续正常 context 仍可验证。
		if err := h.process(h.newEvent(event.KindGroupMessage, "g", "ucancel", code)); err != nil {
			t.Fatalf("answer after canceled read: %v", err)
		}
		if got := vcReplyText(em.takeDelivered()); got != "验证通过。" {
			t.Fatalf("reply after canceled read recovery = %q", got)
		}
	})

	t.Run("attempt_persist_canceled", func(t *testing.T) {
		base := state.NewMemory()
		faults := &vcFaultStore{Store: base}
		clk := newVCClock()
		em := &vcTestEmitter{}
		h := newVCHarness(t, vcConfig(3), vcHarnessConfig{store: faults, base: base, emitter: em, clock: clk})
		downstream := vcHasDownstreamMatcher(t, h, "verifycode/test-cancel-cas-691")
		code := "7391"
		rawBefore := vcSeedChallenge(t, base, "g", "ucas", code, 0, clk.Now().Add(2*time.Minute))

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		var once sync.Once
		faults.setBeforeCAS(func(_ context.Context, ns, k string) {
			if ns == namespace && k == key("g", "ucas") {
				once.Do(cancel)
			}
		})
		err := h.processCtx(ctx, h.newEvent(event.KindGroupMessage, "g", "ucas", "0000"))
		if !errors.Is(err, context.Canceled) || !errors.Is(err, ErrStorage) {
			t.Fatalf("canceled CAS error = %v, want ErrStorage+context.Canceled", err)
		}
		if downstream.Load() != 0 {
			t.Fatalf("downstream on canceled CAS = %d, want 0", downstream.Load())
		}
		if got, ok := vcRaw(t, h.base, "g", "ucas"); !ok || !bytes.Equal(got, rawBefore) {
			t.Fatalf("challenge changed by canceled attempt CAS = (%q, %v)", got, ok)
		}
		if effects := em.deliveredSnapshot(); len(effects) != 0 {
			t.Fatalf("canceled attempt delivered effects = %+v, want none", effects)
		}
		recs := h.audit.snapshot()
		if len(recs) != 1 || recs[0].Meta["phase"] != "attempt_persist" || recs[0].Meta["reason"] != "canceled" {
			t.Fatalf("canceled CAS audit = %+v", recs)
		}
		if got := h.metricsValue(t, "gate_failures_total"); got != 1 {
			t.Fatalf("gate_failures_total = %v, want 1", got)
		}

		faults.setBeforeCAS(nil)
		if err := h.process(h.newEvent(event.KindGroupMessage, "g", "ucas", "0000")); err != nil {
			t.Fatalf("retry wrong answer after cancellation: %v", err)
		}
		effects := em.takeDelivered()
		if got := vcReplyText(effects); got != "验证码错误，还可尝试 2 次。" {
			t.Fatalf("retry reply = %q, effects=%+v", got, effects)
		}
		ch, _, ok := vcStoredChallenge(t, h.base, "g", "ucas")
		if !ok || ch.Attempts != 1 {
			t.Fatalf("challenge after retry = (%+v, %v), want attempts 1", ch, ok)
		}
	})
}

// TestVerifyCodeConcurrentGateFaultsBlockDownstream691 覆盖 #691 并发故障：
// 多个并发请求在存储读取故障期间全部 fail closed、后续 handler 零执行、挑战
// 字节不变、指标/审计按请求计数；故障恢复后正常验证。
func TestVerifyCodeConcurrentGateFaultsBlockDownstream691(t *testing.T) {
	base := state.NewMemory()
	faults := &vcFaultStore{Store: base}
	clk := newVCClock()
	em := &vcTestEmitter{}
	h := newVCHarness(t, vcConfig(3), vcHarnessConfig{store: faults, base: base, emitter: em, clock: clk})
	downstream := vcHasDownstreamMatcher(t, h, "verifycode/test-concurrent-691")
	code := "7391"
	rawBefore := vcSeedChallenge(t, base, "g", "u691", code, 0, clk.Now().Add(2*time.Minute))
	faults.setFailGet(func(_ context.Context, ns, k string) error {
		if ns == namespace && k == key("g", "u691") {
			return errVCBackend
		}
		return nil
	})

	const workers = 16
	errs := make([]error, workers)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			errs[i] = h.process(h.newEvent(event.KindGroupMessage, "g", "u691", code))
		}(i)
	}
	close(start)
	wg.Wait()
	for i, err := range errs {
		if !errors.Is(err, ErrStorage) {
			t.Fatalf("worker %d error = %v, want ErrStorage", i, err)
		}
	}
	if got := downstream.Load(); got != 0 {
		t.Fatalf("downstream runs during concurrent outage = %d, want 0", got)
	}
	if got, ok := vcRaw(t, h.base, "g", "u691"); !ok || !bytes.Equal(got, rawBefore) {
		t.Fatalf("challenge mutated under concurrent outage = (%q, %v)", got, ok)
	}
	if got := h.metricsValue(t, "gate_failures_total"); got != workers {
		t.Fatalf("gate_failures_total = %v, want %d", got, workers)
	}
	if recs := h.audit.snapshot(); len(recs) != workers {
		t.Fatalf("audit records = %d, want %d", len(recs), workers)
	}
	if strings.Contains(h.logs.String(), code) {
		t.Fatalf("concurrent failure logs leaked challenge code: %s", h.logs.String())
	}

	faults.clearFaults()
	if err := h.process(h.newEvent(event.KindGroupMessage, "g", "u691", code)); err != nil {
		t.Fatalf("answer after concurrent outage recovery: %v", err)
	}
	effects := em.takeDelivered()
	if len(effects) != 1 || vcReplyText(effects) != "验证通过。" {
		t.Fatalf("recovery effects = %+v, want one success reply", effects)
	}
	if _, _, ok := vcStoredChallenge(t, h.base, "g", "u691"); ok {
		t.Fatal("challenge still present after recovery")
	}
}
