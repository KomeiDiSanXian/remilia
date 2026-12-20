package qos

import (
	"math"
	"strings"
	"testing"
)

func TestNonFinitePerSecond681(t *testing.T) {
	base := DefaultConfig()
	for _, tc := range []struct {
		name  string
		value float64
	}{
		{"nan", math.NaN()},
		{"pos_inf", math.Inf(1)},
		{"neg_inf", math.Inf(-1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := base
			cfg.PerSecond = tc.value
			if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "per_second must be finite") {
				t.Fatalf("Validate() error = %v, want finite per_second rejection", err)
			}
			if _, err := NewLimiter(cfg); err == nil || !strings.Contains(err.Error(), "per_second must be finite") {
				t.Fatalf("NewLimiter() error = %v, want finite per_second rejection", err)
			}
		})
	}
}

func TestFinitePerSecondStillWorks681(t *testing.T) {
	for _, value := range []float64{0, 0.1, 2.5, 100000} {
		cfg := DefaultConfig()
		cfg.PerSecond = value
		if err := cfg.Validate(); err != nil {
			t.Fatalf("Validate(per_second=%v): %v", value, err)
		}
		if _, err := NewLimiter(cfg); err != nil {
			t.Fatalf("NewLimiter(per_second=%v): %v", value, err)
		}
	}
}
