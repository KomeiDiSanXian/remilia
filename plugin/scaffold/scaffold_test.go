package scaffold_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/plugin/scaffold"
	"github.com/KomeiDiSanXian/remilia/v2/plugin/wasm/harness"
)

func repoRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	return root
}

// 回归 #743：scaffold 生成的 SDK 模块版本必须与 version.json framework 一致，
// 防止再次固定到不存在的预发布版本号导致外部插件构建失败。
func TestSDKModuleVersionMatchesVersionJSON(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(repoRoot(t), "version.json"))
	if err != nil {
		t.Fatalf("read version.json: %v", err)
	}
	var version struct {
		Framework string `json:"framework"`
	}
	if err := jsonx.Unmarshal(data, &version); err != nil {
		t.Fatalf("parse version.json: %v", err)
	}
	if version.Framework == "" {
		t.Fatal("version.json framework is empty")
	}
	want := "v" + version.Framework
	if scaffold.SDKModuleVersion != want {
		t.Fatalf("scaffold.SDKModuleVersion = %q, want %q from version.json framework %q", scaffold.SDKModuleVersion, want, version.Framework)
	}
}

func TestGenerateGoModUsesFrameworkVersion(t *testing.T) {
	root := repoRoot(t)
	wantRequire := "require github.com/KomeiDiSanXian/remilia/v2 " + scaffold.SDKModuleVersion
	cases := []struct {
		name        string
		sdkPath     string
		wantReplace bool
	}{
		{name: "without sdk path"},
		{name: "with sdk path", sdkPath: root, wantReplace: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "version-demo")
			if _, err := scaffold.Generate(dir, scaffold.Options{Name: "version-demo", SDKPath: tc.sdkPath}); err != nil {
				t.Fatalf("Generate: %v", err)
			}
			data, err := os.ReadFile(filepath.Join(dir, "go.mod"))
			if err != nil {
				t.Fatalf("read generated go.mod: %v", err)
			}
			text := string(data)
			if !strings.Contains(text, wantRequire+"\n") {
				t.Fatalf("go.mod missing %q:\n%s", wantRequire, text)
			}
			replacePrefix := "replace github.com/KomeiDiSanXian/remilia/v2 => "
			if tc.wantReplace {
				wantReplace := replacePrefix + filepath.ToSlash(root)
				if !strings.Contains(text, wantReplace+"\n") {
					t.Fatalf("go.mod missing %q:\n%s", wantReplace, text)
				}
			} else if strings.Contains(text, replacePrefix) {
				t.Fatalf("go.mod without SDKPath unexpectedly contains replace:\n%s", text)
			}
		})
	}
}

func TestGenerateWritesBuildableProject(t *testing.T) {
	root := repoRoot(t)
	dir := filepath.Join(t.TempDir(), "echo-demo")
	opts := scaffold.Options{
		Name:    "echo-demo",
		SDKPath: root,
	}
	result, err := scaffold.Generate(dir, opts)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if result.Name != "echo-demo" {
		t.Fatalf("result name = %q", result.Name)
	}
	wantFiles := []string{
		"go.mod", "manifest.json", "config.schema.json", "config.yaml", "plugin.yaml",
		"plugin.go", "main.go", "plugin_test.go", "remilia.yaml", "README.md", ".gitignore",
		"fixtures/ping_emits_pong.json", "fixtures/state_denied.json",
	}
	for _, rel := range wantFiles {
		if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(rel))); err != nil {
			t.Fatalf("missing generated file %s: %v", rel, err)
		}
	}
	manifest, err := harness.LoadManifestFile(filepath.Join(dir, "manifest.json"))
	if err != nil {
		t.Fatalf("LoadManifestFile: %v", err)
	}
	if manifest.Name != "echo-demo" || manifest.Version != "1.0.0" || manifest.Scope != plugin.ScopeAccount {
		t.Fatalf("manifest = %+v", manifest)
	}
	if !manifest.HasCapability(plugin.CapabilityConfig) || !manifest.HasCapability(plugin.CapabilityState) {
		t.Fatalf("manifest capabilities = %v", manifest.Capabilities)
	}
	schema, err := harness.LoadConfigSchemaFile(filepath.Join(dir, "config.schema.json"))
	if err != nil {
		t.Fatalf("LoadConfigSchemaFile: %v", err)
	}
	if err := plugin.ValidateConfigSchema(schema); err != nil {
		t.Fatalf("generated schema invalid: %v", err)
	}
	readme, err := os.ReadFile(filepath.Join(dir, "README.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"plugin-sign sign", "plugin-sign verify", "pluginlint", "remilia --config remilia.yaml --check", "remilia plugin test"} {
		if !strings.Contains(string(readme), want) {
			t.Fatalf("README missing workflow step %q", want)
		}
	}

	// 重复生成（--force）必须产生逐字节一致的项目文件，不追加重复内容。
	firstDigest := dirDigest(t, dir)
	if _, err := scaffold.Generate(dir, scaffold.Options{Name: "echo-demo", SDKPath: root, Force: true}); err != nil {
		t.Fatalf("Generate force: %v", err)
	}
	secondDigest := dirDigest(t, dir)
	if firstDigest != secondDigest {
		t.Fatalf("regenerated project differs: %s != %s", firstDigest, secondDigest)
	}

	// 无网络、空模块缓存下构建与项目测试必须成功（纯 Go SDK + stdlib）。
	emptyModCache := filepath.Join(t.TempDir(), "modcache")
	env := append(os.Environ(), "GOWORK=off", "GOPROXY=off", "GOMODCACHE="+emptyModCache)
	run := func(name string, args ...string) {
		t.Helper()
		cmd := exec.CommandContext(context.Background(), name, args...)
		cmd.Dir = dir
		cmd.Env = env
		output, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s %s failed: %v\n%s", name, strings.Join(args, " "), err, output)
		}
	}
	run("go", "build", "-o", filepath.Join(dir, "build-tool.exe"), ".")
	run("go", "test", "./...")
	artifact := filepath.Join(dir, "plugin.wasm")
	run("go", "run", ".", "-out", artifact)
	info, err := os.Stat(artifact)
	if err != nil || info.Size() == 0 {
		t.Fatalf("artifact = %v, %v", info, err)
	}

	// 生成的示例 fixture 必须通过 harness 的真实 wasm 沙箱执行。
	report, err := harness.RunProjectTests(context.Background(), harness.ProjectTestOptions{
		Dir:         dir,
		NoBuild:     true,
		TempBaseDir: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("RunProjectTests: %v", err)
	}
	if report.Failed != 0 || report.Passed < 2 {
		t.Fatalf("report = %+v, want >=2 passed and 0 failed", report)
	}
	for _, result := range report.Fixtures {
		if !result.Passed {
			t.Fatalf("fixture %s failed: %s", result.Name, result.Error)
		}
	}
}

func dirDigest(t *testing.T, dir string) string {
	t.Helper()
	files := make(map[string]string)
	err := filepath.WalkDir(dir, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if entry.Name() == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if rel == "build-tool.exe" {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		files[rel] = string(data)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return scaffold.FileDigest(files)
}

func TestGenerateValidatesOptionsAndExistingDirectory(t *testing.T) {
	cases := []struct {
		name string
		opts scaffold.Options
		want string
	}{
		{name: "empty name", opts: scaffold.Options{}, want: "name is required"},
		{name: "bad name", opts: scaffold.Options{Name: "Bad Name"}, want: "invalid plugin name"},
		{name: "traversal", opts: scaffold.Options{Name: "../evil"}, want: "invalid plugin name"},
		{name: "slash", opts: scaffold.Options{Name: "foo/bar"}, want: "invalid plugin name"},
		{name: "backslash", opts: scaffold.Options{Name: `foo\bar`}, want: "invalid plugin name"},
		{name: "colon", opts: scaffold.Options{Name: "foo:bar"}, want: "invalid plugin name"},
		{name: "dotdot", opts: scaffold.Options{Name: "foo..bar"}, want: "invalid plugin name"},
		{name: "leading dot", opts: scaffold.Options{Name: ".hidden"}, want: "invalid plugin name"},
		{name: "leading dash", opts: scaffold.Options{Name: "-bad"}, want: "invalid plugin name"},
		{name: "leading underscore", opts: scaffold.Options{Name: "_bad"}, want: "invalid plugin name"},
		{name: "too long", opts: scaffold.Options{Name: strings.Repeat("a", plugin.MaxPluginNameLength+1)}, want: "invalid plugin name"},
		{name: "reserved", opts: scaffold.Options{Name: "trust"}, want: "reserved"},
		{name: "bad version", opts: scaffold.Options{Name: "echo", Version: "v1.0.0"}, want: "invalid version"},
		{name: "bad scope", opts: scaffold.Options{Name: "echo", Scope: "global"}, want: "invalid scope"},
		{name: "bad capability", opts: scaffold.Options{Name: "echo", Capabilities: []string{"network"}}, want: "invalid capability"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := scaffold.Generate(filepath.Join(t.TempDir(), "out"), tc.opts); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Generate error = %v, want %q", err, tc.want)
			}
		})
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "user.txt"), []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := scaffold.Generate(dir, scaffold.Options{Name: "echo"}); err == nil || !strings.Contains(err.Error(), "not empty") {
		t.Fatalf("Generate non-empty err = %v, want not empty", err)
	}
	if _, err := scaffold.Generate(dir, scaffold.Options{Name: "echo", Force: true}); err != nil {
		t.Fatalf("Generate force: %v", err)
	}
	if opts, err := scaffold.NormalizeOptions(scaffold.Options{Name: "echo-demo.v2_1"}); err != nil || opts.Name != "echo-demo.v2_1" {
		t.Fatalf("NormalizeOptions valid shared identifier = (%+v, %v)", opts, err)
	}
	if data, err := os.ReadFile(filepath.Join(dir, "user.txt")); err != nil || string(data) != "keep" {
		t.Fatalf("force overwrote unrelated user file: %q, %v", data, err)
	}
}

func TestScaffoldSchemaExercisesNewConfigFieldFeatures(t *testing.T) {
	schema := scaffold.SchemaFields("echo")
	byKey := make(map[string]plugin.ConfigField, len(schema))
	for _, field := range schema {
		byKey[field.Key] = field
	}
	if got := byKey["mode"]; len(got.Enum) == 0 {
		t.Fatal("mode field missing enum")
	}
	if got := byKey["state_namespace"]; got.Pattern == "" {
		t.Fatal("state_namespace field missing pattern")
	}
	if got := byKey["max_reply_chars"]; got.Min == nil || got.Max == nil {
		t.Fatal("max_reply_chars missing min/max")
	}
	if got := byKey["api_token"]; !got.IsSecret() {
		t.Fatal("api_token must be secret")
	}
	if got := byKey["data_file"]; got.Type != plugin.ConfigTypeFilePath {
		t.Fatalf("data_file type = %q", got.Type)
	}
	fallback := byKey["fallback_chat"]
	if fallback.RequiredIf == nil || fallback.RequiredIf.Key != "mode" {
		t.Fatalf("fallback_chat required_if = %+v", fallback.RequiredIf)
	}
	if _, err := plugin.ValidateConfig(schema, map[string]any{"mode": "fallback"}); err == nil || !strings.Contains(err.Error(), "fallback_chat") {
		t.Fatalf("conditional required error = %v", err)
	}
	if _, err := plugin.ValidateConfig(schema, map[string]any{"mode": "nope"}); err == nil || !strings.Contains(err.Error(), "enum") && !strings.Contains(err.Error(), "not one of") {
		t.Fatalf("enum error = %v", err)
	}
}
