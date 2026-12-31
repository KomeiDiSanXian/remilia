package scheduler

import (
	"strings"
	"testing"
	"time"
)

func TestCronSecondsFieldAndDescriptors(t *testing.T) {
	cases := []struct {
		expr string
		from time.Time
		want time.Time
	}{
		{
			expr: "*/10 * * * * *",
			from: time.Date(2026, 1, 1, 0, 0, 1, 0, time.UTC),
			want: time.Date(2026, 1, 1, 0, 0, 10, 0, time.UTC),
		},
		{
			expr: "5 30 12 * * *",
			from: time.Date(2026, 1, 1, 12, 30, 4, 0, time.UTC),
			want: time.Date(2026, 1, 1, 12, 30, 5, 0, time.UTC),
		},
		{
			expr: "@daily",
			from: time.Date(2026, 1, 1, 0, 0, 1, 0, time.UTC),
			want: time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC),
		},
		{
			expr: "@hourly",
			from: time.Date(2026, 1, 1, 12, 30, 0, 0, time.UTC),
			want: time.Date(2026, 1, 1, 13, 0, 0, 0, time.UTC),
		},
		{
			expr: "@weekly",
			from: time.Date(2026, 1, 1, 0, 0, 1, 0, time.UTC), // Thursday
			want: time.Date(2026, 1, 4, 0, 0, 0, 0, time.UTC), // Sunday
		},
		{
			expr: "@monthly",
			from: time.Date(2026, 1, 15, 0, 0, 0, 0, time.UTC),
			want: time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC),
		},
		{
			expr: "@yearly",
			from: time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC),
			want: time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC),
		},
	}
	for _, tc := range cases {
		cron, err := ParseCron(tc.expr)
		if err != nil {
			t.Fatalf("ParseCron(%q): %v", tc.expr, err)
		}
		if got := cron.Next(tc.from); !got.Equal(tc.want) || got.Location() != tc.want.Location() {
			t.Fatalf("%s Next(%s) = %s, want %s", tc.expr, tc.from, got, tc.want)
		}
	}
	cron, err := ParseCron("@daily")
	if err != nil {
		t.Fatal(err)
	}
	if !cron.HasSeconds() || cron.Expression() != "@daily" {
		t.Fatalf("descriptor metadata = seconds:%v expr:%q", cron.HasSeconds(), cron.Expression())
	}
}

func TestCronTimezoneIANA(t *testing.T) {
	shanghai, err := LoadCronLocation("Asia/Shanghai")
	if err != nil {
		t.Fatalf("LoadCronLocation: %v", err)
	}
	cron, err := ParseCronWithOptions("0 9 * * *", CronOptions{Timezone: "Asia/Shanghai"})
	if err != nil {
		t.Fatal(err)
	}
	if cron.Timezone() != "Asia/Shanghai" {
		t.Fatalf("timezone = %q", cron.Timezone())
	}
	from := time.Date(2026, 1, 1, 0, 30, 0, 0, time.UTC) // 08:30 CST
	got := cron.Next(from)
	want := time.Date(2026, 1, 1, 9, 0, 0, 0, shanghai)
	if !got.Equal(want) || got.Location().String() != "Asia/Shanghai" {
		t.Fatalf("Next = %s (%v), want %s", got, got.Location(), want)
	}

	prefixed, err := ParseCron("CRON_TZ=America/New_York 0 9 * * *")
	if err != nil {
		t.Fatalf("ParseCron prefix: %v", err)
	}
	if prefixed.Timezone() != "America/New_York" {
		t.Fatalf("prefix timezone = %q", prefixed.Timezone())
	}
	explicitOverride, err := ParseCronWithOptions("TZ=Asia/Tokyo 0 9 * * *", CronOptions{Timezone: "UTC"})
	if err != nil {
		t.Fatalf("ParseCron override: %v", err)
	}
	if explicitOverride.Timezone() != "Asia/Tokyo" {
		t.Fatalf("explicit timezone = %q, want Asia/Tokyo", explicitOverride.Timezone())
	}
}

func TestCronRejectsInvalidTimezoneAndJitter(t *testing.T) {
	if _, err := ParseCronWithOptions("* * * * *", CronOptions{Timezone: "Mars/Olympus"}); err == nil || !strings.Contains(err.Error(), "timezone") {
		t.Fatalf("invalid timezone error = %v", err)
	}
	if _, err := ParseCron("CRON_TZ=Not/AZone * * * * *"); err == nil || !strings.Contains(err.Error(), "timezone") {
		t.Fatalf("invalid prefix timezone error = %v", err)
	}
	if _, err := ParseCronWithOptions("* * * * *", CronOptions{Jitter: -time.Second}); err == nil || !strings.Contains(err.Error(), "jitter") {
		t.Fatalf("negative jitter error = %v", err)
	}
	if _, err := ParseCronWithOptions("* * * * *", CronOptions{Jitter: MaxCronJitter + time.Second}); err == nil || !strings.Contains(err.Error(), "jitter") {
		t.Fatalf("oversized jitter error = %v", err)
	}
	if _, err := ParseCron("@nope"); err == nil || !strings.Contains(err.Error(), "descriptor") {
		t.Fatalf("unknown descriptor error = %v", err)
	}
	if _, err := ParseCron("@daily extra"); err == nil || !strings.Contains(err.Error(), "descriptor") {
		t.Fatalf("trailing descriptor fields error = %v", err)
	}
}

func TestCronJitterDeterministicBounded(t *testing.T) {
	from := time.Date(2026, 1, 1, 0, 0, 1, 0, time.UTC)
	opts := CronOptions{Jitter: 5 * time.Second, JitterSeed: 42}
	a, err := ParseCronWithOptions("* * * * *", opts)
	if err != nil {
		t.Fatal(err)
	}
	b, err := ParseCronWithOptions("* * * * *", opts)
	if err != nil {
		t.Fatal(err)
	}
	first := a.Next(from)
	if !first.After(from) {
		t.Fatalf("jittered Next = %s, must be strictly after %s", first, from)
	}
	if base := a.NextBase(from); !base.Equal(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("NextBase = %s, want 00:00 (base of earliest jittered trigger after %s)", base, from)
	}
	if !first.Equal(a.NextBase(from).Add(a.jitterOffset(a.NextBase(from)))) {
		t.Fatalf("Next = %s does not equal NextBase + jitter offset", first)
	}
	if first.Before(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)) || first.After(time.Date(2026, 1, 1, 0, 0, 5, 0, time.UTC)) {
		t.Fatalf("jittered Next = %s out of bounds", first)
	}
	if second := b.Next(from); !second.Equal(first) {
		t.Fatalf("jitter not deterministic: %s != %s", second, first)
	}
	otherSeed, err := ParseCronWithOptions("* * * * *", CronOptions{Jitter: 5 * time.Second, JitterSeed: 43})
	if err != nil {
		t.Fatal(err)
	}
	_ = otherSeed.Next(from)
	// 不同触发点的确定性序列既验证范围与可重复性，也必须真的注入偏移
	// （否则确定性抖动实现被删除时测试仍会通过，形成假信心）。
	nonzero := 0
	for i := range 20 {
		at := from.Add(time.Duration(i) * time.Minute)
		got := a.Next(at)
		base := a.NextBase(at)
		if got.Before(base) || got.After(base.Add(5*time.Second)) {
			t.Fatalf("jitter at %s = %s out of [%s,%s]", at, got, base, base.Add(5*time.Second))
		}
		if !got.Equal(base) {
			nonzero++
		}
		if !b.Next(at).Equal(got) {
			t.Fatalf("jitter nondeterministic at %s", at)
		}
	}
	if nonzero == 0 {
		t.Fatal("jitter produced no non-zero offset over 20 samples")
	}
	noJitter, err := ParseCron("* * * * *")
	if err != nil {
		t.Fatal(err)
	}
	if got := noJitter.Next(from); !got.Equal(noJitter.NextBase(from)) {
		t.Fatalf("zero jitter changed Next: %s", got)
	}
}

func TestCronDSTGapAndFoldDeterministic(t *testing.T) {
	ny, err := LoadCronLocation("America/New_York")
	if err != nil {
		t.Fatalf("America/New_York: %v", err)
	}
	// 2026-03-08 02:30 不存在（gap）：跳过，不在跳变后补跑。
	gapCron, err := ParseCronWithOptions("30 2 * * *", CronOptions{Timezone: "America/New_York"})
	if err != nil {
		t.Fatal(err)
	}
	from := time.Date(2026, 3, 7, 12, 0, 0, 0, ny)
	gapNext := gapCron.Next(from)
	wantGap := time.Date(2026, 3, 9, 2, 30, 0, 0, ny)
	if !gapNext.Equal(wantGap) {
		t.Fatalf("gap Next = %s, want %s", gapNext, wantGap)
	}
	if gapNext.In(ny).Hour() != 2 || gapNext.In(ny).Minute() != 30 {
		t.Fatalf("gap Next local = %s", gapNext.In(ny))
	}

	// 2026-11-01 01:30 重复（fold）：两个绝对时刻各触发一次。
	foldCron, err := ParseCronWithOptions("30 1 * * *", CronOptions{Timezone: "America/New_York"})
	if err != nil {
		t.Fatal(err)
	}
	beforeFold := time.Date(2026, 10, 31, 12, 0, 0, 0, ny)
	firstFold := foldCron.Next(beforeFold)
	firstWant := time.Date(2026, 11, 1, 1, 30, 0, 0, ny) // Go time.Date 选择较早/夏令时偏移
	// 显式比较绝对 UTC：05:30Z 与 06:30Z。
	if !firstFold.Equal(firstWant) && firstFold.UTC().Format(time.RFC3339) != "2026-11-01T05:30:00Z" {
		t.Fatalf("first fold = %s (%s)", firstFold, firstFold.UTC())
	}
	if got := firstFold.UTC().Format(time.RFC3339); got != "2026-11-01T05:30:00Z" {
		t.Fatalf("first fold UTC = %s, want 2026-11-01T05:30:00Z", got)
	}
	secondFold := foldCron.Next(firstFold)
	if got := secondFold.UTC().Format(time.RFC3339); got != "2026-11-01T06:30:00Z" {
		t.Fatalf("second fold UTC = %s, want 2026-11-01T06:30:00Z", got)
	}
	if got := foldCron.Next(secondFold).UTC().Format(time.RFC3339); got != "2026-11-02T06:30:00Z" {
		t.Fatalf("next day fold UTC = %s, want 2026-11-02T06:30:00Z", got)
	}
	// 同一输入重复计算字节级一致。
	if again := foldCron.Next(beforeFold); !again.Equal(firstFold) {
		t.Fatalf("fold not deterministic: %s != %s", again, firstFold)
	}
}

func TestCronLeapAndSecondBoundary(t *testing.T) {
	cron, err := ParseCron("0 0 0 29 2 *")
	if err != nil {
		t.Fatal(err)
	}
	from := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	want := time.Date(2028, 2, 29, 0, 0, 0, 0, time.UTC)
	if got := cron.Next(from); !got.Equal(want) {
		t.Fatalf("leap Next = %s, want %s", got, want)
	}
	// 秒级表达式在整点边界严格递增。
	sec, err := ParseCron("* * * * * *")
	if err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, 12, 31, 23, 59, 59, 0, time.UTC)
	if got := sec.Next(base); !got.Equal(time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("second boundary Next = %s", got)
	}
}
