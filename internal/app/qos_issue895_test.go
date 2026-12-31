package app

import (
	"strings"
	"testing"
)

// #895 回归：配置层 QoS burst 与 qos.Config.Normalize 一致使用 ceil 语义，
// 以及对超出 MaxInt 的 per_second 显式拒绝而不是溢出回绕。
func TestQoSConfigBurstCeilAndOverflow895(t *testing.T) {
	cases := []struct {
		name      string
		yaml      string
		wantBurst int
	}{
		{"fractional_1_5", "qos:\n  per_second: 1.5\n", 2},
		{"fractional_2_9", "qos:\n  per_second: 2.9\n", 3},
		{"small_0_1", "qos:\n  per_second: 0.1\n", 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := ParseConfig([]byte(qosBaseConfig + tc.yaml))
			if err != nil {
				t.Fatalf("ParseConfig: %v", err)
			}
			if cfg.QoS.Burst != tc.wantBurst {
				t.Fatalf("cfg.QoS.Burst = %d, want %d", cfg.QoS.Burst, tc.wantBurst)
			}
			if got := cfg.QoS.Settings().Burst; got != tc.wantBurst {
				t.Fatalf("Settings().Burst = %d, want %d", got, tc.wantBurst)
			}
		})
	}

	t.Run("huge_finite_rate_rejected", func(t *testing.T) {
		cfg, err := ParseConfig([]byte(qosBaseConfig + "qos:\n  per_second: 1e300\n"))
		if err == nil || cfg != nil {
			t.Fatalf("ParseConfig accepted overflowing qos.per_second: cfg=%+v err=%v", cfg, err)
		}
		if !strings.Contains(err.Error(), "per_second") || !strings.Contains(err.Error(), "overflow") {
			t.Fatalf("ParseConfig error = %q, want per_second overflow", err.Error())
		}
	})

	t.Run("huge_finite_rate_with_explicit_burst_rejected", func(t *testing.T) {
		cfg, err := ParseConfig([]byte(qosBaseConfig + "qos:\n  per_second: 1e300\n  burst: 10\n"))
		if err == nil || cfg != nil {
			t.Fatalf("ParseConfig accepted overflowing qos.per_second with burst: cfg=%+v err=%v", cfg, err)
		}
		if !strings.Contains(err.Error(), "per_second") || !strings.Contains(err.Error(), "overflow") {
			t.Fatalf("ParseConfig error = %q, want per_second overflow", err.Error())
		}
	})
}
