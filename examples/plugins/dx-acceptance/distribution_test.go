package dxacceptance

import (
	"context"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

type distributionEmitter struct {
	mu      sync.Mutex
	effects []effect.Effect
}

func (e *distributionEmitter) Emit(_ context.Context, eff effect.Effect) error {
	e.mu.Lock()
	e.effects = append(e.effects, eff)
	e.mu.Unlock()
	return nil
}

func (e *distributionEmitter) reset() {
	e.mu.Lock()
	e.effects = nil
	e.mu.Unlock()
}

func (e *distributionEmitter) texts() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]string, 0, len(e.effects))
	for _, eff := range e.effects {
		var b strings.Builder
		for _, seg := range eff.Message.Segments {
			if seg.Type == event.SegmentText {
				b.WriteString(seg.Text)
			}
		}
		out = append(out, b.String())
	}
	return out
}

func loadSampleDistributionConfig(t *testing.T) map[string]map[string]any {
	t.Helper()
	data, err := os.ReadFile("examples/config.yaml")
	if err != nil {
		t.Fatalf("read examples/config.yaml: %v", err)
	}
	var doc struct {
		Plugins map[string]map[string]any `yaml:"plugins"`
	}
	if err := yaml.Unmarshal(data, &doc); err != nil {
		t.Fatalf("parse examples/config.yaml: %v", err)
	}
	if doc.Plugins[StoragePluginName] == nil || doc.Plugins[PluginName] == nil {
		t.Fatalf("sample config missing plugins.%s/plugins.%s: %+v", StoragePluginName, PluginName, doc.Plugins)
	}
	return doc.Plugins
}

func TestDistributionStyleEmbeddingAndReload(t *testing.T) {
	ctx := context.Background()
	pluginsConfig := loadSampleDistributionConfig(t)
	reg := plugin.NewRegistry()
	if err := reg.Register(NewStorage); err != nil {
		t.Fatalf("Register storage: %v", err)
	}
	if err := reg.Register(New); err != nil {
		t.Fatalf("Register %s: %v", PluginName, err)
	}
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	eng := engine.New()
	store := state.NewMemory()
	em := &distributionEmitter{}
	host, err := plugin.NewHost(plugin.HostConfig{
		Scope:    plugin.ScopeAccount,
		Account:  &account,
		Registry: reg,
		Engine:   eng,
		State:    store,
		Emitter:  em,
		Config:   pluginsConfig,
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := host.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = host.Stop(context.Background()) })

	beforeAny, ok := host.Get(PluginName)
	if !ok {
		t.Fatalf("plugin %s instance missing after Start", PluginName)
	}
	before := beforeAny.(*Plugin)
	send := func(seq uint64, text string) {
		t.Helper()
		ev := event.Event{
			Schema: event.SchemaVersion,
			ID:     "evt-" + text, DedupKey: "dedup-" + text, NativeID: "native-" + text,
			Kind: event.KindGroupMessage, Seq: seq,
			Tenant: account.Tenant, Platform: account.Platform, Account: account.Account,
			OccurredAt: time.Now().UTC(), ReceivedAt: time.Now().UTC(),
			Chat:     event.Chat{ID: "chat-dx"},
			Sender:   event.User{ID: "user"},
			Segments: []event.Segment{{Type: event.SegmentText, Text: text}},
		}
		if err := eng.Process(engine.WithEmitter(ctx, em), ev); err != nil {
			t.Fatalf("Process(%q): %v", text, err)
		}
	}
	send(1, "/dx Remilia")
	if got := em.texts(); len(got) != 1 || got[0] != "hello, Remilia [storage:v1]" {
		t.Fatalf("replies = %v, want [hello, Remilia [storage:v1]]", got)
	}
	raw, err := store.Get(ctx, "plugin/"+PluginName+"/"+PluginName, "count")
	if err != nil || string(raw) != "1" {
		t.Fatalf("embedded plugin state count = %q, %v, want 1", raw, err)
	}
	raw, err = store.Get(ctx, "plugin/"+PluginName+"/"+PluginName, "last_reply")
	if err != nil || string(raw) != "hello, Remilia [storage:v1]" {
		t.Fatalf("embedded plugin state last_reply = %q, %v", raw, err)
	}

	// 修改配置并执行受支持的 Reload（in-place），配置效果可观察且 State 保留。
	reloadedConfig := map[string]any{"greeting": "welcome", "timeout": "3s"}
	if err := host.ReloadPluginConfig(ctx, PluginName, reloadedConfig); err != nil {
		t.Fatalf("ReloadPluginConfig: %v", err)
	}
	afterAny, ok := host.Get(PluginName)
	if !ok {
		t.Fatalf("plugin instance missing after ReloadPluginConfig")
	}
	if afterAny.(*Plugin) != before {
		t.Fatal("in-place Reload should keep the same plugin instance")
	}
	em.reset()
	send(2, "/dx Remilia")
	if got := em.texts(); len(got) != 1 || got[0] != "welcome, Remilia [storage:v1]" {
		t.Fatalf("replies after reload = %v, want [welcome, Remilia [storage:v1]]", got)
	}
	raw, err = store.Get(ctx, "plugin/"+PluginName+"/"+PluginName, "count")
	if err != nil || string(raw) != "2" {
		t.Fatalf("embedded plugin state count after reload = %q, %v, want 2", raw, err)
	}

	// 非法配置 Reload 保留旧配置/旧实例。
	if err := host.ReloadPluginConfig(ctx, PluginName, map[string]any{"greeting": 123}); err == nil {
		t.Fatal("invalid ReloadPluginConfig unexpectedly succeeded")
	}
	em.reset()
	send(3, "/dx Remilia")
	if got := em.texts(); len(got) != 1 || got[0] != "welcome, Remilia [storage:v1]" {
		t.Fatalf("replies after failed reload = %v", got)
	}
	if err := host.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}
