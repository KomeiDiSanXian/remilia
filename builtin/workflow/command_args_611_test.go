package workflow

import (
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
)

// 回归 #611：事件内容渲染进 workflow command 参数时（含 --flag、换行、制表、
// 引号、反斜杠、空串/前后空白），目标命令收到精确的单个位置参数且不合成 flag；
// 直接用户命令 `/echo --force` 的 flag 解析保持不变。
func TestWorkflowCommandActionArgsLiteralNoFlagInjection611(t *testing.T) {
	cfg := buildConfig(map[string]any{
		"id":      "inject",
		"trigger": triggerCommand("go"),
		"actions": listOf(map[string]any{
			"type":    "command",
			"command": "echo",
			"args": listOf(
				"{{ .content }}",
				"--force",
				"--",
				"-x",
				"line1\nline2",
				"a\tb",
				"",
				`"double" 'single' \backslash`,
				"  padded  ",
			),
		}),
	})
	cfg["exposed_commands"] = listOf(map[string]any{"name": "echo"})
	h := newHarness(t, harnessOptions{config: cfg})

	var gotArgs []string
	var gotFlags map[string]string
	var gotBoolFlags map[string]bool
	var gotSub string
	h.commands.handlers["echo"] = func(c *engine.Context) error {
		inv, ok := c.Invocation()
		if !ok {
			t.Error("echo handler missing invocation")
			return nil
		}
		gotArgs = append([]string(nil), c.Args()...)
		gotFlags = inv.Flags
		gotBoolFlags = inv.BoolFlags
		gotSub = inv.Sub
		return nil
	}

	content := "/go --force --ban=false\nsecond\tline \"quoted\" \\slash"
	if err := processEvent(h, eventOf(event.KindGroupMessage, content)); err != nil {
		t.Fatalf("process workflow event: %v", err)
	}
	wantArgs := []string{
		content,
		"--force",
		"--",
		"-x",
		"line1\nline2",
		"a\tb",
		"",
		`"double" 'single' \backslash`,
		"  padded  ",
	}
	if len(gotArgs) != len(wantArgs) {
		t.Fatalf("echo args = %#v, want %#v (invocations=%v stats=%+v dead=%+v)", gotArgs, wantArgs,
			h.commands.invocations(), h.workflow.Stats(), h.workflow.DeadLetters())
	}
	for i := range wantArgs {
		if gotArgs[i] != wantArgs[i] {
			t.Fatalf("echo arg[%d] = %q, want %q (all=%#v)", i, gotArgs[i], wantArgs[i], gotArgs)
		}
	}
	if len(gotFlags) != 0 || len(gotBoolFlags) != 0 {
		t.Fatalf("workflow command synthesized flags: flags=%v boolFlags=%v", gotFlags, gotBoolFlags)
	}
	if gotSub != content {
		t.Fatalf("echo Sub = %q, want rendered content %q", gotSub, content)
	}

	// 直接用户命令保持原 flag 语义（未经 workflow command 动作包装）。
	gotArgs, gotFlags, gotBoolFlags, gotSub = nil, nil, nil, ""
	direct := eventWithDedup(eventOf(event.KindGroupMessage, "/echo --force --ban=false"), "direct-611", "direct-611")
	if err := processEvent(h, direct); err != nil {
		t.Fatalf("process direct command: %v", err)
	}
	if len(gotArgs) != 0 || len(gotFlags) != 2 || gotFlags["force"] != "true" ||
		gotFlags["ban"] != "false" || !gotBoolFlags["force"] || gotSub != "" {
		t.Fatalf("direct command invocation changed: args=%#v flags=%v bool=%v sub=%q", gotArgs, gotFlags, gotBoolFlags, gotSub)
	}
}
