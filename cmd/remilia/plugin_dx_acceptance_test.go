package main

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

// TestPluginDXAcceptanceIndependentModule800 是 Plugin DX Acceptance Test：
// 独立 Go module 插件（own go.mod、无框架 internal/ 依赖）在 GOWORK=off + 本地 replace
// 下独立通过 go test ./...，并通过 remilia plugin validate 的元数据/导入/测试校验。
func TestPluginDXAcceptanceIndependentModule800(t *testing.T) {
	root := cmdRepoRoot(t)
	dir := filepath.Join(root, "examples", "plugins", "dx-acceptance")

	goMod, err := os.ReadFile(filepath.Join(dir, "go.mod"))
	if err != nil {
		t.Fatalf("read acceptance plugin go.mod: %v", err)
	}
	text := string(goMod)
	if !strings.Contains(text, "module example.com/remilia-dx-acceptance") {
		t.Fatalf("acceptance plugin must be its own Go module:\n%s", text)
	}
	if !strings.Contains(text, "replace github.com/KomeiDiSanXian/remilia/v2 => ../../..") {
		t.Fatalf("acceptance plugin missing relative local SDK replace:\n%s", text)
	}

	// 独立 module 在 GOWORK=off + 本地 replace 下离线通过全部单元/集成/嵌入测试。
	run := func(name string, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(context.Background(), name, args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GOWORK=off", "GOPROXY=off")
		output, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s %s failed: %v\n%s", name, strings.Join(args, " "), err, output)
		}
		return string(output)
	}
	run("go", "test", "-count=1", "./...")

	// 导入边界二次确认：不出现框架 internal/ 或 cmd/。
	listOutput := run("go", "list", "-f", "{{range .Imports}}{{println .}}{{end}}", "./...")
	for importPath := range strings.FieldsSeq(listOutput) {
		if strings.Contains(importPath, "github.com/KomeiDiSanXian/remilia/v2/internal") ||
			strings.Contains(importPath, "github.com/KomeiDiSanXian/remilia/v2/cmd") {
			t.Fatalf("acceptance plugin imports forbidden framework package %q", importPath)
		}
	}

	// 交付前独立检查：remilia plugin validate 执行 plugin.yaml/导入边界/go test。
	var stdout, stderr bytes.Buffer
	code := runPluginCommand([]string{"validate", "--dir", dir, "--json"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("plugin validate acceptance plugin exit=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	var report struct {
		Dir    string              `json:"dir"`
		Plugin string              `json:"plugin"`
		Type   string              `json:"type"`
		OK     bool                `json:"ok"`
		Checks []plugin.Diagnostic `json:"checks"`
	}
	if err := jsonx.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatalf("parse validate report: %v\n%s", err, stdout.String())
	}
	if !report.OK || report.Type != "native" || report.Plugin != "dx-acceptance" {
		t.Fatalf("acceptance validate report = %+v", report)
	}
	find := func(stage, severity, substr string) bool {
		for _, check := range report.Checks {
			if check.Stage == stage && check.Severity == severity && strings.Contains(check.Reason, substr) {
				return true
			}
		}
		return false
	}
	if !find("imports", plugin.DiagnosticInfo, "public framework packages") {
		t.Fatalf("validate report missing public-import check: %+v", report.Checks)
	}
	if !find("tests", plugin.DiagnosticInfo, "go test ./... passed") {
		t.Fatalf("validate report missing passing tests check: %+v", report.Checks)
	}
	if !find("trust", plugin.DiagnosticInfo, "signature requirement N/A for native") {
		t.Fatalf("validate report missing native trust N/A check: %+v", report.Checks)
	}
}
