package all

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/scheduler"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

func factoryMap() map[string]plugin.Factory {
	out := make(map[string]plugin.Factory)
	for _, factory := range Factories() {
		d := factory()
		out[d.Manifest.Name] = factory
	}
	return out
}

func commandMatcherIDs(eng *engine.Engine) []string {
	out := make([]string, 0, len(eng.Commands()))
	for _, info := range eng.Commands() {
		out = append(out, info.MatcherID)
	}
	slices.Sort(out)
	return out
}

func expectedCommandIDs(pluginName string, commands ...string) []string {
	out := make([]string, 0, len(commands)*2)
	for _, command := range commands {
		for _, kind := range []event.Kind{event.KindGroupMessage, event.KindPrivateMessage} {
			out = append(out, fmt.Sprintf("%s/%s/%s", pluginName, command, kind))
		}
	}
	slices.Sort(out)
	return out
}

// TestBuiltinRegisterCommandHelperIDs812 验证已迁移的内置插件通过 plugin.RegisterCommand
// 注册稳定 ID <plugin>/<command>/<kind>，且每个命令在群聊/私聊各注册一次。
func TestBuiltinRegisterCommandHelperIDs812(t *testing.T) {
	factories := factoryMap()
	cases := map[string]struct {
		commands []string
	}{
		"about":         {commands: []string{"about"}},
		"help":          {commands: []string{"help"}},
		"dice":          {commands: []string{"r"}},
		"antispam":      {commands: []string{"antispam"}},
		"verifycode":    {commands: []string{"verify"}},
		"broadcast":     {commands: []string{"broadcast"}},
		"subscription":  {commands: []string{"sub"}},
		"stats":         {commands: []string{"stats"}},
		"jobs":          {commands: []string{"job"}},
		"updater":       {commands: []string{"update"}},
		"messagelog":    {commands: []string{"msglog"}},
		"logviewer":     {commands: []string{"logs"}},
		"ratelimit":     {commands: []string{"rl"}},
		"acl":           {commands: []string{"acl"}},
		"admin":         {commands: []string{"admin"}},
		"pluginctrl":    {commands: []string{"plugin"}},
		"remind":        {commands: []string{"remind"}},
		"keywordfilter": {commands: []string{"filter"}},
		"auditlog":      {commands: []string{"logs", "audit"}},
	}
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			factory, ok := factories[name]
			if !ok {
				t.Fatalf("factory %q missing from Factories()", name)
			}
			reg := plugin.NewRegistry()
			if err := reg.Register(factory); err != nil {
				t.Fatalf("Register: %v", err)
			}
			configs := map[string]map[string]any{}
			cfg := map[string]any{}
			if name == "updater" {
				cfg["data_dir"] = t.TempDir()
			}
			if name == "auditlog" || name == "messagelog" {
				cfg["dir"] = t.TempDir()
				cfg["backend"] = "jsonl"
				cfg["retention_interval"] = "1h"
			}
			if len(cfg) > 0 || name == "updater" {
				configs[name] = cfg
			}
			eng := engine.New()
			host, err := plugin.NewHost(plugin.HostConfig{
				Scope:     plugin.ScopeAccount,
				Account:   &account,
				Registry:  reg,
				Engine:    eng,
				State:     state.NewMemory(),
				Scheduler: scheduler.New(),
				Config:    configs,
			})
			if err != nil {
				t.Fatalf("NewHost: %v", err)
			}
			if err := host.Start(context.Background()); err != nil {
				t.Fatalf("Start: %v", err)
			}
			t.Cleanup(func() { _ = host.Stop(context.Background()) })
			if _, ok := host.Get(name); !ok {
				t.Fatalf("plugin %q instance missing", name)
			}
			got := commandMatcherIDs(eng)
			want := expectedCommandIDs(name, tc.commands...)
			if !slices.Equal(got, want) {
				t.Fatalf("command matcher IDs = %v, want %v", got, want)
			}
		})
	}
}

// TestMigratedCommandHelperHostDisableEnableReload812 验证 Helper 注册的 matcher
// 随 Host Disable/Enable/Reload 正确移除并重建，不产生重复 matcher。
func TestMigratedCommandHelperHostDisableEnableReload812(t *testing.T) {
	factories := factoryMap()
	reg := plugin.NewRegistry()
	if err := reg.Register(factories["about"]); err != nil {
		t.Fatalf("Register: %v", err)
	}
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	eng := engine.New()
	host, err := plugin.NewHost(plugin.HostConfig{
		Scope:    plugin.ScopeAccount,
		Account:  &account,
		Registry: reg,
		Engine:   eng,
		State:    state.NewMemory(),
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := host.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = host.Stop(context.Background()) })
	want := expectedCommandIDs("about", "about")
	if got := commandMatcherIDs(eng); !slices.Equal(got, want) {
		t.Fatalf("initial IDs = %v, want %v", got, want)
	}
	if err := host.DisablePlugin(context.Background(), "about"); err != nil {
		t.Fatalf("DisablePlugin: %v", err)
	}
	if got := commandMatcherIDs(eng); len(got) != 0 {
		t.Fatalf("IDs after disable = %v, want none", got)
	}
	if err := host.EnablePlugin(context.Background(), "about"); err != nil {
		t.Fatalf("EnablePlugin: %v", err)
	}
	if got := commandMatcherIDs(eng); !slices.Equal(got, want) {
		t.Fatalf("IDs after enable = %v, want %v", got, want)
	}
	if err := host.ReloadPlugin(context.Background(), "about"); err != nil {
		t.Fatalf("ReloadPlugin: %v", err)
	}
	if got := commandMatcherIDs(eng); !slices.Equal(got, want) {
		t.Fatalf("IDs after reload = %v, want %v", got, want)
	}
}
