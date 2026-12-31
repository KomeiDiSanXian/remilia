package scheduler

import (
	"testing"
	"time"
)

// #892 回归测试：cron Next 必须返回严格晚于 after 的最早 jitter 后触发时间
// （不是只抖动单个 nextBase），即使 jitter 超过调度间隔；NextBase/PrevBase/Prev
// 在 jitter 重排、秒级精度、时区与 DST 场景下必须与 Next 保持一致。

func expectedNextJittered892(t *testing.T, c *Cron, after time.Time) (time.Time, time.Time) {
	t.Helper()
	loc := c.loc
	if loc == nil {
		loc = after.Location()
		if loc == nil {
			loc = time.UTC
		}
	}
	firstBase := c.nextBase(after, loc)
	if firstBase.IsZero() {
		return time.Time{}, time.Time{}
	}
	// 超过 firstBase+Jitter 的基础点满足 trigger >= base > firstBase+Jitter
	// >= trigger(firstBase)，不可能成为更早的未来触发点。
	limit := firstBase.Add(c.jitter)
	var best, bestBase time.Time
	for b := c.nextBase(after.Add(-c.jitter), loc); !b.IsZero(); b = c.nextBase(b, loc) {
		if b.After(limit) {
			break
		}
		cand := b.Add(c.jitterOffset(b))
		if !cand.After(after) {
			continue
		}
		if best.IsZero() || cand.Before(best) || (cand.Equal(best) && b.After(bestBase)) {
			best = cand
			bestBase = b
		}
	}
	if best.IsZero() {
		return time.Time{}, time.Time{}
	}
	return best.In(loc), bestBase.In(loc)
}

func assertJitterConsistency892(t *testing.T, label string, c *Cron, after time.Time) time.Time {
	t.Helper()
	next := c.Next(after)
	if next.IsZero() || !next.After(after) {
		t.Fatalf("%s Next(%s) = %s, want strictly after", label, after, next)
	}
	base := c.NextBase(after)
	if base.IsZero() {
		t.Fatalf("%s NextBase(%s) = zero", label, after)
	}
	if wantNext, wantBase := expectedNextJittered892(t, c, after); !next.Equal(wantNext) || !base.Equal(wantBase) {
		t.Fatalf("%s Next(%s)=(%s,%s), want earliest=(%s,%s)", label, after, next, base, wantNext, wantBase)
	}
	if got := base.Add(c.jitterOffset(base)); !got.Equal(next) {
		t.Fatalf("%s NextBase offset = %s, want Next %s", label, got, next)
	}
	if next.Before(base) || next.After(base.Add(c.jitter)) {
		t.Fatalf("%s Next=%s out of [%s, %s]", label, next, base, base.Add(c.jitter))
	}
	open := c.Prev(next.Add(time.Nanosecond))
	if !open.Equal(next) {
		t.Fatalf("%s Prev(%s+1ns) = %s, want %s", label, next, open, next)
	}
	openBase := c.PrevBase(next.Add(time.Nanosecond))
	if openBase.IsZero() || !openBase.Add(c.jitterOffset(openBase)).Equal(next) {
		t.Fatalf("%s PrevBase(%s+1ns) = %s inconsistent with %s", label, next, openBase, next)
	}
	prev := c.Prev(next)
	if !prev.IsZero() {
		if !prev.Before(next) {
			t.Fatalf("%s Prev(%s) = %s, want strictly before", label, next, prev)
		}
		if got := c.Next(prev); !got.Equal(next) {
			t.Fatalf("%s Next(Prev(%s)) = %s, want %s", label, next, got, next)
		}
		if got := c.NextBase(prev); !got.Equal(base) {
			t.Fatalf("%s NextBase(Prev(%s)) = %s, want base %s", label, next, got, base)
		}
		prevBase := c.PrevBase(next)
		if prevBase.IsZero() || !prevBase.Add(c.jitterOffset(prevBase)).Equal(prev) {
			t.Fatalf("%s PrevBase(%s) = %s inconsistent with Prev %s", label, next, prevBase, prev)
		}
	}
	return next
}

func TestCronNextEarliestJitteredTriggerAndPrevConsistency892(t *testing.T) {
	ny, err := LoadCronLocation("America/New_York")
	if err != nil {
		t.Fatalf("LoadCronLocation: %v", err)
	}
	cases := []struct {
		name  string
		expr  string
		opts  CronOptions
		after time.Time
	}{
		{
			name:  "probe-minute-2m",
			expr:  "* * * * *",
			opts:  CronOptions{Jitter: 2 * time.Minute, JitterSeed: 2},
			after: time.Date(2026, 1, 1, 0, 0, 30, 0, time.UTC),
		},
		{
			name:  "jitter-equals-cadence",
			expr:  "* * * * *",
			opts:  CronOptions{Jitter: time.Minute, JitterSeed: 7},
			after: time.Date(2026, 1, 1, 0, 0, 30, 0, time.UTC),
		},
		{
			name:  "jitter-multiple-cadence",
			expr:  "* * * * *",
			opts:  CronOptions{Jitter: 3 * time.Minute, JitterSeed: 11},
			after: time.Date(2026, 1, 1, 0, 0, 30, 0, time.UTC),
		},
		{
			name:  "seconds-jitter",
			expr:  "*/10 * * * * *",
			opts:  CronOptions{Jitter: 25 * time.Second, JitterSeed: 5},
			after: time.Date(2026, 1, 1, 0, 0, 1, 0, time.UTC),
		},
		{
			name:  "timezone-jitter",
			expr:  "0 9 * * *",
			opts:  CronOptions{Timezone: "Asia/Shanghai", Jitter: 90 * time.Minute, JitterSeed: 9},
			after: time.Date(2026, 1, 1, 0, 30, 0, 0, time.UTC),
		},
		{
			name:  "dst-fold-jitter",
			expr:  "30 1 * * *",
			opts:  CronOptions{Timezone: "America/New_York", Jitter: 40 * time.Minute, JitterSeed: 3},
			after: time.Date(2026, 11, 1, 5, 0, 0, 0, ny),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cron, err := ParseCronWithOptions(tc.expr, tc.opts)
			if err != nil {
				t.Fatalf("ParseCronWithOptions: %v", err)
			}
			after := tc.after
			for i := range 8 {
				next := assertJitterConsistency892(t, tc.name+" step "+itoa892(i), cron, after)
				if !next.After(after) {
					t.Fatalf("step %d not strictly increasing: %s <= %s", i, next, after)
				}
				after = next
			}
		})
	}
}

func TestCronNextProbeTriggerOrder892(t *testing.T) {
	cron, err := ParseCronWithOptions("* * * * *", CronOptions{Jitter: 2 * time.Minute, JitterSeed: 2})
	if err != nil {
		t.Fatalf("ParseCronWithOptions: %v", err)
	}
	after := time.Date(2026, 1, 1, 0, 0, 30, 0, time.UTC)
	base2 := time.Date(2026, 1, 1, 0, 2, 0, 0, time.UTC)
	base1 := time.Date(2026, 1, 1, 0, 1, 0, 0, time.UTC)
	want1 := base2.Add(cron.jitterOffset(base2))
	want2 := base1.Add(cron.jitterOffset(base1))
	if want1.Second() != 32 || want2.Second() != 47 {
		t.Fatalf("probe seed offsets changed: first=%s second=%s (want seconds 32 and 47)", want1, want2)
	}

	got1 := cron.Next(after)
	if !got1.Equal(want1) {
		t.Fatalf("Next(%s) = %s, want earliest 00:02 base trigger %s (not 00:01 base %s)", after, got1, want1, want2)
	}
	if base := cron.NextBase(after); !base.Equal(base2) {
		t.Fatalf("NextBase(%s) = %s, want base %s", after, base, base2)
	}
	got2 := cron.Next(got1)
	if !got2.Equal(want2) {
		t.Fatalf("Next(%s) = %s, want reordered earlier-base trigger %s", got1, got2, want2)
	}
	if base := cron.NextBase(got1); !base.Equal(base1) {
		t.Fatalf("NextBase(%s) = %s, want base %s", got1, base, base1)
	}
	if prev := cron.Prev(got2); !prev.Equal(got1) {
		t.Fatalf("Prev(%s) = %s, want %s", got2, prev, got1)
	}
	if prevBase := cron.PrevBase(got2); !prevBase.Equal(base2) {
		t.Fatalf("PrevBase(%s) = %s, want %s", got2, prevBase, base2)
	}
	if prev := cron.Prev(got1); !prev.Equal(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).Add(cron.jitterOffset(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)))) {
		t.Fatalf("Prev(%s) = %s, want earliest trigger from base 00:00", got1, prev)
	}
	if NoJitter, err := ParseCron("* * * * *"); err != nil {
		t.Fatal(err)
	} else if got := NoJitter.Next(after); !got.Equal(NoJitter.NextBase(after)) || !got.Equal(time.Date(2026, 1, 1, 0, 1, 0, 0, time.UTC)) {
		t.Fatalf("zero-jitter Next/NextBase = %s/%s, want 00:01", got, NoJitter.NextBase(after))
	}
}

func itoa892(n int) string {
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
