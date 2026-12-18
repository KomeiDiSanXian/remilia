package updater

import (
	"context"
	"maps"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/builtin/permission"
	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

type commandEmitter struct {
	mu    sync.Mutex
	texts []string
}

func (e *commandEmitter) Emit(_ context.Context, eff effect.Effect) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, seg := range eff.Message.Segments {
		e.texts = append(e.texts, seg.Text)
	}
	return nil
}

func (e *commandEmitter) all() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.texts...)
}

func (e *commandEmitter) joined() string {
	return strings.Join(e.all(), "\n")
}

type testAuditSink struct {
	mu      sync.Mutex
	records []plugin.AuditRecord
}

func (s *testAuditSink) Audit(rec plugin.AuditRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.records = append(s.records, rec)
	return nil
}

func (s *testAuditSink) all() []plugin.AuditRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]plugin.AuditRecord(nil), s.records...)
}

func (s *testAuditSink) actions() []string {
	out := make([]string, 0)
	for _, rec := range s.all() {
		out = append(out, rec.Action)
	}
	return out
}

func testAuditLog() *plugin.Descriptor {
	return &plugin.Descriptor{
		Manifest: plugin.Manifest{
			APIVersion: "v2", Name: "auditlog", Version: "1.0.0",
			Scope: plugin.ScopeAccount, Source: plugin.SourceBuiltin, Isolation: plugin.IsolationInProc,
		},
		Setup: func(*plugin.Context) (any, error) { return &testAuditSink{}, nil },
	}
}

func commandEvent(text, sender string) event.Event {
	return event.Event{
		ID: "e1", DedupKey: "d1", Kind: event.KindPrivateMessage, Seq: 1,
		Tenant: "t", Platform: "p", Account: "a",
		Chat:     event.Chat{ID: "private"},
		Sender:   event.User{ID: sender},
		Segments: []event.Segment{{Type: event.SegmentText, Text: text}},
	}
}

func newCommandHost(t *testing.T, cfg map[string]any, services map[string]any, version plugin.VersionInfo) (*plugin.Host, *engine.Engine, *commandEmitter, *testAuditSink) {
	t.Helper()
	if cfg == nil {
		cfg = map[string]any{}
	}
	cfg["data_dir"] = t.TempDir()
	reg := plugin.NewRegistry()
	for _, factory := range []plugin.Factory{New, permission.New, testAuditLog} {
		if err := reg.Register(factory); err != nil {
			t.Fatalf("Register: %v", err)
		}
	}
	allServices := map[string]any{plugin.ServiceVersion: version}
	maps.Copy(allServices, services)
	eng := engine.New()
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	h, err := plugin.NewHost(plugin.HostConfig{
		Scope:    plugin.ScopeAccount,
		Account:  &account,
		Registry: reg,
		Engine:   eng,
		State:    state.NewMemory(),
		Config: map[string]map[string]any{
			"permission": {"admins": []any{"admin"}},
			"updater":    cfg,
		},
		Services: allServices,
		Logger:   testLogger(),
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = h.Stop(context.Background()) })
	sinkAny, _ := h.Get("auditlog")
	sink, _ := sinkAny.(*testAuditSink)
	return h, eng, &commandEmitter{}, sink
}

func runCommand(t *testing.T, eng *engine.Engine, em *commandEmitter, text, sender string) {
	t.Helper()
	ctx := engine.WithEmitter(context.Background(), em)
	if err := eng.Process(ctx, commandEvent(text, sender)); err != nil {
		t.Fatalf("Process(%q): %v", text, err)
	}
}

func TestCheckCommandRequiresAdminAndAudits(t *testing.T) {
	srv := newReleaseServer(t, "remilia-v2.1.0", nil, false, nil)
	h, eng, em, sink := newCommandHost(t, map[string]any{
		"api_base": srv.URL,
		"channel":  "stable",
		"data_dir": "",
	}, nil, plugin.VersionInfo{Distribution: "2.0.0", Framework: "v2.0.0"})
	_ = h

	runCommand(t, eng, em, "/update check", "user")
	if got := em.joined(); !strings.Contains(got, "权限不足") {
		t.Fatalf("non-admin reply = %q", got)
	}
	if actions := sink.actions(); len(actions) != 0 {
		t.Fatalf("non-admin should not be audited: %v", actions)
	}

	em.texts = nil
	runCommand(t, eng, em, "/update check", "admin")
	if got := em.joined(); !strings.Contains(got, "发现新版本") || !strings.Contains(got, "2.1.0") {
		t.Fatalf("check reply = %q", got)
	}
	actions := sink.actions()
	if len(actions) != 1 || actions[0] != "updater.check" {
		t.Fatalf("audit actions = %v", actions)
	}
}

func TestCheckOfflineErrorIsActionable(t *testing.T) {
	srv := httptest.NewServer(nil)
	base := srv.URL
	srv.Close()
	_, eng, em, sink := newCommandHost(t, map[string]any{"api_base": base}, nil,
		plugin.VersionInfo{Distribution: "2.0.0"})
	runCommand(t, eng, em, "/update check", "admin")
	got := em.joined()
	if !strings.Contains(got, "检查更新失败") || !strings.Contains(got, "UPDATER.md") {
		t.Fatalf("offline reply = %q", got)
	}
	records := sink.all()
	if len(records) != 1 || records[0].Action != "updater.check" || records[0].Meta["result"] != "error" {
		t.Fatalf("audit records = %+v", records)
	}
}

func TestApplyDrainGuard(t *testing.T) {
	_, eng, em, sink := newCommandHost(t, nil, map[string]any{
		plugin.ServiceDraining: func() bool { return true },
	}, plugin.VersionInfo{Distribution: "2.0.0"})
	runCommand(t, eng, em, "/update apply", "admin")
	if got := em.joined(); !strings.Contains(got, "drain") {
		t.Fatalf("drain reply = %q", got)
	}
	if actions := sink.actions(); len(actions) != 1 || actions[0] != "updater.apply" {
		t.Fatalf("audit actions = %v", actions)
	}
}

func TestApplyOfflineGuard(t *testing.T) {
	_, eng, em, _ := newCommandHost(t, nil, map[string]any{
		plugin.ServiceOffline: true,
	}, plugin.VersionInfo{Distribution: "2.0.0"})
	runCommand(t, eng, em, "/update apply", "admin")
	if got := em.joined(); !strings.Contains(got, "离线回放") {
		t.Fatalf("offline reply = %q", got)
	}
}

func TestApplyCommandAuditsAndSchedulesRestart(t *testing.T) {
	name, archive := archiveForRuntime(t, []byte("new-binary"))
	srv := newReleaseServer(t, "remilia-v2.1.0", map[string][]byte{name: archive}, true, nil)
	h, eng, em, sink := newCommandHost(t, map[string]any{"api_base": srv.URL}, nil,
		plugin.VersionInfo{Distribution: "2.0.0"})

	instAny, ok := h.Get("updater")
	if !ok {
		t.Fatal("updater instance not started")
	}
	inst := instAny.(*Plugin)
	exePath := exePathForTest(t)
	if err := os.WriteFile(exePath, []byte("old-binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	fake := &fakeRestarter{}
	after := false
	inst.executable = func() (string, error) { return exePath, nil }
	inst.spawnRestarter = fake.spawn
	inst.alive = func(int) bool { return false }
	inst.afterUpdate = func() { after = true }
	inst.shutdown = func() {}

	runCommand(t, eng, em, "/update apply", "admin")
	if got := em.joined(); !strings.Contains(got, "更新已就绪") || !strings.Contains(got, "2.1.0") {
		t.Fatalf("apply reply = %q", got)
	}
	if len(fake.plans) != 1 {
		t.Fatalf("restarter plans = %d", len(fake.plans))
	}
	if !after {
		t.Fatal("afterUpdate should be called after a successful staged update")
	}
	actions := sink.actions()
	if len(actions) != 1 || actions[0] != "updater.apply" {
		t.Fatalf("audit actions = %v", actions)
	}
	if sink.all()[0].Meta["result"] != "staged" {
		t.Fatalf("audit meta = %+v", sink.all()[0].Meta)
	}
	if !exists(pendingPath(inst.dataDir)) {
		t.Fatal("pending marker should be written")
	}
}

func TestRollbackCommandAudits(t *testing.T) {
	h, eng, em, sink := newCommandHost(t, nil, nil, plugin.VersionInfo{Distribution: "2.1.0"})
	instAny, _ := h.Get("updater")
	inst := instAny.(*Plugin)
	exePath := exePathForTest(t)
	if err := os.WriteFile(exePath, []byte("bad-new"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(backupPathFor(exePath, "2.0.0"), []byte("good-old"), 0o755); err != nil {
		t.Fatal(err)
	}
	inst.setLastGood(context.Background(), "2.0.0")
	fake := &fakeRestarter{}
	after := false
	inst.executable = func() (string, error) { return exePath, nil }
	inst.spawnRestarter = fake.spawn
	inst.alive = func(int) bool { return false }
	inst.afterUpdate = func() { after = true }
	inst.shutdown = func() {}

	runCommand(t, eng, em, "/update rollback", "admin")
	if got := em.joined(); !strings.Contains(got, "回滚已就绪") || !strings.Contains(got, "2.0.0") {
		t.Fatalf("rollback reply = %q", got)
	}
	if len(fake.plans) != 1 {
		t.Fatalf("restarter plans = %d", len(fake.plans))
	}
	if !after {
		t.Fatal("afterUpdate should be called after staging rollback")
	}
	actions := sink.actions()
	if len(actions) != 1 || actions[0] != "updater.rollback" {
		t.Fatalf("audit actions = %v", actions)
	}
	marker, err := readPending(pendingPath(inst.dataDir))
	if err != nil || marker == nil || marker.To != "2.0.0" {
		t.Fatalf("pending marker = %+v, err=%v", marker, err)
	}
}

func TestStatusShowsVersionsAndPending(t *testing.T) {
	h, eng, em, _ := newCommandHost(t, nil, nil, plugin.VersionInfo{
		Distribution: "2.0.0", Framework: "v2.0.0", Commit: "abc", Built: "2026-12-13",
	})
	instAny, _ := h.Get("updater")
	inst := instAny.(*Plugin)
	inst.setLastGood(context.Background(), "2.0.0")
	if err := writePending(pendingPath(inst.dataDir), &PendingUpdate{
		From: "2.0.0", To: "2.1.0", StartedAt: time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC), Attempts: 1,
	}); err != nil {
		t.Fatal(err)
	}
	runCommand(t, eng, em, "/update status", "admin")
	got := em.joined()
	for _, want := range []string{"当前版本：2.0.0", "framework v2.0.0", "channel=stable", "待确认更新：2.0.0 → 2.1.0", "最近成功版本：2.0.0"} {
		if !strings.Contains(got, want) {
			t.Fatalf("status missing %q:\n%s", want, got)
		}
	}
}

func TestLoadConfigDefaultsAndValidation(t *testing.T) {
	cfg, err := loadConfig(nil)
	if err != nil {
		t.Fatalf("loadConfig(nil): %v", err)
	}
	if cfg.repo != defaultRepo || cfg.channel != "stable" || cfg.apiBase != defaultAPIBase ||
		!cfg.checksum || cfg.bootGrace != defaultBootGrace || cfg.allowPrerelease || cfg.allowDowngrade {
		t.Fatalf("defaults = %+v", cfg)
	}
	if _, err := loadConfig(map[string]any{"channel": "nightly"}); err == nil {
		t.Fatal("invalid channel should fail")
	}
	if _, err := loadConfig(map[string]any{"checksum": false}); err == nil {
		t.Fatal("checksum=false without attestation should fail")
	}
	if _, err := loadConfig(map[string]any{
		"checksum": false, "attestation_command": "gh",
	}); err != nil {
		t.Fatalf("attestation-only config: %v", err)
	}
	if _, err := loadConfig(map[string]any{"api_base": "http://example.com"}); err == nil {
		t.Fatal("non-loopback http api_base should fail")
	}
	cfg, err = loadConfig(map[string]any{"api_base": "http://127.0.0.1:8080", "boot_grace": "5s"})
	if err != nil {
		t.Fatalf("loopback http config: %v", err)
	}
	if cfg.bootGrace != 5*time.Second || requiresHTTPS(cfg.apiBase) {
		t.Fatalf("cfg = %+v", cfg)
	}
	if _, err := loadConfig(map[string]any{"boot_grace": "-1s"}); err == nil {
		t.Fatal("negative boot_grace should fail")
	}
	if _, err := loadConfig(map[string]any{"boot_grace": "nope"}); err == nil {
		t.Fatal("invalid boot_grace should fail")
	}
}
