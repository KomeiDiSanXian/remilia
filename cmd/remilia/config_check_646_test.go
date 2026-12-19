package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/doctor"
)

func checkConfig646(t *testing.T, body string) (string, string, error) {
	t.Helper()
	path := writeConfig(t, body)
	var stdout, stderr bytes.Buffer
	err := runWith(context.Background(), []string{"--check", "--config", path}, &stdout, &stderr)
	return stdout.String(), stderr.String(), err
}

func sharedDirsConfig646(root string, extra string) string {
	return fmt.Sprintf(`version: 1
%s
accounts:
  - tenant: t
    account: "1"
    onebot: {mode: reverse, listen: "127.0.0.1:18080"}
    spool_dir: %q
    outbox_dir: %q
    state_dir: %q
  - tenant: t
    account: "2"
    onebot: {mode: reverse, listen: "127.0.0.1:18081"}
    spool_dir: %q
    outbox_dir: %q
    state_dir: %q
`,
		extra,
		filepath.ToSlash(filepath.Join(root, "shared-spool")),
		filepath.ToSlash(filepath.Join(root, "shared-outbox")),
		filepath.ToSlash(filepath.Join(root, "shared-state")),
		filepath.ToSlash(filepath.Join(root, "shared-spool")),
		filepath.ToSlash(filepath.Join(root, "shared-outbox")),
		filepath.ToSlash(filepath.Join(root, "shared-state")),
	)
}

// TestCheckRejectsTopologyCollisionsAndNodeFileOutbox646 回归 #646：
// --check 对重复监听、共享目录与 node+file outbox 返回非零错误并给出可操作
// 提示，且同一非法配置重复校验结果确定、不产生目录副作用。
func TestCheckRejectsTopologyCollisionsAndNodeFileOutbox646(t *testing.T) {
	root := t.TempDir()
	duplicateListen := fmt.Sprintf(`version: 1
accounts:
  - tenant: t
    account: "1"
    onebot: {mode: reverse, listen: "127.0.0.1:18080"}
    spool_dir: %q
    outbox_dir: %q
    state_dir: %q
  - tenant: t
    account: "2"
    onebot: {mode: reverse, listen: "127.0.0.1:18080"}
    spool_dir: %q
    outbox_dir: %q
    state_dir: %q
`,
		filepath.ToSlash(filepath.Join(root, "a", "spool")),
		filepath.ToSlash(filepath.Join(root, "a", "outbox")),
		filepath.ToSlash(filepath.Join(root, "a", "state")),
		filepath.ToSlash(filepath.Join(root, "b", "spool")),
		filepath.ToSlash(filepath.Join(root, "b", "outbox")),
		filepath.ToSlash(filepath.Join(root, "b", "state")),
	)
	nodeFile := `version: 1
state: {backend: redis, addr: "redis.internal:6379"}
ha:
  mode: node
  profile: strict
  lease: {backend: etcd, endpoints: ["etcd.internal:2379"]}
  spool: {backend: redis, addr: "redis.internal:6379"}
  outbox: {backend: file}
accounts:
  - tenant: t
    account: "1"
    onebot: {mode: reverse, listen: "127.0.0.1:18080"}
`
	cases := []struct {
		name string
		body string
		want []string
	}{
		{
			name: "duplicate account listen",
			body: duplicateListen,
			want: []string{"listen address collision", "t/onebot/1", "t/onebot/2", "127.0.0.1:18080"},
		},
		{
			name: "shared account dirs",
			body: sharedDirsConfig646(root, ""),
			want: []string{"directory collision", "spool_dir", "t/onebot/1", "t/onebot/2", "allow_unsafe_shared_dirs"},
		},
		{
			name: "node file outbox",
			body: nodeFile,
			want: []string{"ha.mode node", "ha.outbox.backend", "allow_unsafe_file", "data loss"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := writeConfig(t, tc.body)
			var firstOut, firstErrBuf bytes.Buffer
			firstErr := runWith(context.Background(), []string{"--check", "--config", path}, &firstOut, &firstErrBuf)
			if firstErr == nil {
				t.Fatal("--check accepted invalid topology config")
			}
			if firstOut.Len() != 0 {
				t.Fatalf("--check wrote stdout on error: %q", firstOut.String())
			}
			for _, want := range tc.want {
				if !strings.Contains(firstErr.Error(), want) {
					t.Fatalf("--check error = %q, want substring %q", firstErr, want)
				}
			}
			// 重复 --check 结果稳定（不依赖目录是否创建）。
			var secondOut, secondErrBuf bytes.Buffer
			secondErr := runWith(context.Background(), []string{"--check", "--config", path}, &secondOut, &secondErrBuf)
			if secondErr == nil || secondErr.Error() != firstErr.Error() {
				t.Fatalf("repeated --check error = %v, want same as %v", secondErr, firstErr)
			}
		})
	}
	// --check 只做静态校验，不应创建任何数据目录。
	for _, rel := range []string{"a", "b", "shared-spool", "shared-outbox", "shared-state"} {
		if _, err := os.Stat(filepath.Join(root, rel)); !os.IsNotExist(err) {
			t.Fatalf("--check created data path %q: %v", rel, err)
		}
	}
}

// TestCheckAllowsValidTopologiesAndUnsafeOptIns646 验证正常多账号默认/独立目录、
// 显式 unsafe opt-in 与 node+Redis 可通过 --check（opt-in 仅放行对应风险项）。
func TestCheckAllowsValidTopologiesAndUnsafeOptIns646(t *testing.T) {
	root := t.TempDir()
	validMulti := fmt.Sprintf(`version: 1
admin: {listen: "127.0.0.1:18090"}
observability:
  pprof: {enabled: true, listen: "127.0.0.1:18091"}
accounts:
  - tenant: t
    account: "1"
    onebot: {mode: reverse, listen: "127.0.0.1:18080"}
    spool_dir: %q
    outbox_dir: %q
    state_dir: %q
  - tenant: t
    account: "2"
    onebot: {mode: reverse, listen: "127.0.0.2:18080"}
    spool_dir: %q
    outbox_dir: %q
    state_dir: %q
`,
		filepath.ToSlash(filepath.Join(root, "one", "spool")),
		filepath.ToSlash(filepath.Join(root, "one", "outbox")),
		filepath.ToSlash(filepath.Join(root, "one", "state")),
		filepath.ToSlash(filepath.Join(root, "two", "spool")),
		filepath.ToSlash(filepath.Join(root, "two", "outbox")),
		filepath.ToSlash(filepath.Join(root, "two", "state")),
	)
	optInShared := sharedDirsConfig646(root, "ha: {allow_unsafe_shared_dirs: true}")
	nodeRedis := `version: 1
state: {backend: redis, addr: "redis.internal:6379"}
ha:
  mode: node
  profile: strict
  lease: {backend: etcd, endpoints: ["etcd.internal:2379"]}
  spool:
    backend: redis
    addr: "redis.internal:6379"
    username: "${TEST_REDIS_USER_646}"
    password: "${TEST_REDIS_PASS_646}"
  outbox: {backend: redis, addr: "redis.internal:6379"}
accounts:
  - tenant: t
    account: "1"
    onebot: {mode: reverse, listen: "127.0.0.1:18080"}
`
	nodeFileOptIn := strings.Replace(nodeRedis, `outbox: {backend: redis, addr: "redis.internal:6379"}`, `outbox: {backend: file, allow_unsafe_file: true}`, 1)
	for _, tc := range []struct {
		name string
		body string
	}{
		{"distinct multi-account defaults and pprof", validMulti},
		{"shared dirs opt-in", optInShared},
		{"node redis outbox", nodeRedis},
		{"node file outbox explicit opt-in", nodeFileOptIn},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TEST_REDIS_USER_646", "")
			t.Setenv("TEST_REDIS_PASS_646", "")
			stdout, stderr, err := checkConfig646(t, tc.body)
			if err != nil {
				t.Fatalf("--check rejected valid config: %v (stdout=%q stderr=%q)", err, stdout, stderr)
			}
		})
	}
}

// TestDoctorCLIReportsTopologyCollisionsAndOptIns646 回归 #646：doctor 对
// 重复监听/共享目录/node+file 返回失败并在 config 检查中给出冲突双方；
// 显式 opt-in 时 doctor 通过并在 config 检查消息/详情中确认 unsafe 选项。
func TestDoctorCLIReportsTopologyCollisionsAndOptIns646(t *testing.T) {
	root := t.TempDir()
	duplicateListen := `version: 1
accounts:
  - tenant: t
    account: "1"
    onebot: {mode: reverse, listen: "127.0.0.1:18080"}
  - tenant: t
    account: "2"
    onebot: {mode: reverse, listen: "127.0.0.1:18080"}
`
	shared := sharedDirsConfig646(root, "")
	optIn := sharedDirsConfig646(root, "ha:\n  allow_unsafe_shared_dirs: true")
	nodeFile := `version: 1
state: {backend: redis, addr: "redis.internal:6379"}
ha:
  mode: node
  profile: strict
  lease: {backend: etcd, endpoints: ["etcd.internal:2379"]}
  spool: {backend: redis, addr: "redis.internal:6379"}
  outbox: {backend: file}
accounts:
  - tenant: t
    account: "1"
    onebot: {mode: reverse, listen: "127.0.0.1:18080"}
`
	for _, tc := range []struct {
		name string
		body string
		want []string
	}{
		{"duplicate listen", duplicateListen, []string{"listen address collision", "t/onebot/1", "t/onebot/2", "127.0.0.1:18080"}},
		{"shared dirs", shared, []string{"directory collision", "t/onebot/1", "t/onebot/2"}},
		{"node file outbox", nodeFile, []string{"ha.mode node", "ha.outbox.backend", "allow_unsafe_file"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := writeConfig(t, tc.body)
			var stdout, stderr strings.Builder
			if code := runDoctorCommand([]string{"--config", path, "--json"}, &stdout, &stderr); code != 1 {
				t.Fatalf("doctor exit = %d, want 1 (stderr=%s report=%s)", code, stderr.String(), stdout.String())
			}
			report := decodeDoctorReport(t, stdout.String())
			if report.Summary.Fail == 0 {
				t.Fatalf("doctor summary = %+v, want fail", report.Summary)
			}
			var configCheck doctor.Check
			for _, check := range report.Checks {
				if check.Name == "config" {
					configCheck = check
				}
			}
			if configCheck.Status != doctor.StatusFail {
				t.Fatalf("config check = %+v, want fail", configCheck)
			}
			text := configCheck.Message + " " + fmt.Sprint(configCheck.Details)
			for _, want := range tc.want {
				if !strings.Contains(text, want) {
					t.Fatalf("doctor config check = %q details=%v, want substring %q", configCheck.Message, configCheck.Details, want)
				}
			}
		})
	}

	t.Run("shared dirs opt-in acknowledged", func(t *testing.T) {
		path := writeConfig(t, optIn)
		var stdout, stderr strings.Builder
		if code := runDoctorCommand([]string{"--config", path, "--json"}, &stdout, &stderr); code != 0 {
			t.Fatalf("doctor opt-in exit = %d, want 0 (stdout=%s stderr=%s)", code, stdout.String(), stderr.String())
		}
		report := decodeDoctorReport(t, stdout.String())
		if report.Summary.Fail != 0 {
			t.Fatalf("doctor opt-in summary = %+v, want pass/skip", report.Summary)
		}
		configCheck := findDoctorCheck646(t, report, "config")
		if configCheck.Status != doctor.StatusPass ||
			!strings.Contains(configCheck.Message, "unsafe opt-in enabled") ||
			!strings.Contains(configCheck.Message, "ha.allow_unsafe_shared_dirs") {
			t.Fatalf("doctor opt-in config check = %+v, want acknowledgement", configCheck)
		}
		if txt := fmt.Sprint(configCheck.Details); !strings.Contains(txt, "directory") || !strings.Contains(txt, "allowed:true") {
			t.Fatalf("doctor opt-in details = %v, want allowed directory collision recorded", configCheck.Details)
		}
	})

	t.Run("node file opt-in acknowledged", func(t *testing.T) {
		body := strings.Replace(nodeFile, "outbox: {backend: file}", "outbox: {backend: file, allow_unsafe_file: true}", 1)
		path := writeConfig(t, body)
		var stdout, stderr strings.Builder
		if code := runDoctorCommand([]string{"--config", path, "--json"}, &stdout, &stderr); code != 1 {
			// Redis probes may be unreachable in offline tests, but config must pass.
			report := decodeDoctorReport(t, stdout.String())
			configCheck := findDoctorCheck646(t, report, "config")
			if configCheck.Status != doctor.StatusPass {
				t.Fatalf("doctor node+file opt-in config check = %+v, want pass (stderr=%s)", configCheck, stderr.String())
			}
			if !strings.Contains(configCheck.Message, "ha.outbox.allow_unsafe_file") ||
				!strings.Contains(configCheck.Message, "unsafe opt-in enabled") {
				t.Fatalf("doctor node+file opt-in config check = %+v, want acknowledgement", configCheck)
			}
			return
		}
		report := decodeDoctorReport(t, stdout.String())
		configCheck := findDoctorCheck646(t, report, "config")
		if configCheck.Status != doctor.StatusPass ||
			!strings.Contains(configCheck.Message, "ha.outbox.allow_unsafe_file") {
			t.Fatalf("doctor node+file opt-in config check = %+v, want acknowledgement", configCheck)
		}
	})
}

func findDoctorCheck646(t *testing.T, report doctor.Report, name string) doctor.Check {
	t.Helper()
	for _, check := range report.Checks {
		if check.Name == name {
			return check
		}
	}
	t.Fatalf("doctor check %q not found", name)
	return doctor.Check{}
}
