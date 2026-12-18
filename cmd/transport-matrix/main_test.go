package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/transport"
	"github.com/KomeiDiSanXian/remilia/v2/transport/conformance"
)

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("stdout write failed") }

// TestRenderMatrixSnapshotAndDeterminism 验证矩阵渲染包含所有适配器行、平台清单且重复渲染逐字节一致。
func TestRenderMatrixSnapshotAndDeterminism(t *testing.T) {
	rows, err := conformance.Matrix()
	if err != nil {
		t.Fatalf("Matrix: %v", err)
	}
	first := render(rows)
	second := render(rows)
	if !bytes.Equal(first, second) {
		t.Fatal("render is not deterministic")
	}
	text := string(first)
	if !strings.HasPrefix(text, "<!-- 代码生成文件，请勿手工编辑。") {
		t.Fatalf("missing generated header: %q", text[:min(len(text), 80)])
	}
	if strings.Contains(text, "_生成时间不写入文件") == false {
		t.Fatal("missing deterministic-time note")
	}
	if !strings.Contains(text, "生成的矩阵行数：") || !strings.Contains(text, "（平台：") {
		t.Fatal("missing row/platform summary")
	}
	for _, row := range rows {
		if !strings.Contains(text, "| "+row.Adapter+" | "+row.Mode+" |") {
			t.Fatalf("missing rendered row for %s/%s", row.Adapter, row.Mode)
		}
	}
	gotPlatforms := strings.Join(platforms(rows), ", ")
	if !strings.Contains(text, gotPlatforms) {
		t.Fatalf("platform summary %q not found in output", gotPlatforms)
	}
}

// TestRenderSyntheticRowsCoversFormatting 验证单元格转义、空值、limit、被动窗口、
// 未声明动作与未验证项等渲染分支。
func TestRenderSyntheticRowsCoversFormatting(t *testing.T) {
	rows := []conformance.Row{
		{
			Adapter: "beta",
			Mode:    "main|mode",
			Caps: transport.Capabilities{
				MaxTextBytes:  2048,
				MaxMediaBytes: 1024 * 1024 * 3,
				Passive: transport.PassiveLimits{
					MaxAge:     90 * time.Minute,
					MaxReplies: 2,
				},
			},
			Actions:    []string{"send", "delete"},
			Flags:      []string{"buttons", "markdown"},
			Interfaces: []string{"MetaAPI"},
			Undeclared: []conformance.Undeclared{{Action: "react"}},
			Unverified: []conformance.Unverified{{Capability: "OCR", Reason: "需要真实服务"}},
			Note:       "a|b",
		},
		{
			Adapter: "alpha",
			Mode:    "ws",
			Caps: transport.Capabilities{
				Passive: transport.PassiveLimits{MaxAge: 5 * time.Minute},
			},
		},
	}
	text := string(render(rows))
	for _, want := range []string{
		"| beta | main\\|mode | send, delete | buttons, markdown | 2048 字节 | 3 MiB | 90m / 2 条 |",
		"| alpha | ws | — | — | 不限/未知 | — | 5m |",
		"| beta | main\\|mode | MetaAPI |",
		"| alpha | ws | — |",
		"| beta | main\\|mode | react | OCR: 需要真实服务 | a\\|b |",
		"| alpha | ws | — | — | — |",
		"生成的矩阵行数：2（平台：alpha, beta）。",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("rendered matrix missing %q:\n%s", want, text)
		}
	}
}

// TestFormatHelpers 覆盖单位、时长与空值格式化的边界。
func TestFormatHelpers(t *testing.T) {
	byteCases := []struct {
		in   int64
		want string
	}{
		{0, "—"},
		{-1, "—"},
		{1, "1 B"},
		{1023, "1023 B"},
		{1024, "1 KiB"},
		{3 * 1024 * 1024, "3 MiB"},
		{2 * 1024 * 1024 * 1024, "2 GiB"},
	}
	for _, tc := range byteCases {
		if got := mediaLimit(tc.in); got != tc.want {
			t.Errorf("mediaLimit(%d) = %q, want %q", tc.in, got, tc.want)
		}
	}
	if got := textLimit(0); got != "不限/未知" {
		t.Errorf("textLimit(0) = %q", got)
	}
	if got := textLimit(1024); got != "1024 字节" {
		t.Errorf("textLimit(1024) = %q", got)
	}
	if got := cell("a|b"); got != "a\\|b" {
		t.Errorf("cell escape = %q", got)
	}
	if got := cell(""); got != "—" {
		t.Errorf("cell empty = %q", got)
	}
	durationCases := []struct {
		in   time.Duration
		want string
	}{
		{0, "—"},
		{-time.Second, "—"},
		{2 * time.Hour, "2h"},
		{5 * time.Minute, "5m"},
		{90 * time.Second, "1m30s"},
	}
	for _, tc := range durationCases {
		if got := formatDuration(tc.in); got != tc.want {
			t.Errorf("formatDuration(%s) = %q, want %q", tc.in, got, tc.want)
		}
	}
	if got := passive(transport.Capabilities{}); got != "—" {
		t.Errorf("passive empty = %q", got)
	}
}

// TestRunOutAndCheckFlow 覆盖 -out 写文件、-check 成功/漂移/缺失与 -out - stdout。
func TestRunOutAndCheckFlow(t *testing.T) {
	rows, err := conformance.Matrix()
	if err != nil {
		t.Fatalf("Matrix: %v", err)
	}
	want := render(rows)

	dir := t.TempDir()
	target := filepath.Join(dir, "matrix.md")
	var stdout, stderr bytes.Buffer
	if code := run([]string{"-out", target}, &stdout, &stderr); code != 0 {
		t.Fatalf("generate exit = %d, stderr = %s", code, stderr.String())
	}
	if stdout.Len() != 0 || stderr.Len() != 0 {
		t.Fatalf("generate output stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
	written, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("read generated: %v", err)
	}
	if !bytes.Equal(written, want) {
		t.Fatal("generated file differs from render output")
	}

	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"-check", "-out", target}, &stdout, &stderr); code != 0 {
		t.Fatalf("check fresh exit = %d, stderr = %s", code, stderr.String())
	}
	if stdout.Len() != 0 || stderr.Len() != 0 {
		t.Fatalf("fresh check output stdout=%q stderr=%q", stdout.String(), stderr.String())
	}

	if err := os.WriteFile(target, append(append([]byte(nil), want...), '\n'), 0o600); err != nil {
		t.Fatalf("drift write: %v", err)
	}
	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"-check", "-out", target}, &stdout, &stderr); code != 1 {
		t.Fatalf("drift check exit = %d, want 1", code)
	}
	if !strings.Contains(stderr.String(), "已过期") || !strings.Contains(stderr.String(), target) {
		t.Fatalf("drift stderr = %q", stderr.String())
	}

	drifted, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("read drifted: %v", err)
	}
	if string(drifted) != string(want)+"\n" {
		t.Fatal("-check must not rewrite the target file")
	}

	missing := filepath.Join(dir, "missing.md")
	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"-check", "-out", missing}, &stdout, &stderr); code != 1 {
		t.Fatalf("missing check exit = %d, want 1", code)
	}
	if !strings.Contains(stderr.String(), missing) {
		t.Fatalf("missing check stderr = %q", stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"-out", "-"}, &stdout, &stderr); code != 0 {
		t.Fatalf("stdout exit = %d, stderr = %s", code, stderr.String())
	}
	if !bytes.Equal(stdout.Bytes(), want) {
		t.Fatal("stdout output differs from render output")
	}
	if stderr.Len() != 0 {
		t.Fatalf("stdout run stderr = %q", stderr.String())
	}
}

// TestRunErrorsCoverMissingDirAndBadFlags 验证写文件失败和非法参数返回非零退出码。
func TestRunErrorsCoverMissingDirAndBadFlags(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := run([]string{"-bogus"}, &stdout, &stderr); code != 2 {
		t.Fatalf("bad flag exit = %d, want 2", code)
	}
	if !strings.Contains(stderr.String(), "bogus") {
		t.Fatalf("bad flag stderr = %q", stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	target := filepath.Join(t.TempDir(), "no-such-dir", "matrix.md")
	if code := run([]string{"-out", target}, &stdout, &stderr); code != 1 {
		t.Fatalf("write failure exit = %d, want 1", code)
	}
	if !strings.Contains(stderr.String(), "transport-matrix:") {
		t.Fatalf("write failure stderr = %q", stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"-out", "-"}, failingWriter{}, &stderr); code != 1 {
		t.Fatalf("stdout failure exit = %d, want 1", code)
	}
	if !strings.Contains(stderr.String(), "stdout write failed") {
		t.Fatalf("stdout failure stderr = %q", stderr.String())
	}
}
