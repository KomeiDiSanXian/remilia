package keywordfilter

// Regression coverage for #447 (management self-lock, empty/corrupt persisted
// words and corrupt enabled state) and #394 unit test gaps.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/builtin/permission"
	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/state/filestore"
)

func newKeywordHostAt(t *testing.T, dir string, cfg map[string]any) (*engine.Engine, *plugin.Host, *filestore.Store) {
	t.Helper()
	st, err := filestore.Open(filestore.Config{Dir: dir})
	if err != nil {
		t.Fatalf("filestore: %v", err)
	}
	reg := plugin.NewRegistry()
	if err := reg.Register(permission.New); err != nil {
		t.Fatalf("Register permission: %v", err)
	}
	if err := reg.Register(New); err != nil {
		t.Fatalf("Register keywordfilter: %v", err)
	}
	eng := engine.New()
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	h, err := plugin.NewHost(plugin.HostConfig{
		Scope: plugin.ScopeAccount, Account: &account, Registry: reg, Engine: eng, State: st,
		Config: map[string]map[string]any{"keywordfilter": cfg, "permission": {"admins": []any{"u"}}},
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = h.Stop(context.Background()) })
	return eng, h, st
}

func keywordPlugin(t *testing.T, h *plugin.Host) *Plugin {
	t.Helper()
	inst, ok := h.Get("keywordfilter")
	if !ok || inst == nil {
		t.Fatal("keywordfilter plugin missing")
	}
	return inst.(*Plugin)
}

func keywordEvent(id, text string, role event.GroupRole) event.Event {
	ev := msgEvent(text, role)
	ev.ID = id
	ev.DedupKey = "d/" + id
	ev.NativeID = "n-" + id
	return ev
}

func replyTexts(effects []effect.Effect) []string {
	out := make([]string, 0, len(effects))
	for _, eff := range effects {
		for _, seg := range eff.Message.Segments {
			out = append(out, seg.Text)
		}
	}
	return out
}

// TestKeywordFilterConcurrentProcessingMutationAndCommands 验证并发消息过滤、
// 直接增删禁用词与 /filter add 管理命令交错执行时：稳定禁用词始终命中并撤回、
// 命令回复不丢失、最终内存与持久化词表完全一致且无数据竞争。
func TestKeywordFilterConcurrentProcessingMutationAndCommands(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	eng, h, st := newKeywordHostAt(t, dir, map[string]any{"words": []any{"base"}})
	p := keywordPlugin(t, h)
	ctx := context.Background()

	const (
		messageWorkers = 4
		messagePer     = 20
		mutators       = 4
		mutatePer      = 8
		commandWorkers = 4
		commandPer     = 6
	)
	start := make(chan struct{})
	errCh := make(chan error, messageWorkers+mutators+commandWorkers)
	var wg sync.WaitGroup

	for w := range messageWorkers {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			<-start
			em := &emitter{}
			for i := range messagePer {
				id := fmt.Sprintf("msg-%d-%d", w, i)
				ev := keywordEvent(id, "contains base word", event.GroupRoleMember)
				if err := eng.Process(engine.WithEmitter(ctx, em), ev); err != nil {
					errCh <- fmt.Errorf("process %s: %w", id, err)
					return
				}
				if len(em.effects) != 1 || em.effects[0].Action != effect.ActionDelete ||
					em.effects[0].Message.MessageID != ev.NativeID {
					errCh <- fmt.Errorf("message %s effects = %+v", id, em.effects)
					return
				}
				em.effects = nil
			}
		}(w)
	}

	for w := range mutators {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			<-start
			for i := range mutatePer {
				tmp := fmt.Sprintf("tmp-%d-%d", w, i)
				if err := p.Add(ctx, tmp); err != nil {
					errCh <- fmt.Errorf("Add(%s): %w", tmp, err)
					return
				}
				if err := p.Delete(ctx, tmp); err != nil {
					errCh <- fmt.Errorf("Delete(%s): %w", tmp, err)
					return
				}
				keep := fmt.Sprintf("keep-%d-%d", w, i)
				if err := p.Add(ctx, keep); err != nil {
					errCh <- fmt.Errorf("Add(%s): %w", keep, err)
					return
				}
			}
		}(w)
	}

	for w := range commandWorkers {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			<-start
			em := &emitter{}
			for i := range commandPer {
				word := fmt.Sprintf("cf-%d-%d", w, i)
				ev := keywordEvent(fmt.Sprintf("cmd-%d-%d", w, i), "/filter add "+word, event.GroupRoleAdmin)
				if err := eng.Process(engine.WithEmitter(ctx, em), ev); err != nil {
					errCh <- fmt.Errorf("command %s: %w", word, err)
					return
				}
				texts := replyTexts(em.effects)
				if len(texts) != 1 || !strings.Contains(texts[0], "已添加禁用词") {
					errCh <- fmt.Errorf("command %s reply = %v", word, texts)
					return
				}
				em.effects = nil
			}
		}(w)
	}

	close(start)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	want := []string{"base"}
	for w := range mutators {
		for i := range mutatePer {
			want = append(want, fmt.Sprintf("keep-%d-%d", w, i))
		}
	}
	for w := range commandWorkers {
		for i := range commandPer {
			want = append(want, fmt.Sprintf("cf-%d-%d", w, i))
		}
	}
	sort.Strings(want)
	if got := p.Words(); !slices.Equal(got, want) {
		t.Fatalf("Words() = %v, want %v", got, want)
	}

	items, err := st.List(ctx, namespace, "word:", 0)
	if err != nil {
		t.Fatalf("state List: %v", err)
	}
	persisted := make([]string, 0, len(items))
	for _, item := range items {
		persisted = append(persisted, strings.TrimPrefix(item.Key, "word:"))
	}
	sort.Strings(persisted)
	wantPersisted := want[1:] // 配置声明的 base 不写入 state；其余运行期新增词应全部持久化。
	if !slices.Equal(persisted, wantPersisted) {
		t.Fatalf("persisted words = %v, want %v", persisted, wantPersisted)
	}

	// 并发结束后过滤仍应命中稳定词并撤回消息，证明互斥状态未损坏。
	em := &emitter{}
	ev := keywordEvent("after", "still base", event.GroupRoleMember)
	if err := eng.Process(engine.WithEmitter(ctx, em), ev); err != nil {
		t.Fatalf("Process after concurrency: %v", err)
	}
	if len(em.effects) != 1 || em.effects[0].Action != effect.ActionDelete {
		t.Fatalf("after effects = %+v", em.effects)
	}
}

// TestKeywordFilterManageCommandsBypassFilteredWords 覆盖管理命令自锁缺陷：
// 禁用词命中 /filter 命令文本时（如 /filter off、/filter del off），管理命令
// 仍必须到达处理器并持久化状态，不能被关键词 gate 拦截或误撤回。
func TestKeywordFilterManageCommandsBypassFilteredWords(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	eng, h, st := newKeywordHostAt(t, dir, map[string]any{"words": []any{"off", "on", "delword", "list"}})
	p := keywordPlugin(t, h)
	ctx := context.Background()

	process := func(id, text string) *emitter {
		t.Helper()
		em := &emitter{}
		if err := eng.Process(engine.WithEmitter(ctx, em), keywordEvent(id, text, event.GroupRoleAdmin)); err != nil {
			t.Fatalf("Process(%q): %v", text, err)
		}
		return em
	}

	em := process("del-off", "/filter del off")
	if len(em.effects) != 1 || em.effects[0].Action != effect.ActionSend ||
		!strings.Contains(replyTexts(em.effects)[0], "已删除禁用词") {
		t.Fatalf("del off effects = %+v", em.effects)
	}
	if slices.Contains(p.Words(), "off") {
		t.Fatalf("off still present: %v", p.Words())
	}
	if _, err := st.Get(ctx, namespace, "word:off"); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("word:off still in state: %v", err)
	}

	em = process("off", "/filter off")
	if len(em.effects) != 1 || !strings.Contains(replyTexts(em.effects)[0], "过滤已关闭") {
		t.Fatalf("filter off reply = %+v", em.effects)
	}
	if p.enabled {
		t.Fatal("filter should be disabled")
	}

	em = process("del-delword", "/filter del delword")
	if len(em.effects) != 1 || !strings.Contains(replyTexts(em.effects)[0], "已删除禁用词") {
		t.Fatalf("del delword reply = %+v", em.effects)
	}
	em = process("on", "/filter on")
	if len(em.effects) != 1 || !strings.Contains(replyTexts(em.effects)[0], "过滤已开启") {
		t.Fatalf("filter on reply = %+v", em.effects)
	}
	if !p.enabled {
		t.Fatal("filter should be enabled")
	}

	em = process("list", "/filter list")
	texts := replyTexts(em.effects)
	if len(em.effects) != 1 || len(texts) != 1 || !strings.Contains(texts[0], "on") || !strings.Contains(texts[0], "list") {
		t.Fatalf("filter list reply = %+v", texts)
	}
	if slices.Contains(p.Words(), "off") || slices.Contains(p.Words(), "delword") {
		t.Fatalf("deleted words returned: %v", p.Words())
	}

	// 普通消息命中剩余禁用词时仍正常工作，且只产生撤回而不是回复。
	em = &emitter{}
	ev := keywordEvent("normal-hit", "please on now", event.GroupRoleMember)
	if err := eng.Process(engine.WithEmitter(ctx, em), ev); err != nil {
		t.Fatalf("Process normal hit: %v", err)
	}
	if len(em.effects) != 1 || em.effects[0].Action != effect.ActionDelete {
		t.Fatalf("normal hit effects = %+v", em.effects)
	}
}

// TestKeywordFilterMalformedConfigAndState 验证畸形配置与损坏的持久化状态：
// 空白/类型错误配置被忽略并回退默认值；损坏的 null/空白词键不会变成匹配所有消息
// 的空串；损坏 enabled 值保留配置默认；损坏 namespace 文件返回 setup 错误。
func TestKeywordFilterMalformedConfigAndState(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	st, err := filestore.Open(filestore.Config{Dir: dir})
	if err != nil {
		t.Fatalf("filestore: %v", err)
	}
	ctx := context.Background()
	for key, value := range map[string][]byte{
		"word:ok":     []byte("{broken json"),
		"word:":       []byte("true"),
		"word:   ":    []byte("true"),
		"word:  ok2 ": []byte("true"),
		"word:bad":    []byte("not-json"),
		"enabled":     []byte("not-a-bool"),
	} {
		if err := st.Put(ctx, namespace, key, value); err != nil {
			t.Fatalf("Put(%s): %v", key, err)
		}
	}

	cfg := map[string]any{
		"words":   []any{"cfg", 123, "", "   ", nil, map[string]any{"x": 1}},
		"action":  42,
		"reply":   "",
		"enabled": "false",
	}
	eng, h, _ := newKeywordHostAt(t, dir, cfg)
	p := keywordPlugin(t, h)
	if got, want := p.Words(), []string{"bad", "cfg", "ok", "ok2"}; !slices.Equal(got, want) {
		t.Fatalf("Words() = %v, want %v", got, want)
	}
	if p.action != "delete" || p.reply == "" {
		t.Fatalf("malformed config defaults not applied: action=%q reply=%q", p.action, p.reply)
	}
	// 损坏的 enabled 值必须保留配置默认（未配置 enabled 时为开启）。
	if !p.enabled {
		t.Fatal("malformed stored enabled disabled default enabled state")
	}
	// 空词键不能造成“所有消息命中”。
	em := &emitter{}
	ev := keywordEvent("hello", "hello clean message", event.GroupRoleMember)
	if err := eng.Process(engine.WithEmitter(ctx, em), ev); err != nil {
		t.Fatalf("Process clean: %v", err)
	}
	if len(em.effects) != 0 {
		t.Fatalf("clean message matched empty word: %+v", em.effects)
	}
	em = &emitter{}
	ev = keywordEvent("hit", "this has ok inside", event.GroupRoleMember)
	if err := eng.Process(engine.WithEmitter(ctx, em), ev); err != nil {
		t.Fatalf("Process hit: %v", err)
	}
	if len(em.effects) != 1 || em.effects[0].Action != effect.ActionDelete {
		t.Fatalf("valid persisted word did not match: %+v", em.effects)
	}

	// 配置 words 不是列表时忽略而不是异常崩溃。
	eng2, h2, _ := newKeywordHostAt(t, filepath.Join(t.TempDir(), "cfg2"), map[string]any{"words": "not-a-list"})
	if got := keywordPlugin(t, h2).Words(); len(got) != 0 {
		t.Fatalf("malformed words loaded: %v", got)
	}
	em = &emitter{}
	if err := eng2.Process(engine.WithEmitter(ctx, em), keywordEvent("c", "anything", event.GroupRoleMember)); err != nil {
		t.Fatalf("Process: %v", err)
	}
	if len(em.effects) != 0 {
		t.Fatalf("no words should not filter: %+v", em.effects)
	}

	// 损坏的 namespace 文件：Setup 返回明确错误且不覆写损坏文件。
	corruptDir := filepath.Join(t.TempDir(), "corrupt")
	corruptStore, err := filestore.Open(filestore.Config{Dir: corruptDir})
	if err != nil {
		t.Fatalf("filestore: %v", err)
	}
	_ = corruptStore
	sum := sha256.Sum256([]byte(namespace))
	corruptFile := filepath.Join(corruptDir, hex.EncodeToString(sum[:16])+".json")
	if err := os.WriteFile(corruptFile, []byte("{broken"), 0o600); err != nil {
		t.Fatalf("write corrupt namespace: %v", err)
	}
	reg := plugin.NewRegistry()
	if err := reg.Register(permission.New); err != nil {
		t.Fatalf("Register permission: %v", err)
	}
	if err := reg.Register(New); err != nil {
		t.Fatalf("Register: %v", err)
	}
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	badHost, err := plugin.NewHost(plugin.HostConfig{
		Scope: plugin.ScopeAccount, Account: &account, Registry: reg, Engine: engine.New(),
		State: corruptStore,
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	t.Cleanup(func() { _ = badHost.Stop(context.Background()) })
	if err := badHost.Start(context.Background()); err == nil || !strings.Contains(err.Error(), "decode") {
		t.Fatalf("Start with corrupt state error = %v, want decode error", err)
	}
	if _, ok := badHost.Get("keywordfilter"); ok {
		t.Fatal("keywordfilter instance created despite corrupt state")
	}
	raw, err := os.ReadFile(corruptFile)
	if err != nil || string(raw) != "{broken" {
		t.Fatalf("corrupt file overwritten: %q err=%v", raw, err)
	}
}

// TestKeywordFilterPersistenceReopen 验证增删词与开关跨进程重开持久化：
// 删除的词不复活、关闭状态覆盖配置默认、重开后过滤行为与配置开关一起恢复。
func TestKeywordFilterPersistenceReopen(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	cfg := map[string]any{"words": []any{"cfg"}, "action": "reply", "reply": "blocked"}
	eng, h, _ := newKeywordHostAt(t, dir, cfg)
	ctx := context.Background()
	em := &emitter{}
	for i, command := range []string{"/filter add spam", "/filter add temp", "/filter del temp", "/filter off"} {
		em = &emitter{}
		ev := keywordEvent(fmt.Sprintf("cmd-%d", i), command, event.GroupRoleAdmin)
		if err := eng.Process(engine.WithEmitter(ctx, em), ev); err != nil {
			t.Fatalf("Process(%q): %v", command, err)
		}
		texts := replyTexts(em.effects)
		if len(em.effects) != 1 || len(texts) != 1 || texts[0] == "" {
			t.Fatalf("command %q reply = %+v", command, em.effects)
		}
	}
	before := keywordPlugin(t, h)
	if got, want := before.Words(), []string{"cfg", "spam"}; !slices.Equal(got, want) {
		t.Fatalf("before Words() = %v, want %v", got, want)
	}
	if before.enabled {
		t.Fatal("before enabled = true, want false")
	}
	if err := h.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}

	eng2, h2, _ := newKeywordHostAt(t, dir, cfg)
	after := keywordPlugin(t, h2)
	if got, want := after.Words(), []string{"cfg", "spam"}; !slices.Equal(got, want) {
		t.Fatalf("after Words() = %v, want %v", got, want)
	}
	if after.enabled {
		t.Fatal("disabled state was not persisted across reopen")
	}
	em = &emitter{}
	if err := eng2.Process(engine.WithEmitter(ctx, em), keywordEvent("off-msg", "spam cfg", event.GroupRoleMember)); err != nil {
		t.Fatalf("Process after reopen off: %v", err)
	}
	if len(em.effects) != 0 {
		t.Fatalf("disabled filter emitted effects after reopen: %+v", em.effects)
	}

	em = &emitter{}
	if err := eng2.Process(engine.WithEmitter(ctx, em), keywordEvent("on-cmd", "/filter on", event.GroupRoleAdmin)); err != nil {
		t.Fatalf("Process on: %v", err)
	}
	em = &emitter{}
	if err := eng2.Process(engine.WithEmitter(ctx, em), keywordEvent("spam-msg", "spam now", event.GroupRoleMember)); err != nil {
		t.Fatalf("Process spam: %v", err)
	}
	texts := replyTexts(em.effects)
	if len(em.effects) != 1 || len(texts) != 1 || texts[0] != "blocked" {
		t.Fatalf("re-enabled filter reply = %+v", texts)
	}
}

// TestKeywordFilterConfigReloadAppliesNewConfigKeepsPersistedWords 验证运行期
// 重载配置：配置声明的旧词被移除、新词与动作生效、持久化词保留，且命令 matcher
// 不重复回复；随后带畸形配置的重载仍安全回退默认动作。
func TestKeywordFilterConfigReloadAppliesNewConfigKeepsPersistedWords(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	st, err := filestore.Open(filestore.Config{Dir: dir})
	if err != nil {
		t.Fatalf("filestore: %v", err)
	}
	cfg := map[string]any{"words": []any{"old"}, "action": "delete"}
	reg := plugin.NewRegistry()
	if err := reg.Register(permission.New); err != nil {
		t.Fatalf("Register permission: %v", err)
	}
	if err := reg.Register(New); err != nil {
		t.Fatalf("Register: %v", err)
	}
	eng := engine.New()
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	h, err := plugin.NewHost(plugin.HostConfig{
		Scope: plugin.ScopeAccount, Account: &account, Registry: reg, Engine: eng, State: st,
		Config: map[string]map[string]any{"keywordfilter": cfg, "permission": {"admins": []any{"u"}}},
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = h.Stop(context.Background()) })
	ctx := context.Background()
	em := &emitter{}
	if err := eng.Process(engine.WithEmitter(ctx, em), keywordEvent("add", "/filter add saved", event.GroupRoleAdmin)); err != nil {
		t.Fatalf("Process add: %v", err)
	}

	cfg["words"] = []any{"new"}
	cfg["action"] = "reply"
	cfg["reply"] = "blocked"
	if err := h.ReloadPlugin(ctx, "keywordfilter"); err != nil {
		t.Fatalf("ReloadPlugin: %v", err)
	}
	p := keywordPlugin(t, h)
	if got, want := p.Words(), []string{"new", "saved"}; !slices.Equal(got, want) {
		t.Fatalf("after reload Words() = %v, want %v", got, want)
	}
	if p.action != "reply" || p.reply != "blocked" {
		t.Fatalf("after reload action/reply = %q/%q", p.action, p.reply)
	}

	em = &emitter{}
	if err := eng.Process(engine.WithEmitter(ctx, em), keywordEvent("old-msg", "old text", event.GroupRoleMember)); err != nil {
		t.Fatalf("Process old: %v", err)
	}
	if len(em.effects) != 0 {
		t.Fatalf("removed config word still matched: %+v", em.effects)
	}
	for _, tc := range []struct{ id, text string }{{"new-msg", "new text"}, {"saved-msg", "saved text"}} {
		em = &emitter{}
		if err := eng.Process(engine.WithEmitter(ctx, em), keywordEvent(tc.id, tc.text, event.GroupRoleMember)); err != nil {
			t.Fatalf("Process %s: %v", tc.id, err)
		}
		texts := replyTexts(em.effects)
		if len(em.effects) != 1 || len(texts) != 1 || texts[0] != "blocked" {
			t.Fatalf("%s reply = %+v", tc.id, texts)
		}
	}
	em = &emitter{}
	if err := eng.Process(engine.WithEmitter(ctx, em), keywordEvent("list", "/filter list", event.GroupRoleAdmin)); err != nil {
		t.Fatalf("Process list: %v", err)
	}
	if len(em.effects) != 1 {
		t.Fatalf("reload duplicated command handlers: %+v", em.effects)
	}

	cfg["words"] = "broken"
	cfg["action"] = 7
	if err := h.ReloadPlugin(ctx, "keywordfilter"); err != nil {
		t.Fatalf("reload malformed config: %v", err)
	}
	p = keywordPlugin(t, h)
	if got, want := p.Words(), []string{"saved"}; !slices.Equal(got, want) {
		t.Fatalf("after malformed reload Words() = %v, want %v", got, want)
	}
	if p.action != "delete" || p.reply == "" {
		t.Fatalf("malformed reload defaults = action %q reply %q", p.action, p.reply)
	}
}
