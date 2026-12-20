package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestCheckRejectsNonFiniteCoreFloats681(t *testing.T) {
	base := `
accounts:
  - account: "10001"
    onebot: {listen: "127.0.0.1:8080"}
`
	cases := []struct {
		name  string
		extra string
		want  string
	}{
		{"qos nan", "qos:\n  per_second: .nan\n", "qos.per_second must be finite"},
		{"qos inf", "qos:\n  per_second: .inf\n", "qos.per_second must be finite"},
		{"qos neg inf", "qos:\n  per_second: -.inf\n", "qos.per_second must be finite"},
		{"tracing nan", "observability:\n  tracing:\n    enabled: true\n    endpoint: http://127.0.0.1:4318\n    sample_ratio: .nan\n", "observability.tracing.sample_ratio must be finite"},
		{"tracing inf", "observability:\n  tracing:\n    enabled: true\n    endpoint: http://127.0.0.1:4318\n    sample_ratio: .inf\n", "observability.tracing.sample_ratio must be finite"},
		{"tracing neg inf", "observability:\n  tracing:\n    enabled: true\n    endpoint: http://127.0.0.1:4318\n    sample_ratio: -.inf\n", "observability.tracing.sample_ratio must be finite"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := writeConfig(t, base+tc.extra)
			var out, errOut bytes.Buffer
			err := runWith(t.Context(), []string{"--check", "--config", path}, &out, &errOut)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("--check error = %v, want substring %q", err, tc.want)
			}
			if out.Len() != 0 {
				t.Fatalf("--check invalid config wrote stdout=%q", out.String())
			}
		})
	}

	valid := writeConfig(t, base+`observability:
  tracing:
    enabled: true
    endpoint: http://127.0.0.1:4318
    sample_ratio: 0.25
qos:
  per_second: 10
  burst: 20
`)
	var out, errOut bytes.Buffer
	if err := runWith(t.Context(), []string{"--check", "--config", valid}, &out, &errOut); err != nil {
		t.Fatalf("--check valid config: %v (stderr=%s)", err, errOut.String())
	}
}
