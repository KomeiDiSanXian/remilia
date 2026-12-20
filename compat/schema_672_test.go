package compat

import (
	"bytes"
	"context"
	"errors"
	"testing"

	coreai "github.com/KomeiDiSanXian/remilia/v2/ai"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/state/schema"
)

func TestGoldenKnowledgeDocumentV2AndIndexV1Schema672(t *testing.T) {
	ctx := context.Background()
	account := "default/onebot/10001"
	namespace := account + "/ai.kb"

	docRaw := goldenBytes(t, "ai_knowledge_document_v2.json")
	if err := schema.Check(namespace, "doc:current", docRaw); err != nil {
		t.Fatalf("current KB document v2 golden rejected by state/schema: %v", err)
	}
	indexRaw := goldenBytes(t, "ai_knowledge_index_v1.json")
	if err := schema.Check(namespace, "idx:meta", indexRaw); err != nil {
		t.Fatalf("current KB index v1 golden rejected by state/schema: %v", err)
	}
	// The golden document loads through KnowledgeBase and remains schema_version 2.
	store := state.NewMemory()
	if err := store.Put(ctx, coreai.DefaultKnowledgeNamespace, "doc:current", docRaw); err != nil {
		t.Fatal(err)
	}
	kb := coreai.NewKnowledgeBase(store, "")
	doc, err := kb.Get(ctx, "current")
	if err != nil || doc.SchemaVersion != coreai.DocumentSchemaVersion || doc.Text != "current body" {
		t.Fatalf("golden KB document = (%+v, %v), want schema %d", doc, err, coreai.DocumentSchemaVersion)
	}
	assertGoldenUnchanged(t, "ai_knowledge_document_v2.json", docRaw)
	assertGoldenUnchanged(t, "ai_knowledge_index_v1.json", indexRaw)

	futureRaw := goldenBytes(t, "ai_knowledge_future_v99.json")
	err = schema.Check(namespace, "doc:future", futureRaw)
	if !errors.Is(err, schema.ErrFutureVersion) {
		t.Fatalf("future KB golden schema.Check = %v, want ErrFutureVersion", err)
	}
	var schemaErr *schema.Error
	if !errors.As(err, &schemaErr) || len(schemaErr.Issues) != 1 || schemaErr.Issues[0].Supported != 2 {
		t.Fatalf("future KB golden issue = %+v, want supported 2", schemaErr)
	}
	if err := store.Put(ctx, coreai.DefaultKnowledgeNamespace, "doc:future", futureRaw); err != nil {
		t.Fatal(err)
	}
	if _, err := kb.Get(ctx, "future"); !errors.Is(err, coreai.ErrDocumentIncompatible) {
		t.Fatalf("future KB golden Get = %v, want ErrDocumentIncompatible", err)
	}
	if after, _ := store.Get(ctx, coreai.DefaultKnowledgeNamespace, "doc:future"); !bytes.Equal(after, futureRaw) {
		t.Fatalf("future KB golden bytes changed: %q", after)
	}
	assertGoldenUnchanged(t, "ai_knowledge_future_v99.json", futureRaw)

	// Plugin-owned subnamespace with core suffix is not validated as core KB.
	pluginFuture := []byte(`{"schema_version":99,"plugin":"owned"}`)
	if err := schema.Check(account+"/my.ns/ai.kb", "doc:plugin", pluginFuture); err != nil {
		t.Fatalf("plugin subnamespace rejected: %v", err)
	}
}
