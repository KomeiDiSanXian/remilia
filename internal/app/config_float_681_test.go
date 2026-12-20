package app

import (
	"strings"
	"testing"
)

const baseConfig681 = `
accounts:
  - account: "10001"
    onebot: {listen: "127.0.0.1:8080"}
`

func TestParseConfigRejectsNonFiniteFloat681(t *testing.T) {
	cases := []struct {
		name  string
		extra string
		want  string
	}{
		{"qos nan", "qos:\n  per_second: .nan\n", "qos.per_second must be finite"},
		{"qos pos inf", "qos:\n  per_second: .inf\n", "qos.per_second must be finite"},
		{"qos neg inf", "qos:\n  per_second: -.inf\n", "qos.per_second must be finite"},
		{"tracing nan", "observability:\n  tracing:\n    enabled: true\n    endpoint: http://127.0.0.1:4318\n    sample_ratio: .nan\n", "observability.tracing.sample_ratio must be finite"},
		{"tracing pos inf", "observability:\n  tracing:\n    enabled: true\n    endpoint: http://127.0.0.1:4318\n    sample_ratio: .inf\n", "observability.tracing.sample_ratio must be finite"},
		{"tracing neg inf", "observability:\n  tracing:\n    enabled: true\n    endpoint: http://127.0.0.1:4318\n    sample_ratio: -.inf\n", "observability.tracing.sample_ratio must be finite"},
		{"tracing nan disabled", "observability:\n  tracing:\n    sample_ratio: .nan\n", "observability.tracing.sample_ratio must be finite"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := ParseConfig([]byte(baseConfig681 + tc.extra))
			if err == nil {
				t.Fatalf("ParseConfig accepted non-finite float: %+v", cfg)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("ParseConfig error = %q, want substring %q", err, tc.want)
			}
		})
	}
}

func TestParseConfigAcceptsFiniteFloat681(t *testing.T) {
	cases := []struct {
		name  string
		extra string
	}{
		{"qos disabled rate", "qos:\n  per_second: 0\n"},
		{"qos finite rate", "qos:\n  per_second: 2.5\n"},
		{"tracing zero", "observability:\n  tracing:\n    enabled: true\n    endpoint: http://127.0.0.1:4318\n    sample_ratio: 0\n"},
		{"tracing one", "observability:\n  tracing:\n    enabled: true\n    endpoint: http://127.0.0.1:4318\n    sample_ratio: 1\n"},
		{"tracing fraction", "observability:\n  tracing:\n    enabled: true\n    endpoint: http://127.0.0.1:4318\n    sample_ratio: 0.25\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := ParseConfig([]byte(baseConfig681 + tc.extra))
			if err != nil {
				t.Fatalf("ParseConfig: %v", err)
			}
			if cfg == nil {
				t.Fatal("ParseConfig returned nil config")
			}
		})
	}
}
