package qos

import (
	"errors"
	"math"
	"strings"
	"testing"
	"time"
)

func baseValidConfig681() Config {
	return DefaultConfig().Normalize()
}

// TestQoSRejectsNonFinitePerSecond681 回归 #681：qos.Config.Validate 与
// NewLimiter 独立拒绝 NaN/±Inf，避免程序化调用静默禁用或绕过速率限制。
func TestQoSRejectsNonFinitePerSecond681(t *testing.T) {
	badValues := []struct {
		name string
		val  float64
		text string
	}{
		{"nan", math.NaN(), "NaN"},
		{"pos_inf", math.Inf(1), "+Inf"},
		{"neg_inf", math.Inf(-1), "-Inf"},
	}
	for _, tc := range badValues {
		t.Run("validate/"+tc.name, func(t *testing.T) {
			cfg := baseValidConfig681()
			cfg.PerSecond = tc.val
			err := cfg.Validate()
			if err == nil {
				t.Fatalf("Validate accepted PerSecond=%v", tc.val)
			}
			if !strings.Contains(err.Error(), "per_second") || !strings.Contains(err.Error(), "finite") {
				t.Fatalf("Validate error = %q, want per_second finite", err.Error())
			}
			if !strings.Contains(err.Error(), tc.text) {
				t.Fatalf("Validate error = %q, want offending value %q", err.Error(), tc.text)
			}
		})
		t.Run("new_limiter/"+tc.name, func(t *testing.T) {
			limiter, err := NewLimiter(Config{PerSecond: tc.val})
			if err == nil {
				t.Fatalf("NewLimiter accepted PerSecond=%v: %+v", tc.val, limiter)
			}
			if limiter != nil {
				t.Fatalf("NewLimiter returned non-nil limiter with error: %+v", limiter)
			}
			if !strings.Contains(err.Error(), "per_second") || !strings.Contains(err.Error(), "finite") {
				t.Fatalf("NewLimiter error = %q, want per_second finite", err.Error())
			}
			// Normalize 不得把非有限值转成 int（+Inf 的 int 转换依赖实现）。
			normalized := Config{PerSecond: tc.val}.Normalize()
			if normalized.Burst != 0 {
				t.Fatalf("Normalize(%v).Burst = %d, want 0", tc.val, normalized.Burst)
			}
		})
	}

	t.Run("negative", func(t *testing.T) {
		cfg := baseValidConfig681()
		cfg.PerSecond = -0.5
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "per_second") {
			t.Fatalf("Validate negative PerSecond error = %v", err)
		}
		if l, err := NewLimiter(Config{PerSecond: -0.5}); err == nil || l != nil {
			t.Fatalf("NewLimiter negative PerSecond = %v, %v", l, err)
		}
	})
	t.Run("negative_zero", func(t *testing.T) {
		negZero := math.Copysign(0, -1)
		cfg := baseValidConfig681()
		cfg.PerSecond = negZero
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "per_second") {
			t.Fatalf("Validate negative zero PerSecond error = %v", err)
		}
		if l, err := NewLimiter(Config{PerSecond: negZero}); err == nil || l != nil {
			t.Fatalf("NewLimiter negative zero PerSecond = %v, %v", l, err)
		}
	})
}

func TestQoSNonFiniteValidationKeepsFiniteLimiterBehavior681(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	for _, perSecond := range []float64{0, 0.001, 1, 2.5, 1e6} {
		cfg := baseValidConfig681()
		cfg.PerSecond = perSecond
		if perSecond > 0 {
			cfg.Burst = 0
		}
		if err := cfg.Validate(); err != nil {
			t.Fatalf("Validate finite PerSecond=%v: %v", perSecond, err)
		}
		if _, err := NewLimiter(cfg, WithClock(clock)); err != nil {
			t.Fatalf("NewLimiter finite PerSecond=%v: %v", perSecond, err)
		}
	}

	cfg := baseValidConfig681()
	if cfg.PerSecond != 0 || cfg.QuotaEnabled() {
		t.Fatalf("zero default config = %+v, want quota disabled", cfg)
	}
	limiter, err := NewLimiter(Config{PerSecond: 1, Burst: 1}, WithClock(clock))
	if err != nil {
		t.Fatalf("NewLimiter valid config: %v", err)
	}
	if err := limiter.Allow(testRef("finite-681")); err != nil {
		t.Fatalf("first Allow: %v", err)
	}
	if err := limiter.Allow(testRef("finite-681")); !errors.Is(err, ErrQuotaExceeded) {
		t.Fatalf("second Allow = %v, want ErrQuotaExceeded", err)
	}
}
