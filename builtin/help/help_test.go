package help

import (
	"context"
	"fmt"
	"strings"
	"sync"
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
	return strings.Join(runHelpSegments(t, eng, event.KindGroupMessage, text), "\n")
}

func runHelpSegments(t *testing.T, eng *engine.Engine, kind event.Kind, text string) []string {
	t.Helper()
	em := &emitter{}
	ev := event.Event{
		ID: "e", DedupKey: "d", Kind: kind, Seq: 1,
		Tenant: "t", Platform: "p", Account: "a", Chat: event.Chat{ID: "g"},
		Segments: []event.Segment{{Type: event.SegmentText, Text: text}},
	}
	if err := eng.Process(engine.WithEmitter(context.Background(), em), ev); err != nil {
		t.Fatalf("Process: %v", err)
	}
	return em.texts
}

func startHelpHost(t *testing.T, eng *engine.Engine) *plugin.Host {
	t.Helper()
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
	return h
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

// TestHelpListsEachCommandOnceAcrossMessageKinds578 覆盖 #578：同一命令为群聊与
// 私聊分别注册时，/help 只列出一次并合并元数据；隐藏命令仍隐藏、不同前缀仍区分。
func TestHelpListsEachCommandOnceAcrossMessageKinds578(t *testing.T) {
	eng := engine.New()
	kinds := []event.Kind{event.KindGroupMessage, event.KindPrivateMessage}
	noop := func(*engine.Context) error { return nil }
	pingDef := command.Definition{Name: "ping", Usage: "/ping", Summary: "health check", Category: "通用"}
	for _, kind := range kinds {
		eng.OnDefinition(kind, pingDef).ID("ping/" + string(kind)).Handle(noop)
	}
	eng.OnDefinition(event.KindGroupMessage, command.Definition{
		Name: "multi", Aliases: []string{"m1"}, Usage: "/multi", Summary: "multi summary",
		Category: "工具", Permissions: []string{"perm-a"},
	}).ID("multi/group").Handle(noop)
	eng.OnDefinition(event.KindPrivateMessage, command.Definition{
		Name: "multi", Aliases: []string{"m2"}, Description: "multi detail",
		Category: "工具", Permissions: []string{"perm-b"}, Examples: []string{"/multi"},
	}).ID("multi/private").Handle(noop)
	for _, kind := range kinds {
		eng.OnDefinition(kind, command.Definition{
			Name: "secret", Summary: "hidden", Category: "工具", Hidden: true,
		}).ID("secret/" + string(kind)).Handle(noop)
	}
	eng.OnDefinition(event.KindGroupMessage, command.Definition{
		Name: "dup", Prefix: "/", Summary: "slash prefix", Category: "工具",
	}).ID("dup/slash").Handle(noop)
	eng.OnDefinition(event.KindGroupMessage, command.Definition{
		Name: "dup", Prefix: "!", Summary: "bang prefix", Category: "工具",
	}).ID("dup/bang").Handle(noop)
	startHelpHost(t, eng)

	text := runHelp(t, eng, "/help")
	for _, name := range []string{"ping", "help", "multi"} {
		if got := strings.Count(text, "  /"+name+" - "); got != 1 {
			t.Fatalf("/%s listed %d times, want 1:\n%s", name, got, text)
		}
	}
	if strings.Contains(text, "secret") {
		t.Fatalf("hidden command leaked:\n%s", text)
	}
	if strings.Count(text, "/dup") != 1 || strings.Count(text, "!dup") != 1 {
		t.Fatalf("same name with different prefixes not kept distinct:\n%s", text)
	}
	if !strings.Contains(text, "需要 perm-a/perm-b") {
		t.Fatalf("merged permissions missing:\n%s", text)
	}

	detail := runHelp(t, eng, "/help multi")
	for _, want := range []string{
		"用法：/multi", "说明：multi summary", "multi detail",
		"别名：m1, m2", "权限：perm-a/perm-b", "示例：", "/multi",
	} {
		if !strings.Contains(detail, want) {
			t.Fatalf("merged detail missing %q:\n%s", want, detail)
		}
	}
	if got := runHelp(t, eng, "/help ping"); !strings.Contains(got, "用法：/ping") || strings.Count(got, "说明：") != 1 {
		t.Fatalf("/help ping = %s", got)
	}
	if got := runHelp(t, eng, "/help m2"); !strings.Contains(got, "用法：/multi") {
		t.Fatalf("/help alias m2 = %s", got)
	}
	if got := runHelp(t, eng, "/help secret"); !strings.Contains(got, "未找到命令") {
		t.Fatalf("/help hidden = %s", got)
	}
	if private := runHelpSegments(t, eng, event.KindPrivateMessage, "/help"); len(private) == 0 ||
		strings.Count(strings.Join(private, "\n"), "  /ping - ") != 1 {
		t.Fatalf("private /help duplicated or empty: %v", private)
	}
}

// TestHelpDedupeEdgeCases578 覆盖空目录、部分可见重复定义与确定性排序。
func TestHelpDedupeEdgeCases578(t *testing.T) {
	if got := render(engine.New(), nil); got != "可用命令：" {
		t.Fatalf("empty catalog render = %q", got)
	}
	eng := engine.New()
	noop := func(*engine.Context) error { return nil }
	eng.OnDefinition(event.KindGroupMessage, command.Definition{
		Name: "half", Summary: "visible", Category: "默认", Hidden: true,
	}).ID("half/group").Handle(noop)
	eng.OnDefinition(event.KindPrivateMessage, command.Definition{
		Name: "half", Summary: "visible", Category: "默认",
	}).ID("half/private").Handle(noop)
	eng.OnDefinition(event.KindGroupMessage, command.Definition{
		Name: "same", Summary: "s", Category: "b",
	}).ID("same/b").Handle(noop)
	eng.OnDefinition(event.KindPrivateMessage, command.Definition{
		Name: "same", Summary: "s", Category: "b",
	}).ID("same/b/private").Handle(noop)
	eng.OnDefinition(event.KindGroupMessage, command.Definition{
		Name: "first", Summary: "f", Category: "a",
	}).ID("first").Handle(noop)

	got := render(eng, nil)
	if strings.Count(got, "  /half") != 1 || strings.Count(got, "  /same") != 1 {
		t.Fatalf("dedupe failed:\n%s", got)
	}
	if strings.Index(got, "[a]") > strings.Index(got, "[b]") {
		t.Fatalf("categories not sorted:\n%s", got)
	}
	if again := render(eng, nil); again != got {
		t.Fatalf("render not deterministic:\n%s\n---\n%s", got, again)
	}
}

// TestHelpChunksLargeDedupedCatalogAndStaysStable578 覆盖 #578：去重后仍按
// maxReplyBytes 分块、不截断命令且多次运行字节一致。
func TestHelpChunksLargeDedupedCatalogAndStaysStable578(t *testing.T) {
	eng := engine.New()
	noop := func(*engine.Context) error { return nil }
	const commandCount = 120
	for i := range commandCount {
		def := command.Definition{
			Name:     fmt.Sprintf("cmd-%03d", i),
			Usage:    fmt.Sprintf("/cmd-%03d", i),
			Summary:  strings.Repeat("meta", 8),
			Category: fmt.Sprintf("cat-%d", i%4),
		}
		for _, kind := range []event.Kind{event.KindGroupMessage, event.KindPrivateMessage} {
			eng.OnDefinition(kind, def).ID(fmt.Sprintf("cmd-%03d/%s", i, kind)).Handle(noop)
		}
	}
	startHelpHost(t, eng)
	segments := runHelpSegments(t, eng, event.KindGroupMessage, "/help")
	if len(segments) < 2 {
		t.Fatalf("large catalog emitted %d segment(s), want chunked >1", len(segments))
	}
	var builder strings.Builder
	for _, chunk := range segments {
		if len(chunk) == 0 || len(chunk) > maxReplyBytes {
			t.Fatalf("chunk length = %d, want 1..%d", len(chunk), maxReplyBytes)
		}
		builder.WriteString(chunk)
	}
	text := builder.String()
	for i := range commandCount {
		name := fmt.Sprintf("  /cmd-%03d", i)
		if got := strings.Count(text, name); got != 1 {
			t.Fatalf("%s appears %d times, want 1", name, got)
		}
	}
	again := runHelpSegments(t, eng, event.KindGroupMessage, "/help")
	if strings.Join(segments, "\x00") != strings.Join(again, "\x00") {
		t.Fatalf("chunked /help not deterministic")
	}
}

// TestHelpConcurrentDispatchDedupes578RaceFree 验证并发 /help 调用无竞态且输出一致。
func TestHelpConcurrentDispatchDedupes578RaceFree(t *testing.T) {
	eng := engine.New()
	noop := func(*engine.Context) error { return nil }
	def := command.Definition{Name: "ping", Usage: "/ping", Summary: "health check", Category: "通用"}
	for _, kind := range []event.Kind{event.KindGroupMessage, event.KindPrivateMessage} {
		eng.OnDefinition(kind, def).ID("ping/" + string(kind)).Handle(noop)
	}
	startHelpHost(t, eng)

	const workers = 16
	results := make(chan string, workers)
	errs := make(chan error, workers)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func(seq int) {
			defer wg.Done()
			em := &emitter{}
			ev := event.Event{
				ID: fmt.Sprintf("e-%d", seq), DedupKey: fmt.Sprintf("d-%d", seq),
				Kind: event.KindGroupMessage, Seq: uint64(seq + 1),
				Tenant: "t", Platform: "p", Account: "a", Chat: event.Chat{ID: "g"},
				Segments: []event.Segment{{Type: event.SegmentText, Text: "/help"}},
			}
			if err := eng.Process(engine.WithEmitter(context.Background(), em), ev); err != nil {
				errs <- err
				return
			}
			results <- strings.Join(em.texts, "\n")
		}(i)
	}
	wg.Wait()
	close(results)
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent /help error: %v", err)
	}
	var want string
	for got := range results {
		if strings.Count(got, "  /ping - ") != 1 || strings.Count(got, "  /help - ") != 1 {
			t.Fatalf("concurrent /help duplicated:\n%s", got)
		}
		if want == "" {
			want = got
		} else if got != want {
			t.Fatalf("concurrent /help outputs differ")
		}
	}
	if want == "" {
		t.Fatal("no concurrent /help outputs")
	}
}
