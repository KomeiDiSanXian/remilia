package lang

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/i18n"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

type emitter struct{ texts []string }

func (e *emitter) Emit(_ context.Context, eff effect.Effect) error {
	for _, seg := range eff.Message.Segments {
		e.texts = append(e.texts, seg.Text)
	}
	return nil
}

func ev(text string) event.Event {
	return event.Event{
		ID: "e", DedupKey: "d", Kind: event.KindGroupMessage, Seq: 1,
		Tenant: "t", Platform: "p", Account: "a",
		Chat: event.Chat{ID: "g", IsGroup: true}, Sender: event.User{ID: "u"},
		Segments: []event.Segment{{Type: event.SegmentText, Text: text}},
	}
}

type allowAll struct{}

func (allowAll) Authorize(context.Context, event.Event, ...string) bool { return true }

func newTestHost(t *testing.T, bundle *i18n.Bundle, authorizer engine.Authorizer) (*engine.Engine, state.Store) {
	t.Helper()
	reg := plugin.NewRegistry()
	if err := reg.Register(New); err != nil {
		t.Fatalf("Register: %v", err)
	}
	eng := engine.New()
	if authorizer != nil {
		eng.SetAuthorizer(authorizer)
	}
	st := state.NewMemory()
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	h, err := plugin.NewHost(plugin.HostConfig{
		Scope: plugin.ScopeAccount, Account: &account, Registry: reg, Engine: eng, State: st, I18n: bundle,
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = h.Stop(context.Background()) })
	return eng, st
}

func process(t *testing.T, eng *engine.Engine, text string) []string {
	t.Helper()
	em := &emitter{}
	ctx := engine.WithEmitter(context.Background(), em)
	if err := eng.Process(ctx, ev(text)); err != nil {
		t.Fatalf("Process %q: %v", text, err)
	}
	return em.texts
}

func TestLangSet(t *testing.T) {
	bundle := i18n.New("zh-CN")
	bundle.Set("en-US", map[string]string{"hello": "Hello"})
	eng, st := newTestHost(t, bundle, nil)
	texts := process(t, eng, "/lang set en-US")
	if got := i18n.UserLocale(context.Background(), st, "u", "zh-CN"); got != "en-US" {
		t.Fatalf("locale = %q", got)
	}
	if len(texts) == 0 || texts[0] != "语言已设置为 en-US" {
		t.Fatalf("texts = %+v", texts)
	}
}

func TestLangReload(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "zh-CN.yaml")
	writeLocale(t, path, "hello: \"你好，{{.name}}！\"\n")
	bundle := i18n.New("zh-CN")
	if err := bundle.LoadDir(dir); err != nil {
		t.Fatalf("LoadDir: %v", err)
	}
	eng, _ := newTestHost(t, bundle, allowAll{})

	texts := process(t, eng, "/lang reload")
	if len(texts) != 1 || !strings.Contains(texts[0], "语言包已重载") {
		t.Fatalf("reload texts = %+v", texts)
	}
	if got, err := bundle.TData("zh-CN", "hello", map[string]any{"name": "Alice"}); err != nil || got != "你好，Alice！" {
		t.Fatalf("before reload = %q, %v", got, err)
	}

	writeLocale(t, path, "hello: \"您好，{{.name}}！\"\nbye: 再见\n")
	texts = process(t, eng, "/lang reload")
	if len(texts) != 1 || !strings.Contains(texts[0], "语言包已重载") {
		t.Fatalf("reload texts = %+v", texts)
	}
	if got, err := bundle.TData("zh-CN", "hello", map[string]any{"name": "Alice"}); err != nil || got != "您好，Alice！" {
		t.Fatalf("after reload = %q, %v", got, err)
	}
	if got := bundle.T("zh-CN", "bye"); got != "再见" {
		t.Fatalf("new key after reload = %q", got)
	}
}

func TestLangReloadDenied(t *testing.T) {
	dir := t.TempDir()
	writeLocale(t, filepath.Join(dir, "zh-CN.yaml"), "hello: 你好\n")
	bundle := i18n.New("zh-CN")
	if err := bundle.LoadDir(dir); err != nil {
		t.Fatalf("LoadDir: %v", err)
	}
	eng, _ := newTestHost(t, bundle, nil)

	texts := process(t, eng, "/lang reload")
	if len(texts) != 1 || texts[0] != "权限不足：需要 admin 权限。" {
		t.Fatalf("texts = %+v", texts)
	}
}

func TestLangReloadWithoutDir(t *testing.T) {
	bundle := i18n.New("zh-CN")
	bundle.Set("zh-CN", map[string]string{"hello": "你好"})
	eng, _ := newTestHost(t, bundle, allowAll{})
	texts := process(t, eng, "/lang reload")
	if len(texts) != 1 || texts[0] != "未配置 i18n 目录，无法热重载。" {
		t.Fatalf("texts = %+v", texts)
	}
}

func TestLangReloadFailureKeepsOldMessages(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "zh-CN.yaml")
	writeLocale(t, path, "hello: 你好\n")
	bundle := i18n.New("zh-CN")
	if err := bundle.LoadDir(dir); err != nil {
		t.Fatalf("LoadDir: %v", err)
	}
	eng, _ := newTestHost(t, bundle, allowAll{})

	writeLocale(t, path, "hello: [unclosed\n")
	texts := process(t, eng, "/lang reload")
	if len(texts) != 1 || !strings.Contains(texts[0], "语言包重载失败") {
		t.Fatalf("texts = %+v", texts)
	}
	if got := bundle.T("zh-CN", "hello"); got != "你好" {
		t.Fatalf("old message after failed reload = %q", got)
	}
}

func writeLocale(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}
