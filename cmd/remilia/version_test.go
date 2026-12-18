package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// TestMakefileVersionDoesNotUseV1Tags 覆盖 #257/#387：仓库只有 v1 标签时，
// make print-version 必须显式输出 dev，且版本探测不能产生噪音或遗留 NUL 文件。
func TestMakefileVersionDoesNotUseV1Tags(t *testing.T) {
	if _, err := exec.LookPath("make"); err != nil {
		t.Skip("make is not installed")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}

	repo := t.TempDir()
	data, err := os.ReadFile(filepath.Join("..", "..", "Makefile"))
	if err != nil {
		t.Fatalf("read Makefile: %v", err)
	}
	if err := os.WriteFile(filepath.Join(repo, "Makefile"), data, 0o600); err != nil {
		t.Fatalf("copy Makefile: %v", err)
	}
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	runGit("init", "-q")
	runGit("config", "user.email", "ci@example.invalid")
	runGit("config", "user.name", "ci")
	runGit("commit", "--allow-empty", "-q", "-m", "init")
	runGit("tag", "v1.83.1")

	var env []string
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		switch name {
		case "VERSION", "FRAMEWORK_VERSION", "DIST_TAG", "FRAMEWORK_TAG", "BUILD_TIME":
			continue
		}
		env = append(env, kv)
	}
	env = append(env, "BUILD_TIME=2026-01-01T00:00:00Z")

	runMake := func(target string) string {
		t.Helper()
		cmd := exec.Command("make", "--no-print-directory", "-C", repo, target)
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("make %s: %v\n%s", target, err, out)
		}
		if strings.Contains(string(out), "fatal:") {
			t.Fatalf("make %s leaked git describe noise: %s", target, out)
		}
		// Windows 上 NUL 是保留设备名，os.Stat 总会成功；该回归只针对 POSIX。
		if runtime.GOOS != "windows" {
			if _, statErr := os.Stat(filepath.Join(repo, "NUL")); !os.IsNotExist(statErr) {
				t.Fatalf("make %s created stray NUL file (stat err=%v)", target, statErr)
			}
		}
		return string(out)
	}

	// 无版本目标不应触发清晰的 git 探测错误。
	runMake("clean")
	out := runMake("print-version")
	values := make(map[string]string, 2)
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		key, value, ok := strings.Cut(strings.TrimSpace(line), "=")
		if ok {
			values[key] = value
		}
	}
	if values["distribution"] != "dev" {
		t.Fatalf("distribution version with only v1 tag = %q, want dev", values["distribution"])
	}
	if values["framework"] != "dev" {
		t.Fatalf("framework version with only v1 tag = %q, want dev", values["framework"])
	}
	for name, value := range values {
		if strings.HasPrefix(value, "v1.") || strings.HasPrefix(value, "1.") {
			t.Fatalf("%s version %q must never be v1 on the v2 branch", name, value)
		}
	}
}

// TestBuildVersionNeverReportsV1 覆盖 #257：即使外部 ldflags 注入 v1 版本，
// --version、/healthz、启动日志和插件 VersionInfo 使用的版本也会回退到 dev。
func TestBuildVersionNeverReportsV1(t *testing.T) {
	cases := map[string]string{
		"v1.83.1-170-gc0411fdd": "dev",
		"1.83.1":                "dev",
		"v2.0.0":                "v2.0.0",
		"remilia-v2.0.1":        "remilia-v2.0.1",
		"dev":                   "dev",
		"":                      "dev",
	}
	for input, want := range cases {
		if got := normalizeBuildVersion(input); got != want {
			t.Errorf("normalizeBuildVersion(%q) = %q, want %q", input, got, want)
		}
	}

	oldVersion, oldDistribution, oldFramework := version, distributionVersion, frameworkVersion
	oldCommit, oldDate := commit, date
	t.Cleanup(func() {
		version, distributionVersion, frameworkVersion = oldVersion, oldDistribution, oldFramework
		commit, date = oldCommit, oldDate
	})
	commit = "abc1234"
	date = "2026-12-13T00:00:00Z"

	// 旧的 main.version 注入点报告 v1 时必须回落 dev。
	version = "v1.83.1-170-gc0411fdd"
	distributionVersion = ""
	frameworkVersion = "v1.83.1"
	for name, lines := range map[string][]string{
		"versionInfo":        {versionInfo()},
		"currentVersionInfo": {currentVersionInfo().Distribution, currentVersionInfo().Framework},
	} {
		for _, line := range lines {
			if strings.Contains(line, "v1.") {
				t.Fatalf("%s leaked v1 version: %q", name, line)
			}
		}
	}
	if info := currentVersionInfo(); info.Distribution != "dev" || info.Framework != "dev" {
		t.Fatalf("currentVersionInfo = %+v, want dev/dev", info)
	}

	// 新的 distributionVersion 注入点同样不能把 1.x 报出去。
	version = "dev"
	distributionVersion = "1.83.1"
	frameworkVersion = "v1.83.1"
	if got := versionInfo(); strings.Contains(got, "v1.") || !strings.Contains(got, "distribution_version=dev") {
		t.Fatalf("versionInfo leaked v1 version: %q", got)
	}
	if got := currentVersionInfo(); got.Distribution != "dev" || got.Framework != "dev" {
		t.Fatalf("currentVersionInfo = %+v, want dev/dev", got)
	}
}

// TestDoctorUsesResolvedDistributionVersion 覆盖 #356：只设置新契约的
// distributionVersion/frameworkVersion 时，doctor JSON 与人类可读状态都要与 --version 一致。
func TestDoctorUsesResolvedDistributionVersion(t *testing.T) {
	oldVersion, oldDistribution, oldFramework := version, distributionVersion, frameworkVersion
	t.Cleanup(func() {
		version, distributionVersion, frameworkVersion = oldVersion, oldDistribution, oldFramework
	})
	version = "dev"
	distributionVersion = "2.0.1"
	frameworkVersion = "v2.0.0"

	path := writeDoctorConfig(t, doctorConfigOptions{})
	var stdout, stderr strings.Builder
	if code := runDoctorCommand([]string{"--config", path, "--json"}, &stdout, &stderr); code != 0 {
		t.Fatalf("doctor --json exit = %d, stderr = %s", code, stderr.String())
	}
	report := decodeDoctorReport(t, stdout.String())
	if report.Version != "2.0.1" || report.FrameworkVersion != "v2.0.0" {
		t.Fatalf("doctor header = version:%q framework:%q, want 2.0.1/v2.0.0",
			report.Version, report.FrameworkVersion)
	}

	stdout.Reset()
	stderr.Reset()
	if code := runDoctorCommand([]string{"--config", path}, &stdout, &stderr); code != 0 {
		t.Fatalf("doctor exit = %d, stderr = %s", code, stderr.String())
	}
	if got := stdout.String(); !strings.Contains(got, "version: distribution=2.0.1 framework=v2.0.0") {
		t.Fatalf("doctor human output missing resolved versions:\n%s", got)
	}
}
