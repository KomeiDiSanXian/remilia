package ai

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/state/filestore"
)

func TestKnowledgeBaseUpsertQueryDelete(t *testing.T) {
	kb := NewKnowledgeBase(state.NewMemory(), "")
	ctx := context.Background()
	goDoc, err := kb.Upsert(ctx, Document{
		Title: "Go concurrency",
		Text:  "goroutines and channels coordinate concurrent work",
	})
	if err != nil {
		t.Fatalf("Upsert go: %v", err)
	}
	if goDoc.ID == "" || goDoc.UpdatedAt.IsZero() {
		t.Fatalf("document = %+v", goDoc)
	}
	if _, err := kb.Upsert(ctx, Document{Title: "Python data", Text: "pandas numpy dataframe"}); err != nil {
		t.Fatalf("Upsert python: %v", err)
	}
	if _, err := kb.Upsert(ctx, Document{Title: "烹饪", Text: "并发不是菜谱里的词"}); err != nil {
		t.Fatalf("Upsert cooking: %v", err)
	}

	hits, err := kb.Query(ctx, "goroutine channels", 3)
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	if len(hits) == 0 || hits[0].Document.ID != goDoc.ID {
		t.Fatalf("hits = %+v", hits)
	}
	hits, err = kb.Query(ctx, "并发", 3)
	if err != nil {
		t.Fatalf("Query CJK: %v", err)
	}
	if len(hits) == 0 || hits[0].Document.Title != "烹饪" {
		t.Fatalf("CJK hits = %+v", hits)
	}
	if count, err := kb.Count(ctx); err != nil || count != 3 {
		t.Fatalf("Count = %d %v", count, err)
	}
	if err := kb.Delete(ctx, goDoc.ID); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := kb.Get(ctx, goDoc.ID); !errors.Is(err, ErrDocumentNotFound) {
		t.Fatalf("Get after delete = %v", err)
	}
	if err := kb.Delete(ctx, goDoc.ID); err != nil {
		t.Fatalf("idempotent Delete: %v", err)
	}
	if _, err := kb.Query(ctx, " ", 3); !errors.Is(err, ErrEmptyQuery) {
		t.Fatalf("empty query error = %v", err)
	}
}

func TestKnowledgeBaseRankingIsDeterministic(t *testing.T) {
	kb := NewKnowledgeBase(state.NewMemory(), "kb")
	ctx := context.Background()
	for _, id := range []string{"b", "a", "c"} {
		if _, err := kb.Upsert(ctx, Document{ID: id, Title: "same", Text: "alpha beta gamma"}); err != nil {
			t.Fatalf("Upsert %s: %v", id, err)
		}
	}
	first, err := kb.Query(ctx, "alpha", 10)
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	second, err := kb.Query(ctx, "alpha", 10)
	if err != nil {
		t.Fatalf("Query second: %v", err)
	}
	if len(first) != 3 || len(second) != 3 {
		t.Fatalf("hits = %d/%d", len(first), len(second))
	}
	for i := range first {
		if first[i].Document.ID != second[i].Document.ID || first[i].Score != second[i].Score {
			t.Fatalf("ranking differs at %d: %+v vs %+v", i, first[i], second[i])
		}
	}
	if first[0].Document.ID != "a" || first[1].Document.ID != "b" || first[2].Document.ID != "c" {
		t.Fatalf("tie order = %s,%s,%s", first[0].Document.ID, first[1].Document.ID, first[2].Document.ID)
	}
}

func TestKnowledgeBaseAccountIsolation(t *testing.T) {
	base := state.NewMemory()
	ctx := context.Background()
	a1 := NewKnowledgeBase(state.Scoped(base, "tenant/platform/account-1"), "kb")
	a2 := NewKnowledgeBase(state.Scoped(base, "tenant/platform/account-2"), "kb")
	if _, err := a1.Upsert(ctx, Document{ID: "private", Title: "secret", Text: "account one only"}); err != nil {
		t.Fatalf("Upsert: %v", err)
	}
	if _, err := a2.Get(ctx, "private"); !errors.Is(err, ErrDocumentNotFound) {
		t.Fatalf("cross-account Get = %v", err)
	}
	hits, err := a2.Query(ctx, "account", 5)
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	if len(hits) != 0 {
		t.Fatalf("cross-account hits = %+v", hits)
	}
	if count, err := a2.Count(ctx); err != nil || count != 0 {
		t.Fatalf("count = %d %v", count, err)
	}
}

func TestKnowledgeBasePersistsAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	first, err := filestore.Open(filestore.Config{Dir: dir})
	if err != nil {
		t.Fatalf("filestore.Open: %v", err)
	}
	kb := NewKnowledgeBase(state.Scoped(first, "tenant/platform/account"), "kb")
	doc, err := kb.Upsert(ctx, Document{Title: "deploy", Text: "run remilia --check before restart"})
	if err != nil {
		t.Fatalf("Upsert: %v", err)
	}
	second, err := filestore.Open(filestore.Config{Dir: dir})
	if err != nil {
		t.Fatalf("filestore.Open second: %v", err)
	}
	reloaded := NewKnowledgeBase(state.Scoped(second, "tenant/platform/account"), "kb")
	got, err := reloaded.Get(ctx, doc.ID)
	if err != nil {
		t.Fatalf("Get after restart: %v", err)
	}
	if got.Text != doc.Text || got.Title != doc.Title {
		t.Fatalf("document after restart = %+v", got)
	}
	hits, err := reloaded.Query(ctx, "remilia restart", 5)
	if err != nil || len(hits) == 0 {
		t.Fatalf("Query after restart = %+v %v", hits, err)
	}
}

func TestKnowledgeBaseImportV1Chunks(t *testing.T) {
	kb := NewKnowledgeBase(state.NewMemory(), "kb")
	ctx := context.Background()
	payload := []byte(`{"chunks":[
		{"id":7,"source":"docs/a.md","heading":"Intro","content":"alpha beta","hash":"h1","updated_at":1700000000},
		{"id":8,"source":"docs/b.md","heading":"Empty","content":""},
		{"id":9,"source":"docs/c.md","heading":"Go","content":"goroutine channel","updated_at":"2024-01-02T03:04:05Z"}
	]}`)
	result, err := kb.Import(ctx, payload)
	if err != nil {
		t.Fatalf("Import: %v", err)
	}
	if result.Imported != 2 || result.Skipped != 1 || len(result.IDs) != 2 {
		t.Fatalf("result = %+v", result)
	}
	first, err := kb.Get(ctx, "7")
	if err != nil {
		t.Fatalf("Get imported: %v", err)
	}
	if first.Title != "Intro" || first.Text != "alpha beta" {
		t.Fatalf("imported doc = %+v", first)
	}
	if first.Metadata["source"] != "docs/a.md" || first.Metadata["v1_hash"] != "h1" {
		t.Fatalf("metadata = %+v", first.Metadata)
	}
	if !first.UpdatedAt.Equal(time.Unix(1700000000, 0).UTC()) {
		t.Fatalf("updated_at = %s", first.UpdatedAt)
	}
	hits, err := kb.Query(ctx, "goroutine", 5)
	if err != nil || len(hits) != 1 || hits[0].Document.ID != "9" {
		t.Fatalf("hits = %+v %v", hits, err)
	}
}

func TestKnowledgeBaseImportArrayAndValidation(t *testing.T) {
	kb := NewKnowledgeBase(state.NewMemory(), "kb")
	result, err := kb.Import(context.Background(), []byte(`[{"title":"A","text":"one"},{"title":"B","text":"two"}]`))
	if err != nil || result.Imported != 2 {
		t.Fatalf("array import = %+v %v", result, err)
	}
	if _, err := kb.Import(context.Background(), []byte(`{}`)); err == nil {
		t.Fatal("expected empty import payload to fail")
	}
	if _, err := kb.Import(context.Background(), []byte(`not-json`)); err == nil {
		t.Fatal("expected invalid json to fail")
	}
}

func TestKnowledgeBaseRequiresContent(t *testing.T) {
	kb := NewKnowledgeBase(state.NewMemory(), "kb")
	if _, err := kb.Upsert(context.Background(), Document{}); err == nil {
		t.Fatal("expected empty document to fail")
	}
	large := Document{Title: "big", Text: strings.Repeat("x", maxDocumentBytes)}
	if _, err := kb.Upsert(context.Background(), large); !errors.Is(err, ErrDocumentTooLarge) {
		t.Fatalf("large document error = %v", err)
	}
}
