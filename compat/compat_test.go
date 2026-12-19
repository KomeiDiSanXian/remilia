package compat

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	coreai "github.com/KomeiDiSanXian/remilia/v2/ai"
	"github.com/KomeiDiSanXian/remilia/v2/backup"
	builtinai "github.com/KomeiDiSanXian/remilia/v2/builtin/ai"
	"github.com/KomeiDiSanXian/remilia/v2/egress"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/fsm"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin/pkgmgr"
	"github.com/KomeiDiSanXian/remilia/v2/spool/wal"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

func goldenBytes(t *testing.T, name string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "golden", name))
	if err != nil {
		t.Fatalf("read golden %s: %v", name, err)
	}
	return raw
}

func assertGoldenUnchanged(t *testing.T, name string, before []byte) {
	t.Helper()
	after := goldenBytes(t, name)
	if !bytes.Equal(before, after) {
		t.Fatalf("golden fixture %s was modified by read-only compatibility test", name)
	}
}

func TestGoldenEventAndEgressFixtures652(t *testing.T) {
	v1Raw := goldenBytes(t, "event_v1.json")
	ev, err := event.Unmarshal(v1Raw)
	if err != nil {
		t.Fatalf("event v1 fixture rejected: %v", err)
	}
	if ev.Schema != event.SchemaVersion || ev.ID != "evt-1" || ev.DedupKey != "dedup-1" || ev.Chat.ID != "g1" || ev.Sender.ID != "u1" {
		t.Fatalf("event v1 decoded = %+v", ev)
	}
	assertGoldenUnchanged(t, "event_v1.json", v1Raw)

	futureRaw := goldenBytes(t, "event_future_v2.json")
	if _, err := event.Unmarshal(futureRaw); !errors.Is(err, event.ErrUnsupportedSchema) {
		t.Fatalf("event future schema err = %v, want ErrUnsupportedSchema", err)
	}
	assertGoldenUnchanged(t, "event_future_v2.json", futureRaw)

	envRaw := goldenBytes(t, "egress_envelope_v1.json")
	var env egress.Envelope
	if err := jsonx.Unmarshal(envRaw, &env); err != nil {
		t.Fatalf("egress envelope v1 decode: %v", err)
	}
	if err := env.Validate(); err != nil {
		t.Fatalf("egress envelope v1 rejected: %v", err)
	}
	if env.Schema != egress.SchemaVersion || env.Type != egress.TypeEvent || env.Event == nil || env.Event.ID != "evt-1" {
		t.Fatalf("egress envelope v1 decoded = %+v", env)
	}
	assertGoldenUnchanged(t, "egress_envelope_v1.json", envRaw)

	futureEnvRaw := goldenBytes(t, "egress_envelope_future_v2.json")
	var futureEnv egress.Envelope
	if err := jsonx.Unmarshal(futureEnvRaw, &futureEnv); err != nil {
		t.Fatalf("egress future decode: %v", err)
	}
	if err := futureEnv.Validate(); !errors.Is(err, egress.ErrUnsupportedSchema) {
		t.Fatalf("egress future schema err = %v, want ErrUnsupportedSchema", err)
	}
	assertGoldenUnchanged(t, "egress_envelope_future_v2.json", futureEnvRaw)
}

func TestGoldenWALFixturesLoadAndFutureRefusal652(t *testing.T) {
	ctx := context.Background()
	v1Raw := goldenBytes(t, "wal_record_v1.bin")
	dir := t.TempDir()
	path := filepath.Join(dir, "wal.log")
	if err := os.WriteFile(path, v1Raw, 0o600); err != nil {
		t.Fatal(err)
	}
	w, err := wal.Open(dir)
	if err != nil {
		t.Fatalf("wal.Open(v1 golden): %v", err)
	}
	deliveries, err := w.Read(ctx, "")
	closeErr := w.Close()
	if err != nil || closeErr != nil {
		t.Fatalf("wal read/close = (%v, %v)", err, closeErr)
	}
	if len(deliveries) != 1 || deliveries[0].Receipt != "r1" || deliveries[0].Seq != 1 || string(deliveries[0].Raw.Payload) != "raw-event" {
		t.Fatalf("wal v1 deliveries = %+v", deliveries)
	}
	assertGoldenUnchanged(t, "wal_record_v1.bin", v1Raw)

	futureRaw := goldenBytes(t, "wal_record_future_v2.bin")
	futureDir := t.TempDir()
	futurePath := filepath.Join(futureDir, "wal.log")
	if err := os.WriteFile(futurePath, futureRaw, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := wal.Open(futureDir); !errors.Is(err, wal.ErrUnsupportedVersion) || !errors.Is(err, wal.ErrCorrupt) {
		t.Fatalf("wal.Open(future v2) err = %v, want ErrUnsupportedVersion+ErrCorrupt", err)
	}
	after, err := os.ReadFile(futurePath)
	if err != nil || !bytes.Equal(after, futureRaw) {
		t.Fatalf("wal future bytes modified after refusal: err=%v", err)
	}
}

func TestGoldenBackupArchivesLoadAndFutureRefusal652(t *testing.T) {
	v1Path := filepath.Join("testdata", "golden", "backup_v1.rbk")
	report, err := backup.VerifyFile(v1Path, backup.VerifyOptions{})
	if err != nil {
		t.Fatalf("backup golden v1 verify: %v", err)
	}
	if report.Manifest.SchemaVersion != backup.SchemaVersion || len(report.Components) != 1 {
		t.Fatalf("backup golden report = %+v", report)
	}
	archive, err := backup.DecodeFile(v1Path, backup.VerifyOptions{})
	if err != nil {
		t.Fatalf("backup golden v1 decode: %v", err)
	}
	if len(archive.Components) != 1 || len(archive.Components[0].StateRecords) != 1 {
		t.Fatalf("backup golden decoded = %+v", archive.Components)
	}
	rec := archive.Components[0].StateRecords[0]
	if rec.Key != "legacy/chat/user" || !bytes.Contains(rec.Value, []byte(`"machine":"form"`)) {
		t.Fatalf("backup golden record = %+v", rec)
	}

	futureRaw := goldenBytes(t, "backup_future_v2.rbk")
	futurePath := filepath.Join(t.TempDir(), "future.rbk")
	if err := os.WriteFile(futurePath, futureRaw, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := backup.VerifyFile(futurePath, backup.VerifyOptions{}); !errors.Is(err, backup.ErrUnsupportedVersion) {
		t.Fatalf("backup future verify err = %v, want ErrUnsupportedVersion", err)
	}
	if _, err := backup.DecodeFile(futurePath, backup.VerifyOptions{}); !errors.Is(err, backup.ErrUnsupportedVersion) {
		t.Fatalf("backup future decode err = %v, want ErrUnsupportedVersion", err)
	}
	after, err := os.ReadFile(futurePath)
	if err != nil || !bytes.Equal(after, futureRaw) {
		t.Fatalf("backup future bytes modified after refusal: err=%v", err)
	}
}

func TestGoldenStateAndMigrationFixtures652(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)

	// AI 会话：legacy 0 读取并写回迁移到 1；future 99 typed 拒绝且保留字节。
	sessionStore := state.NewMemory()
	legacySession := goldenBytes(t, "ai_session_legacy_v0.json")
	if err := sessionStore.Put(ctx, builtinai.SessionNamespace, "chat:legacy", legacySession); err != nil {
		t.Fatal(err)
	}
	sessions, err := builtinai.NewSessionStore(sessionStore, builtinai.SessionStoreConfig{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := sessions.Load(ctx, "legacy")
	if err != nil || loaded.SchemaVersion != builtinai.SessionSchemaVersion || len(loaded.Entries) != 1 || loaded.Entries[0].Content != "old" {
		t.Fatalf("legacy AI session load = (%+v, %v)", loaded, err)
	}
	appended, added, err := sessions.Append(ctx, "legacy", builtinai.SessionEntry{ID: "u2", Role: string(coreai.RoleUser), Content: "new"})
	if err != nil || !added || appended.SchemaVersion != builtinai.SessionSchemaVersion || len(appended.Entries) != 2 {
		t.Fatalf("legacy AI session migrate append = (%+v, added=%v, err=%v)", appended, added, err)
	}
	migratedRaw, err := sessionStore.Get(ctx, builtinai.SessionNamespace, "chat:legacy")
	if err != nil {
		t.Fatal(err)
	}
	var migrated struct {
		SchemaVersion int                      `json:"schema_version"`
		Entries       []builtinai.SessionEntry `json:"entries"`
	}
	if err := jsonx.Unmarshal(migratedRaw, &migrated); err != nil || migrated.SchemaVersion != builtinai.SessionSchemaVersion || len(migrated.Entries) != 2 {
		t.Fatalf("migrated AI session bytes = (%s, %+v, %v)", migratedRaw, migrated, err)
	}

	futureSessionStore := state.NewMemory()
	futureSession := goldenBytes(t, "ai_session_future_v99.json")
	if err := futureSessionStore.Put(ctx, builtinai.SessionNamespace, "chat:future", futureSession); err != nil {
		t.Fatal(err)
	}
	futureSessions, err := builtinai.NewSessionStore(futureSessionStore, builtinai.SessionStoreConfig{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := futureSessions.Load(ctx, "future"); !errors.Is(err, builtinai.ErrSessionIncompatible) {
		t.Fatalf("future AI session load err = %v, want ErrSessionIncompatible", err)
	}
	if raw, _ := futureSessionStore.Get(ctx, builtinai.SessionNamespace, "chat:future"); !bytes.Equal(raw, futureSession) {
		t.Fatalf("future AI session bytes changed: %q", raw)
	}

	// AI 知识库：legacy 0 可读（保留 legacy schema=0，#556），写入/MigrateScopes
	// 升级为当前版本；future 99 typed 拒绝且保留字节（#649/#652）。
	kbStore := state.NewMemory()
	legacyKB := goldenBytes(t, "ai_knowledge_legacy_v0.json")
	if err := kbStore.Put(ctx, coreai.DefaultKnowledgeNamespace, "doc:legacy", legacyKB); err != nil {
		t.Fatal(err)
	}
	kb := coreai.NewKnowledgeBase(kbStore, "")
	doc, err := kb.Get(ctx, "legacy")
	if err != nil || doc.SchemaVersion != 0 || doc.Text != "legacy body" {
		t.Fatalf("legacy KB document = (%+v, %v)", doc, err)
	}
	if _, err := kb.MigrateScopes(ctx, coreai.ScopeMigrationOptions{}); err != nil {
		t.Fatalf("migrate legacy KB document: %v", err)
	}
	migratedKB, err := kb.Get(ctx, "legacy")
	if err != nil || migratedKB.SchemaVersion != coreai.DocumentSchemaVersion {
		t.Fatalf("migrated KB document = (%+v, %v)", migratedKB, err)
	}
	futureKB := goldenBytes(t, "ai_knowledge_future_v99.json")
	if err := kbStore.Put(ctx, coreai.DefaultKnowledgeNamespace, "doc:future", futureKB); err != nil {
		t.Fatal(err)
	}
	if _, err := kb.Get(ctx, "future"); !errors.Is(err, coreai.ErrDocumentIncompatible) {
		t.Fatalf("future KB document err = %v, want ErrDocumentIncompatible", err)
	}
	if raw, _ := kbStore.Get(ctx, coreai.DefaultKnowledgeNamespace, "doc:future"); !bytes.Equal(raw, futureKB) {
		t.Fatalf("future KB bytes changed: %q", raw)
	}

	// FSM：legacy 0 读取并迁移；future 99 typed 拒绝且保留字节。
	fsmStore := state.NewMemory()
	legacyFSM := goldenBytes(t, "fsm_session_legacy_v0.json")
	if err := fsmStore.Put(ctx, "fsm", "form/g1/u1", legacyFSM); err != nil {
		t.Fatal(err)
	}
	clock := time.Date(2026, 12, 19, 0, 0, 30, 0, time.UTC)
	manager := fsm.New(fsmStore).SetClock(func() time.Time { return clock })
	if err := manager.Register(fsm.Definition{Name: "form", Initial: "start", TTL: time.Minute, Handler: func(*engine.Context, *fsm.Session) error { return nil }}); err != nil {
		t.Fatal(err)
	}
	ev := event.Event{Chat: event.Chat{ID: "g1"}, Sender: event.User{ID: "u1"}}
	ec := engine.NewContext(ctx, ev, nil)
	session, err := manager.Get(ctx, ec, "form")
	if err != nil || session.SchemaVersion != fsm.SessionSchemaVersion || session.State != "start" {
		t.Fatalf("legacy FSM session = (%+v, %v)", session, err)
	}
	if err := manager.Save(ctx, session); err != nil {
		t.Fatalf("migrate FSM legacy save: %v", err)
	}
	migratedFSMRaw, _ := fsmStore.Get(ctx, "fsm", "form/g1/u1")
	if !bytes.Contains(migratedFSMRaw, []byte(`"schema_version":1`)) {
		t.Fatalf("migrated FSM bytes = %s, want schema_version 1", migratedFSMRaw)
	}
	futureFSM := goldenBytes(t, "fsm_session_future_v99.json")
	if err := fsmStore.Put(ctx, "fsm", "form/g1/u1", futureFSM); err != nil {
		t.Fatal(err)
	}
	manager2 := fsm.New(fsmStore).SetClock(func() time.Time { return clock })
	if err := manager2.Register(fsm.Definition{Name: "form", Initial: "start", TTL: time.Minute, Handler: func(*engine.Context, *fsm.Session) error { return nil }}); err != nil {
		t.Fatal(err)
	}
	if _, err := manager2.Get(ctx, ec, "form"); !errors.Is(err, fsm.ErrSessionIncompatible) {
		t.Fatalf("future FSM session err = %v, want ErrSessionIncompatible", err)
	}
	if raw, _ := fsmStore.Get(ctx, "fsm", "form/g1/u1"); !bytes.Equal(raw, futureFSM) {
		t.Fatalf("future FSM bytes changed: %q", raw)
	}

	// pkgmgr：legacy 0 读取升级为 schema 1；future 99 拒绝。
	legacyState, err := pkgmgr.ParseState(goldenBytes(t, "pkgmgr_state_legacy_v0.json"))
	if err != nil || legacyState.Schema != pkgmgr.StateSchema {
		t.Fatalf("legacy pkgmgr state = (%+v, %v)", legacyState, err)
	}
	encoded, err := pkgmgr.MarshalState(legacyState)
	if err != nil {
		t.Fatalf("marshal migrated pkgmgr state: %v", err)
	}
	migratedState, err := pkgmgr.ParseState(encoded)
	if err != nil || migratedState.Schema != pkgmgr.StateSchema {
		t.Fatalf("migrated pkgmgr state = (%s, %+v, %v)", encoded, migratedState, err)
	}
	v1State, err := pkgmgr.ParseState(goldenBytes(t, "pkgmgr_state_v1.json"))
	if err != nil || v1State.Schema != pkgmgr.StateSchema {
		t.Fatalf("v1 pkgmgr state = (%+v, %v)", v1State, err)
	}
	if _, err := pkgmgr.ParseState(goldenBytes(t, "pkgmgr_state_future_v99.json")); !errors.Is(err, pkgmgr.ErrInvalidConfig) {
		t.Fatalf("future pkgmgr state err = %v, want ErrInvalidConfig", err)
	}
}
