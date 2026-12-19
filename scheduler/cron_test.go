package scheduler

import (
	"strings"
	"testing"
	"time"
)

func TestCronNext(t *testing.T) {
	loc := time.UTC
	tz := time.FixedZone("UTC+8", 8*3600)
	cases := []struct {
		name string
		expr string
		from time.Time
		want time.Time
	}{
		{
			name: "every minute",
			expr: "* * * * *",
			from: time.Date(2026, 1, 1, 0, 0, 30, 0, loc),
			want: time.Date(2026, 1, 1, 0, 1, 0, 0, loc),
		},
		{
			name: "step minutes",
			expr: "*/15 * * * *",
			from: time.Date(2026, 1, 1, 10, 7, 0, 0, loc),
			want: time.Date(2026, 1, 1, 10, 15, 0, 0, loc),
		},
		{
			name: "start offset step",
			expr: "5/15 * * * *",
			from: time.Date(2026, 1, 1, 0, 5, 0, 0, loc),
			want: time.Date(2026, 1, 1, 0, 20, 0, 0, loc),
		},
		{
			name: "weekdays",
			expr: "0 9 * * 1-5",
			from: time.Date(2026, 1, 2, 10, 0, 0, 0, loc), // Friday
			want: time.Date(2026, 1, 5, 9, 0, 0, 0, loc),  // Monday
		},
		{
			name: "sunday zero",
			expr: "0 0 * * 0",
			from: time.Date(2026, 1, 1, 0, 0, 0, 0, loc),
			want: time.Date(2026, 1, 4, 0, 0, 0, 0, loc),
		},
		{
			name: "sunday seven",
			expr: "0 0 * * 7",
			from: time.Date(2026, 1, 1, 0, 0, 0, 0, loc),
			want: time.Date(2026, 1, 4, 0, 0, 0, 0, loc),
		},
		{
			name: "leap day",
			expr: "0 0 29 2 *",
			from: time.Date(2024, 2, 28, 12, 0, 0, 0, loc),
			want: time.Date(2024, 2, 29, 0, 0, 0, 0, loc),
		},
		{
			name: "next leap day",
			expr: "0 0 29 2 *",
			from: time.Date(2024, 2, 29, 0, 0, 0, 0, loc),
			want: time.Date(2028, 2, 29, 0, 0, 0, 0, loc),
		},
		{
			name: "day 31 skips short month",
			expr: "0 0 31 * *",
			from: time.Date(2026, 4, 1, 0, 0, 0, 0, loc),
			want: time.Date(2026, 5, 31, 0, 0, 0, 0, loc),
		},
		{
			name: "same minute is excluded",
			expr: "59 23 31 12 *",
			from: time.Date(2026, 12, 31, 23, 59, 0, 0, loc),
			want: time.Date(2027, 12, 31, 23, 59, 0, 0, loc),
		},
		{
			name: "year boundary",
			expr: "59 23 31 12 *",
			from: time.Date(2026, 12, 31, 23, 58, 0, 0, loc),
			want: time.Date(2026, 12, 31, 23, 59, 0, 0, loc),
		},
		{
			name: "day and weekday use or semantics",
			expr: "0 0 1 * 1",
			from: time.Date(2026, 1, 2, 0, 0, 0, 0, loc),
			want: time.Date(2026, 1, 5, 0, 0, 0, 0, loc), // Monday
		},
		{
			name: "day or weekday picks first of month",
			expr: "0 0 1 * 1",
			from: time.Date(2026, 1, 26, 0, 0, 0, 0, loc), // Monday
			want: time.Date(2026, 2, 1, 0, 0, 0, 0, loc),
		},
		{
			name: "day of month only",
			expr: "0 0 15 * *",
			from: time.Date(2026, 1, 16, 0, 0, 0, 0, loc),
			want: time.Date(2026, 2, 15, 0, 0, 0, 0, loc),
		},
		{
			name: "timezone preserved",
			expr: "0 9 * * *",
			from: time.Date(2026, 1, 1, 8, 0, 0, 0, tz),
			want: time.Date(2026, 1, 1, 9, 0, 0, 0, tz),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cron, err := ParseCron(tc.expr)
			if err != nil {
				t.Fatalf("ParseCron(%q): %v", tc.expr, err)
			}
			got := cron.Next(tc.from)
			if !got.Equal(tc.want) {
				t.Fatalf("Next(%s) = %s, want %s", tc.from.Format(time.RFC3339), got.Format(time.RFC3339), tc.want.Format(time.RFC3339))
			}
			if got.Location() != tc.want.Location() {
				t.Fatalf("location = %v, want %v", got.Location(), tc.want.Location())
			}
		})
	}
}

func TestCronNeverFires(t *testing.T) {
	cron, err := ParseCron("0 0 31 2 *")
	if err != nil {
		t.Fatalf("ParseCron: %v", err)
	}
	from := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if next := cron.Next(from); !next.IsZero() {
		t.Fatalf("expected zero time, got %s", next)
	}
}

func TestCronExpression(t *testing.T) {
	cron, err := ParseCron("  */5   * * * * ")
	if err != nil {
		t.Fatalf("ParseCron: %v", err)
	}
	if got := cron.Expression(); got != "*/5 * * * *" {
		t.Fatalf("Expression = %q", got)
	}
	if got := cron.String(); got != "*/5 * * * *" {
		t.Fatalf("String = %q", got)
	}
}

func TestParseCronRejectsInvalidExpressions(t *testing.T) {
	cases := []struct {
		expr string
		want string
	}{
		{"", "expected 5 fields"},
		{"* * * *", "expected 5 fields"},
		{"* * * * * * *", "expected 5 fields"},
		{"60 * * * *", "minute"},
		{"* 24 * * *", "hour"},
		{"* * 0 * *", "day of month"},
		{"* * 32 * *", "day of month"},
		{"* * * 13 *", "month"},
		{"* * * * 8", "day of week"},
		{"* * * * mon", "not a number"},
		{"*/0 * * * *", "step"},
		{"5-1 * * * *", "greater than"},
		{"1,,2 * * * *", "empty list element"},
		{"*/x * * * *", "step"},
		{"1/2/3 * * * *", "step"},
		{"1-2-3 * * * *", "range"},
		{"-1 * * * *", "range"},
	}
	for _, tc := range cases {
		t.Run(tc.expr, func(t *testing.T) {
			_, err := ParseCron(tc.expr)
			if err == nil {
				t.Fatalf("ParseCron(%q) should fail", tc.expr)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want substring %q", err, tc.want)
			}
			if !strings.Contains(err.Error(), "cron") {
				t.Fatalf("error = %v, want cron context", err)
			}
		})
	}
}

func TestParseCronRangeWrapsSunday(t *testing.T) {
	cron, err := ParseCron("0 0 * * 5-7")
	if err != nil {
		t.Fatalf("ParseCron: %v", err)
	}
	// 5=Friday, 6=Saturday, 7=Sunday(0)
	for _, day := range []time.Time{
		time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC), // Friday
		time.Date(2026, 1, 3, 0, 0, 0, 0, time.UTC), // Saturday
		time.Date(2026, 1, 4, 0, 0, 0, 0, time.UTC), // Sunday
	} {
		if next := cron.Next(day.Add(-time.Minute)); !next.Equal(day) {
			t.Fatalf("Next(%s) = %s, want %s", day, next, day)
		}
	}
}
