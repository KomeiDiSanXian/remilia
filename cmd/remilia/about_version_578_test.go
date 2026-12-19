package main

import (
	"context"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/builtin/about"
	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

type aboutReplyEmitter578 struct {
	effects []effect.Effect
}

func (e *aboutReplyEmitter578) Emit(_ context.Context, eff effect.Effect) error {
	e.effects = append(e.effects, eff)
	return nil
}

// TestAboutCommandUsesInjectedRuntimeVersion578 集成验证 cmd/remilia 注入的
// runtimeServices[plugin.ServiceVersion] 与 --version/health 同源并反映到 /about。
func TestAboutCommandUsesInjectedRuntimeVersion578(t *testing.T) {
	oldVersion, oldDistribution, oldFramework := version, distributionVersion, frameworkVersion
	oldCommit, oldDate := commit, date
	t.Cleanup(func() {
		version, distributionVersion, frameworkVersion = oldVersion, oldDistribution, oldFramework
		commit, date = oldCommit, oldDate
	})
	version = "dev"
	distributionVersion = "2.9.0"
	frameworkVersion = "v2.9.0"
	commit = "abc1234"
	date = "2026-12-19T00:00:00Z"

	info := currentVersionInfo()
	wantVersionLine := versionInfo()
	for _, fragment := range []string{
		"distribution_version=2.9.0",
		"framework_version=v2.9.0",
		"commit=abc1234",
		"built=2026-12-19T00:00:00Z",
	} {
		if !strings.Contains(wantVersionLine, fragment) {
			t.Fatalf("versionInfo = %q, missing %q", wantVersionLine, fragment)
		}
	}
	if info.Distribution != "2.9.0" || info.Framework != "v2.9.0" ||
		info.Commit != "abc1234" || info.Built != "2026-12-19T00:00:00Z" {
		t.Fatalf("currentVersionInfo = %+v", info)
	}

	reg := plugin.NewRegistry()
	if err := reg.Register(about.New); err != nil {
		t.Fatalf("Register about: %v", err)
	}
	eng := engine.New()
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	h, err := plugin.NewHost(plugin.HostConfig{
		Scope: plugin.ScopeAccount, Account: &account, Registry: reg, Engine: eng,
		Services: runtimeServices(nil, nil, nil, nil),
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = h.Stop(context.Background()) })

	em := &aboutReplyEmitter578{}
	ev := event.Event{
		ID: "about-578", DedupKey: "about-578", Kind: event.KindGroupMessage, Seq: 1,
		Tenant: "t", Platform: "p", Account: "a",
		Chat:     event.Chat{ID: "g", IsGroup: true},
		Sender:   event.User{ID: "u"},
		Segments: []event.Segment{{Type: event.SegmentText, Text: "/about"}},
	}
	if err := eng.Process(engine.WithEmitter(context.Background(), em), ev); err != nil {
		t.Fatalf("Process /about: %v", err)
	}
	if len(em.effects) != 1 || len(em.effects[0].Message.Segments) != 1 {
		t.Fatalf("effects = %+v", em.effects)
	}
	reply := em.effects[0].Message.Segments[0].Text
	for _, want := range []string{
		"发行版本：2.9.0", "框架版本：v2.9.0", "提交：abc1234", "构建时间：2026-12-19T00:00:00Z",
	} {
		if !strings.Contains(reply, want) {
			t.Fatalf("/about reply missing %q:\n%s", want, reply)
		}
	}
}
