package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestReplayCLIMissingAndMalformedConfig 覆盖 #401：缺失或损坏的配置文件
// 必须以明确错误退出，不写出报告或部分输出。
func TestReplayCLIMissingAndMalformedConfig(t *testing.T) {
	cases := []struct {
		name     string
		prepare  func(t *testing.T) string
		wantText string
	}{
		{
			name: "missing config",
			prepare: func(t *testing.T) string {
				return filepath.Join(t.TempDir(), "missing.yaml")
			},
			wantText: "remilia-replay:",
		},
		{
			name: "malformed config",
			prepare: func(t *testing.T) string {
				path := filepath.Join(t.TempDir(), "bad.yaml")
				if err := os.WriteFile(path, []byte("accounts: [\n"), 0o600); err != nil {
					t.Fatalf("WriteFile bad config: %v", err)
				}
				return path
			},
			wantText: "remilia-replay:",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			configPath := tc.prepare(t)
			out := filepath.Join(t.TempDir(), "report.json")
			var stdout, stderr bytes.Buffer
			code := run([]string{
				"-config", configPath,
				"-account", "default/terminal/local",
				"-out", out,
			}, &stdout, &stderr)
			if code != exitError {
				t.Fatalf("code = %d, want %d (stderr=%s)", code, exitError, stderr.String())
			}
			if !strings.Contains(stderr.String(), tc.wantText) {
				t.Fatalf("stderr = %q, want prefix/context %q", stderr.String(), tc.wantText)
			}
			if stdout.Len() != 0 {
				t.Fatalf("stdout = %q, want empty", stdout.String())
			}
			if _, err := os.Stat(out); !os.IsNotExist(err) {
				t.Fatalf("failed config run wrote report: %v", err)
			}
		})
	}
}

// TestReplayCLIOutputWriteFailure 覆盖 #401：报告目标不可写时返回错误退出，
// 不向 stdout 写出半截内容（-out 为已有目录）。
func TestReplayCLIOutputWriteFailure(t *testing.T) {
	env := newTestEnv(t)
	at := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	env.record(t, pingDelivery("r-out-fail", at))
	dirOut := filepath.Join(t.TempDir(), "out-dir")
	if err := os.Mkdir(dirOut, 0o700); err != nil {
		t.Fatalf("Mkdir out-dir: %v", err)
	}
	var stdout, stderr bytes.Buffer
	code := run([]string{
		"-config", env.configPath,
		"-account", "default/terminal/local",
		"-out", dirOut,
	}, &stdout, &stderr)
	if code != exitError {
		t.Fatalf("code = %d, want %d (stderr=%s)", code, exitError, stderr.String())
	}
	if stdout.Len() != 0 {
		t.Fatalf("stdout = %q, want empty", stdout.String())
	}
	if !strings.Contains(stderr.String(), "remilia-replay:") {
		t.Fatalf("stderr = %q, want replay error prefix", stderr.String())
	}
}
