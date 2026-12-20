package main

// 回归 #700：node.id 在 --check/doctor/启动/备份前校验；非法/碰撞 ID
// 在打开状态前失败；合法 ID 与自动回退的 doctor/backup 诊断显示真实 ID。

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/backup"
)

func writeNode700CLIConfig(t *testing.T, nodeBlock string) (path string, root string) {
	t.Helper()
	root = t.TempDir()
	body := fmt.Sprintf(`version: 1
%sstate:
  backend: file
  dir: %q
accounts:
  - tenant: t
    platform: onebot
    account: "1"
    onebot: {mode: reverse, listen: "127.0.0.1:18080", path: "/"}
    spool_dir: %q
    outbox_dir: %q
    state_dir: %q
`,
		nodeBlock,
		filepath.Join(root, "state"),
		filepath.Join(root, "spool"),
		filepath.Join(root, "outbox"),
		filepath.Join(root, "acct-state"),
	)
	path = filepath.Join(root, "config.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return path, root
}

func rewriteCLINodeBlock700(t *testing.T, path, nodeBlock string) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", path, err)
	}
	old := []byte("node: {id: cli-test-node}\n")
	if !bytes.Contains(raw, old) {
		t.Fatalf("config %s missing cli node line", path)
	}
	raw = bytes.Replace(raw, old, []byte(nodeBlock), 1)
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatalf("WriteFile(%s): %v", path, err)
	}
}

func assertPathAbsent700(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("path %s should be absent, stat err=%v", path, err)
	}
}

// TestNodeIDInvalidFailsCheckDoctorStartupBackupBeforeStateOpen700 验证非法
// node.id（含 #700 全部碰撞示例）在 --check、doctor、启动与 backup create
// 均以 node.id 字段错误失败，且不会创建/打开任何状态目录。
func TestNodeIDInvalidFailsCheckDoctorStartupBackupBeforeStateOpen700(t *testing.T) {
	invalidBlocks := []struct {
		name  string
		block string
	}{
		{"separator_slash", "node:\n  id: \"node/a\"\n"},
		{"trailing_dot", "node:\n  id: \"a.\"\n"},
		{"at_sign", "node:\n  id: \"@node/x\"\n"},
		{"leading_underscore", "node:\n  id: \"_node_x\"\n"},
		{"only_separators", "node:\n  id: \"///\"\n"},
		{"explicit_empty", "node:\n  id: \"\"\n"},
	}
	for _, tc := range invalidBlocks {
		t.Run(tc.name, func(t *testing.T) {
			path, root := writeNode700CLIConfig(t, tc.block)
			stateDir := filepath.Join(root, "state")

			var stdout, stderr bytes.Buffer
			err := runWith(context.Background(), []string{"--check", "--config", path}, &stdout, &stderr)
			if err == nil || !strings.Contains(err.Error(), "node.id") {
				t.Fatalf("--check err = %v, want node.id validation error (stdout=%q stderr=%q)", err, stdout.String(), stderr.String())
			}
			if strings.Contains(stdout.String(), "is valid") {
				t.Fatalf("--check reported valid config: %q", stdout.String())
			}

			stdout.Reset()
			stderr.Reset()
			err = runWith(context.Background(), []string{"--config", path}, &stdout, &stderr)
			if err == nil || !strings.Contains(err.Error(), "node.id") {
				t.Fatalf("startup err = %v, want node.id validation error", err)
			}

			code, docOut, docErr := runDoctorJSON(t, path)
			if code != 1 {
				t.Fatalf("doctor exit = %d, want 1 (stdout=%s stderr=%s)", code, docOut, docErr)
			}
			report := decodeDoctorReport(t, docOut)
			found := false
			for _, check := range report.Checks {
				if check.Name == "config" && check.Status == "fail" && strings.Contains(check.Message, "node.id") {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("doctor config check missing node.id failure: %+v", report.Checks)
			}

			archive := filepath.Join(root, "invalid.rbk")
			code, out, errOut := execBackupCLI(t, context.Background(), "backup", "create", "--config", path, "--out", archive, "--offline")
			if code == 0 {
				t.Fatalf("backup create accepted invalid node.id: stdout=%s", out)
			}
			if !strings.Contains(errOut, "node.id") {
				t.Fatalf("backup create stderr = %q, want node.id validation error", errOut)
			}
			assertPathAbsent700(t, archive)
			assertPathAbsent700(t, stateDir)
			assertPathAbsent700(t, filepath.Join(root, "acct-state"))
			assertPathAbsent700(t, filepath.Join(root, "spool"))
			assertPathAbsent700(t, filepath.Join(root, "outbox"))
		})
	}
}

// TestSafeNodeIDDiagnosticsUseConfiguredID700 验证安全 node.id 的备份排除
// 报告与 doctor 头部显示真实配置 ID（不做有损清洗）；省略 node.id 时显示
// 确定性保留自动回退 ID，而非旧的 node-1 碰撞回退。
func TestSafeNodeIDDiagnosticsUseConfiguredID700(t *testing.T) {
	t.Run("explicit_safe_id", func(t *testing.T) {
		root := t.TempDir()
		cfgPath := writeCLIBackupConfig(t, root, cliTestConfigOptions{
			StateBackend: "file",
			StateDir:     filepath.Join(root, "state"),
		})
		rewriteCLINodeBlock700(t, cfgPath, "node:\n  id: \"Node-A.v1\"\n")

		archive := filepath.Join(root, "safe.rbk")
		code, out, errOut := execBackupCLI(t, context.Background(), "backup", "create", "--config", cfgPath, "--out", archive, "--offline")
		assertCode(t, code, 0, out, errOut)
		if !strings.Contains(out, "account=@node/Node-A.v1") {
			t.Fatalf("backup create output lacks real configured node prefix: %s", out)
		}
		if strings.Contains(out, "@node/Node_A.v1") {
			t.Fatalf("backup create output contains sanitized node prefix: %s", out)
		}
		manifest, err := backup.InspectFile(archive)
		if err != nil {
			t.Fatalf("InspectFile: %v", err)
		}
		foundNodeExcluded := false
		for _, item := range manifest.Excluded {
			if item.Name == "node-plugin-state" {
				foundNodeExcluded = true
				if item.Account != "@node/Node-A.v1" {
					t.Fatalf("manifest excluded node-plugin-state account = %q, want @node/Node-A.v1", item.Account)
				}
			}
		}
		if !foundNodeExcluded {
			t.Fatalf("manifest excluded missing node-plugin-state: %+v", manifest.Excluded)
		}

		code, docOut, docErr := runDoctorJSON(t, cfgPath)
		if code != 0 {
			t.Fatalf("doctor exit = %d, want 0 (stdout=%s stderr=%s)", code, docOut, docErr)
		}
		report := decodeDoctorReport(t, docOut)
		if report.Node != "Node-A.v1" {
			t.Fatalf("doctor report node = %q, want configured Node-A.v1", report.Node)
		}
	})

	t.Run("derived_fallback", func(t *testing.T) {
		root := t.TempDir()
		cfgPath := writeCLIBackupConfig(t, root, cliTestConfigOptions{
			StateBackend: "file",
			StateDir:     filepath.Join(root, "state"),
		})
		rewriteCLINodeBlock700(t, cfgPath, "")

		code, docOut, docErr := runDoctorJSON(t, cfgPath)
		if code != 0 {
			t.Fatalf("doctor exit = %d, want 0 (stdout=%s stderr=%s)", code, docOut, docErr)
		}
		report := decodeDoctorReport(t, docOut)
		if !strings.HasPrefix(report.Node, "_auto-") {
			t.Fatalf("doctor fallback node = %q, want reserved _auto- prefix", report.Node)
		}
		if report.Node == "node-1" {
			t.Fatalf("doctor fallback node reused colliding node-1")
		}

		archive := filepath.Join(root, "fallback.rbk")
		code, out, errOut := execBackupCLI(t, context.Background(), "backup", "create", "--config", cfgPath, "--out", archive, "--offline")
		assertCode(t, code, 0, out, errOut)
		want := "account=@node/" + report.Node
		if !strings.Contains(out, want) {
			t.Fatalf("backup create output = %s, want %q", out, want)
		}
		if strings.Contains(out, "@node/node-1") {
			t.Fatalf("backup create output used colliding node-1 fallback: %s", out)
		}
	})
}
