package ai

import (
	"context"
	"errors"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

func TestKnowledgeDocumentSchemaGoldenLegacyAndFuturePreserved649(t *testing.T) {
	ctx := context.Background()
	store := state.NewMemory()
	kb := NewKnowledgeBase(store, "")

	legacy := []byte(`{"id":"legacy","title":"old","text":"legacy body","updated_at":"2026-12-19T00:00:00Z"}`)
	if err := store.Put(ctx, DefaultKnowledgeNamespace, "doc:legacy", legacy); err != nil {
		t.Fatal(err)
	}
	doc, err := kb.Get(ctx, "legacy")
	// #556/#649 合并语义：旧记录读取保留 legacy schema_version=0，首次写入升级为当前版本。
	if err != nil || doc.SchemaVersion != 0 || doc.ID != "legacy" {
		t.Fatalf("legacy document Get = (%+v, %v)", doc, err)
	}
	if _, err := kb.Upsert(ctx, Document{ID: "legacy", Title: "new", Text: "new body"}); err != nil {
		t.Fatalf("legacy document migrate: %v", err)
	}
	raw, _ := store.Get(ctx, DefaultKnowledgeNamespace, "doc:legacy")
	var decoded Document
	if err := jsonx.Unmarshal(raw, &decoded); err != nil || decoded.SchemaVersion != DocumentSchemaVersion {
		t.Fatalf("migrated document = (%s, %+v, %v)", raw, decoded, err)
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
