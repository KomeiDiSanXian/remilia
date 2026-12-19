package workflow

import (
	"context"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/builtin/autoresponder"
	"github.com/KomeiDiSanXian/remilia/v2/builtin/customcommands"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/fsm"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/scheduler"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

func (r *effectRecorder) reset() {
	r.mu.Lock()
	r.effects = nil
	r.mu.Unlock()
}

func TestWorkflowCoexistsWithCustomCommandsAndAutoresponder(t *testing.T) {
	for _, withWorkflow := range []bool{false, true} {
		name := "without_workflow"
		if withWorkflow {
			name = "with_workflow"
		}
		t.Run(name, func(t *testing.T) {
			registry := plugin.NewRegistry()
			if err := registry.Register(customcommands.New); err != nil {
				t.Fatal(err)
			}
			if err := registry.Register(autoresponder.New); err != nil {
				t.Fatal(err)
			}
			if err := registry.Register(New); err != nil {
				t.Fatal(err)
			}
			account := identity.AccountRef{Tenant: "default", Platform: "onebot", Account: "10001"}
			eng := engine.New()
			em := &effectRecorder{}
			st := state.NewMemory()
			sched := scheduler.New()
			fsmMgr := fsm.New(st)
			configs := map[string]map[string]any{
				"customcommands": {"commands": map[string]any{"hello": "world"}},
				"autoresponder":  {"rules": map[string]any{"ping": "pong"}},
				"workflow":       map[string]any{},
			}
			if withWorkflow {
				configs["workflow"] = map[string]any{
					"version": 1,
					"rules": []any{map[string]any{
						"id":      "wf-only",
						"trigger": map[string]any{"type": "event", "kinds": []any{"group_message"}},
						"conditions": []any{map[string]any{
							"type": "text", "op": "equals", "pattern": "workflow-only",
						}},
						"actions": []any{map[string]any{"type": "reply", "text": "wf"}},
					}},
				}
			}
			host, err := plugin.NewHost(plugin.HostConfig{
				Scope:     plugin.ScopeAccount,
				Account:   &account,
				Registry:  registry,
				Emitter:   em,
				Engine:    eng,
				State:     st,
				FSM:       fsmMgr,
				Scheduler: sched,
				Config:    configs,
				Logger:    discardLogger(),
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := host.Prepare(t.Context()); err != nil {
				t.Fatalf("Prepare: %v", err)
			}
			t.Cleanup(func() { _ = host.Stop(context.Background()) })

			process := func(id, content string) []string {
				em.reset()
				ev := eventWithDedup(eventOf(event.KindGroupMessage, content), id, id)
				if err := eng.Process(engine.WithEmitter(t.Context(), em), ev); err != nil {
					t.Fatalf("process %q: %v", content, err)
				}
				var texts []string
				for _, eff := range em.snapshot() {
					var text string
					for _, seg := range eff.Message.Segments {
						text += seg.Text
					}
					texts = append(texts, text)
				}
				return texts
			}
			if got := process("cc-1", "/hello"); len(got) != 1 || got[0] != "world" {
				t.Fatalf("customcommands reply = %v, want [world]", got)
			}
			if got := process("ar-1", "ping"); len(got) != 1 || got[0] != "pong" {
				t.Fatalf("autoresponder reply = %v, want [pong]", got)
			}
			got := process("wf-1", "workflow-only")
			if withWorkflow {
				if len(got) != 1 || got[0] != "wf" {
					t.Fatalf("workflow reply = %v, want [wf]", got)
				}
			} else if len(got) != 0 {
				t.Fatalf("absent workflow changed behavior: %v", got)
			}
			if got := process("cc-2", "/hello"); len(got) != 1 || got[0] != "world" {
				t.Fatalf("customcommands after workflow event = %v", got)
			}
		})
	}
}
