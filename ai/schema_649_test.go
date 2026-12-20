package ai

import (
	"context"
	"errors"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/state"
)

func TestKnowledgeDocumentSchemaGoldenLegacyAndFuturePreserved649(t *testing.T) {
	ctx := context.Background()
	store := state.NewMemory()
	kb := NewKnowledgeBase(store, "")

	// #679：缺失 schema_version（schema 0）的预发布文档拒绝并保留原字节。
	legacy := []byte(`{"id":"legacy","title":"old","text":"legacy body","updated_at":"2026-12-19T00:00:00Z"}`)
	if err := store.Put(ctx, DefaultKnowledgeNamespace, "doc:legacy", legacy); err != nil {
		t.Fatal(err)
	}
	if _, err := kb.Get(ctx, "legacy"); !errors.Is(err, ErrDocumentIncompatible) {
		t.Fatalf("schema-0 document Get err = %v, want ErrDocumentIncompatible", err)
	}
	if _, err := kb.Upsert(ctx, Document{ID: "legacy", Title: "new", Text: "new body"}); !errors.Is(err, ErrDocumentIncompatible) {
		t.Fatalf("schema-0 document Upsert err = %v, want ErrDocumentIncompatible", err)
	}
	if raw, _ := store.Get(ctx, DefaultKnowledgeNamespace, "doc:legacy"); string(raw) != string(legacy) {
		t.Fatalf("schema-0 document bytes changed: %q", raw)
	}

	// 显式 schema_version=1 旧文档仍可由显式 MigrateScopes 迁移到当前版本。
	v1 := []byte(`{"schema_version":1,"id":"v1","title":"old","text":"legacy body","updated_at":"2026-12-19T00:00:00Z"}`)
	if err := store.Put(ctx, DefaultKnowledgeNamespace, "doc:v1", v1); err != nil {
		t.Fatal(err)
	}
	if _, err := kb.MigrateScopes(ctx, ScopeMigrationOptions{}); err != nil {
		t.Fatalf("migrate v1 document: %v", err)
	}
	migrated, err := kb.Get(ctx, "v1")
	if err != nil || migrated.SchemaVersion != DocumentSchemaVersion {
		t.Fatalf("migrated v1 document = (%+v, %v)", migrated, err)
	}

	future := []byte(`{"schema_version":99,"id":"future","title":"newer","text":"newer body"}`)
	if err := store.Put(ctx, DefaultKnowledgeNamespace, "doc:future", future); err != nil {
		t.Fatal(err)
	}
	if _, err := kb.Get(ctx, "future"); !errors.Is(err, ErrDocumentIncompatible) {
		t.Fatalf("future document Get err = %v, want ErrDocumentIncompatible", err)
	}
	if _, err := kb.Upsert(ctx, Document{ID: "future", Title: "overwrite", Text: "overwrite"}); !errors.Is(err, ErrDocumentIncompatible) {
		t.Fatalf("future document Upsert err = %v, want ErrDocumentIncompatible", err)
	}
	if _, err := kb.Ingest(ctx, IngestRequest{ID: "future", Title: "x", Format: FormatText, Content: []byte("y")}); !errors.Is(err, ErrDocumentIncompatible) {
		t.Fatalf("future document Ingest err = %v, want ErrDocumentIncompatible", err)
	}
	if got, _ := store.Get(ctx, DefaultKnowledgeNamespace, "doc:future"); string(got) != string(future) {
		t.Fatalf("future document bytes changed: %q", got)
	}

	corrupt := []byte(`{broken`)
	if err := store.Put(ctx, DefaultKnowledgeNamespace, "doc:corrupt", corrupt); err != nil {
		t.Fatal(err)
	}
	if _, err := kb.Upsert(ctx, Document{ID: "corrupt", Title: "x", Text: "y"}); !errors.Is(err, ErrDocumentCorrupt) {
		t.Fatalf("corrupt document Upsert err = %v, want ErrDocumentCorrupt", err)
	}
	if got, _ := store.Get(ctx, DefaultKnowledgeNamespace, "doc:corrupt"); string(got) != string(corrupt) {
		t.Fatalf("corrupt document bytes changed: %q", got)
	}
}
