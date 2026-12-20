package webhooktime

import (
	"errors"
	"strconv"
	"testing"
	"time"
)

func TestCheckTimestampBoundaryMalformedAndOverflow(t *testing.T) {
	now := time.Unix(1700000000, 0)
	window := 5 * time.Minute

	cases := []struct {
		name string
		raw  string
		want error
	}{
		{"fresh exact now", "1700000000", nil},
		{"fresh past inside", strconv.FormatInt(now.Add(-window+time.Second).Unix(), 10), nil},
		{"fresh future inside", strconv.FormatInt(now.Add(window-time.Second).Unix(), 10), nil},
		{"boundary past exactly at limit", strconv.FormatInt(now.Add(-window).Unix(), 10), nil},
		{"boundary future exactly at limit", strconv.FormatInt(now.Add(window).Unix(), 10), nil},
		{"past one second outside", strconv.FormatInt(now.Add(-window-time.Second).Unix(), 10), ErrOutsideWindow},
		{"future one second outside", strconv.FormatInt(now.Add(window+time.Second).Unix(), 10), ErrOutsideWindow},
		{"far past", "1000000000", ErrOutsideWindow},
		{"far future", "2000000000", ErrOutsideWindow},
		{"zero", "0", ErrOutsideWindow},
		{"empty", "", ErrMalformed},
		{"spaces", " 1700000000", ErrMalformed},
		{"trailing spaces", "1700000000 ", ErrMalformed},
		{"plus sign", "+1700000000", ErrMalformed},
		{"negative", "-1", ErrMalformed},
		{"decimal", "1700000000.5", ErrMalformed},
		{"letters", "not-a-timestamp", ErrMalformed},
		{"overflow int64", "9223372036854775808", ErrMalformed},
		{"huge digits", "999999999999999999999999999999", ErrMalformed},
		{"max int64 outside window", "9223372036854775807", ErrOutsideWindow},
		{"milliseconds future", "1700000001000", ErrOutsideWindow},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := Check(tc.raw, now, window)
			if tc.want == nil {
				if err != nil {
					t.Fatalf("Check(%q) = %v, want nil", tc.raw, err)
				}
				return
			}
			if !errors.Is(err, tc.want) {
				t.Fatalf("Check(%q) = %v, want %v", tc.raw, err, tc.want)
			}
		})
	}

	if err := Check("1700000000", now, 0); err != nil {
		t.Fatalf("zero window should use DefaultWindow, got %v", err)
	}
	if err := Check(strconv.FormatInt(now.Add(DefaultWindow+time.Second).Unix(), 10), now, -time.Second); !errors.Is(err, ErrOutsideWindow) {
		t.Fatalf("negative window should use DefaultWindow, got %v", err)
	}
}

func TestCheckTimestampDeterministicClockAndConcurrency(t *testing.T) {
	now := time.Unix(1700000000, 0)
	errs := make(chan error, 64)
	for i := range 32 {
		go func() {
			raw := strconv.FormatInt(now.Unix()+int64(i%2), 10)
			if i%2 == 1 {
				raw = strconv.FormatInt(now.Add(-DefaultWindow-time.Second).Unix(), 10)
			}
			errs <- Check(raw, now, DefaultWindow)
		}()
	}
	fresh := 0
	stale := 0
	for range 32 {
		err := <-errs
		switch {
		case err == nil:
			fresh++
		case errors.Is(err, ErrOutsideWindow):
			stale++
		default:
			t.Fatalf("unexpected error: %v", err)
		}
	}
	// i%2==0 is fresh (16), i%2==1 is stale (16).
	if fresh != 16 || stale != 16 {
		t.Fatalf("fresh=%d stale=%d, want 16/16", fresh, stale)
	}
}
