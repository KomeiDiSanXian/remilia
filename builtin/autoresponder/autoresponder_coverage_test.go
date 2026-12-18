package autoresponder

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/state/filestore"
)

func autoEvent(id, text string, role event.GroupRole, user, chat string) event.Event {
	ev := eventFrom(text, role, user, chat)
	ev.ID = id
	ev.DedupKey = "d/" + id
	ev.NativeID = "n-" + id
	return ev
}

func mustProcess(t *testing.T, eng *engine.Engine, em *emitter, ev event.Event) {
	t.Helper()
	em.reset()
	if err := eng.Process(engine.WithEmitter(context.Background(), em), ev); err != nil {
		t.Fatalf("Process(%q): %v", eventContent(ev), err)
	}
}

func eventContent(ev event.Event) string {
	return event.Content(ev)
}

func replyOf(em *emitter) string {
	if len(em.texts) == 0 {
		return ""
	}
	return strings.Join(em.texts, "\n")
}

// TestAutoresponderConcurrentMatchAndRuleMutations 验证并发匹配/触发与规则新增、
// 冷却修改、启停、删除交错时：稳定规则每次都命中回复，新增规则全部落盘且最终
// 内存视图与持久化状态一致（配合 -race 捕获锁外读写）。
func TestAutoresponderConcurrentMatchAndRuleMutations(t *testing.T) {
	st, _ := mustStore(t)
	eng, h := newEngineHostWithStore(t, st, nil)
	p := pluginOf(t, h)
	ctx := context.Background()

	stable, err := p.Add(ctx, RuleSpec{Mode: ModeExact, Pattern: "ping", Reply: "pong"})
	if err != nil {
		t.Fatalf("Add stable: %v", err)
	}

	const (
		matchWorkers = 4
		matchPer     = 25
		mutators     = 4
		mutatePer    = 8
	)
	start := make(chan struct{})
	errCh := make(chan error, matchWorkers+mutators)
	var wg sync.WaitGroup

	for w := range matchWorkers {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			<-start
			em := &emitter{}
			for i := range matchPer {
				ev := autoEvent(fmt.Sprintf("m-%d-%d", w, i), "ping", event.GroupRoleMember, "u", "g")
				if err := eng.Process(engine.WithEmitter(context.Background(), em), ev); err != nil {
					errCh <- fmt.Errorf("Process: %w", err)
					return
				}
				if got := replyOf(em); got != "pong" {
					errCh <- fmt.Errorf("reply = %q, want pong", got)
					return
				}
				em.reset()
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
				rule, err := p.Add(context.Background(), RuleSpec{
					Mode: ModeContains, Pattern: tmp, Reply: "r", Cooldown: 5 * time.Second,
				})
				if err != nil {
					errCh <- fmt.Errorf("Add(%s): %w", tmp, err)
					return
				}
				if _, err := p.SetCooldown(context.Background(), rule.ID, 10); err != nil {
					errCh <- fmt.Errorf("SetCooldown(%s): %w", tmp, err)
					return
				}
				if _, err := p.SetEnabled(context.Background(), rule.ID, false); err != nil {
					errCh <- fmt.Errorf("SetEnabled(false %s): %w", tmp, err)
					return
				}
				if _, err := p.SetEnabled(context.Background(), rule.ID, true); err != nil {
					errCh <- fmt.Errorf("SetEnabled(true %s): %w", tmp, err)
					return
				}
				if _, err := p.Remove(context.Background(), rule.ID); err != nil {
					errCh <- fmt.Errorf("Remove(%s): %w", tmp, err)
					return
				}
				keep := fmt.Sprintf("keep-%d-%d", w, i)
				rule, err = p.Add(context.Background(), RuleSpec{
					Mode: ModePrefix, Pattern: keep, Reply: "kept",
				})
				if err != nil {
					errCh <- fmt.Errorf("Add(%s): %w", keep, err)
					return
				}
				if _, err := p.SetCooldown(context.Background(), rule.ID, 7); err != nil {
					errCh <- fmt.Errorf("SetCooldown(%s): %w", keep, err)
					return
				}
			}
		}(w)
	}

	close(start)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	rules := p.Rules()
	if want := 1 + mutators*mutatePer; len(rules) != want {
		t.Fatalf("Rules count = %d, want %d", len(rules), want)
	}
	foundStable, ok := p.Find(stable.ID)
	if !ok || foundStable.Reply != "pong" || !foundStable.Enabled {
		t.Fatalf("stable rule = %+v ok=%v", foundStable, ok)
	}
	for w := range mutators {
		for i := range mutatePer {
			pattern := fmt.Sprintf("keep-%d-%d", w, i)
			rule, ok := p.Find(pattern)
			if !ok {
				t.Fatalf("missing rule %q", pattern)
			}
			if rule.Mode != ModePrefix || rule.Reply != "kept" || rule.CooldownSeconds != 7 || !rule.Enabled {
				t.Fatalf("rule %q = %+v", pattern, rule)
			}
			if _, ok := p.Find(fmt.Sprintf("tmp-%d-%d", w, i)); ok {
				t.Fatalf("removed rule tmp-%d-%d still present", w, i)
			}
		}
	}

	items, err := st.List(ctx, namespace, "rule:", 0)
	if err != nil {
		t.Fatalf("state List: %v", err)
	}
	if len(items) != len(rules) {
		t.Fatalf("persisted rules = %d, want %d", len(items), len(rules))
	}
	var stored Rule
	if err := jsonx.Unmarshal(items[0].Value, &stored); err != nil {
		t.Fatalf("decode persisted rule: %v", err)
	}
	if found, _ := p.Find(strings.TrimPrefix(items[0].Key, "rule:")); found.ID != stored.ID {
		t.Fatalf("persisted key %s id %s != memory id %s", items[0].Key, stored.ID, found.ID)
	}

	em := &emitter{}
	if err := eng.Process(engine.WithEmitter(context.Background(), em),
		autoEvent("after", "ping", event.GroupRoleMember, "u", "g")); err != nil {
		t.Fatalf("Process after concurrency: %v", err)
	}
	if replyOf(em) != "pong" {
		t.Fatalf("after concurrency reply = %q", replyOf(em))
	}
}

// TestAutoresponderConcurrentCooldownFirstTriggerWins 验证冷却占用的并发互斥与
// 到期边界恢复：同一（会话, 用户, 规则）并发触发时恰好一条回复；到期时刻
// now == expiry 立即恢复，随后再次进入冷却。
func TestAutoresponderConcurrentCooldownFirstTriggerWins(t *testing.T) {
	eng, h := newEngineHost(t, nil)
	p := pluginOf(t, h)
	base := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	var clock atomic.Int64
	clock.Store(base.UnixNano())
	p.mu.Lock()
	p.now = func() time.Time { return time.Unix(0, clock.Load()).UTC() }
	p.mu.Unlock()

	ctx := context.Background()
	if _, err := p.Add(ctx, RuleSpec{
		Mode: ModeExact, Pattern: "trigger", Reply: "once", Cooldown: 60 * time.Second,
	}); err != nil {
		t.Fatalf("Add: %v", err)
	}

	fire := func(prefix string, n int) int {
		t.Helper()
		start := make(chan struct{})
		emitters := make([]*emitter, n)
		errCh := make(chan error, n)
		var wg sync.WaitGroup
		for i := range n {
			emitters[i] = &emitter{}
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				<-start
				ev := autoEvent(fmt.Sprintf("%s-%d", prefix, i), "trigger", event.GroupRoleMember, "u", "g")
				if err := eng.Process(engine.WithEmitter(context.Background(), emitters[i]), ev); err != nil {
					errCh <- err
				}
			}(i)
		}
		close(start)
		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Fatalf("Process: %v", err)
		}
		total := 0
		for _, em := range emitters {
			for _, text := range em.texts {
				if text == "once" {
					total++
				}
			}
		}
		return total
	}

	const workers = 16
	if got := fire("first", workers); got != 1 {
		t.Fatalf("concurrent first triggers replied %d, want 1", got)
	}
	clock.Store(base.Add(59 * time.Second).UnixNano())
	if got := fire("within", workers); got != 0 {
		t.Fatalf("triggers inside cooldown replied %d, want 0", got)
	}
	// 到期边界 now == until 必须允许恢复，但并发下只能有一条先手回复。
	clock.Store(base.Add(60 * time.Second).UnixNano())
	if got := fire("boundary", workers); got != 1 {
		t.Fatalf("triggers at expiry boundary replied %d, want 1", got)
	}
	if got := fire("again", workers); got != 0 {
		t.Fatalf("triggers right after recovery replied %d, want 0", got)
	}
	// 其他会话/用户的冷却键互相独立。
	em := &emitter{}
	if err := eng.Process(engine.WithEmitter(ctx, em),
		autoEvent("other", "trigger", event.GroupRoleMember, "u2", "g2")); err != nil {
		t.Fatalf("Process other key: %v", err)
	}
	if replyOf(em) != "once" {
		t.Fatalf("other cooldown key reply = %q", replyOf(em))
	}
}

// TestAutoresponderSetCooldownClearsOnlyTargetRule 验证修改冷却只清理目标规则的
// 冷却记录，不影响其他规则；并验证过期/超容量内存表清理释放已到期条目。
func TestAutoresponderSetCooldownClearsOnlyTargetRule(t *testing.T) {
	eng, h := newEngineHost(t, nil)
	p := pluginOf(t, h)
	base := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	clock := base
	p.mu.Lock()
	p.now = func() time.Time { return clock }
	p.mu.Unlock()
	ctx := context.Background()

	ruleA, err := p.Add(ctx, RuleSpec{Mode: ModeExact, Pattern: "a", Reply: "A", Cooldown: time.Minute})
	if err != nil {
		t.Fatalf("Add a: %v", err)
	}
	if _, err := p.Add(ctx, RuleSpec{Mode: ModeExact, Pattern: "b", Reply: "B", Cooldown: time.Minute}); err != nil {
		t.Fatalf("Add b: %v", err)
	}
	em := &emitter{}
	for _, tc := range []struct{ id, text, want string }{
		{"a1", "a", "A"},
		{"b1", "b", "B"},
	} {
		if err := eng.Process(engine.WithEmitter(ctx, em),
			autoEvent(tc.id, tc.text, event.GroupRoleMember, "u", "g")); err != nil {
			t.Fatalf("Process %s: %v", tc.id, err)
		}
		if replyOf(em) != tc.want {
			t.Fatalf("%s reply = %q, want %q", tc.id, replyOf(em), tc.want)
		}
		em.reset()
	}
	clock = base.Add(30 * time.Second)
	if _, err := p.SetCooldown(ctx, ruleA.ID, 120); err != nil {
		t.Fatalf("SetCooldown: %v", err)
	}
	// A 的旧冷却被清理，可立即再次回复；B 的冷却记录必须保留。
	if err := eng.Process(engine.WithEmitter(ctx, em),
		autoEvent("a2", "a", event.GroupRoleMember, "u", "g")); err != nil {
		t.Fatalf("Process a2: %v", err)
	}
	if replyOf(em) != "A" {
		t.Fatalf("A after cooldown change reply = %q, want A", replyOf(em))
	}
	em.reset()
	if err := eng.Process(engine.WithEmitter(ctx, em),
		autoEvent("b2", "b", event.GroupRoleMember, "u", "g")); err != nil {
		t.Fatalf("Process b2: %v", err)
	}
	if replyOf(em) != "" {
		t.Fatalf("B cooldown unexpectedly cleared, reply = %q", replyOf(em))
	}

	// 内存冷却表超过阈值时清理已过期条目，只保留新写入的活跃条目。
	ev := event.Event{Chat: event.Chat{ID: "g0"}, Sender: event.User{ID: "u0"}}
	now := base.Add(10 * time.Minute)
	for i := range 4100 {
		ev.Chat.ID = fmt.Sprintf("g%d", i)
		if !p.tryConsume(now, ev, "rule-"+fmt.Sprint(i%3), 60) {
			t.Fatalf("first tryConsume(%d) returned false", i)
		}
	}
	now = now.Add(61 * time.Second)
	ev.Chat.ID = "fresh"
	if !p.tryConsume(now, ev, "fresh-rule", 60) {
		t.Fatal("fresh tryConsume returned false")
	}
	p.cdMu.Lock()
	size := len(p.cooldown)
	_, freshFound := p.cooldown["fresh\x00u0\x00fresh-rule"]
	p.cdMu.Unlock()
	if size != 1 || !freshFound {
		t.Fatalf("cooldown map size = %d, freshFound = %v, want 1/true", size, freshFound)
	}
}

// TestAutoresponderMalformedConfigEntriesSkipped 验证畸形配置规则被安全跳过或
// 归一化：类型错误/未知模式/非法正则/空 pattern 或回复不加载；负冷却钳制为 0；
// 支持列表、旧映射与 map[string]string 形式，非法 enabled 类型保默认开启。
func TestAutoresponderMalformedConfigEntriesSkipped(t *testing.T) {
	t.Run("list", func(t *testing.T) {
		cfg := map[string]any{"rules": []any{
			"not-a-map",
			123,
			map[string]any{"mode": 123, "pattern": "bad-mode-type", "reply": "x"},
			map[string]any{"mode": "bogus", "pattern": "bad-mode", "reply": "x"},
			map[string]any{"mode": "regex", "pattern": "[", "reply": "x"},
			map[string]any{"mode": "exact", "pattern": "   ", "reply": "x"},
			map[string]any{"mode": "exact", "pattern": "noreply", "reply": "   "},
			map[string]any{"mode": "contains", "keyword": "alias-key", "response": "alias-reply", "cooldown_seconds": "15", "enabled": "false"},
			map[string]any{"mode": "exact", "pattern": "neg", "reply": "y", "cooldown": -5},
			map[string]any{"pattern": "defaults", "response": "ok"},
		}}
		eng, h := newEngineHost(t, cfg)
		p := pluginOf(t, h)
		rules := p.Rules()
		if len(rules) != 3 {
			t.Fatalf("rules = %+v, want 3 valid rules", rules)
		}
		aliased, ok := p.Find("alias-key")
		if !ok || aliased.Mode != ModeContains || aliased.Reply != "alias-reply" ||
			aliased.CooldownSeconds != 15 || !aliased.Enabled {
			t.Fatalf("aliased rule = %+v ok=%v", aliased, ok)
		}
		neg, ok := p.Find("neg")
		if !ok || neg.Mode != ModeExact || neg.Reply != "y" || neg.CooldownSeconds != 0 || !neg.Enabled {
			t.Fatalf("negative cooldown rule = %+v ok=%v", neg, ok)
		}
		def, ok := p.Find("defaults")
		if !ok || def.Mode != ModeContains || def.Reply != "ok" || def.CooldownSeconds != 0 || !def.Enabled {
			t.Fatalf("defaults rule = %+v ok=%v", def, ok)
		}
		em := &emitter{}
		mustProcess(t, eng, em, eventFor("has alias-key", event.GroupRoleMember))
		if replyOf(em) != "alias-reply" {
			t.Fatalf("service alias-key reply = %q", replyOf(em))
		}
	})

	t.Run("legacy-map", func(t *testing.T) {
		_, h := newEngineHost(t, map[string]any{"rules": map[string]any{
			"good": "reply", "bad": 123, "empty": "   ",
		}})
		p := pluginOf(t, h)
		if rules := p.Rules(); len(rules) != 1 || rules[0].Pattern != "good" || rules[0].Reply != "reply" {
			t.Fatalf("legacy map rules = %+v", rules)
		}
	})

	t.Run("string-map", func(t *testing.T) {
		_, h := newEngineHost(t, map[string]any{"rules": map[string]string{"direct": "reply"}})
		p := pluginOf(t, h)
		rule, ok := p.Find("direct")
		if !ok || rule.Mode != ModeContains || rule.Reply != "reply" {
			t.Fatalf("string map rule = %+v ok=%v", rule, ok)
		}
	})

	t.Run("wrong-type", func(t *testing.T) {
		eng, h := newEngineHost(t, map[string]any{"rules": "not-rules"})
		p := pluginOf(t, h)
		if rules := p.Rules(); len(rules) != 0 {
			t.Fatalf("rules = %+v, want empty", rules)
		}
		em := &emitter{}
		mustProcess(t, eng, em, eventFor("anything", event.GroupRoleMember))
		if len(em.texts) != 0 {
			t.Fatalf("unexpected reply = %+v", em.texts)
		}
	})
}

// TestAutoresponderMalformedPersistedEntriesSkipped 验证损坏的 state 条目不会
// 阻止加载：非法 JSON/空 pattern/空回复/未知模式/非法正则被跳过，负冷却归一为 0，
// 同模式同 pattern 的重复条目按排序后的后者覆盖，旧版空回复不被迁移。
func TestAutoresponderMalformedPersistedEntriesSkipped(t *testing.T) {
	st, _ := mustStore(t)
	ctx := context.Background()
	put := func(key string, raw []byte) {
		t.Helper()
		if err := st.Put(ctx, namespace, key, raw); err != nil {
			t.Fatalf("Put(%s): %v", key, err)
		}
	}
	encodeRule := func(rule Rule) []byte {
		t.Helper()
		raw, err := jsonx.Marshal(rule)
		if err != nil {
			t.Fatalf("Marshal: %v", err)
		}
		return raw
	}
	encodeString := func(s string) []byte {
		t.Helper()
		raw, err := jsonx.Marshal(s)
		if err != nil {
			t.Fatalf("Marshal string: %v", err)
		}
		return raw
	}
	put("rule:corrupt", []byte("{broken"))
	put("rule:number", []byte("123"))
	put("rule:empty", encodeRule(Rule{Mode: ModeExact, Reply: "x", Enabled: true}))
	put("rule:noreply", encodeRule(Rule{Mode: ModeExact, Pattern: "p", Enabled: true}))
	put("rule:badmode", encodeRule(Rule{Mode: "bogus", Pattern: "x", Reply: "y", Enabled: true}))
	put("rule:badregex", encodeRule(Rule{Mode: ModeRegex, Pattern: "[", Reply: "y", Enabled: true}))
	put("rule:neg", encodeRule(Rule{Mode: ModeContains, Pattern: "neg", Reply: "ok", CooldownSeconds: -5, Enabled: true}))
	put("rule:a-dup", encodeRule(Rule{Mode: ModeContains, Pattern: "dup", Reply: "first", Enabled: true}))
	put("rule:b-dup", encodeRule(Rule{Mode: ModeContains, Pattern: "dup", Reply: "second", Enabled: true}))
	put("rule:legacybad", encodeString(""))
	put("rule:goodlegacy", encodeString("legacy reply"))

	_, h := newEngineHostWithStore(t, st, nil)
	p := pluginOf(t, h)
	rules := p.Rules()
	if len(rules) != 3 {
		t.Fatalf("loaded rules = %+v, want 3 valid rules", rules)
	}
	neg, ok := p.Find("neg")
	if !ok || neg.CooldownSeconds != 0 || neg.Reply != "ok" {
		t.Fatalf("neg rule = %+v ok=%v", neg, ok)
	}
	if neg.CooldownSeconds < 0 {
		t.Fatal("negative cooldown was not clamped")
	}
	dup, ok := p.Find("dup")
	if !ok || dup.Reply != "second" {
		t.Fatalf("duplicate pattern winner = %+v ok=%v", dup, ok)
	}
	legacy, ok := p.Find("goodlegacy")
	if !ok || legacy.Mode != ModeContains || legacy.Reply != "legacy reply" || legacy.ID != legacyRuleID(ModeContains, "goodlegacy") {
		t.Fatalf("legacy rule = %+v ok=%v", legacy, ok)
	}
	for _, bad := range []string{"x", "p", "corrupt"} {
		if _, exists := p.Find(bad); exists {
			t.Fatalf("malformed persisted rule %q loaded", bad)
		}
	}
	if _, err := st.Get(ctx, namespace, "rule:goodlegacy"); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("legacy key still present: %v", err)
	}
	if _, err := st.Get(ctx, namespace, "rule:"+legacy.ID); err != nil {
		t.Fatalf("migrated legacy key missing: %v", err)
	}
}

// TestAutoresponderConfigReloadRuntime 验证运行期重载：配置声明的旧规则被移除、
// 新配置规则生效、已持久化规则继续覆盖同名配置，且触发与命令 matcher 不重复。
func TestAutoresponderConfigReloadRuntime(t *testing.T) {
	st, _ := mustStore(t)
	cfg := map[string]any{"rules": map[string]any{"onlycfg": "one", "shared": "cfg-one"}}
	eng, h := newEngineHostWithStore(t, st, cfg)
	ctx := context.Background()
	em := &emitter{}

	mustProcess(t, eng, em, eventFor("/auto add shared => persisted", event.GroupRoleAdmin))
	if !strings.Contains(replyOf(em), "已保存") {
		t.Fatalf("add reply = %q", replyOf(em))
	}
	before, ok := pluginOf(t, h).Find("shared")
	if !ok || before.Reply != "persisted" {
		t.Fatalf("shared before reload = %+v ok=%v", before, ok)
	}

	cfg["rules"] = []any{
		configRule(ModeContains, "shared", "cfg-two"),
		configRule(ModeExact, "newrule", "new"),
	}
	if err := h.ReloadPlugin(ctx, "autoresponder"); err != nil {
		t.Fatalf("ReloadPlugin: %v", err)
	}
	afterPlugin := pluginOf(t, h)
	after, ok := afterPlugin.Find("shared")
	if !ok || after.ID != before.ID || after.Reply != "persisted" {
		t.Fatalf("shared after reload = %+v ok=%v (before %+v)", after, ok, before)
	}
	if _, ok := afterPlugin.Find("onlycfg"); ok {
		t.Fatal("removed config-only rule still present after reload")
	}
	newRule, ok := afterPlugin.Find("newrule")
	if !ok || newRule.Mode != ModeExact || newRule.Reply != "new" {
		t.Fatalf("new config rule = %+v ok=%v", newRule, ok)
	}
	if got := afterPlugin.Rules(); len(got) != 2 {
		t.Fatalf("rules after reload = %+v, want 2", got)
	}

	for _, tc := range []struct{ id, text, want string }{
		{"shared", "say shared", "persisted"},
		{"newrule", "newrule", "new"},
		{"onlycfg", "onlycfg", ""},
	} {
		mustProcess(t, eng, em, autoEvent(tc.id, tc.text, event.GroupRoleMember, "u", "g"))
		if got := replyOf(em); got != tc.want {
			t.Fatalf("%s trigger reply = %q, want %q", tc.id, got, tc.want)
		}
	}
	mustProcess(t, eng, em, eventFor("/auto list", event.GroupRoleAdmin))
	texts := em.texts
	if len(texts) != 1 || !strings.Contains(texts[0], "共 2 条") {
		t.Fatalf("list after reload = %+v", texts)
	}

	items, err := st.List(ctx, namespace, "rule:", 0)
	if err != nil {
		t.Fatalf("state List: %v", err)
	}
	if len(items) != 1 || items[0].Key != "rule:"+before.ID {
		t.Fatalf("persisted rules after reload = %+v", items)
	}
}

func TestAutoresponderCooldownPersistedNegativeNormalizedAndReopen(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	st, err := filestore.Open(filestore.Config{Dir: dir})
	if err != nil {
		t.Fatalf("filestore: %v", err)
	}
	raw, err := jsonx.Marshal(Rule{
		ID: "rule-neg", Mode: ModeExact, Pattern: "neg", Reply: "ok",
		CooldownSeconds: -3, Enabled: true,
	})
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if err := st.Put(context.Background(), namespace, "rule:rule-neg", raw); err != nil {
		t.Fatalf("Put: %v", err)
	}
	eng, h := newEngineHostWithStore(t, st, nil)
	p := pluginOf(t, h)
	rule, ok := p.Find("rule-neg")
	if !ok || rule.CooldownSeconds != 0 {
		t.Fatalf("loaded negative cooldown rule = %+v ok=%v", rule, ok)
	}
	if rule.ID != "rule-neg" {
		t.Fatalf("id = %q, want rule-neg", rule.ID)
	}
	em := &emitter{}
	mustProcess(t, eng, em, autoEvent("neg-trigger", "neg", event.GroupRoleMember, "u", "g"))
	if replyOf(em) != "ok" {
		t.Fatalf("trigger reply = %q", replyOf(em))
	}
	if err := h.Stop(context.Background()); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	st2, err := filestore.Open(filestore.Config{Dir: dir})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	eng2, h2 := newEngineHostWithStore(t, st2, nil)
	p2 := pluginOf(t, h2)
	reloaded, ok := p2.Find("rule-neg")
	if !ok || reloaded.CooldownSeconds != 0 || reloaded.Reply != "ok" {
		t.Fatalf("reloaded rule = %+v ok=%v", reloaded, ok)
	}
	mustProcess(t, eng2, &emitter{}, autoEvent("neg-trigger-2", "neg", event.GroupRoleMember, "u", "g"))
}
