// Command pluginlint 检查原生插件包的可变包级状态。
//
// 原生 Go 插件同进程、可信；为保持多账号/多实例隔离，插件不得捕获可变包级
// 状态。该检查是保守的启发式：只允许 const、空白标识符、哨兵 error 变量和
// 显式 `//pluginlint:allow` 注释。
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
)

// Finding 是一条 lint 结果。
type Finding struct {
	Pos  token.Position
	Name string
}

func main() {
	warnOnly := flag.Bool("warn", false, "report findings but exit 0")
	flag.Parse()
	dirs := flag.Args()
	if len(dirs) == 0 {
		dirs = []string{"."}
	}
	var findings []Finding
	for _, dir := range dirs {
		dir = strings.TrimSuffix(dir, "...")
		if dir == "" {
			dir = "."
		}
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
	if len(findings) > 0 && !*warnOnly {
		os.Exit(1)
	}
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
