package help

import (
	"context"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/command"
	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

type emitter struct{ texts []string }

func (e *emitter) Emit(_ context.Context, eff effect.Effect) error {
	for _, seg := range eff.Message.Segments {
		e.texts = append(e.texts, seg.Text)
	}
	return nil
}

func setupEngine(t *testing.T) (*engine.Engine, *plugin.Host) {
	t.Helper()
	eng := engine.New()
	eng.OnDefinition(event.KindGroupMessage, command.Definition{
		Name: "ping", Summary: "health check", Category: "通用",
	}).ID("ping").Handle(func(*engine.Context) error { return nil })
	eng.OnDefinition(event.KindGroupMessage, command.Definition{
		Name: "ban", Summary: "ban user", Category: "管理", Permissions: []string{"admin"},
		Aliases: []string{"b"}, Usage: "/ban <user>",
		Subcommands: []command.Subcommand{{Name: "add", Usage: "/ban add <user>", Summary: "add ban"}},
	}).ID("ban").Handle(func(*engine.Context) error { return nil })
	eng.OnDefinition(event.KindGroupMessage, command.Definition{
		Name: "secret", Summary: "hidden", Hidden: true,
	}).ID("secret").Handle(func(*engine.Context) error { return nil })
	maxTimes := 9.0
	eng.OnDefinition(event.KindGroupMessage, command.Definition{
		Name: "announce", Summary: "broadcast", Category: "管理", Usage: "/announce <target> [times]",
		Arguments: []command.Argument{
			{Name: "target", Type: command.ArgText, Required: true, Usage: "目标会话", Example: "@all"},
			{Name: "times", Type: command.ArgInt, Default: "1", Max: &maxTimes, Usage: "重复次数"},
			{Name: "delay", Type: command.ArgDuration, Default: "5s", Usage: "间隔"},
		},
		Examples: []string{"/announce @all 2"},
	}).ID("announce").Handle(func(*engine.Context) error { return nil })
	eng.OnDefinition(event.KindGroupMessage, command.Definition{
		Name: "echo", Summary: "echo text", Category: "通用",
		Arguments: []command.Argument{{Name: "msg", Required: true}},
	}).ID("echo").Handle(func(*engine.Context) error { return nil })

	reg := plugin.NewRegistry()
	if err := reg.Register(New); err != nil {
		t.Fatalf("Register: %v", err)
	}
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	h, err := plugin.NewHost(plugin.HostConfig{
		Scope: plugin.ScopeAccount, Account: &account, Registry: reg, Engine: eng,
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = h.Stop(context.Background()) })
	return eng, h
}

func runHelp(t *testing.T, eng *engine.Engine, text string) string {
	t.Helper()
	em := &emitter{}
	ev := event.Event{
		ID: "e", DedupKey: "d", Kind: event.KindGroupMessage, Seq: 1,
		Tenant: "t", Platform: "p", Account: "a", Chat: event.Chat{ID: "g"},
		Segments: []event.Segment{{Type: event.SegmentText, Text: text}},
	}
	if err := eng.Process(engine.WithEmitter(context.Background(), em), ev); err != nil {
		t.Fatalf("Process: %v", err)
	}
	return strings.Join(em.texts, "\n")
}

func TestHelpListsCategoriesAndHidesHidden(t *testing.T) {
	eng, _ := setupEngine(t)
	text := runHelp(t, eng, "/help")
	if !strings.Contains(text, "ping") || !strings.Contains(text, "ban") {
		t.Fatalf("missing commands: %s", text)
	}
	if strings.Contains(text, "secret") {
		t.Fatalf("hidden command leaked: %s", text)
	}
	if !strings.Contains(text, "[管理]") || !strings.Contains(text, "[通用]") {
		t.Fatalf("missing categories: %s", text)
	}
	if !strings.Contains(text, "需要 admin") {
		t.Fatalf("missing permission hint: %s", text)
	}
}

func TestHelpDetailByAlias(t *testing.T) {
	eng, _ := setupEngine(t)
	text := runHelp(t, eng, "/help b")
	for _, want := range []string{"用法：/ban <user>", "别名：b", "子命令", "add"} {
		if !strings.Contains(text, want) {
			t.Fatalf("missing %q in %s", want, text)
		}
	}
	if !strings.Contains(runHelp(t, eng, "/help nope"), "未找到命令") {
		t.Fatal("missing not-found message")
	}
}

func TestHelpRendersArgumentsAndExamples(t *testing.T) {
	eng, _ := setupEngine(t)
	text := runHelp(t, eng, "/help announce")
	for _, want := range []string{
		"用法：/announce <target> [times]",
		"参数：",
		"<target>",
		"文本，必填",
		"目标会话",
		"（示例：@all）",
		"[times]",
		"整数，可选",
		`默认 "1"`,
		"[delay]",
		"时长，可选",
		`默认 "5s"`,
		"示例：",
		"/announce @all 2",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("missing %q in:\n%s", want, text)
		}
	}

	// 未声明 Usage 时按参数定义推导用法。
	echo := runHelp(t, eng, "/help echo")
	if !strings.Contains(echo, "用法：/echo <msg>") {
		t.Fatalf("derived usage missing:\n%s", echo)
	}

	// 命令列表仍正常渲染，并包含新增命令。
	list := runHelp(t, eng, "/help")
	if !strings.Contains(list, "announce") || !strings.Contains(list, "ping") || !strings.Contains(list, "echo") {
		t.Fatalf("list missing commands:\n%s", list)
	}
	if strings.Contains(list, "secret") {
		t.Fatalf("hidden command leaked:\n%s", list)
	}
}
