package ai

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/state"
)

func FuzzKnowledgeImportJSON(f *testing.F) {
	for _, seed := range [][]byte{
		[]byte(`[{"id":"c1","source":"doc.md","heading":"Intro","content":"hello world","hash":"abc","updated_at":1700000000,"vector":[0.1,0.2]}]`),
		[]byte(`{"documents":[{"id":1,"title":"T","content":"doc text","metadata":{"k":"v"}}]}`),
		[]byte(`{"chunks":[{"source":"s","heading":"h","content":"chunk text","updated_at":"2026-01-02T03:04:05Z"},{"source":"s","content":"   "},{"content":"","text":"fallback text","id":"c2"}]}`),
		[]byte(`{"id":"single","title":"S","text":"single text","updated_at":1700000000123}`),
		[]byte(`[]`),
		[]byte(`{}`),
		[]byte(`{"content":"missing id but has content"}`),
		[]byte(`{"id":"bad id","content":"contains space in id"}`),
		[]byte(`{"id":"x","documents":[{"content":"one"}]}`),
		[]byte(`{"documents":null,"chunks":null}`),
		[]byte(`[{"content":"\u0000\u202e"}]`),
		[]byte(`{`),
		[]byte(`null`),
		[]byte(`""`),
		[]byte(``),
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 128<<10 {
			return
		}
		fixed := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
		store := state.NewMemory()
		kb := NewKnowledgeBase(store, "kb")
		kb.now = func() time.Time { return fixed }
		ctx := context.Background()
		first, err := kb.Import(ctx, data)
		if err != nil {
			if first.Imported < 0 || first.Skipped < 0 {
				t.Fatalf("Import returned negative result with error %v: %+v", err, first)
			}
			return
		}
		if first.Imported != len(first.IDs) {
			t.Fatalf("Imported=%d but len(IDs)=%d", first.Imported, len(first.IDs))
		}
		if first.Imported < 0 || first.Skipped < 0 {
			t.Fatalf("Import returned negative result: %+v", first)
		}
		unique := make(map[string]struct{}, len(first.IDs))
		for i, id := range first.IDs {
			if id == "" || len(id) > maxDocumentID {
				t.Fatalf("ID[%d]=%q is invalid", i, id)
			}
			unique[id] = struct{}{}
		}
		count, err := kb.Count(ctx)
		if err != nil {
			t.Fatalf("Count: %v", err)
		}
		if count != len(unique) {
			t.Fatalf("stored document count = %d, want %d unique imported IDs", count, len(unique))
		}
		second, err := kb.Import(ctx, data)
		if err != nil {
			t.Fatalf("second Import failed: %v", err)
		}
		if second.Imported != first.Imported || second.Skipped != first.Skipped || !slices.Equal(second.IDs, first.IDs) {
			t.Fatalf("Import not idempotent: first=%+v second=%+v", first, second)
		}
		countAfter, err := kb.Count(ctx)
		if err != nil || countAfter != count {
			t.Fatalf("Count after repeat import = %d/%v, want %d", countAfter, err, count)
		}
	})
}

func TestKnowledgeImportHonorsCanceledContext(t *testing.T) {
	kb := NewKnowledgeBase(state.NewMemory(), "kb")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := kb.Import(ctx, []byte(`[{"id":"c1","content":"hello"}]`)); !errors.Is(err, context.Canceled) {
		t.Fatalf("Import canceled error = %v, want context.Canceled", err)
	}
}
