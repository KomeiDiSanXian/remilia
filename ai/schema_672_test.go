package ai

import (
	"context"
	"errors"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/state/schema"
)

func TestKnowledgeBaseCurrentBytesPassStateSchema672(t *testing.T) {
	ctx := context.Background()
	account := "default/onebot/10001"
	base := state.NewMemory()
	scoped := state.Scoped(base, account)
	kb := NewKnowledgeBase(scoped, DefaultKnowledgeNamespace)

	doc, err := kb.Upsert(ctx, Document{ID: "d1", Title: "Title", Text: "hello world"})
	if err != nil {
		t.Fatalf("Upsert: %v", err)
	}
	if doc.SchemaVersion != DocumentSchemaVersion || DocumentSchemaVersion != 2 {
		t.Fatalf("document schema version = %d, want %d", doc.SchemaVersion, DocumentSchemaVersion)
	}
	if _, err := kb.Ingest(ctx, IngestRequest{ID: "d2", Title: "Ingest", Format: FormatText, Content: []byte("ingested body")}); err != nil {
		t.Fatalf("Ingest: %v", err)
	}
	if _, err := kb.SetDocumentScope(ctx, "d1", DocumentScope{Visibility: ScopeVisibilityPublic}); err != nil {
		t.Fatalf("SetDocumentScope: %v", err)
	}
	items, err := scoped.List(ctx, DefaultKnowledgeNamespace, "", 0)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	ns := account + "/" + DefaultKnowledgeNamespace
	sawDoc, sawIndex := false, false
	for _, item := range items {
		if err := schema.Check(ns, item.Key, item.Value); err != nil {
			t.Fatalf("current KB record %s rejected by state/schema: %v", item.Key, err)
		}
		if len(item.Key) >= 4 && item.Key[:4] == "doc:" {
			sawDoc = true
		}
		if len(item.Key) >= 4 && item.Key[:4] == "idx:" {
			sawIndex = true
		}
	}
	if !sawDoc || !sawIndex {
		t.Fatalf("expected KB document and index records, saw doc=%v index=%v", sawDoc, sawIndex)
	}

	futureRaw := []byte(`{"schema_version":99,"id":"future","title":"new","text":"newer"}`)
	if err := base.Put(ctx, ns, "doc:future", futureRaw); err != nil {
		t.Fatal(err)
	}
	if err := schema.Check(ns, "doc:future", futureRaw); !errors.Is(err, schema.ErrFutureVersion) {
		t.Fatalf("future KB doc schema.Check = %v, want ErrFutureVersion", err)
	}
	// Future records remain byte-identical after rejected KB operations.
	if _, err := kb.Get(ctx, "future"); !errors.Is(err, ErrDocumentIncompatible) {
		t.Fatalf("future KB Get = %v, want ErrDocumentIncompatible", err)
	}
	if _, err := kb.Upsert(ctx, Document{ID: "future", Title: "overwrite", Text: "overwrite"}); !errors.Is(err, ErrDocumentIncompatible) {
		t.Fatalf("future KB Upsert = %v, want ErrDocumentIncompatible", err)
	}
	raw, err := base.Get(ctx, ns, "doc:future")
	if err != nil || string(raw) != string(futureRaw) {
		t.Fatalf("future KB bytes changed: %q (%v)", raw, err)
	}
}
