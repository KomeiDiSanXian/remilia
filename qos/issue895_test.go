// #895 回归：持久化配额缺失记录的所有权校验、PickTable 权重语义与
// Config.Normalize 的 ceil/MaxInt 溢出边界。
package qos

import (
	"bytes"
	"context"
	"errors"
	"math"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

func TestConfigNormalizeBurstCeilOverflow895(t *testing.T) {
	t.Run("ceil_semantics", func(t *testing.T) {
		cases := []struct {
			name      string
			perSecond float64
			want      int
		}{
			{"zero", 0, 0},
			{"negative_zero", math.Copysign(0, -1), 0},
			{"below_one", 0.1, 1},
			{"half", 0.5, 1},
			{"one", 1, 1},
			{"just_above_one", 1.001, 2},
			{"fractional_1_5", 1.5, 2},
			{"fractional_2_9", 2.9, 3},
			{"integer", 10, 10},
			{"large_integer", 1e6, 1000000},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				got := (Config{PerSecond: tc.perSecond}).Normalize().Burst
				if got != tc.want {
					t.Fatalf("Normalize(PerSecond=%v).Burst = %d, want %d", tc.perSecond, got, tc.want)
				}
			})
		}
		for _, bad := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
			if got := (Config{PerSecond: bad}).Normalize().Burst; got != 0 {
				t.Fatalf("Normalize(PerSecond=%v).Burst = %d, want 0 (no int conversion)", bad, got)
			}
		}
		if got := (Config{PerSecond: 1.5, Burst: 5}).Normalize().Burst; got != 5 {
			t.Fatalf("explicit Burst overwritten: got %d, want 5", got)
		}
	})

	t.Run("overflow_boundary", func(t *testing.T) {
		// maxValid 是 <= math.MaxInt 的最大整数值 float64；64 位下
		// float64(math.MaxInt) 会舍入为 2^63，因此需回退一个 ULP。
		maxValid := float64(math.MaxInt)
		if maxValid >= maxBurstExclusive() {
			maxValid = math.Nextafter(maxValid, 0)
		}
		if math.Ceil(maxValid) != maxValid {
			t.Fatalf("test fixture maxValid=%v is not an integer", maxValid)
		}
		safe := Config{PerSecond: maxValid}.Normalize()
		if safe.Burst != int(maxValid) || safe.Burst <= 0 {
			t.Fatalf("safe boundary Burst = %d, want %d", safe.Burst, int(maxValid))
		}
		if err := safe.Validate(); err != nil {
			t.Fatalf("Validate safe boundary PerSecond=%v: %v", maxValid, err)
		}

		for _, tc := range []struct {
			name      string
			perSecond float64
		}{
			{"exclusive_limit", maxBurstExclusive()},
			{"next_above_safe", math.Nextafter(maxValid, math.Inf(1))},
			{"max_float64", math.MaxFloat64},
		} {
			t.Run(tc.name, func(t *testing.T) {
				cfg := Config{PerSecond: tc.perSecond}.Normalize()
				if cfg.Burst != math.MaxInt {
					t.Fatalf("Normalize(PerSecond=%v).Burst = %d, want saturated %d", tc.perSecond, cfg.Burst, math.MaxInt)
				}
				err := cfg.Validate()
				if err == nil {
					t.Fatalf("Validate accepted overflowing PerSecond=%v", tc.perSecond)
				}
				if !strings.Contains(err.Error(), "per_second") || !strings.Contains(err.Error(), "overflow") {
					t.Fatalf("Validate overflow error = %q, want per_second overflow", err.Error())
				}
				if l, lerr := NewLimiter(Config{PerSecond: tc.perSecond}); lerr == nil || l != nil {
					t.Fatalf("NewLimiter(PerSecond=%v) = (%+v, %v), want error and nil limiter", tc.perSecond, l, lerr)
				}
				if lerr := (Config{PerSecond: tc.perSecond, Burst: 5}).Validate(); lerr == nil {
					t.Fatalf("Validate accepted overflowing PerSecond=%v with explicit Burst", tc.perSecond)
				}
			})
		}
	})

	t.Run("limiter_uses_ceil_burst", func(t *testing.T) {
		fixed := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
		for i, tc := range []struct {
			perSecond float64
			wantBurst int
		}{
			{0.1, 1},
			{1.5, 2},
			{2.9, 3},
		} {
			limiter, err := NewLimiter(Config{PerSecond: tc.perSecond}, WithClock(func() time.Time { return fixed }))
			if err != nil {
				t.Fatalf("NewLimiter(%v): %v", tc.perSecond, err)
			}
			if got := limiter.Config().Burst; got != tc.wantBurst {
				t.Fatalf("NewLimiter(%v).Burst = %d, want %d", tc.perSecond, got, tc.wantBurst)
			}
			ref := testRef("ceil-" + string(rune('a'+i)))
			for j := range tc.wantBurst {
				if err := limiter.Allow(ref); err != nil {
					t.Fatalf("PerSecond=%v Allow #%d: %v", tc.perSecond, j, err)
				}
			}
			if err := limiter.Allow(ref); !errors.Is(err, ErrQuotaExceeded) {
				t.Fatalf("PerSecond=%v Allow after burst = %v, want ErrQuotaExceeded", tc.perSecond, err)
			}
		}

		now := fixed
		limiter, err := NewLimiter(Config{PerSecond: 1.5}, WithClock(func() time.Time { return now }))
		if err != nil {
			t.Fatalf("NewLimiter(1.5): %v", err)
		}
		ref := testRef("fractional-refill")
		for range 2 {
			if err := limiter.Allow(ref); err != nil {
				t.Fatalf("initial Allow: %v", err)
			}
		}
		if err := limiter.Allow(ref); !errors.Is(err, ErrQuotaExceeded) {
			t.Fatalf("third Allow = %v, want ErrQuotaExceeded", err)
		}
		now = now.Add(time.Second) // 补充 1.5 个令牌，允许 1 条后余 0.5
		if err := limiter.Allow(ref); err != nil {
			t.Fatalf("Allow after 1s refill: %v", err)
		}
		if err := limiter.Allow(ref); !errors.Is(err, ErrQuotaExceeded) {
			t.Fatalf("Allow with 0.5 token left = %v, want ErrQuotaExceeded", err)
		}
		now = now.Add(500 * time.Millisecond) // 再补 0.75，合计 1.25 > 1
		if err := limiter.Allow(ref); err != nil {
			t.Fatalf("Allow after 500ms refill: %v", err)
		}
		if err := limiter.Allow(ref); !errors.Is(err, ErrQuotaExceeded) {
			t.Fatalf("Allow with 0.25 token left = %v, want ErrQuotaExceeded", err)
		}
	})
}

func assertPickSequence895(t *testing.T, p *PickTable, want []NextIndex) {
	t.Helper()
	for i, wantIdx := range want {
		got, ok := p.Next(true, true)
		if !ok {
			t.Fatalf("pick[%d] returned ok=false with both queues ready", i)
		}
		if got != wantIdx {
			t.Fatalf("pick[%d] = %v, want %v", i, got, wantIdx)
		}
	}
}

func expandPickCycle895(cycle []NextIndex, repeats int) []NextIndex {
	out := make([]NextIndex, 0, len(cycle)*repeats)
	for range repeats {
		out = append(out, cycle...)
	}
	return out
}

func TestPickTableWeightedSteadyState895(t *testing.T) {
	I, B := NextInteractive, NextBulk
	cases := []struct {
		name        string
		interactive int
		bulk        int
		cycle       []NextIndex
	}{
		{"4_to_1", 4, 1, []NextIndex{I, I, I, I, B}},
		{"4_to_2", 4, 2, []NextIndex{I, I, I, I, B, B}},
		{"1_to_3", 1, 3, []NextIndex{I, B, B, B}},
		{"3_to_5", 3, 5, []NextIndex{I, I, I, B, B, B, B, B}},
		{"2_to_2", 2, 2, []NextIndex{I, I, B, B}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := NewPickTable(tc.interactive, tc.bulk)
			assertPickSequence895(t, p, expandPickCycle895(tc.cycle, 3))
		})
	}

	t.Run("literal_fields_zero_credit_initializes", func(t *testing.T) {
		p := &PickTable{Interactive: 4, Bulk: 2}
		assertPickSequence895(t, p, []NextIndex{I, I, I, I, B, B})
	})
}

func TestPickTableWeightExtremes895(t *testing.T) {
	for _, tc := range []struct {
		name        string
		interactive int
		bulk        int
	}{
		{"bulk_1000", 1, 1000},
		{"interactive_1000", 1000, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := NewPickTable(tc.interactive, tc.bulk)
			total := tc.interactive + tc.bulk
			var iCount, bCount int
			for i := range total {
				idx, ok := p.Next(true, true)
				if !ok {
					t.Fatalf("pick[%d] ok=false", i)
				}
				if i < tc.interactive {
					if idx != NextInteractive {
						t.Fatalf("pick[%d] = %v, want interactive for weight %d:%d", i, idx, tc.interactive, tc.bulk)
					}
					iCount++
				} else {
					if idx != NextBulk {
						t.Fatalf("pick[%d] = %v, want bulk for weight %d:%d", i, idx, tc.interactive, tc.bulk)
					}
					bCount++
				}
			}
			if iCount != tc.interactive || bCount != tc.bulk {
				t.Fatalf("counts I=%d B=%d, want %d/%d", iCount, bCount, tc.interactive, tc.bulk)
			}
		})
	}

	t.Run("non_positive_weights_use_defaults", func(t *testing.T) {
		for _, p := range []*PickTable{NewPickTable(0, 0), NewPickTable(-4, -2)} {
			assertPickSequence895(t, p, []NextIndex{
				NextInteractive, NextInteractive, NextInteractive, NextInteractive, NextBulk,
			})
		}
		p := &PickTable{}
		assertPickSequence895(t, p, []NextIndex{
			NextInteractive, NextInteractive, NextInteractive, NextInteractive, NextBulk,
		})
	})
}

func TestPickTableEmptyQueuesAndReset895(t *testing.T) {
	t.Run("both_empty_is_non_blocking_and_preserves_credits", func(t *testing.T) {
		p := NewPickTable(1, 3)
		for range 5 {
			if idx, ok := p.Next(false, false); ok || idx != NextBulk {
				t.Fatalf("both empty Next = (%v, %v), want (%v, false)", idx, ok, NextBulk)
			}
		}
		assertPickSequence895(t, p, []NextIndex{NextInteractive, NextBulk, NextBulk, NextBulk})
	})

	t.Run("interactive_only_never_blocks", func(t *testing.T) {
		p := NewPickTable(1, 3)
		for i := range 10 {
			if idx, ok := p.Next(true, false); !ok || idx != NextInteractive {
				t.Fatalf("interactive-only pick[%d] = (%v, %v), want interactive", i, idx, ok)
			}
		}
		// 空队列期间重置周期信用：bulk 恢复后从 interactive 段开始。
		assertPickSequence895(t, p, []NextIndex{NextInteractive, NextBulk, NextBulk, NextBulk})
	})

	t.Run("bulk_only_never_blocks", func(t *testing.T) {
		p := NewPickTable(1, 3)
		for i := range 10 {
			if idx, ok := p.Next(false, true); !ok || idx != NextBulk {
				t.Fatalf("bulk-only pick[%d] = (%v, %v), want bulk", i, idx, ok)
			}
		}
		// bulk-only 不消耗或扭曲 interactive 的新周期信用。
		assertPickSequence895(t, p, []NextIndex{NextInteractive, NextBulk, NextBulk, NextBulk})
	})

	t.Run("empty_bulk_mid_cycle_resets", func(t *testing.T) {
		p := NewPickTable(2, 1)
		if idx, ok := p.Next(true, true); !ok || idx != NextInteractive {
			t.Fatalf("first pick = (%v, %v), want interactive", idx, ok)
		}
		if idx, ok := p.Next(true, true); !ok || idx != NextInteractive {
			t.Fatalf("second pick = (%v, %v), want interactive", idx, ok)
		}
		for i := range 3 {
			if idx, ok := p.Next(true, false); !ok || idx != NextInteractive {
				t.Fatalf("interactive-only after exhausted credit[%d] = (%v, %v), want interactive", i, idx, ok)
			}
		}
		assertPickSequence895(t, p, []NextIndex{NextInteractive, NextInteractive, NextBulk})
	})

	t.Run("reset_restarts_cycle", func(t *testing.T) {
		p := NewPickTable(2, 2)
		assertPickSequence895(t, p, []NextIndex{NextInteractive, NextInteractive})
		p.Reset()
		assertPickSequence895(t, p, []NextIndex{
			NextInteractive, NextInteractive, NextBulk, NextBulk,
		})
	})
}

type countingQuotaStore895 struct {
	state.Store
	casCalls    atomic.Int32
	putCalls    atomic.Int32
	deleteCalls atomic.Int32
}

func (s *countingQuotaStore895) Put(ctx context.Context, namespace, key string, value []byte, opts ...state.Opt) error {
	s.putCalls.Add(1)
	return s.Store.Put(ctx, namespace, key, value, opts...)
}

func (s *countingQuotaStore895) CAS(ctx context.Context, namespace, key string, old, new []byte) (bool, error) {
	s.casCalls.Add(1)
	return s.Store.CAS(ctx, namespace, key, old, new)
}

func (s *countingQuotaStore895) Delete(ctx context.Context, namespace, key string) error {
	s.deleteCalls.Add(1)
	return s.Store.Delete(ctx, namespace, key)
}

type cancelAfterGetStore895 struct {
	state.Store
	cancel   context.CancelFunc
	casCalls atomic.Int32
}

func (s *cancelAfterGetStore895) Get(ctx context.Context, namespace, key string) ([]byte, error) {
	raw, err := s.Store.Get(ctx, namespace, key)
	if s.cancel != nil {
		s.cancel()
	}
	return raw, err
}

func (s *cancelAfterGetStore895) CAS(ctx context.Context, namespace, key string, old, new []byte) (bool, error) {
	s.casCalls.Add(1)
	return s.Store.CAS(ctx, namespace, key, old, new)
}

type failOnceCASStore895 struct {
	state.Store
	failed   atomic.Bool
	casCalls atomic.Int32
}

func (s *failOnceCASStore895) CAS(ctx context.Context, namespace, key string, old, new []byte) (bool, error) {
	s.casCalls.Add(1)
	if s.failed.CompareAndSwap(false, true) {
		return false, nil
	}
	return s.Store.CAS(ctx, namespace, key, old, new)
}

type interleaveOwnerStore895 struct {
	state.Store
	once   sync.Once
	inject func()
}

func (s *interleaveOwnerStore895) CAS(ctx context.Context, namespace, key string, old, new []byte) (bool, error) {
	s.once.Do(s.inject)
	return s.Store.CAS(ctx, namespace, key, old, new)
}

func TestLimiterPersistentOwnershipFencing895(t *testing.T) {
	for _, backend := range quotaStateBackendsWithRedis() {
		t.Run(backend.name, func(t *testing.T) {
			store, closeStore := backend.open(t)
			defer closeStore()
			now := time.Date(2027, 1, 1, 10, 0, 0, 0, time.UTC)
			clock := func() time.Time { return now }
			cfg := Config{PerSecond: 10, Burst: 3, DailyQuota: 5}
			ctx := context.Background()

			t.Run("missing_bucket_unowned_fails_closed_without_write", func(t *testing.T) {
				ref := testRef("unowned-missing")
				wrapped := &countingQuotaStore895{Store: store}
				fence := &testFence{epoch: 5, owned: false}
				limiter, err := NewLimiter(cfg, WithClock(clock), WithState(wrapped, fence))
				if err != nil {
					t.Fatalf("NewLimiter: %v", err)
				}
				if err := limiter.Allow(ref); !errors.Is(err, ErrNotOwner) {
					t.Fatalf("missing unowned Allow = %v, want ErrNotOwner", err)
				}
				if _, err := limiter.Acquire(ctx, ref); !errors.Is(err, ErrNotOwner) {
					t.Fatalf("missing unowned Acquire = %v, want ErrNotOwner", err)
				}
				if wrapped.casCalls.Load() != 0 || wrapped.putCalls.Load() != 0 || wrapped.deleteCalls.Load() != 0 {
					t.Fatalf("unowned missing bucket performed writes: cas=%d put=%d delete=%d",
						wrapped.casCalls.Load(), wrapped.putCalls.Load(), wrapped.deleteCalls.Load())
				}
				if raw, err := store.Get(ctx, defaultPersistNamespace, limiter.persistKey(ref)); !errors.Is(err, state.ErrNotFound) {
					t.Fatalf("unowned missing bucket persisted record: raw=%q err=%v", raw, err)
				}
				stats := limiter.Stats(ref)
				if stats.DailyUsed != 0 || stats.Allowed != 0 || stats.Throttled != 0 {
					t.Fatalf("unowned missing bucket mutated stats: %+v", stats)
				}
			})

			t.Run("missing_bucket_zero_epoch_unowned_fails_closed", func(t *testing.T) {
				ref := testRef("unowned-zero-epoch")
				fence := &testFence{epoch: 0, owned: false}
				limiter, err := NewLimiter(cfg, WithClock(clock), WithState(store, fence))
				if err != nil {
					t.Fatalf("NewLimiter: %v", err)
				}
				if err := limiter.Allow(ref); !errors.Is(err, ErrNotOwner) {
					t.Fatalf("missing unowned epoch=0 Allow = %v, want ErrNotOwner", err)
				}
				if _, err := store.Get(ctx, defaultPersistNamespace, limiter.persistKey(ref)); !errors.Is(err, state.ErrNotFound) {
					t.Fatalf("unowned epoch=0 created record: err=%v", err)
				}
			})

			t.Run("missing_bucket_fenced_store_returns_not_owner", func(t *testing.T) {
				ref := testRef("fenced-store-missing")
				fence := &testFence{epoch: 3, owned: false}
				fenced := state.Fenced(store, fence)
				limiter, err := NewLimiter(cfg, WithClock(clock), WithState(fenced, fence))
				if err != nil {
					t.Fatalf("NewLimiter: %v", err)
				}
				err = limiter.Allow(ref)
				if !errors.Is(err, ErrNotOwner) {
					t.Fatalf("fenced missing Allow = %v, want ErrNotOwner (not wrapped store fencing error)", err)
				}
				if errors.Is(err, ErrQuotaStateUnavailable) {
					t.Fatalf("fenced missing Allow wrapped as unavailable: %v", err)
				}
				if raw, err := store.Get(ctx, defaultPersistNamespace, limiter.persistKey(ref)); !errors.Is(err, state.ErrNotFound) {
					t.Fatalf("fenced missing bucket persisted record: raw=%q err=%v", raw, err)
				}
			})

			t.Run("normal_update_revoked_fencing_and_stale_owner", func(t *testing.T) {
				ref := testRef("existing-fencing")
				fence := &testFence{epoch: 1, owned: true}
				l1, err := NewLimiter(cfg, WithClock(clock), WithState(store, fence))
				if err != nil {
					t.Fatalf("NewLimiter l1: %v", err)
				}
				if err := l1.Allow(ref); err != nil {
					t.Fatalf("owned Allow: %v", err)
				}
				rawBefore, err := store.Get(ctx, defaultPersistNamespace, l1.persistKey(ref))
				if err != nil {
					t.Fatalf("read created record: %v", err)
				}
				var pb persistedBucket
				if err := jsonx.Unmarshal(rawBefore, &pb); err != nil {
					t.Fatalf("decode created record: %v", err)
				}
				if pb.Epoch != 1 || pb.DailyUsed != 1 || pb.Allowed != 1 {
					t.Fatalf("created record = %+v, want epoch=1 dailyUsed=1 allowed=1", pb)
				}

				// 失租（Owned=false）对已有记录也必须返回 ErrNotOwner 且不改字节。
				fence.set(1, false)
				if err := l1.Allow(ref); !errors.Is(err, ErrNotOwner) {
					t.Fatalf("revoked existing Allow = %v, want ErrNotOwner", err)
				}
				if _, err := l1.Acquire(ctx, ref); !errors.Is(err, ErrNotOwner) {
					t.Fatalf("revoked existing Acquire = %v, want ErrNotOwner", err)
				}
				rawAfter, err := store.Get(ctx, defaultPersistNamespace, l1.persistKey(ref))
				if err != nil {
					t.Fatalf("read after revoked Allow: %v", err)
				}
				if !bytes.Equal(rawBefore, rawAfter) {
					t.Fatalf("revoked Allow changed persisted record:\nbefore=%s\nafter=%s", rawBefore, rawAfter)
				}
				fence.set(2, false)
				if err := l1.Allow(ref); !errors.Is(err, ErrNotOwner) {
					t.Fatalf("revoked higher-epoch Allow = %v, want ErrNotOwner", err)
				}

				// 新 owner 以 epoch=2 恢复并更新，记录 epoch 提升。
				fence.set(2, true)
				if err := l1.Allow(ref); err != nil {
					t.Fatalf("new owner Allow: %v", err)
				}
				rawNew, err := store.Get(ctx, defaultPersistNamespace, l1.persistKey(ref))
				if err != nil {
					t.Fatalf("read after new owner Allow: %v", err)
				}
				var pbNew persistedBucket
				if err := jsonx.Unmarshal(rawNew, &pbNew); err != nil {
					t.Fatalf("decode new record: %v", err)
				}
				if pbNew.Epoch != 2 || pbNew.DailyUsed != 2 {
					t.Fatalf("new owner record = %+v, want epoch=2 dailyUsed=2", pbNew)
				}

				// 旧 epoch 持有者（仍 Owned=true）提交必须被 ErrStaleOwner 拒绝且不改字节。
				oldFence := &testFence{epoch: 1, owned: true}
				lOld, err := NewLimiter(cfg, WithClock(clock), WithState(store, oldFence))
				if err != nil {
					t.Fatalf("NewLimiter old: %v", err)
				}
				if err := lOld.Allow(ref); !errors.Is(err, ErrStaleOwner) {
					t.Fatalf("stale owner Allow = %v, want ErrStaleOwner", err)
				}
				rawOld, err := store.Get(ctx, defaultPersistNamespace, lOld.persistKey(ref))
				if err != nil {
					t.Fatalf("read after stale Allow: %v", err)
				}
				if !bytes.Equal(rawNew, rawOld) {
					t.Fatalf("stale owner changed persisted record:\nbefore=%s\nafter=%s", rawNew, rawOld)
				}
			})

			t.Run("delete_and_restart_recovery", func(t *testing.T) {
				ref := testRef("delete-restart")
				fence1 := &testFence{epoch: 3, owned: true}
				l1, err := NewLimiter(cfg, WithClock(clock), WithState(store, fence1))
				if err != nil {
					t.Fatalf("NewLimiter l1: %v", err)
				}
				if err := l1.Allow(ref); err != nil {
					t.Fatalf("Allow before delete: %v", err)
				}
				if err := store.Delete(ctx, defaultPersistNamespace, l1.persistKey(ref)); err != nil {
					t.Fatalf("delete persisted bucket: %v", err)
				}
				fence2 := &testFence{epoch: 4, owned: true}
				l2, err := NewLimiter(cfg, WithClock(clock), WithState(store, fence2))
				if err != nil {
					t.Fatalf("NewLimiter l2: %v", err)
				}
				if err := l2.Allow(ref); err != nil {
					t.Fatalf("Allow after delete/restart: %v", err)
				}
				raw, err := store.Get(ctx, defaultPersistNamespace, l2.persistKey(ref))
				if err != nil {
					t.Fatalf("read recreated record: %v", err)
				}
				var pb persistedBucket
				if err := jsonx.Unmarshal(raw, &pb); err != nil {
					t.Fatalf("decode recreated record: %v", err)
				}
				if pb.Epoch != 4 || pb.DailyUsed != 1 {
					t.Fatalf("recreated record = %+v, want epoch=4 dailyUsed=1", pb)
				}

				// 同 owner 重启（新 Limiter 同 store/fence）延续记录。
				l3, err := NewLimiter(cfg, WithClock(clock), WithState(store, fence2))
				if err != nil {
					t.Fatalf("NewLimiter l3: %v", err)
				}
				if err := l3.Allow(ref); err != nil {
					t.Fatalf("Allow after same-owner restart: %v", err)
				}
				if got := l3.Stats(ref).DailyUsed; got != 2 {
					t.Fatalf("DailyUsed after restart = %d, want 2", got)
				}
			})

			t.Run("corrupt_schema_and_account_mismatch_fail_closed", func(t *testing.T) {
				fence := &testFence{epoch: 1, owned: true}
				base := func(schema int, account string) []byte {
					t.Helper()
					pb := persistedBucket{
						Schema: schema, Account: account, Day: now.Format("2006-01-02"),
						Tokens: 1, LastUnixNano: now.UnixNano(), Epoch: 1,
					}
					raw, err := jsonx.Marshal(pb)
					if err != nil {
						t.Fatalf("marshal fixture: %v", err)
					}
					return raw
				}
				refSchema := testRef("bad-schema")
				lSchema, err := NewLimiter(cfg, WithClock(clock), WithState(store, fence))
				if err != nil {
					t.Fatalf("NewLimiter schema: %v", err)
				}
				rawSchema := base(999, refSchema.Key())
				if err := store.Put(ctx, defaultPersistNamespace, lSchema.persistKey(refSchema), rawSchema); err != nil {
					t.Fatalf("seed schema record: %v", err)
				}
				if err := lSchema.Allow(refSchema); !errors.Is(err, ErrQuotaStateUnavailable) {
					t.Fatalf("corrupt schema Allow = %v, want ErrQuotaStateUnavailable", err)
				}
				if got, err := store.Get(ctx, defaultPersistNamespace, lSchema.persistKey(refSchema)); err != nil || !bytes.Equal(got, rawSchema) {
					t.Fatalf("corrupt schema record changed: got=%q err=%v", got, err)
				}

				refAccount := testRef("bad-account")
				lAccount, err := NewLimiter(cfg, WithClock(clock), WithState(store, fence))
				if err != nil {
					t.Fatalf("NewLimiter account: %v", err)
				}
				rawAccount := base(persistSchemaVersion, "other/account")
				if err := store.Put(ctx, defaultPersistNamespace, lAccount.persistKey(refAccount), rawAccount); err != nil {
					t.Fatalf("seed account record: %v", err)
				}
				if err := lAccount.Allow(refAccount); !errors.Is(err, ErrQuotaStateUnavailable) {
					t.Fatalf("account mismatch Allow = %v, want ErrQuotaStateUnavailable", err)
				}
				if got, err := store.Get(ctx, defaultPersistNamespace, lAccount.persistKey(refAccount)); err != nil || !bytes.Equal(got, rawAccount) {
					t.Fatalf("account mismatch record changed: got=%q err=%v", got, err)
				}
			})
		})
	}
}

func TestLimiterPersistentCancellationLeavesNoState895(t *testing.T) {
	store := state.NewMemory()
	ctx, cancel := context.WithCancel(context.Background())
	wrapped := &cancelAfterGetStore895{Store: store, cancel: cancel}
	now := time.Date(2027, 1, 1, 10, 0, 0, 0, time.UTC)
	cfg := Config{PerSecond: 10, Burst: 3, DailyQuota: 5}
	fence := &testFence{epoch: 1, owned: true}
	limiter, err := NewLimiter(cfg, WithClock(func() time.Time { return now }), WithState(wrapped, fence))
	if err != nil {
		t.Fatalf("NewLimiter: %v", err)
	}
	ref := testRef("cancel-after-get")
	if _, err := limiter.Acquire(ctx, ref); !errors.Is(err, context.Canceled) {
		t.Fatalf("Acquire with canceled-after-get ctx = %v, want context.Canceled", err)
	}
	if wrapped.casCalls.Load() != 0 {
		t.Fatalf("canceled Acquire invoked CAS %d times, want 0", wrapped.casCalls.Load())
	}
	if raw, err := store.Get(context.Background(), defaultPersistNamespace, limiter.persistKey(ref)); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("canceled Acquire persisted record: raw=%q err=%v", raw, err)
	}
	if stats := limiter.Stats(ref); stats.DailyUsed != 0 || stats.Allowed != 0 || stats.Throttled != 0 {
		t.Fatalf("canceled Acquire mutated stats: %+v", stats)
	}
}

func TestLimiterPersistentCASRetryAndStaleOwnerRace895(t *testing.T) {
	now := time.Date(2027, 1, 1, 10, 0, 0, 0, time.UTC)
	cfg := Config{PerSecond: 10, Burst: 3, DailyQuota: 5}
	ctx := context.Background()

	t.Run("same_owner_retries_cas_without_double_commit", func(t *testing.T) {
		inner := state.NewMemory()
		failStore := &failOnceCASStore895{Store: inner}
		fence := &testFence{epoch: 1, owned: true}
		limiter, err := NewLimiter(cfg, WithClock(func() time.Time { return now }), WithState(failStore, fence))
		if err != nil {
			t.Fatalf("NewLimiter: %v", err)
		}
		ref := testRef("cas-retry")
		if err := limiter.Allow(ref); err != nil {
			t.Fatalf("Allow across CAS retry: %v", err)
		}
		if got := failStore.casCalls.Load(); got != 2 {
			t.Fatalf("CAS calls = %d, want 2 (one failed compare + one commit)", got)
		}
		raw, err := inner.Get(ctx, defaultPersistNamespace, limiter.persistKey(ref))
		if err != nil {
			t.Fatalf("read persisted record: %v", err)
		}
		var pb persistedBucket
		if err := jsonx.Unmarshal(raw, &pb); err != nil {
			t.Fatalf("decode persisted record: %v", err)
		}
		if pb.Allowed != 1 || pb.DailyUsed != 1 || pb.Epoch != 1 {
			t.Fatalf("persisted record = %+v, want allowed=1 dailyUsed=1 epoch=1", pb)
		}
	})

	t.Run("stale_owner_retry_does_not_overwrite_new_epoch", func(t *testing.T) {
		inner := state.NewMemory()
		ref := testRef("stale-cas-race")
		newFence := &testFence{epoch: 2, owned: true}
		newOwner, err := NewLimiter(cfg, WithClock(func() time.Time { return now }), WithState(inner, newFence))
		if err != nil {
			t.Fatalf("NewLimiter new owner: %v", err)
		}
		interleaved := &interleaveOwnerStore895{Store: inner}
		var injectErr error
		interleaved.inject = func() {
			injectErr = newOwner.Allow(ref)
		}
		oldFence := &testFence{epoch: 1, owned: true}
		oldOwner, err := NewLimiter(cfg, WithClock(func() time.Time { return now }), WithState(interleaved, oldFence))
		if err != nil {
			t.Fatalf("NewLimiter old owner: %v", err)
		}
		err = oldOwner.Allow(ref)
		if injectErr != nil {
			t.Fatalf("injected new owner Allow: %v", injectErr)
		}
		if !errors.Is(err, ErrStaleOwner) {
			t.Fatalf("old owner Allow after new-epoch create race = %v, want ErrStaleOwner", err)
		}
		raw, err := inner.Get(ctx, defaultPersistNamespace, oldOwner.persistKey(ref))
		if err != nil {
			t.Fatalf("read winner record: %v", err)
		}
		var pb persistedBucket
		if err := jsonx.Unmarshal(raw, &pb); err != nil {
			t.Fatalf("decode winner record: %v", err)
		}
		if pb.Epoch != 2 || pb.Allowed != 1 || pb.DailyUsed != 1 {
			t.Fatalf("winner record overwritten: %+v, want epoch=2 allowed=1 dailyUsed=1", pb)
		}
	})
}

func TestLimiterPersistentDeterministicRepeatedAllow895(t *testing.T) {
	now := time.Date(2027, 1, 1, 10, 0, 0, 0, time.UTC)
	cfg := Config{PerSecond: 10, Burst: 3, DailyQuota: 5}
	run := func(t *testing.T) (AccountStats, []byte) {
		t.Helper()
		store := state.NewMemory()
		fence := &testFence{epoch: 7, owned: true}
		limiter, err := NewLimiter(cfg, WithClock(func() time.Time { return now }), WithState(store, fence))
		if err != nil {
			t.Fatalf("NewLimiter: %v", err)
		}
		ref := testRef("deterministic")
		for i := range 3 {
			if err := limiter.Allow(ref); err != nil {
				t.Fatalf("Allow #%d: %v", i, err)
			}
		}
		for i := range 2 {
			if err := limiter.Allow(ref); !errors.Is(err, ErrQuotaExceeded) {
				t.Fatalf("denied Allow #%d = %v, want ErrQuotaExceeded", i, err)
			}
		}
		stats := limiter.Stats(ref)
		raw, err := store.Get(context.Background(), defaultPersistNamespace, limiter.persistKey(ref))
		if err != nil {
			t.Fatalf("read persisted record: %v", err)
		}
		return stats, raw
	}

	stats1, raw1 := run(t)
	stats2, raw2 := run(t)
	if !reflect.DeepEqual(stats1, stats2) {
		t.Fatalf("repeated deterministic stats differ:\nfirst=%+v\nsecond=%+v", stats1, stats2)
	}
	if !bytes.Equal(raw1, raw2) {
		t.Fatalf("repeated deterministic persisted bytes differ:\nfirst=%s\nsecond=%s", raw1, raw2)
	}
	if stats1.Allowed != 3 || stats1.Throttled != 2 || stats1.DailyUsed != 3 ||
		stats1.Tokens != 0 || stats1.ByReason[ReasonRate] != 2 {
		t.Fatalf("deterministic stats = %+v, want allowed=3 throttled=2 dailyUsed=3 tokens=0 rate=2", stats1)
	}
	var pb persistedBucket
	if err := jsonx.Unmarshal(raw1, &pb); err != nil {
		t.Fatalf("decode persisted record: %v", err)
	}
	if pb.Epoch != 7 || pb.Allowed != 3 || pb.Throttled != 2 || pb.DailyUsed != 3 || pb.Tokens != 0 {
		t.Fatalf("persisted record = %+v, want epoch=7 allowed=3 throttled=2 dailyUsed=3 tokens=0", pb)
	}
}
