package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/internal/replay"
)

// writeReplayConfig 写入独立配置，供 Redis/spool 等校验路径使用。
func writeReplayConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("WriteFile config: %v", err)
	}
	return path
}

// produceBaselineReport 生成基线报告到指定路径，并可选地修改后写回。
func produceBaselineReport(t *testing.T, env testEnv, path string, mutate func(*replay.Report)) []byte {
	t.Helper()
	var stdout, stderr bytes.Buffer
	if code := run([]string{
		"-config", env.configPath,
		"-account", "default/terminal/local",
		"-out", path,
	}, &stdout, &stderr); code != exitOK {
		t.Fatalf("produce baseline code = %d (stderr: %s)", code, stderr.String())
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile baseline: %v", err)
	}
	if mutate != nil {
		report, err := replay.ParseReport(raw)
		if err != nil {
			t.Fatalf("ParseReport baseline: %v", err)
		}
		mutate(report)
		raw, err = replay.MarshalReport(report)
		if err != nil {
			t.Fatalf("MarshalReport baseline: %v", err)
		}
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			t.Fatalf("WriteFile baseline: %v", err)
		}
	}
	return raw
}

func TestReplayCLIStdoutReportAndDiff(t *testing.T) {
	env := newTestEnv(t)
	at := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	env.record(t, pingDelivery("r-stdout", at))

	var stdout, stderr bytes.Buffer
	code := run([]string{
		"-config", env.configPath,
		"-account", "default/terminal/local",
		"-out", "-",
	}, &stdout, &stderr)
	if code != exitOK {
		t.Fatalf("report stdout code = %d (stderr: %s)", code, stderr.String())
	}
	if !strings.HasSuffix(stdout.String(), "\n") {
		t.Fatalf("stdout report missing trailing newline: %q", stdout.String())
	}
	report, err := replay.ParseReport(stdout.Bytes())
	if err != nil {
		t.Fatalf("ParseReport stdout: %v", err)
	}
	if report.Summary.Events != 1 || report.Summary.Matched != 1 || report.Summary.Effects != 1 {
		t.Fatalf("stdout report summary = %+v", report.Summary)
	}
	if !strings.Contains(stderr.String(), "replay: account=default/terminal/local") {
		t.Fatalf("stderr summary missing: %s", stderr.String())
	}

	baselinePath := filepath.Join(env.dir, "baseline.json")
	produceBaselineReport(t, env, baselinePath, nil)
	stdout.Reset()
	stderr.Reset()
	code = run([]string{
		"-config", env.configPath,
		"-account", "default/terminal/local",
		"-baseline", baselinePath,
		"-out", "-",
	}, &stdout, &stderr)
	if code != exitOK {
		t.Fatalf("diff stdout code = %d (stderr: %s)", code, stderr.String())
	}
	var diff replay.DiffReport
	if err := jsonx.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &diff); err != nil {
		t.Fatalf("decode stdout diff %q: %v", stdout.String(), err)
	}
	if diff.Schema != replay.DiffSchema || diff.HasChanges() ||
		diff.Summary.BaselineEvents != 1 || diff.Summary.CandidateEvents != 1 {
		t.Fatalf("stdout diff = %+v", diff)
	}
	if !strings.Contains(stderr.String(), "diff: baseline_events=1 candidate_events=1") {
		t.Fatalf("stderr diff summary missing: %s", stderr.String())
	}
}

func TestReplayCLIStdinBaseline(t *testing.T) {
	env := newTestEnv(t)
	at := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	env.record(t, pingDelivery("r-stdin", at))
	baselinePath := filepath.Join(env.dir, "baseline.json")
	baselineRaw := produceBaselineReport(t, env, baselinePath, nil)

	var stdout, stderr bytes.Buffer
	code := runWithInput([]string{
		"-config", env.configPath,
		"-account", "default/terminal/local",
		"-baseline", "-",
		"-out", "-",
	}, bytes.NewReader(baselineRaw), &stdout, &stderr)
	if code != exitOK {
		t.Fatalf("stdin baseline code = %d (stderr: %s)", code, stderr.String())
	}
	var diff replay.DiffReport
	if err := jsonx.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &diff); err != nil {
		t.Fatalf("decode diff from stdout: %v", err)
	}
	if diff.HasChanges() || diff.Baseline != "-" {
		t.Fatalf("stdin diff = %+v", diff)
	}
	if !strings.Contains(stderr.String(), "diff: baseline_events=1 candidate_events=1") {
		t.Fatalf("stderr summary missing: %s", stderr.String())
	}

	// 通过 stdin 注入已变更的基线：必须报告变化，并在 -fail-on-diff 下退出 3。
	changed, err := replay.ParseReport(baselineRaw)
	if err != nil {
		t.Fatalf("ParseReport baseline: %v", err)
	}
	changed.Events[0].Effects[0].MessageDigest = "sha256:changed"
	changedRaw, err := replay.MarshalReport(changed)
	if err != nil {
		t.Fatalf("MarshalReport changed: %v", err)
	}
	stdout.Reset()
	stderr.Reset()
	code = runWithInput([]string{
		"-config", env.configPath,
		"-account", "default/terminal/local",
		"-baseline", "-",
		"-out", "-",
		"-fail-on-diff",
	}, bytes.NewReader(changedRaw), &stdout, &stderr)
	if code != exitDiff {
		t.Fatalf("changed stdin baseline code = %d, want %d (stderr: %s)", code, exitDiff, stderr.String())
	}
	if err := jsonx.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &diff); err != nil {
		t.Fatalf("decode changed diff: %v", err)
	}
	if diff.Summary.EffectsChanged != 1 {
		t.Fatalf("changed diff summary = %+v", diff.Summary)
	}
}

func TestReplayCLIStateDir(t *testing.T) {
	env := newTestEnv(t)
	at := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	env.record(t, pingDelivery("r-state", at))

	stateDir := filepath.Join(t.TempDir(), "state-copy")
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatalf("MkdirAll stateDir: %v", err)
	}
	sentinelPath := filepath.Join(stateDir, "sentinel.txt")
	if err := os.WriteFile(sentinelPath, []byte("keep-me"), 0o600); err != nil {
		t.Fatalf("WriteFile sentinel: %v", err)
	}
	out := filepath.Join(env.dir, "state-report.json")
	var stdout, stderr bytes.Buffer
	code := run([]string{
		"-config", env.configPath,
		"-account", "default/terminal/local",
		"-state-dir", stateDir,
		"-out", out,
	}, &stdout, &stderr)
	if code != exitOK {
		t.Fatalf("state-dir run code = %d (stderr: %s)", code, stderr.String())
	}
	report := readReport(t, out)
	if report.Summary.Events != 1 || report.Summary.Effects != 1 {
		t.Fatalf("state-dir report summary = %+v", report.Summary)
	}
	if raw, err := os.ReadFile(sentinelPath); err != nil || string(raw) != "keep-me" {
		t.Fatalf("state-dir sentinel changed: %q %v", raw, err)
	}

	// 尚不存在的 state-dir 由 filestore.Open 创建，回放仍可正常完成。
	freshDir := filepath.Join(t.TempDir(), "fresh-state")
	outFresh := filepath.Join(env.dir, "fresh-state-report.json")
	if code := run([]string{
		"-config", env.configPath,
		"-account", "default/terminal/local",
		"-state-dir", freshDir,
		"-out", outFresh,
	}, &stdout, &stderr); code != exitOK {
		t.Fatalf("fresh state-dir run code = %d (stderr: %s)", code, stderr.String())
	}
	if info, err := os.Stat(freshDir); err != nil || !info.IsDir() {
		t.Fatalf("fresh state-dir not created: %v %v", info, err)
	}

	// state-dir 指向普通文件时必须失败，且不得写出报告。
	blockedDir := filepath.Join(t.TempDir(), "blocked")
	if err := os.WriteFile(blockedDir, []byte("file"), 0o600); err != nil {
		t.Fatalf("WriteFile blocked: %v", err)
	}
	failedOut := filepath.Join(env.dir, "failed-state-report.json")
	stderr.Reset()
	code = run([]string{
		"-config", env.configPath,
		"-account", "default/terminal/local",
		"-state-dir", blockedDir,
		"-out", failedOut,
	}, &stdout, &stderr)
	if code != exitError {
		t.Fatalf("blocked state-dir code = %d, want %d (stderr: %s)", code, exitError, stderr.String())
	}
	if !strings.Contains(stderr.String(), "remilia-replay: state:") {
		t.Fatalf("blocked state-dir stderr = %q", stderr.String())
	}
	if _, err := os.Stat(failedOut); !os.IsNotExist(err) {
		t.Fatalf("failed state-dir wrote report: %v", err)
	}
}

func TestReplayCLIMalformedBaseline(t *testing.T) {
	env := newTestEnv(t)
	at := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	env.record(t, pingDelivery("r-baseline", at))
	validPath := filepath.Join(env.dir, "valid-baseline.json")
	produceBaselineReport(t, env, validPath, nil)
	validRaw, err := os.ReadFile(validPath)
	if err != nil {
		t.Fatalf("ReadFile valid baseline: %v", err)
	}

	writeBaseline := func(t *testing.T, mutate func(*replay.Report)) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), "baseline.json")
		raw := append([]byte(nil), validRaw...)
		if mutate != nil {
			report, err := replay.ParseReport(raw)
			if err != nil {
				t.Fatalf("ParseReport baseline: %v", err)
			}
			mutate(report)
			raw, err = replay.MarshalReport(report)
			if err != nil {
				t.Fatalf("MarshalReport baseline: %v", err)
			}
		}
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			t.Fatalf("WriteFile baseline: %v", err)
		}
		return path
	}

	cases := []struct {
		name    string
		prepare func(t *testing.T) string
		wantErr string
	}{
		{
			name: "missing file",
			prepare: func(t *testing.T) string {
				return filepath.Join(t.TempDir(), "missing-baseline.json")
			},
			wantErr: "remilia-replay: baseline:",
		},
		{
			name: "invalid JSON",
			prepare: func(t *testing.T) string {
				path := filepath.Join(t.TempDir(), "bad.json")
				if err := os.WriteFile(path, []byte("{not-json"), 0o600); err != nil {
					t.Fatalf("WriteFile bad baseline: %v", err)
				}
				return path
			},
			wantErr: "decode report",
		},
		{
			name: "wrong schema",
			prepare: func(t *testing.T) string {
				path := filepath.Join(t.TempDir(), "wrong-schema.json")
				if err := os.WriteFile(path, []byte(`{"schema":"other/v1"}`), 0o600); err != nil {
					t.Fatalf("WriteFile wrong schema: %v", err)
				}
				return path
			},
			wantErr: "unsupported report schema",
		},
		{
			name: "account mismatch",
			prepare: func(t *testing.T) string {
				return writeBaseline(t, func(r *replay.Report) {
					r.Account = identity.AccountRef{Tenant: "other", Platform: "terminal", Account: "local"}
				})
			},
			wantErr: "diff account mismatch",
		},
		{
			name: "window mismatch",
			prepare: func(t *testing.T) string {
				return writeBaseline(t, func(r *replay.Report) {
					r.From = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
					r.To = time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
				})
			},
			wantErr: "diff window mismatch",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			baselinePath := tc.prepare(t)
			out := filepath.Join(t.TempDir(), "diff.json")
			var stdout, stderr bytes.Buffer
			code := run([]string{
				"-config", env.configPath,
				"-account", "default/terminal/local",
				"-baseline", baselinePath,
				"-out", out,
				"-fail-on-diff",
			}, &stdout, &stderr)
			if code != exitError {
				t.Fatalf("code = %d, want %d (stderr: %s)", code, exitError, stderr.String())
			}
			if !strings.Contains(stderr.String(), tc.wantErr) {
				t.Fatalf("stderr = %q, want contains %q", stderr.String(), tc.wantErr)
			}
			if stdout.Len() != 0 {
				t.Fatalf("stdout = %q, want empty", stdout.String())
			}
			if _, err := os.Stat(out); !os.IsNotExist(err) {
				t.Fatalf("malformed baseline still wrote output: %v", err)
			}
		})
	}
}

func TestReplayCLIReversedAndInvalidBounds(t *testing.T) {
	env := newTestEnv(t)
	cases := []struct {
		name    string
		args    []string
		wantErr string
	}{
		{
			name:    "reversed RFC3339 bounds",
			args:    []string{"-from", "2026-12-02T00:00:00Z", "-to", "2026-12-01T23:59:59Z"},
			wantErr: "remilia-replay: --from must not be after --to",
		},
		{
			name:    "reversed date bounds",
			args:    []string{"-from", "2026-12-02", "-to", "2026-12-01"},
			wantErr: "remilia-replay: --from must not be after --to",
		},
		{
			name:    "invalid to bound",
			args:    []string{"-to", "not-a-time"},
			wantErr: "remilia-replay: --to:",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out := filepath.Join(t.TempDir(), "report.json")
			args := append([]string{
				"-config", env.configPath,
				"-account", "default/terminal/local",
				"-out", out,
			}, tc.args...)
			var stdout, stderr bytes.Buffer
			if code := run(args, &stdout, &stderr); code != exitUsage {
				t.Fatalf("code = %d, want %d (stderr: %s)", code, exitUsage, stderr.String())
			}
			if !strings.Contains(stderr.String(), tc.wantErr) {
				t.Fatalf("stderr = %q, want contains %q", stderr.String(), tc.wantErr)
			}
			if stdout.Len() != 0 {
				t.Fatalf("stdout = %q, want empty", stdout.String())
			}
			if _, err := os.Stat(out); !os.IsNotExist(err) {
				t.Fatalf("invalid bounds wrote report: %v", err)
			}
		})
	}
}

func TestReplayCLIRedisSpoolValidation(t *testing.T) {
	accountBlock := `
accounts:
  - tenant: default
    platform: terminal
    account: local
    terminal: {chat_id: terminal}
`
	cases := []struct {
		name    string
		body    string
		wantErr string
	}{
		{
			name: "process mode rejects redis spool",
			body: `version: 1
node: {id: test}
state: {backend: memory}
ha:
  mode: process
  lease: {backend: memory}
  spool: {backend: redis, addr: "127.0.0.1:6379"}
  outbox: {backend: file}
` + accountBlock,
			wantErr: "config: ha.mode process requires spool wal and outbox file",
		},
		{
			name: "node mode redis spool requires addr",
			body: `version: 1
node: {id: test}
state: {backend: redis}
ha:
  mode: node
  lease: {backend: etcd, endpoints: ["etcd.internal:2379"]}
  spool: {backend: redis}
  outbox: {backend: file}
` + accountBlock,
			wantErr: "ha.mode node requires ha.spool.addr with a shared Redis address",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfgPath := writeReplayConfig(t, tc.body)
			out := filepath.Join(t.TempDir(), "report.json")
			var stdout, stderr bytes.Buffer
			code := run([]string{
				"-config", cfgPath,
				"-account", "default/terminal/local",
				"-out", out,
			}, &stdout, &stderr)
			if code != exitError {
				t.Fatalf("code = %d, want %d (stderr: %s)", code, exitError, stderr.String())
			}
			if !strings.Contains(stderr.String(), tc.wantErr) {
				t.Fatalf("stderr = %q, want contains %q", stderr.String(), tc.wantErr)
			}
			if stdout.Len() != 0 {
				t.Fatalf("stdout = %q, want empty", stdout.String())
			}
			if _, err := os.Stat(out); !os.IsNotExist(err) {
				t.Fatalf("rejected redis config wrote report: %v", err)
			}
		})
	}
}
