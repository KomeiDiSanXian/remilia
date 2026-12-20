package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

const finiteCliBaseConfig681 = `version: 1
accounts:
  - tenant: default
    platform: onebot
    account: "10001"
    onebot: {mode: reverse, listen: "127.0.0.1:18081"}
`

// TestCheckRejectsNonFiniteCoreFloats681 回归 #681：--check 与启动路径共用
// LoadConfig/ParseConfig，必须拒绝 qos.per_second 与 tracing.sample_ratio 的
// .nan/.inf/-.inf 并输出带字段路径的清晰错误；合法有限值/边界保持通过。
func TestCheckRejectsNonFiniteCoreFloats681(t *testing.T) {
	invalid := []struct {
		name     string
		body     string
		wantPath string
		wantText string
	}{
		{
			name:     "qos_per_second_nan",
			body:     finiteCliBaseConfig681 + "qos:\n  per_second: .nan\n",
			wantPath: "qos.per_second",
			wantText: "NaN",
		},
		{
			name:     "qos_per_second_inf",
			body:     finiteCliBaseConfig681 + "qos:\n  per_second: .inf\n",
			wantPath: "qos.per_second",
			wantText: "+Inf",
		},
		{
			name:     "qos_per_second_neg_inf",
			body:     finiteCliBaseConfig681 + "qos:\n  per_second: -.inf\n",
			wantPath: "qos.per_second",
			wantText: "-Inf",
		},
		{
			name: "tracing_sample_ratio_nan",
			body: finiteCliBaseConfig681 + `observability:
  tracing:
    enabled: true
    endpoint: "http://127.0.0.1:4318"
    sample_ratio: .nan
`,
			wantPath: "observability.tracing.sample_ratio",
			wantText: "NaN",
		},
		{
			name: "tracing_sample_ratio_inf",
			body: finiteCliBaseConfig681 + `observability:
  tracing:
    enabled: true
    endpoint: "http://127.0.0.1:4318"
    sample_ratio: .inf
`,
			wantPath: "observability.tracing.sample_ratio",
			wantText: "+Inf",
		},
		{
			name: "tracing_sample_ratio_neg_inf",
			body: finiteCliBaseConfig681 + `observability:
  tracing:
    enabled: true
    endpoint: "http://127.0.0.1:4318"
    sample_ratio: -.inf
`,
			wantPath: "observability.tracing.sample_ratio",
			wantText: "-Inf",
		},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			path := writeConfig(t, tc.body)
			var stdout, stderr bytes.Buffer
			err := runWith(context.Background(), []string{"--check", "--config", path}, &stdout, &stderr)
			if err == nil {
				t.Fatalf("--check accepted non-finite config %s; stdout=%q stderr=%q", tc.name, stdout.String(), stderr.String())
			}
			if !strings.Contains(err.Error(), tc.wantPath) || !strings.Contains(err.Error(), "finite") || !strings.Contains(err.Error(), tc.wantText) {
				t.Fatalf("--check error = %q, want path %q finite and value %q", err.Error(), tc.wantPath, tc.wantText)
			}
			if stdout.Len() != 0 {
				t.Fatalf("--check wrote stdout on error: %q", stdout.String())
			}
			// 启动路径（无 --check）同样在加载阶段失败，不创建运行期状态。
			var stdout2, stderr2 bytes.Buffer
			startErr := runWith(context.Background(), []string{"--config", path}, &stdout2, &stderr2)
			if startErr == nil || startErr.Error() != err.Error() {
				t.Fatalf("startup error = %v, want same as --check %q", startErr, err.Error())
			}
			// 重复 --check 结果稳定（幂等）。
			var stdout3, stderr3 bytes.Buffer
			errAgain := runWith(context.Background(), []string{"--check", "--config", path}, &stdout3, &stderr3)
			if errAgain == nil || errAgain.Error() != err.Error() {
				t.Fatalf("repeated --check error = %v, want %q", errAgain, err.Error())
			}
		})
	}
}

func TestCheckAcceptsFiniteBoundaries681(t *testing.T) {
	valid := []struct {
		name string
		body string
	}{
		{
			name: "qos_zero",
			body: finiteCliBaseConfig681 + "qos:\n  per_second: 0\n  burst: 0\n",
		},
		{
			name: "qos_finite",
			body: finiteCliBaseConfig681 + "qos:\n  per_second: 1.5\n",
		},
		{
			name: "tracing_ratio_zero_and_one",
			body: finiteCliBaseConfig681 + `observability:
  tracing:
    enabled: true
    endpoint: "http://127.0.0.1:4318"
    sample_ratio: 0
`,
		},
		{
			name: "tracing_ratio_finite",
			body: finiteCliBaseConfig681 + `observability:
  tracing:
    enabled: true
    endpoint: "http://127.0.0.1:4318"
    sample_ratio: 1
`,
		},
	}
	for _, tc := range valid {
		t.Run(tc.name, func(t *testing.T) {
			path := writeConfig(t, tc.body)
			var stdout, stderr bytes.Buffer
			if err := runWith(context.Background(), []string{"--check", "--config", path}, &stdout, &stderr); err != nil {
				t.Fatalf("--check rejected valid finite config: %v (stderr=%q)", err, stderr.String())
			}
		})
	}
}
