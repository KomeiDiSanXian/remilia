package workflow

import (
	"testing"
	"unicode/utf8"

	"github.com/KomeiDiSanXian/remilia/v2/command"
)

// 回归 #611：每个 workflow command 动作参数经编码 -> command.Parse 后必须精确
// 还原为单个位置参数，不得合成 flag，也不得把换行/制表/回车变成字母。
func TestWorkflowCommandArgRoundTrip611(t *testing.T) {
	args := []string{
		"simple",
		"",
		"-",
		"--",
		"--force",
		"--flag=value",
		"-x",
		"-1",
		"line1\nline2",
		"a\tb",
		"a\rb",
		`quote"double`,
		`quote'single`,
		`back\slash`,
		`trailing\`,
		`\n\t\r literal`,
		`" quoted "`,
		"  leading and trailing  ",
		"中文 🚀 café",
	}
	for _, arg := range args {
		t.Run("single_"+arg, func(t *testing.T) {
			content := buildCommandActionContent("/", "echo", []string{arg})
			inv, ok := command.Parse(content, "/")
			if !ok {
				t.Fatalf("Parse(%q) failed", content)
			}
			if inv.Name != "echo" || inv.Sub != arg || len(inv.Args) != 1 || inv.Args[0] != arg {
				t.Fatalf("Parse(%q) = %+v, want single positional arg %q", content, inv, arg)
			}
			if len(inv.Flags) != 0 || len(inv.BoolFlags) != 0 {
				t.Fatalf("Parse(%q) synthesized flags=%v boolFlags=%v", content, inv.Flags, inv.BoolFlags)
			}
		})
	}

	// 多参数组合、无前缀命令：顺序与边界必须完整保留，首个参数作为 Sub。
	content := buildCommandActionContent("", "mod", args)
	inv, ok := command.Parse(content, "")
	if !ok {
		t.Fatalf("Parse multi-arg content failed: %q", content)
	}
	if inv.Name != "mod" || inv.Sub != args[0] || len(inv.Flags) != 0 || len(inv.BoolFlags) != 0 {
		t.Fatalf("multi-arg invocation = %+v", inv)
	}
	if len(inv.Args) != len(args) {
		t.Fatalf("args = %#v, want %#v", inv.Args, args)
	}
	for i := range args {
		if inv.Args[i] != args[i] {
			t.Fatalf("arg[%d] = %q, want %q", i, inv.Args[i], args[i])
		}
	}

	// 无参数时不插入多余的 `--`。
	if got := buildCommandActionContent("/", "ping", nil); got != "/ping" {
		t.Fatalf("no-arg content = %q, want /ping", got)
	}

	// 直接用户命令解析语义保持不变：用户显式输入的 flag / `--` 仍按既有规则解析。
	direct, ok := command.Parse("/mod --force -x --key=v -- --literal", "/")
	if !ok {
		t.Fatal("direct Parse failed")
	}
	if direct.Name != "mod" || len(direct.Args) != 1 || direct.Args[0] != "--literal" || direct.Sub != "--literal" {
		t.Fatalf("direct args = %+v, want only --literal", direct)
	}
	if direct.Flags["force"] != "true" || direct.Flags["x"] != "true" || direct.Flags["key"] != "v" || !direct.BoolFlag("force") {
		t.Fatalf("direct flags = %v bool=%v", direct.Flags, direct.BoolFlags)
	}
}

// 回归 #611：旧实现只对含空白/引号的参数加引号且不插入 `--`，这些用例在旧实现下
// 会合成 --force/-- 等 flag 或把转义变成字母；现在必须全部通过。
func TestWorkflowCommandArgQuotingRejectsFlagInjection611(t *testing.T) {
	for _, arg := range []string{"--force", "--", "-x", "line1\nline2", "a\tb"} {
		content := buildCommandActionContent("/", "echo", []string{arg})
		inv, ok := command.Parse(content, "/")
		if !ok {
			t.Fatalf("Parse(%q) failed", content)
		}
		if len(inv.Flags) != 0 || len(inv.BoolFlags) != 0 || len(inv.Args) != 1 || inv.Args[0] != arg {
			t.Fatalf("arg %q invoked as %+v", arg, inv)
		}
	}
}

func FuzzWorkflowCommandArgRoundTrip611(f *testing.F) {
	for _, seed := range []string{
		"--force", "--", "-x", "", "a b", "line1\nline2", "a\tb", `"q"`, `a\b`, "中文",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, arg string) {
		if !utf8.ValidString(arg) {
			return
		}
		content := buildCommandActionContent("/", "echo", []string{arg})
		inv, ok := command.Parse(content, "/")
		if !ok {
			t.Fatalf("Parse(%q) failed", content)
		}
		if inv.Name != "echo" || len(inv.Flags) != 0 || len(inv.BoolFlags) != 0 ||
			len(inv.Args) != 1 || inv.Args[0] != arg || inv.Sub != arg {
			t.Fatalf("arg %q parsed as %+v", arg, inv)
		}
	})
}
