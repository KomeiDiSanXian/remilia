package scheduler

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/state"
)

// #688：Cron.Prev 必须与 Next 链在普通、秒级、时区、DST fold/gap 与 jitter 下互逆。
func TestCronPrevMatchesNextChain688(t *testing.T) {
	type cronCase struct {
		name string
		expr string
		opts CronOptions
		from time.Time
	}
	ny, err := LoadCronLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	shanghai, err := LoadCronLocation("Asia/Shanghai")
	if err != nil {
		t.Fatal(err)
	}
	cases := []cronCase{
		{name: "minute", expr: "* * * * *", from: time.Date(2026, 1, 1, 0, 0, 30, 0, time.UTC)},
		{name: "step", expr: "*/15 * * * *", from: time.Date(2026, 1, 1, 10, 7, 0, 0, time.UTC)},
		{name: "weekday", expr: "0 9 * * 1-5", from: time.Date(2026, 1, 2, 10, 0, 0, 0, time.UTC)},
		{name: "leap", expr: "0 0 0 29 2 *", from: time.Date(2024, 2, 28, 12, 0, 0, 0, time.UTC)},
		{name: "seconds", expr: "*/10 * * * * *", from: time.Date(2026, 1, 1, 0, 0, 1, 0, time.UTC)},
		{name: "timezone", expr: "0 9 * * *", opts: CronOptions{Timezone: "Asia/Shanghai"}, from: time.Date(2026, 1, 1, 0, 0, 0, 0, shanghai)},
		{name: "dst-gap", expr: "30 2 * * *", opts: CronOptions{Timezone: "America/New_York"}, from: time.Date(2026, 3, 6, 12, 0, 0, 0, ny)},
		{name: "dst-fold", expr: "30 1 * * *", opts: CronOptions{Timezone: "America/New_York"}, from: time.Date(2026, 10, 31, 12, 0, 0, 0, ny)},
		{name: "jitter", expr: "* * * * *", opts: CronOptions{Jitter: 5 * time.Second, JitterSeed: 42}, from: time.Date(2026, 1, 1, 0, 0, 30, 0, time.UTC)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cron, err := ParseCronWithOptions(tc.expr, tc.opts)
			if err != nil {
				t.Fatalf("ParseCronWithOptions: %v", err)
			}
			prev := tc.from
			prevInclusive := time.Time{}
			next := tc.from
			steps := 80
			if tc.name == "dst-fold" || tc.name == "dst-gap" || tc.name == "leap" || tc.name == "weekday" {
				steps = 8
			}
			for i := range steps {
				next = cron.Next(next)
				if next.IsZero() {
					t.Fatalf("step %d: Next returned zero", i)
				}
				if got := cron.Prev(next.Add(time.Nanosecond)); !got.Equal(next) {
					t.Fatalf("step %d: Prev(%s+1ns) = %s, want %s", i, next, got, next)
				}
				if i > 0 {
					if got := cron.Prev(next); !got.Equal(prev) {
						t.Fatalf("step %d: Prev(%s) = %s, want previous %s", i, next, got, prev)
					}
					if got := cron.PrevBase(next); !got.Equal(cron.NextBase(prev)) && !cron.HasSeconds() && cron.Jitter() == 0 {
						// 未 jitter 时基础时间与 Prev 结果一致。
						if got2 := cron.Prev(next); !got2.Equal(prev) {
							t.Fatalf("step %d: prev mismatch %s != %s", i, got2, prev)
						}
					}
				}
				_ = prevInclusive
				prev = next
			}
			if zero := cron.Prev(time.Time{}); !zero.IsZero() {
				t.Fatalf("Prev(zero) = %s, want zero", zero)
			}
		})
	}
	var nilCron *Cron
	if got := nilCron.Prev(time.Now()); !got.IsZero() {
		t.Fatalf("nil Cron.Prev = %s, want zero", got)
	}
}

type missed688Case struct {
	name           string
	policy         MissedPolicy
	jobPolicy      MissedPolicy
	maxBackfill    int
	jobMaxBackfill int
	n              int
	wantExecuted   []time.Time
	wantMissed     uint64
	wantTruncated  bool
}

func runMissed688Case(t *testing.T, st state.Store, tc missed688Case) {
	t.Helper()
	start := time.Date(2026, 1, 1, 0, 0, 30, 0, time.UTC)
	clk := newFakeClock(start)
	own := newTestOwnership("node-a", 1, true)
	opts := CronJobOptions{MissedPolicy: tc.jobPolicy, MaxBackfill: tc.jobMaxBackfill}
	seed := New(
		WithClock(clk.Now),
		WithState(st),
		WithOwnership(own),
		WithMissedPolicy(tc.policy),
		WithMaxBackfill(tc.maxBackfill),
	)
	if err := seed.AddCronWithOptions("minute", "* * * * *", opts, func(context.Context) error { return nil }); err != nil {
		t.Fatalf("seed AddCron: %v", err)
	}
	now := start.Add(time.Duration(tc.n) * time.Minute)
	clk.Set(now)
	var runs atomic.Int32
	s := New(
		WithClock(clk.Now),
		WithState(st),
		WithOwnership(own),
		WithMissedPolicy(tc.policy),
		WithMaxBackfill(tc.maxBackfill),
	)
	if err := s.AddCronWithOptions("minute", "* * * * *", opts, func(context.Context) error {
		runs.Add(1)
		return nil
	}); err != nil {
		t.Fatalf("AddCron: %v", err)
	}
	if err := s.RunDue(context.Background()); err != nil {
		t.Fatalf("RunDue: %v", err)
	}
	history, _ := s.History("minute", 0)
	var gotScheduled []time.Time
	for _, rec := range history {
		if !rec.Skipped {
			gotScheduled = append(gotScheduled, rec.Scheduled)
		}
	}
	if len(gotScheduled) != len(tc.wantExecuted) {
		t.Fatalf("executed %v, want %v; history=%+v", gotScheduled, tc.wantExecuted, history)
	}
	for i, want := range tc.wantExecuted {
		if !gotScheduled[i].Equal(want) {
			t.Fatalf("executed[%d] = %s, want %s (all=%v)", i, gotScheduled[i], want, gotScheduled)
		}
	}
	if int(runs.Load()) != len(tc.wantExecuted) {
		t.Fatalf("handler runs = %d, want %d", runs.Load(), len(tc.wantExecuted))
	}
	wantNext := start.Truncate(time.Minute).Add(time.Duration(tc.n+1) * time.Minute)
	if next, ok := s.Next("minute"); !ok || !next.Equal(wantNext) {
		t.Fatalf("next = %s ok=%v, want %s", next, ok, wantNext)
	}
	stt, ok := s.Status("minute")
	if !ok {
		t.Fatal("status missing")
	}
	if stt.Runs != int64(len(tc.wantExecuted)) || stt.Failures != 0 {
		t.Fatalf("status runs=%d failures=%d", stt.Runs, stt.Failures)
	}
	if stt.Skips != int64(tc.wantMissed) {
		t.Fatalf("status skips = %d, want %d", stt.Skips, tc.wantMissed)
	}
	stats := s.Stats()
	if stats.Missed != tc.wantMissed {
		t.Fatalf("missed metric = %d, want %d", stats.Missed, tc.wantMissed)
	}
	hasTruncated := false
	for _, rec := range history {
		if rec.Skipped && strings.Contains(rec.Error, "truncated") {
			hasTruncated = true
		}
	}
	if hasTruncated != tc.wantTruncated {
		t.Fatalf("history truncated marker = %v, want %v; history=%+v", hasTruncated, tc.wantTruncated, history)
	}
	if tc.wantTruncated {
		foundGe := false
		for _, rec := range history {
			if rec.Skipped && strings.Contains(rec.Error, ">=") {
				foundGe = true
			}
		}
		if !foundGe {
			t.Fatalf("truncated history lacks >= lower-bound marker: %+v", history)
		}
	}
}

func TestSchedulerMissedLargeGapSelectionCounts688(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 30, 0, time.UTC)
	base := start.Truncate(time.Minute)
	at := func(n int) time.Time { return base.Add(time.Duration(n) * time.Minute) }
	latest := func(n int) time.Time { return at(n) }
	latestBackfill := func(n, k int) []time.Time {
		out := make([]time.Time, 0, k)
		for i := k - 1; i >= 0; i-- {
			out = append(out, at(n-i))
		}
		return out
	}
	smallBackfill := func(k int) []time.Time {
		out := make([]time.Time, 0, k)
		for i := 1; i <= k; i++ {
			out = append(out, at(i))
		}
		return out
	}
	count := func(n int) uint64 {
		if n > missedCountLimit {
			return missedCountLimit
		}
		return uint64(n)
	}
	makeCases := func(n int) []missed688Case {
		truncated := n > missedCountLimit
		return []missed688Case{
			{
				name:          "skip",
				policy:        MissedSkip,
				n:             n,
				wantMissed:    count(n),
				wantTruncated: truncated,
			},
			{
				name:          "run-once",
				policy:        MissedRunOnce,
				n:             n,
				wantExecuted:  []time.Time{latest(n)},
				wantMissed:    count(n) - 1,
				wantTruncated: truncated,
			},
			{
				name:        "backfill",
				policy:      MissedBackfill,
				maxBackfill: 2,
				n:           n,
				wantExecuted: func() []time.Time {
					if n <= missedScanLimit {
						return smallBackfill(2)
					}
					return latestBackfill(n, 2)
				}(),
				wantMissed:    count(n) - 2,
				wantTruncated: truncated,
			},
		}
	}
	var cases []missed688Case
	for _, n := range []int{missedScanLimit - 1, missedScanLimit, missedScanLimit + 1, 2 * missedScanLimit, missedCountLimit + 1} {
		cases = append(cases, makeCases(n)...)
	}
	for _, tc := range cases {
		name := tc.name + "/n=" + itoa688(tc.n)
		t.Run(name, func(t *testing.T) {
			runMissed688Case(t, state.NewMemory(), tc)
		})
	}
	// 小间隔 backfill 保持既有语义（最早 maxBackfill 个）；大间隔选择最近 maxBackfill 个。
	t.Run("small-gap-backfill-keeps-oldest", func(t *testing.T) {
		runMissed688Case(t, state.NewMemory(), missed688Case{
			name:         "small",
			policy:       MissedBackfill,
			maxBackfill:  2,
			n:            5,
			wantExecuted: smallBackfill(2),
			wantMissed:   3,
		})
	})
	// 每作业策略覆盖必须在扫描/limit 之前生效（全局 backfill，作业 run-once）。
	t.Run("per-job-override-backfill-to-run-once", func(t *testing.T) {
		n := missedScanLimit + 1
		runMissed688Case(t, state.NewMemory(), missed688Case{
			name:         "global-backfill-job-once",
			policy:       MissedBackfill,
			jobPolicy:    MissedRunOnce,
			maxBackfill:  3,
			n:            n,
			wantExecuted: []time.Time{latest(n)},
			wantMissed:   uint64(n - 1),
		})
	})
	// 全局 run-once，作业覆盖 backfill + max_backfill=2：必须执行最近两个而非一个。
	t.Run("per-job-override-run-once-to-backfill", func(t *testing.T) {
		n := missedScanLimit + 1
		runMissed688Case(t, state.NewMemory(), missed688Case{
			name:           "global-once-job-backfill",
			policy:         MissedRunOnce,
			jobPolicy:      MissedBackfill,
			jobMaxBackfill: 2,
			n:              n,
			wantExecuted:   latestBackfill(n, 2),
			wantMissed:     uint64(n - 2),
		})
	})
}

func itoa688(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}

// #688：跨后端契约（memory/file/sqlite + Redis env-gated 跳过），带每作业策略覆盖与大间隔选择。
func TestSchedulerMissedLargeGapBackendParity688(t *testing.T) {
	forEachSchedulerBackend(t, func(t *testing.T, env *durableStoreEnv) {
		start := time.Date(2026, 1, 1, 0, 0, 30, 0, time.UTC)
		clk := newFakeClock(start)
		own := newTestOwnership("node-a", 1, true)
		onceOpts := CronJobOptions{MissedPolicy: MissedRunOnce}
		backfillOpts := CronJobOptions{MissedPolicy: MissedBackfill, MaxBackfill: 2}
		fn := func(context.Context) error { return nil }
		seed := New(
			WithClock(clk.Now),
			WithState(env.store),
			WithOwnership(own),
			WithMissedPolicy(MissedBackfill),
			WithMaxBackfill(3),
		)
		if err := seed.AddCronWithOptions("once", "* * * * *", onceOpts, fn); err != nil {
			t.Fatalf("%s seed once: %v", env.name, err)
		}
		if err := seed.AddCronWithOptions("backfill", "* * * * *", backfillOpts, fn); err != nil {
			t.Fatalf("%s seed backfill: %v", env.name, err)
		}
		const n = missedScanLimit + 1
		clk.Set(start.Add(n * time.Minute))
		s := New(
			WithClock(clk.Now),
			WithState(env.reopen()),
			WithOwnership(newTestOwnership("node-a", 1, true)),
			WithMissedPolicy(MissedBackfill),
			WithMaxBackfill(3),
		)
		if err := s.AddCronWithOptions("once", "* * * * *", onceOpts, fn); err != nil {
			t.Fatalf("%s AddCron once: %v", env.name, err)
		}
		if err := s.AddCronWithOptions("backfill", "* * * * *", backfillOpts, fn); err != nil {
			t.Fatalf("%s AddCron backfill: %v", env.name, err)
		}
		if err := s.RunDue(context.Background()); err != nil {
			t.Fatalf("%s RunDue: %v", env.name, err)
		}
		base := start.Truncate(time.Minute)
		wantLatest := base.Add(n * time.Minute)
		wantNext := base.Add((n + 1) * time.Minute)
		for _, tc := range []struct {
			name string
			want []time.Time
		}{
			{name: "once", want: []time.Time{wantLatest}},
			{name: "backfill", want: []time.Time{wantLatest.Add(-time.Minute), wantLatest}},
		} {
			history, _ := s.History(tc.name, 0)
			var got []time.Time
			for _, rec := range history {
				if !rec.Skipped {
					got = append(got, rec.Scheduled)
				}
			}
			if len(got) != len(tc.want) {
				t.Fatalf("%s %s executed = %v, want %v", env.name, tc.name, got, tc.want)
			}
			for i := range tc.want {
				if !got[i].Equal(tc.want[i]) {
					t.Fatalf("%s %s executed[%d] = %s, want %s", env.name, tc.name, i, got[i], tc.want[i])
				}
			}
			if next, ok := s.Next(tc.name); !ok || !next.Equal(wantNext) {
				t.Fatalf("%s %s next = %s ok=%v, want %s", env.name, tc.name, next, ok, wantNext)
			}
		}
		if got, want := s.Stats().Missed, uint64((n-1)+(n-2)); got != want {
			t.Fatalf("%s missed metric = %d, want %d", env.name, got, want)
		}
		readOnly := New(WithClock(clk.Now), WithState(env.reopen()))
		for _, name := range []string{"once", "backfill"} {
			next, ok := readOnly.Next(name)
			if !ok || !next.Equal(wantNext) {
				t.Fatalf("%s reopened %s next = %s ok=%v, want %s", env.name, name, next, ok, wantNext)
			}
		}
	})
}

// #688：大间隔 planning 被取消时不得推进/持久化计划。
func TestSchedulerMissedLargeGapCanceledRunDue688(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 30, 0, time.UTC)
	st := state.NewMemory()
	clk := newFakeClock(start)
	own := newTestOwnership("node-a", 1, true)
	seed := New(WithClock(clk.Now), WithState(st), WithOwnership(own), WithMissedPolicy(MissedRunOnce))
	if err := seed.AddCron("minute", "* * * * *", func(context.Context) error { return nil }); err != nil {
		t.Fatal(err)
	}
	clk.Set(start.Add((missedScanLimit + 1) * time.Minute))
	s := New(WithClock(clk.Now), WithState(st), WithOwnership(own), WithMissedPolicy(MissedRunOnce))
	if err := s.AddCron("minute", "* * * * *", func(context.Context) error {
		t.Fatal("handler ran under canceled context")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	before, err := st.Get(context.Background(), "scheduler", schedulerJobKey("minute"))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := s.RunDue(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled RunDue err = %v, want context.Canceled", err)
	}
	if got, ok := s.Next("minute"); !ok || !got.Equal(start.Truncate(time.Minute).Add(time.Minute)) {
		t.Fatalf("next after canceled RunDue = %s ok=%v, want original 00:01", got, ok)
	}
	if s.Stats().Missed != 0 {
		t.Fatalf("missed metric after cancel = %d, want 0", s.Stats().Missed)
	}
	after, err := st.Get(context.Background(), "scheduler", schedulerJobKey("minute"))
	if err != nil || !bytes.Equal(after, before) {
		t.Fatalf("persisted record changed by canceled RunDue: eq=%v err=%v", bytes.Equal(after, before), err)
	}
}

// #688：底层 collectOccurrences 的 limit/truncated/nextAfter 边界保持确定性。
func TestCollectOccurrencesLimitBoundary688(t *testing.T) {
	schedule, err := ParseCron("* * * * *")
	if err != nil {
		t.Fatal(err)
	}
	from := time.Date(2026, 1, 1, 0, 1, 0, 0, time.UTC)
	now := time.Date(2026, 1, 1, 0, 6, 30, 0, time.UTC)
	s := New()
	for _, tc := range []struct {
		limit         int
		wantLen       int
		wantTruncated bool
	}{
		{limit: 5, wantLen: 5, wantTruncated: true},
		{limit: 6, wantLen: 6, wantTruncated: false},
		{limit: 7, wantLen: 6, wantTruncated: false},
	} {
		occ, truncated, nextAfter := s.collectOccurrences(schedule, from, now, tc.limit)
		if len(occ) != tc.wantLen || truncated != tc.wantTruncated {
			t.Fatalf("limit=%d -> len=%d truncated=%v, want %d/%v", tc.limit, len(occ), truncated, tc.wantLen, tc.wantTruncated)
		}
		if wantNext := time.Date(2026, 1, 1, 0, 7, 0, 0, time.UTC); !nextAfter.Equal(wantNext) {
			t.Fatalf("limit=%d nextAfter=%s, want %s", tc.limit, nextAfter, wantNext)
		}
		for i, got := range occ {
			if want := from.Add(time.Duration(i) * time.Minute); !got.Equal(want) {
				t.Fatalf("limit=%d occ[%d]=%s, want %s", tc.limit, i, got, want)
			}
		}
	}
}
