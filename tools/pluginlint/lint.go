// Command pluginlint 检查原生插件包的可变包级状态与插件 Manifest。
//
// 原生 Go 插件同进程、可信；为保持多账号/多实例隔离，插件不得捕获可变包级
// 状态。该检查是保守的启发式：只允许 const、空白标识符、哨兵 error 变量和
// 显式 `//pluginlint:allow` 注释。
//
// 同时静态提取 plugin.Manifest 字面量并调用 Manifest.Validate：声明
// source process 的插件会直接失败（v2 未实现进程运行时，#186/#679）。提供
// -lockfile 时还会检查 lockfile 漂移与外部插件签名。
//
// 用法：
//
//	go run ./tools/pluginlint ./builtin/... ./plugins/...
package main

import (
	"flag"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"

	"github.com/KomeiDiSanXian/remilia/v2/plugin/trust"
)

// Finding 是一条 lint 结果。
type Finding struct {
	Pos  token.Position
	Name string
}

func main() {
	warnOnly := flag.Bool("warn", false, "report findings but exit 0")
	lockfilePath := flag.String("lockfile", "", "plugin lockfile to check for manifest drift")
	trustConfigPath := flag.String("trust-config", "", "config containing plugins.trust (or a standalone trust policy YAML)")
	writeLock := flag.Bool("write-lock", false, "regenerate builtin/native lockfile entries before checking")
	flag.Parse()
	dirs := normalizeDirs(flag.Args())
	var findings []Finding
	for _, dir := range dirs {
		got, err := LintDir(dir)
		if err != nil {
			fmt.Fprintf(os.Stderr, "pluginlint: %v\n", err)
			os.Exit(2)
		}
		findings = append(findings, got...)
	}
	for _, f := range findings {
		fmt.Fprintf(os.Stderr, "%s: package-level var %s is mutable state; use a Factory/Context instead (add //pluginlint:allow to suppress)\n", f.Pos, f.Name)
	}

	failed := len(findings) > 0

	var trustCfg *trust.Config
	if *trustConfigPath != "" {
		cfg, err := LoadTrustConfig(*trustConfigPath, *lockfilePath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "pluginlint: %v\n", err)
			os.Exit(2)
		}
		trustCfg = cfg
		if *lockfilePath == "" {
			*lockfilePath = cfg.Lockfile
		}
		if *lockfilePath == "" && cfg.RequireSignature {
			fmt.Fprintln(os.Stderr, "pluginlint: -trust-config requires a lockfile (set plugins.trust.lockfile or pass -lockfile)")
			os.Exit(2)
		}
	}
	// Manifest 静态校验与 lockfile 无关：source process、未知字段、无法静态
	// 求值的 Manifest 都应让 pluginlint 失败（#186/#679）。
	manifests, err := scanManifestDirs(dirs)
	if err != nil {
		fmt.Fprintf(os.Stderr, "pluginlint: %v\n", err)
		os.Exit(2)
	}
	namespaceIssues := CheckStateNamespaces(manifests)
	for _, issue := range namespaceIssues {
		fmt.Fprintf(os.Stderr, "%s\n", issue)
	}
	if len(namespaceIssues) > 0 {
		failed = true
	}
	if *lockfilePath != "" {
		if *writeLock {
			if err := WriteLockfile(*lockfilePath, manifests); err != nil {
				fmt.Fprintf(os.Stderr, "pluginlint: write lockfile: %v\n", err)
				os.Exit(2)
			}
		}
		issues, err := CheckLockfile(*lockfilePath, manifests, trustCfg)
		if err != nil {
			fmt.Fprintf(os.Stderr, "pluginlint: %v\n", err)
			os.Exit(2)
		}
		for _, issue := range issues {
			fmt.Fprintf(os.Stderr, "%s\n", issue)
		}
		if len(issues) > 0 {
			failed = true
		}
	}
	if failed && !*warnOnly {
		os.Exit(1)
	}
}

// normalizeDirs 展开 `path/...` 参数并去重；没有参数时检查当前目录。
func normalizeDirs(args []string) []string {
	if len(args) == 0 {
		return []string{"."}
	}
	seen := make(map[string]struct{}, len(args))
	out := make([]string, 0, len(args))
	for _, dir := range args {
		dir = strings.TrimSuffix(dir, "...")
		dir = strings.TrimSuffix(dir, string(filepath.Separator))
		if dir == "" {
			dir = "."
		}
		if _, ok := seen[dir]; ok {
			continue
		}
		seen[dir] = struct{}{}
		out = append(out, dir)
	}
	return out
}

func scanManifestDirs(dirs []string) ([]ManifestInfo, error) {
	var out []ManifestInfo
	for _, dir := range dirs {
		infos, err := ScanManifests(dir)
		if err != nil {
			return nil, err
		}
		out = append(out, infos...)
	}
	return out, nil
}

// LintDir 递归检查目录下非测试 Go 文件的包级 var。
func LintDir(dir string) ([]Finding, error) {
	var findings []Finding
	err := filepath.WalkDir(dir, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			name := entry.Name()
			if path != dir && (name == "testdata" || name == "vendor" || strings.HasPrefix(name, ".")) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(entry.Name(), ".go") || strings.HasSuffix(entry.Name(), "_test.go") {
			return nil
		}
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, path, nil, parser.ParseComments)
		if err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		findings = append(findings, LintFile(fset, file)...)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return findings, nil
}

// LintFile 返回一个文件中的可变包级 var。
func LintFile(fset *token.FileSet, file *ast.File) []Finding {
	var findings []Finding
	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.VAR {
			continue
		}
		if allowed(gen.Doc) {
			continue
		}
		for _, spec := range gen.Specs {
			value, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			if allowed(value.Doc) || allowed(value.Comment) {
				continue
			}
			for i, name := range value.Names {
				if name.Name == "_" {
					continue
				}
				if i < len(value.Values) && isSentinelError(name.Name, value.Values[i]) {
					continue
				}
				findings = append(findings, Finding{Pos: fset.Position(name.Pos()), Name: name.Name})
			}
		}
	}
	return findings
}

func allowed(group *ast.CommentGroup) bool {
	if group == nil {
		return false
	}
	for _, comment := range group.List {
		if strings.Contains(comment.Text, "pluginlint:allow") {
			return true
		}
	}
	return false
}

func isSentinelError(name string, value ast.Expr) bool {
	if !strings.HasPrefix(name, "Err") && !strings.HasPrefix(name, "err") {
		return false
	}
	call, ok := value.(*ast.CallExpr)
	if !ok {
		return false
	}
	fn, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	pkg, ok := fn.X.(*ast.Ident)
	if !ok {
		return false
	}
	return (pkg.Name == "errors" && fn.Sel.Name == "New") ||
		(pkg.Name == "fmt" && fn.Sel.Name == "Errorf")
}
