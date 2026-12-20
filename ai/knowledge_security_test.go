package ai

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

type knowledgeFaultStore struct {
	state.Store
	mu     sync.Mutex
	putErr error
	getErr error
	lsErr  error
	delErr error
}

func (s *knowledgeFaultStore) Put(ctx context.Context, namespace, key string, value []byte, opts ...state.Opt) error {
	s.mu.Lock()
	err := s.putErr
	s.mu.Unlock()
	if err != nil {
		return err
	}
	return s.Store.Put(ctx, namespace, key, value, opts...)
}

func (s *knowledgeFaultStore) Get(ctx context.Context, namespace, key string) ([]byte, error) {
	s.mu.Lock()
	err := s.getErr
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return s.Store.Get(ctx, namespace, key)
}

func (s *knowledgeFaultStore) Delete(ctx context.Context, namespace, key string) error {
	s.mu.Lock()
	err := s.delErr
	s.mu.Unlock()
	if err != nil {
		return err
	}
	return s.Store.Delete(ctx, namespace, key)
}

func (s *knowledgeFaultStore) List(ctx context.Context, namespace, prefix string, limit int) ([]state.KV, error) {
	s.mu.Lock()
	err := s.lsErr
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return s.Store.List(ctx, namespace, prefix, limit)
}

func TestKnowledgeBaseInvalidIDsAndQueryLimits(t *testing.T) {
	ctx := context.Background()
	kb := NewKnowledgeBase(state.NewMemory(), "kb")
	if _, err := kb.Upsert(ctx, Document{ID: "has space", Title: "t", Text: "x"}); err == nil || !strings.Contains(err.Error(), "invalid knowledgebase document id") {
		t.Fatalf("whitespace id error = %v", err)
	}
	for _, id := range []string{"tab\tid", "line\nbreak", strings.Repeat("a", maxDocumentID+1)} {
		if _, err := kb.Upsert(ctx, Document{ID: id, Title: "t", Text: "x"}); err == nil {
			t.Fatalf("Upsert accepted invalid id %q", id)
		}
	}
	if _, err := kb.Get(ctx, "  "); !errors.Is(err, ErrDocumentNotFound) {
		t.Fatalf("Get empty id = %v, want ErrDocumentNotFound", err)
	}
	if err := kb.Delete(ctx, ""); !errors.Is(err, ErrDocumentNotFound) {
		t.Fatalf("Delete empty id = %v, want ErrDocumentNotFound", err)
	}
	if _, err := kb.Get(ctx, "missing"); !errors.Is(err, ErrDocumentNotFound) {
		t.Fatalf("Get missing = %v, want ErrDocumentNotFound", err)
	}
	if _, err := kb.Query(ctx, "   ", 0); !errors.Is(err, ErrEmptyQuery) {
		t.Fatalf("blank query = %v, want ErrEmptyQuery", err)
	}
	if hits, err := kb.Query(ctx, "!!! ---", 0); err != nil || len(hits) != 0 {
		t.Fatalf("punctuation-only query = %+v, %v; want empty nil error", hits, err)
	}
	if hits, err := kb.Query(ctx, "the and of", 0); err != nil || len(hits) != 0 {
		t.Fatalf("stopword-only query on empty base = %+v, %v; want empty nil error", hits, err)
	}

	const docs = 55
	for i := range docs {
		id := fmt.Sprintf("d%02d", i)
		if _, err := kb.Upsert(ctx, Document{ID: id, Title: "alpha", Text: "alpha beta"}); err != nil {
			t.Fatalf("Upsert %s: %v", id, err)
		}
	}
	cases := []struct {
		name  string
		limit int
		want  int
	}{
		{"default zero", 0, defaultQueryTop},
		{"negative default", -5, defaultQueryTop},
		{"one", 1, 1},
		{"max clamp", 1000, maxQueryTop},
		{"exact max", maxQueryTop, maxQueryTop},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hits, err := kb.Query(ctx, "alpha", tc.limit)
			if err != nil {
				t.Fatalf("Query: %v", err)
			}
			if len(hits) != tc.want {
				t.Fatalf("hits = %d, want %d", len(hits), tc.want)
			}
			for i, hit := range hits {
				wantID := fmt.Sprintf("d%02d", i)
				if hit.Document.ID != wantID {
					t.Fatalf("hits[%d].ID = %q, want %q", i, hit.Document.ID, wantID)
				}
				if i > 0 && hits[i-1].Score < hit.Score {
					t.Fatalf("scores not descending: %v then %v", hits[i-1].Score, hit.Score)
				}
			}
		})
	}
}

func TestKnowledgeBaseCorruptStoredDataAndStoreErrors(t *testing.T) {
	ctx := context.Background()
	base := state.NewMemory()
	kb := NewKnowledgeBase(base, "kb")
	good, err := kb.Upsert(ctx, Document{ID: "good", Title: "alpha", Text: "alpha text"})
	if err != nil {
		t.Fatalf("Upsert: %v", err)
	}
	if err := base.Put(ctx, "kb", "doc:corrupt", []byte("{not-json")); err != nil {
		t.Fatalf("Put corrupt: %v", err)
	}
	noID := Document{ID: "", Title: "fallback", Text: "beta text", SchemaVersion: 1}
	raw, err := jsonx.Marshal(noID)
	if err != nil {
		t.Fatalf("marshal fallback: %v", err)
	}
	if err := base.Put(ctx, "kb", "doc:fallback", raw); err != nil {
		t.Fatalf("Put fallback: %v", err)
	}

	count, err := kb.Count(ctx)
	if err != nil || count != 2 {
		t.Fatalf("Count = %d, %v; want 2 valid docs (corrupt skipped)", count, err)
	}
	if _, err := kb.Get(ctx, "corrupt"); err == nil || !strings.Contains(err.Error(), "decode knowledgebase document") {
		t.Fatalf("Get corrupt = %v, want decode error", err)
	}
	hits, err := kb.Query(ctx, "beta", 5)
	if err != nil || len(hits) != 1 || hits[0].Document.ID != "fallback" {
		t.Fatalf("Query fallback = %+v, %v", hits, err)
	}
	hits, err = kb.Query(ctx, "alpha", 5)
	if err != nil || len(hits) != 1 || hits[0].Document.ID != good.ID {
		t.Fatalf("Query good = %+v, %v", hits, err)
	}
	if err := kb.Delete(ctx, "corrupt"); err != nil {
		t.Fatalf("Delete corrupt: %v", err)
	}
	if count, err := kb.Count(ctx); err != nil || count != 2 {
		t.Fatalf("Count after corrupt delete = %d, %v; want 2 valid docs", count, err)
	}
	if err := kb.Delete(ctx, "good"); err != nil {
		t.Fatalf("Delete good: %v", err)
	}
	if count, err := kb.Count(ctx); err != nil || count != 1 {
		t.Fatalf("Count after valid delete = %d, %v; want 1", count, err)
	}

	backendErr := errors.New("backend unavailable")
	faulty := &knowledgeFaultStore{Store: state.NewMemory(), putErr: backendErr}
	fk := NewKnowledgeBase(faulty, "kb")
	if _, err := fk.Upsert(ctx, Document{ID: "x", Text: "x"}); !errors.Is(err, backendErr) {
		t.Fatalf("Upsert store error = %v, want backend error", err)
	}
	faulty.putErr = nil
	faulty.getErr = backendErr
	if _, err := fk.Get(ctx, "x"); !errors.Is(err, backendErr) {
		t.Fatalf("Get store error = %v, want backend error", err)
	}
	faulty.getErr = nil
	faulty.lsErr = backendErr
	if _, err := fk.Count(ctx); !errors.Is(err, backendErr) {
		t.Fatalf("Count store error = %v, want backend error", err)
	}
	if _, err := fk.Query(ctx, "x", 5); !errors.Is(err, backendErr) {
		t.Fatalf("Query store error = %v, want backend error", err)
	}
	faulty.lsErr = nil
	faulty.delErr = backendErr
	if err := fk.Delete(ctx, "x"); !errors.Is(err, backendErr) {
		t.Fatalf("Delete store error = %v, want backend error", err)
	}

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := kb.Upsert(canceled, Document{ID: "cx", Text: "cx"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("Upsert canceled = %v, want context.Canceled", err)
	}
	if _, err := kb.Query(canceled, "alpha", 1); !errors.Is(err, context.Canceled) {
		t.Fatalf("Query canceled = %v, want context.Canceled", err)
	}
}

func TestKnowledgeBaseUnavailableStore(t *testing.T) {
	ctx := context.Background()
	for name, kb := range map[string]*KnowledgeBase{
		"nil receiver": nil,
		"nil store":    NewKnowledgeBase(nil, "kb"),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := kb.Upsert(ctx, Document{Title: "t", Text: "x"}); !errors.Is(err, ErrKnowledgeBaseUnavailable) {
				t.Fatalf("Upsert = %v, want ErrKnowledgeBaseUnavailable", err)
			}
			if _, err := kb.Get(ctx, "x"); !errors.Is(err, ErrKnowledgeBaseUnavailable) {
				t.Fatalf("Get = %v, want ErrKnowledgeBaseUnavailable", err)
			}
			if err := kb.Delete(ctx, "x"); !errors.Is(err, ErrKnowledgeBaseUnavailable) {
				t.Fatalf("Delete = %v, want ErrKnowledgeBaseUnavailable", err)
			}
			if _, err := kb.Count(ctx); !errors.Is(err, ErrKnowledgeBaseUnavailable) {
				t.Fatalf("Count = %v, want ErrKnowledgeBaseUnavailable", err)
			}
			if _, err := kb.Query(ctx, "x", 1); !errors.Is(err, ErrKnowledgeBaseUnavailable) {
				t.Fatalf("Query = %v, want ErrKnowledgeBaseUnavailable", err)
			}
			if _, err := kb.Import(ctx, []byte(`[{"text":"x"}]`)); !errors.Is(err, ErrKnowledgeBaseUnavailable) {
				t.Fatalf("Import = %v, want ErrKnowledgeBaseUnavailable", err)
			}
		})
	}
}

func TestKnowledgeBaseImportPartialFailure(t *testing.T) {
	ctx := context.Background()
	t.Run("invalid id after valid entry", func(t *testing.T) {
		kb := NewKnowledgeBase(state.NewMemory(), "kb")
		payload := []byte(`{"chunks":[
			{"id":"ok","title":"First","text":"alpha"},
			{"id":"bad id","title":"Second","text":"beta"},
			{"id":"after","title":"Third","text":"gamma"}
		]}`)
		result, err := kb.Import(ctx, payload)
		if err == nil {
			t.Fatal("Import succeeded with invalid id entry")
		}
		if result.Imported != 1 || len(result.IDs) != 1 || result.IDs[0] != "ok" {
			t.Fatalf("partial result = %+v, want only first doc imported", result)
		}
		if _, err := kb.Get(ctx, "ok"); err != nil {
			t.Fatalf("first valid doc missing: %v", err)
		}
		if count, err := kb.Count(ctx); err != nil || count != 1 {
			t.Fatalf("Count = %d, %v; want 1", count, err)
		}
	})

	t.Run("store failure after valid entry", func(t *testing.T) {
		backendErr := errors.New("disk full")
		base := state.NewMemory()
		faulty := &knowledgeFaultStore{Store: base}
		kb := NewKnowledgeBase(faulty, "kb")
		faulty.putErr = backendErr
		result, err := kb.Import(ctx, []byte(`{"documents":[
			{"id":"first","title":"First","text":"alpha"},
			{"id":"second","title":"Second","text":"beta"}
		]}`))
		if !errors.Is(err, backendErr) {
			t.Fatalf("Import error = %v, want backend error", err)
		}
		if result.Imported != 0 {
			t.Fatalf("Imported = %d, want 0 when first write fails", result.Imported)
		}

		// 第一次写成功、第二次写失败时，已完成部分保留且错误返回。
		faulty.putErr = nil
		var calls int
		var mu sync.Mutex
		flaky := &hookPutStore{Store: base, hook: func() error {
			mu.Lock()
			defer mu.Unlock()
			calls++
			if calls == 2 {
				return backendErr
			}
			return nil
		}}
		kb = NewKnowledgeBase(flaky, "kb")
		result, err = kb.Import(ctx, []byte(`{"documents":[
			{"id":"first","title":"First","text":"alpha"},
			{"id":"second","title":"Second","text":"beta"}
		]}`))
		if !errors.Is(err, backendErr) {
			t.Fatalf("second Import error = %v, want backend error", err)
		}
		if result.Imported != 1 || len(result.IDs) != 1 || result.IDs[0] != "first" {
			t.Fatalf("partial result = %+v, want first doc imported", result)
		}
		if _, err := kb.Get(ctx, "first"); err != nil {
			t.Fatalf("imported first doc missing: %v", err)
		}
	})

	t.Run("single document object", func(t *testing.T) {
		kb := NewKnowledgeBase(state.NewMemory(), "kb")
		result, err := kb.Import(ctx, []byte(`{"id":"solo","title":"Solo","text":"single doc"}`))
		if err != nil || result.Imported != 1 || len(result.IDs) != 1 || result.IDs[0] != "solo" {
			t.Fatalf("single import = %+v, %v", result, err)
		}
	})
}

type hookPutStore struct {
	state.Store
	hook func() error
}

func (s *hookPutStore) Put(ctx context.Context, namespace, key string, value []byte, opts ...state.Opt) error {
	if err := s.hook(); err != nil {
		return err
	}
	return s.Store.Put(ctx, namespace, key, value, opts...)
}

func TestKnowledgeBaseImportTimestamps(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 19, 1, 2, 3, 0, time.UTC)
	kb := NewKnowledgeBase(state.NewMemory(), "kb")
	kb.now = func() time.Time { return now }
	payload := []byte(`{"chunks":[
		{"id":"rfc3339","text":"a","updated_at":"2024-01-02T03:04:05Z"},
		{"id":"rfc3339nano","text":"a","updated_at":"2024-01-02T03:04:05.123456789Z"},
		{"id":"space","text":"a","updated_at":"2024-01-02 03:04:05"},
		{"id":"date","text":"a","updated_at":"2024-01-02"},
		{"id":"seconds","text":"a","updated_at":1700000000},
		{"id":"millis","text":"a","updated_at":1700000000123},
		{"id":"invalid","text":"a","updated_at":"not-a-date"},
		{"id":"zero","text":"a","updated_at":0}
	]}`)
	result, err := kb.Import(ctx, payload)
	if err != nil {
		t.Fatalf("Import: %v", err)
	}
	if result.Imported != 8 {
		t.Fatalf("Imported = %d, want 8", result.Imported)
	}
	want := map[string]time.Time{
		"rfc3339":     time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC),
		"rfc3339nano": time.Date(2024, 1, 2, 3, 4, 5, 123456789, time.UTC),
		"space":       time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC),
		"date":        time.Date(2024, 1, 2, 0, 0, 0, 0, time.UTC),
		"seconds":     time.Unix(1700000000, 0).UTC(),
		"millis":      time.UnixMilli(1700000000123).UTC(),
		"invalid":     now,
		"zero":        now,
	}
	for id, expected := range want {
		doc, err := kb.Get(ctx, id)
		if err != nil {
			t.Fatalf("Get %s: %v", id, err)
		}
		if !doc.UpdatedAt.Equal(expected) {
			t.Fatalf("%s UpdatedAt = %s, want %s", id, doc.UpdatedAt, expected)
		}
		if doc.UpdatedAt.Location() != time.UTC {
			t.Fatalf("%s UpdatedAt location = %v, want UTC", id, doc.UpdatedAt.Location())
		}
	}

	// 显式时间统一转成 UTC，元数据 map 与调用方隔离。
	meta := map[string]string{"source": "docs/a.md"}
	baseZone := time.FixedZone("UTC+8", 8*3600)
	doc, err := kb.Upsert(ctx, Document{ID: "tz", Text: "x", Metadata: meta, UpdatedAt: time.Date(2024, 1, 2, 10, 0, 0, 0, baseZone)})
	if err != nil {
		t.Fatalf("Upsert tz: %v", err)
	}
	if !doc.UpdatedAt.Equal(time.Date(2024, 1, 2, 2, 0, 0, 0, time.UTC)) || doc.UpdatedAt.Location() != time.UTC {
		t.Fatalf("normalized UpdatedAt = %s (%v)", doc.UpdatedAt, doc.UpdatedAt.Location())
	}
	meta["source"] = "mutated"
	meta["new"] = "value"
	got, err := kb.Get(ctx, "tz")
	if err != nil {
		t.Fatalf("Get tz: %v", err)
	}
	if got.Metadata["source"] != "docs/a.md" || len(got.Metadata) != 1 {
		t.Fatalf("stored metadata mutated through caller map: %+v", got.Metadata)
	}
}
