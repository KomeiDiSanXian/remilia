package app

import (
	"context"
	"math"
	"strings"
	"testing"
)

const finiteBaseConfig681 = `accounts:
  - tenant: default
    platform: onebot
    account: "10001"
    onebot: {listen: "127.0.0.1:8080"}
`

func TestConfigRejectsNonFiniteCoreFloats681(t *testing.T) {
	nonFinite := []struct {
		yaml string
		text string
	}{
		{".nan", "NaN"},
		{".inf", "+Inf"},
		{"-.inf", "-Inf"},
	}
	for _, tc := range nonFinite {
		value := tc.yaml
		t.Run("qos_per_second/"+value, func(t *testing.T) {
			body := finiteBaseConfig681 + "qos:\n  per_second: " + value + "\n"
			assertConfigFiniteError681(t, body, "qos.per_second", "finite", tc.text)
		})
		t.Run("tracing_sample_ratio_enabled/"+value, func(t *testing.T) {
			body := finiteBaseConfig681 + `observability:
  tracing:
    enabled: true
    endpoint: "http://127.0.0.1:4318"
    sample_ratio: ` + value + "\n"
			assertConfigFiniteError681(t, body, "observability.tracing.sample_ratio", "finite", tc.text)
		})
		t.Run("tracing_sample_ratio_disabled/"+value, func(t *testing.T) {
			body := finiteBaseConfig681 + "observability:\n  tracing:\n    sample_ratio: " + value + "\n"
			assertConfigFiniteError681(t, body, "observability.tracing.sample_ratio", "finite", tc.text)
		})
	}
	t.Run("qos_per_second/negative_zero", func(t *testing.T) {
		body := finiteBaseConfig681 + "qos:\n  per_second: -0.0\n"
		assertConfigFiniteError681(t, body, "qos.per_second", ">= 0", "-0")
	})
	t.Run("qos_per_second/negative", func(t *testing.T) {
		body := finiteBaseConfig681 + "qos:\n  per_second: -1\n"
		assertConfigFiniteError681(t, body, "qos.per_second", ">= 0", "-1")
	})
	t.Run("qos_burst_with_nan_not_silently_enabled", func(t *testing.T) {
		body := finiteBaseConfig681 + "qos:\n  per_second: .nan\n"
		cfg, err := ParseConfig([]byte(body))
		if err == nil || cfg != nil {
			t.Fatalf("ParseConfig accepted qos.per_second=.nan: cfg=%+v err=%v", cfg, err)
		}
		if strings.Contains(err.Error(), "burst") {
			t.Fatalf("error should reject per_second itself, got %v", err)
		}
	})
}

func assertConfigFiniteError681(t *testing.T, body, path, contains, value string) {
	t.Helper()
	cfg, err := ParseConfig([]byte(body))
	if err == nil || cfg != nil {
		t.Fatalf("ParseConfig accepted invalid config (want %s %s): cfg=%+v err=%v", path, value, cfg, err)
	}
	if !strings.Contains(err.Error(), path) || !strings.Contains(err.Error(), contains) {
		t.Fatalf("ParseConfig error = %q, want path %q and %q", err.Error(), path, contains)
	}
	if !strings.Contains(err.Error(), value) {
		t.Fatalf("ParseConfig error = %q, want offending value %q", err.Error(), value)
	}
	if strings.Contains(strings.ToLower(err.Error()), "token") || strings.Contains(strings.ToLower(err.Error()), "password") {
		t.Fatalf("validation error leaked unrelated secret field wording: %v", err)
	}
	fromFile, loadErr := LoadConfig(writeConfigFile(t, body))
	if loadErr == nil || fromFile != nil {
		t.Fatalf("LoadConfig accepted invalid config (want %s %s): cfg=%+v err=%v", path, value, fromFile, loadErr)
	}
	if loadErr.Error() != err.Error() {
		t.Fatalf("LoadConfig error = %q, want same as ParseConfig %q", loadErr.Error(), err.Error())
	}
}

func TestConfigFiniteQoSAndTracingBoundaries681(t *testing.T) {
	cases := []struct {
		name       string
		body       string
		check      func(*Config) error
		wantPerSec float64
		wantRatio  *float64
	}{
		{
			name: "qos zero disables quota",
			body: finiteBaseConfig681 + "qos:\n  per_second: 0\n",
			check: func(cfg *Config) error {
				if cfg.QoS.Settings().QuotaEnabled() {
					t.Fatal("per_second: 0 should keep quota disabled")
				}
				return nil
			},
			wantPerSec: 0,
		},
		{
			name: "qos finite small",
			body: finiteBaseConfig681 + "qos:\n  per_second: 0.001\n",
			check: func(cfg *Config) error {
				if cfg.QoS.Burst < 1 {
					t.Fatalf("Burst = %d, want >= 1 for finite positive per_second", cfg.QoS.Burst)
				}
				return nil
			},
			wantPerSec: 0.001,
		},
		{
			name: "qos finite fractional default burst",
			body: finiteBaseConfig681 + "qos:\n  per_second: 2.5\n",
			check: func(cfg *Config) error {
				if cfg.QoS.Settings().PerSecond != 2.5 {
					t.Fatalf("Settings PerSecond = %v, want 2.5", cfg.QoS.Settings().PerSecond)
				}
				return nil
			},
			wantPerSec: 2.5,
		},
		{
			name: "tracing ratio zero accepted",
			body: finiteBaseConfig681 + `observability:
  tracing:
    enabled: true
    endpoint: "http://127.0.0.1:4318"
    sample_ratio: 0
`,
			check: func(cfg *Config) error {
				if cfg.Observability.Tracing.SampleRatio == nil || *cfg.Observability.Tracing.SampleRatio != 0 {
					t.Fatalf("sample_ratio = %v, want 0", cfg.Observability.Tracing.SampleRatio)
				}
				return nil
			},
			wantRatio: new(float64(0)),
		},
		{
			name: "tracing ratio one accepted",
			body: finiteBaseConfig681 + `observability:
  tracing:
    enabled: true
    endpoint: "http://127.0.0.1:4318"
    sample_ratio: 1
`,
			check: func(cfg *Config) error {
				if cfg.Observability.Tracing.SampleRatio == nil || *cfg.Observability.Tracing.SampleRatio != 1 {
					t.Fatalf("sample_ratio = %v, want 1", cfg.Observability.Tracing.SampleRatio)
				}
				return nil
			},
			wantRatio: new(float64(1)),
		},
		{
			name: "tracing ratio finite accepted",
			body: finiteBaseConfig681 + `observability:
  tracing:
    enabled: true
    endpoint: "http://127.0.0.1:4318"
    sample_ratio: 0.25
`,
			check: func(cfg *Config) error {
				if got := *cfg.Observability.Tracing.SampleRatio; got != 0.25 {
					t.Fatalf("sample_ratio = %v, want 0.25", got)
				}
				return nil
			},
			wantRatio: new(float64(0.25)),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := ParseConfig([]byte(tc.body))
			if err != nil {
				t.Fatalf("ParseConfig: %v", err)
			}
			if tc.wantPerSec != 0 && cfg.QoS.PerSecond != tc.wantPerSec {
				t.Fatalf("PerSecond = %v, want %v", cfg.QoS.PerSecond, tc.wantPerSec)
			}
			if tc.wantPerSec == 0 && cfg.QoS.PerSecond != 0 {
				t.Fatalf("PerSecond = %v, want 0", cfg.QoS.PerSecond)
			}
			if tc.wantRatio != nil {
				if cfg.Observability.Tracing.SampleRatio == nil || !finiteEqual681(*cfg.Observability.Tracing.SampleRatio, *tc.wantRatio) {
					t.Fatalf("SampleRatio = %v, want %v", cfg.Observability.Tracing.SampleRatio, *tc.wantRatio)
				}
			}
			if err := tc.check(cfg); err != nil {
				t.Fatal(err)
			}
			// 重复解析/加载结果稳定（无累积状态）。
			again, err := ParseConfig([]byte(tc.body))
			if err != nil {
				t.Fatalf("repeated ParseConfig: %v", err)
			}
			if again.QoS.PerSecond != cfg.QoS.PerSecond || again.QoS.Burst != cfg.QoS.Burst {
				t.Fatalf("repeated ParseConfig QoS = %+v, want %+v", again.QoS, cfg.QoS)
			}
		})
	}
}

func finiteEqual681(a, b float64) bool {
	if math.IsNaN(a) || math.IsInf(a, 0) {
		return false
	}
	return a == b
}

func TestConfigHotReloadWriteRejectsNonFiniteFloats681(t *testing.T) {
	dir, path, initialRaw, initialCfg, store := storeFixture(t)
	badRaw := append(append([]byte(nil), initialRaw...), []byte("qos:\n  per_second: .nan\n")...)
	committed := 0
	_, err := store.Write(context.Background(), badRaw, initialCfg, func(previous, next *Config, _ ConfigWriteMeta) error {
		committed++
		return nil
	})
	if err == nil {
		t.Fatal("hot-reload config write accepted qos.per_second=.nan")
	}
	if committed != 0 {
		t.Fatalf("invalid reload invoked commit %d times, want 0", committed)
	}
	if !strings.Contains(err.Error(), "qos.per_second") || !strings.Contains(err.Error(), "finite") {
		t.Fatalf("hot-reload error = %q, want qos.per_second finite", err.Error())
	}
	assertFileContent(t, path, initialRaw)
	assertNoConfigTempFiles(t, dir)

	fixedRaw := append(append([]byte(nil), initialRaw...), []byte("qos:\n  per_second: 0.5\n")...)
	meta, err := store.Write(context.Background(), fixedRaw, initialCfg, func(previous, next *Config, _ ConfigWriteMeta) error {
		committed++
		return nil
	})
	if err != nil {
		t.Fatalf("fixed reload Write: %v", err)
	}
	if committed != 1 {
		t.Fatalf("fixed reload commit calls = %d, want 1", committed)
	}
	_ = meta
	assertFileContent(t, path, fixedRaw)
}
