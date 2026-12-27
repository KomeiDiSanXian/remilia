package scaffold_test

import (
	"bytes"
	"context"
	"go/format"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/plugin/scaffold"
)

func TestNativeScaffoldNormalizeManifestAndPackageNames797(t *testing.T) {
	opts, err := scaffold.NormalizeOptions(scaffold.Options{Name: "native-demo", Type: "native"})
	if err != nil {
		t.Fatalf("NormalizeOptions native: %v", err)
	}
	if opts.Type != scaffold.TypeNative {
		t.Fatalf("normalized type = %q, want native", opts.Type)
	}
	manifest := scaffold.Manifest(opts)
	if manifest.Source != plugin.SourceNative || manifest.Isolation != plugin.IsolationInProc {
		t.Fatalf("native manifest source/isolation = %s/%s, want native/inproc", manifest.Source, manifest.Isolation)
	}
	if err := manifest.Validate(); err != nil {
		t.Fatalf("native manifest invalid: %v", err)
	}
	if !manifest.HasCapability(plugin.CapabilityConfig) || !manifest.HasCapability(plugin.CapabilityState) {
		t.Fatalf("native default capabilities = %v", manifest.Capabilities)
	}

	defaultOpts, err := scaffold.NormalizeOptions(scaffold.Options{Name: "wasm-demo"})
	if err != nil {
		t.Fatalf("NormalizeOptions default: %v", err)
	}
	if defaultOpts.Type != scaffold.TypeWASM {
		t.Fatalf("default type = %q, want wasm", defaultOpts.Type)
	}
	if m := scaffold.Manifest(defaultOpts); m.Source != plugin.SourceWASM || m.Isolation != plugin.IsolationSandbox {
		t.Fatalf("default manifest source/isolation = %s/%s, want wasm/sandbox", m.Source, m.Isolation)
	}
	if _, err := scaffold.NormalizeOptions(scaffold.Options{Name: "bad", Type: "process"}); err == nil || !strings.Contains(err.Error(), "invalid type") {
		t.Fatalf("invalid type err = %v", err)
	}

	for _, tc := range []struct {
		name      string
		wantPkg   string
		wantScope string
	}{
		{name: "my-plugin", wantPkg: "package my_plugin", wantScope: "plugin.ScopeAccount"},
		{name: "9lives", wantPkg: "package plugin_9lives", wantScope: "plugin.ScopeAccount"},
		{name: "type", wantPkg: "package plugin_type", wantScope: "plugin.ScopeAccount"},
		{name: "node-plugin", wantPkg: "package node_plugin", wantScope: "plugin.ScopeNode"},
	} {
		scope := "account"
		if tc.wantScope == "plugin.ScopeNode" {
			scope = "node"
		}
		dir := filepath.Join(t.TempDir(), tc.name)
		if _, err := scaffold.Generate(dir, scaffold.Options{Name: tc.name, Type: "native", Scope: scope, SDKPath: repoRoot(t)}); err != nil {
			t.Fatalf("Generate %s: %v", tc.name, err)
		}
		pluginGo, err := os.ReadFile(filepath.Join(dir, "plugin.go"))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(pluginGo), tc.wantPkg+"\n") {
			t.Fatalf("%s plugin.go missing %q", tc.name, tc.wantPkg)
		}
		if !strings.Contains(string(pluginGo), tc.wantScope) {
			t.Fatalf("%s plugin.go missing scope %q", tc.name, tc.wantScope)
		}
	}
}

func TestNativeScaffoldGeneratedProjectAndOfflineTests797(t *testing.T) {
	root := repoRoot(t)
	dir := filepath.Join(t.TempDir(), "native-demo")
	opts := scaffold.Options{
		Name:         "native-demo",
		Version:      "1.2.3",
		Scope:        "account",
		Capabilities: []string{"config", "state", "http"},
		Type:         "native",
		SDKPath:      root,
	}
	result, err := scaffold.Generate(dir, opts)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if result.Name != "native-demo" {
		t.Fatalf("result = %+v", result)
	}
	wantFiles := []string{
		"go.mod", "go.sum", "plugin.yaml", "config.go", "plugin.go", "handler.go",
		"plugin_test.go", "examples/config.yaml", "docs/README.md", ".gitignore",
	}
	for _, rel := range wantFiles {
		info, err := os.Stat(filepath.Join(dir, filepath.FromSlash(rel)))
		if err != nil || info.IsDir() {
			t.Fatalf("missing generated native file %s: %v", rel, err)
		}
	}

	descriptorData, err := os.ReadFile(filepath.Join(dir, "plugin.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var descriptor struct {
		Schema int    `yaml:"schema"`
		Name   string `yaml:"name"`
		Type   string `yaml:"type"`
	}
	if err := yaml.Unmarshal(descriptorData, &descriptor); err != nil {
		t.Fatalf("parse plugin.yaml: %v", err)
	}
	if descriptor.Schema != scaffold.ProjectSchema || descriptor.Name != "native-demo" || descriptor.Type != scaffold.TypeNative {
		t.Fatalf("plugin.yaml = %+v", descriptor)
	}

	goMod, err := os.ReadFile(filepath.Join(dir, "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(goMod), "require github.com/KomeiDiSanXian/remilia/v2 "+scaffold.SDKModuleVersion) ||
		!strings.Contains(string(goMod), "replace github.com/KomeiDiSanXian/remilia/v2 => "+filepath.ToSlash(root)) {
		t.Fatalf("native go.mod missing require/replace:\n%s", goMod)
	}
	if _, err := os.Stat(filepath.Join(dir, "go.sum")); err != nil {
		t.Fatalf("native project missing go.sum for offline SDK replace: %v", err)
	}

	readme, err := os.ReadFile(filepath.Join(dir, "docs", "README.md"))
	if err != nil {
		t.Fatal(err)
	}
	readmeText := string(readme)
	for _, want := range []string{
		"remilia plugin new", "--type native", "GOWORK=off go test ./...",
		"remilia plugin validate --dir .", "remilia plugin validate --dir . --json",
		"examples/config.yaml", "ReloadConfig", "plugin.NewResources", "WASM",
		"进程内可信代码", "Capabilities", "Deps", "WatchDependency",
	} {
		if !strings.Contains(readmeText, want) {
			t.Fatalf("native README missing %q", want)
		}
	}
	exampleConfig, err := os.ReadFile(filepath.Join(dir, "examples", "config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"plugins:", "native-demo:", "greeting: hello", "count: 3", "timeout: 5s"} {
		if !strings.Contains(string(exampleConfig), want) {
			t.Fatalf("examples/config.yaml missing %q:\n%s", want, exampleConfig)
		}
	}

	// 生成代码 gofmt 干净，且只导入公共包（绝无 internal/ 或 cmd/）。
	var sourceFiles []string
	err = filepath.WalkDir(dir, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		if strings.HasSuffix(entry.Name(), ".go") {
			sourceFiles = append(sourceFiles, path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	var imports []string
	for _, path := range sourceFiles {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		formatted, err := format.Source(data)
		if err != nil {
			t.Fatalf("format %s: %v", path, err)
		}
		if !bytes.Equal(formatted, data) {
			t.Fatalf("generated file %s is not gofmt-clean", path)
		}
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, path, data, parser.ImportsOnly)
		if err != nil {
			t.Fatalf("parse %s: %v", path, err)
		}
		for _, imp := range file.Imports {
			importPath := strings.Trim(imp.Path.Value, "\"")
			imports = append(imports, importPath)
			if strings.Contains(importPath, "/internal/") || strings.Contains(importPath, "/cmd/") ||
				importPath == "github.com/KomeiDiSanXian/remilia/v2/internal" ||
				importPath == "github.com/KomeiDiSanXian/remilia/v2/cmd" {
				t.Fatalf("%s imports forbidden framework package %q", path, importPath)
			}
		}
	}
	allowedFramework := map[string]bool{
		"github.com/KomeiDiSanXian/remilia/v2/plugin":            true,
		"github.com/KomeiDiSanXian/remilia/v2/engine":            true,
		"github.com/KomeiDiSanXian/remilia/v2/event":             true,
		"github.com/KomeiDiSanXian/remilia/v2/command":           true,
		"github.com/KomeiDiSanXian/remilia/v2/state":             true,
		"github.com/KomeiDiSanXian/remilia/v2/plugin/plugintest": true,
	}
	for _, importPath := range imports {
		if strings.HasPrefix(importPath, "github.com/KomeiDiSanXian/remilia/v2/") && !allowedFramework[importPath] {
			t.Fatalf("generated native project imports unexpected framework package %q", importPath)
		}
	}

	// pluginlint 静态校验生成项目的 Go Manifest 与包级可变状态。
	lint := exec.CommandContext(context.Background(), "go", "run", "./tools/pluginlint", dir)
	lint.Dir = root
	lint.Env = append(os.Environ(), "GOWORK=off")
	if output, err := lint.CombinedOutput(); err != nil {
		t.Fatalf("pluginlint generated native project: %v\n%s", err, output)
	}

	// 本地 SDK replace + 离线 module cache 下 go test ./... 通过。
	goTest := exec.CommandContext(context.Background(), "go", "test", "./...")
	goTest.Dir = dir
	goTest.Env = append(os.Environ(), "GOWORK=off", "GOPROXY=off")
	if output, err := goTest.CombinedOutput(); err != nil {
		t.Fatalf("generated native go test: %v\n%s", err, output)
	}

	// --force 幂等：重复生成相同内容，不触碰无关文件。
	firstDigest := dirDigest(t, dir)
	if err := os.WriteFile(filepath.Join(dir, "user.txt"), []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := scaffold.Generate(dir, scaffold.Options{
		Name: "native-demo", Version: "1.2.3", Scope: "account",
		Capabilities: []string{"config", "state", "http"}, Type: "native", SDKPath: root, Force: true,
	}); err != nil {
		t.Fatalf("Generate force: %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(dir, "user.txt")); err != nil || string(data) != "keep" {
		t.Fatalf("force overwrote unrelated file: %q, %v", data, err)
	}
	if err := os.Remove(filepath.Join(dir, "user.txt")); err != nil {
		t.Fatal(err)
	}
	if secondDigest := dirDigest(t, dir); firstDigest != secondDigest {
		t.Fatalf("repeated native generation is not deterministic: %s != %s", firstDigest, secondDigest)
	}
}
