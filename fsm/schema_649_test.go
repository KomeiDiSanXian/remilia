package fsm

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

func TestFSMSchemaLegacyMigrationAndFutureCorruptPreserved649(t *testing.T) {
	ctx := context.Background()
	store := state.NewMemory()
	m := New(store)
	if err := m.Register(Definition{Name: "form", Initial: "start", TTL: time.Minute, Handler: func(*engine.Context, *Session) error { return nil }}); err != nil {
		t.Fatal(err)
	}
	clk := time.Date(2026, 12, 19, 0, 0, 30, 0, time.UTC)
	m.SetClock(func() time.Time { return clk })
	c := engine.NewContext(ctx, ev("hello"), nil)
	k := sessionKeyRaw("form", ScopeUser, "g1", "u1")

	// #679：缺失 schema_version 的预发布会话拒绝并保留原字节。
	legacy := []byte(`{"machine":"form","scope":"user","chat_id":"g1","user_id":"u1","state":"start","generation":1,"created_at":"2026-12-19T00:00:00Z","updated_at":"2026-12-19T00:00:00Z"}`)
	if err := store.Put(ctx, namespace, k, legacy); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Get(ctx, c, "form"); !errors.Is(err, ErrSessionIncompatible) {
		t.Fatalf("schema-0 session Get err = %v, want ErrSessionIncompatible", err)
	}
	if got, _ := store.Get(ctx, namespace, k); string(got) != string(legacy) {
		t.Fatalf("schema-0 session bytes changed: %q", got)
	}
	// 当前 schema 会话可正常读取与保存。
	current := []byte(`{"schema_version":1,"machine":"form","scope":"user","chat_id":"g1","user_id":"u1","state":"start","generation":1,"created_at":"2026-12-19T00:00:00Z","updated_at":"2026-12-19T00:00:00Z"}`)
	if err := store.Put(ctx, namespace, k, current); err != nil {
		t.Fatal(err)
	}
	m.cacheDelete(k)
	loaded, err := m.Get(ctx, c, "form")
	if err != nil || loaded.SchemaVersion != SessionSchemaVersion || loaded.Machine != "form" {
		t.Fatalf("current session load = (%+v, %v)", loaded, err)
	}

	future := []byte(`{"schema_version":99,"machine":"form","scope":"user","chat_id":"g1","user_id":"u1","state":"start","generation":1}`)
	if err := store.Put(ctx, namespace, k, future); err != nil {
		t.Fatal(err)
	}
	m.cacheDelete(k)
	if _, err := m.Get(ctx, c, "form"); !errors.Is(err, ErrSessionIncompatible) {
		t.Fatalf("future session Get err = %v, want ErrSessionIncompatible", err)
	}
	if err := m.Save(ctx, &Session{SchemaVersion: SessionSchemaVersion, Machine: "form", Scope: ScopeUser, ChatID: "g1", UserID: "u1", State: "start", Generation: 1}); !errors.Is(err, ErrSessionIncompatible) {
		t.Fatalf("future session Save err = %v, want ErrSessionIncompatible", err)
	}
	if got, _ := store.Get(ctx, namespace, k); string(got) != string(future) {
		t.Fatalf("future session bytes changed: %q", got)
	}

	corrupt := []byte(`{broken`)
	if err := store.Put(ctx, namespace, k, corrupt); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Get(ctx, c, "form"); !errors.Is(err, ErrSessionCorrupt) {
		t.Fatalf("corrupt session Get err = %v, want ErrSessionCorrupt", err)
	}
	if got, _ := store.Get(ctx, namespace, k); string(got) != string(corrupt) {
		t.Fatalf("corrupt session bytes changed: %q", got)
	}
}
