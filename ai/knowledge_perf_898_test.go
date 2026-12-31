// #898 性能/等价性/取消测试与基准：覆盖 1000 篇文档规模下的 Query/List/Stats
// 路径、lexicalScores 与旧实现的逐位等价、单遍索引统计以及各扫描循环的取消响应。
// 基准负载与测量目标见各 Benchmark 注释；基准结果不作为正确性证明。
package ai

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/state"
)

// legacyLexicalScores898 是优化前 lexicalScores 的参考实现，用于验证分数逐位一致。
func legacyLexicalScores898(docs []Document, text string) []float64 {
	scores := make([]float64, len(docs))
	if len(docs) == 0 {
		return scores
	}
	queryTokens := uniqueTokens(tokenize(text))
	if len(queryTokens) == 0 {
		return scores
	}
	docTokens := make([][]string, len(docs))
	df := make(map[string]int, len(queryTokens))
	totalLength := 0
	for i, doc := range docs {
		tokens := tokenize(doc.Title + " " + doc.Title + " " + doc.Text)
		docTokens[i] = tokens
		totalLength += len(tokens)
		seen := make(map[string]bool, len(tokens))
		for _, token := range tokens {
			if seen[token] {
				continue
			}
			seen[token] = true
			df[token]++
		}
	}
	avgLength := float64(totalLength) / float64(len(docs))
	if avgLength <= 0 {
		avgLength = 1
	}
	const (
		k1 = 1.2
		b  = 0.75
	)
	lowerQuery := strings.ToLower(text)
	for i, doc := range docs {
		tf := make(map[string]int, len(queryTokens))
		for _, token := range docTokens[i] {
			tf[token]++
		}
		length := float64(len(docTokens[i]))
		var score float64
		for _, token := range queryTokens {
			freq := tf[token]
			if freq == 0 {
				continue
			}
			n := float64(len(docs))
			docFreq := float64(df[token])
			idf := math.Log(1 + (n-docFreq+0.5)/(docFreq+0.5))
			score += idf * (float64(freq) * (k1 + 1)) / (float64(freq) + k1*(1-b+b*length/avgLength))
		}
		if title := strings.ToLower(doc.Title); title != "" && strings.Contains(title, lowerQuery) {
			score += 1.5
		}
		if strings.Contains(strings.ToLower(doc.Text), lowerQuery) {
			score += 0.25
		}
		scores[i] = score
	}
	return scores
}

func assertScoresBitsEqual898(t *testing.T, got, want []float64, label string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s: len(scores) = %d, want %d", label, len(got), len(want))
	}
	for i := range want {
		if math.Float64bits(got[i]) != math.Float64bits(want[i]) {
			t.Fatalf("%s: score[%d] = %v (%x), want %v (%x)",
				label, i, got[i], math.Float64bits(got[i]), want[i], math.Float64bits(want[i]))
		}
	}
}

func TestScanLowerTokensMatchesTokenize898(t *testing.T) {
	inputs := []string{
		"alpha beta ALPHA",
		"alpha!!!beta",
		"alpha_beta token_123",
		"中文标题",
		"并发 并发 测试",
		"中文english混排",
		"!!! ??? ---",
		"",
		"café Straße Ωμέγα",
		"𠀀𠀁𠀂 ascii",
	}
	for _, input := range inputs {
		lower := strings.ToLower(input)
		want := tokenize(input)
		got := make([]string, 0, len(want))
		scanLowerTokens(lower, func(token string) {
			if !strings.Contains(lower, token) {
				t.Fatalf("scanLowerTokens token %q is not a substring of %q", token, lower)
			}
			got = append(got, token)
		})
		if !slices.Equal(got, want) {
			t.Fatalf("scanLowerTokens(%q) = %q, tokenize = %q", input, got, want)
		}
	}
}

func TestLexicalScoresMatchesLegacyReference898(t *testing.T) {
	docs := []Document{
		{ID: "a", Title: "Alpha alpha", Text: "alpha beta ALPHA"},
		{ID: "b"},
		{ID: "c", Title: "Alpha"},
		{ID: "d", Text: "alpha"},
		{ID: "e", Title: "beta guide", Text: "alpha alpha beta"},
		{ID: "f", Title: "中文标题", Text: "并发 并发 测试"},
		{ID: "g", Title: "punct!!!", Text: "--- ???"},
		{ID: "h", Title: "ALPHA", Text: "ALPHA alpha"},
		{ID: "i", Title: "beta alpha", Text: "x_y token_name 123"},
	}
	queries := []string{
		"alpha",
		"alpha alpha ALPHA",
		"beta",
		"alpha beta",
		"alpha!!!beta",
		"ALPHA   Beta",
		"并发",
		"中文",
		"中文标题",
		"测试",
		"中",
		"token_name",
		"missing",
		"!!!",
		"",
	}
	for i, query := range queries {
		t.Run(fmt.Sprintf("q%02d", i), func(t *testing.T) {
			want := legacyLexicalScores898(docs, query)
			got, err := lexicalScoresContext(context.Background(), docs, query)
			if err != nil {
				t.Fatalf("lexicalScoresContext(%q): %v", query, err)
			}
			assertScoresBitsEqual898(t, got, want, fmt.Sprintf("new query=%q", query))
			wrapper := lexicalScores(docs, query)
			assertScoresBitsEqual898(t, wrapper, want, fmt.Sprintf("wrapper query=%q", query))
		})
	}

	emptyWant := legacyLexicalScores898(nil, "alpha")
	emptyGot, err := lexicalScoresContext(context.Background(), nil, "alpha")
	if err != nil {
		t.Fatalf("lexicalScoresContext(nil): %v", err)
	}
	assertScoresBitsEqual898(t, emptyGot, emptyWant, "empty docs")
	if len(emptyGot) != 0 {
		t.Fatalf("empty docs scores = %v", emptyGot)
	}
}

func TestLexicalScoresTitleBodyBonusesAndDuplicates898(t *testing.T) {
	bodyDocs := []Document{{ID: "a", Text: "alpha beta"}, {ID: "b", Text: "beta alpha"}}
	bodyScores := lexicalScores(bodyDocs, "alpha beta")
	if bodyScores[0] != bodyScores[1]+0.25 {
		t.Fatalf("body bonus delta = %v (scores %v), want +0.25", bodyScores[0]-bodyScores[1], bodyScores)
	}

	titleDocs := []Document{{ID: "a", Title: "alpha beta"}, {ID: "b", Title: "beta alpha"}}
	titleScores := lexicalScores(titleDocs, "alpha beta")
	if titleScores[0] != titleScores[1]+1.5 {
		t.Fatalf("title bonus delta = %v (scores %v), want +1.5", titleScores[0]-titleScores[1], titleScores)
	}

	duplicateDocs := []Document{{ID: "x", Title: "alpha", Text: "alpha alpha beta"}}
	singleQuery := lexicalScores(duplicateDocs, "alpha")
	duplicateQuery := lexicalScores(duplicateDocs, "alpha alpha ALPHA")
	// 重复查询词只去重一次 BM25 词项；标题/正文加分仍按旧实现的 lowerQuery 字面包含语义保留。
	assertScoresBitsEqual898(t, duplicateQuery, legacyLexicalScores898(duplicateDocs, "alpha alpha ALPHA"), "duplicate query tokens")
	assertScoresBitsEqual898(t, duplicateQuery, lexicalScores(duplicateDocs, "alpha, alpha"), "duplicate query tokens dedupe")
	if duplicateQuery[0] >= singleQuery[0] {
		t.Fatalf("duplicate query score = %v, single score = %v; want lower due to literal bonus difference", duplicateQuery[0], singleQuery[0])
	}

	singleToken := lexicalScores([]Document{{ID: "x", Text: "alpha"}}, "alpha")
	duplicateToken := lexicalScores([]Document{{ID: "x", Text: "alpha alpha"}}, "alpha")
	if duplicateToken[0] <= singleToken[0] {
		t.Fatalf("duplicate document token score = %v, single = %v; want larger", duplicateToken[0], singleToken[0])
	}

	emptyFields := lexicalScores([]Document{{ID: "empty"}, {ID: "title", Title: "alpha"}, {ID: "body", Text: "alpha"}}, "alpha")
	if emptyFields[0] != 0 || emptyFields[1] <= 0 || emptyFields[2] <= 0 {
		t.Fatalf("empty/title/body scores = %v", emptyFields)
	}
	if got := lexicalScores([]Document{{ID: "punct", Title: "!!!", Text: "---"}}, "alpha"); got[0] != 0 {
		t.Fatalf("punctuation-only doc score = %v, want 0", got[0])
	}
	if got := lexicalScores([]Document{{ID: "title", Title: "alpha"}}, "!!!"); got[0] != 0 {
		t.Fatalf("punctuation-only query score = %v, want 0", got[0])
	}

	wrapperHits := keywordHits(duplicateDocs, "alpha alpha", 5, false)
	contextHits, err := keywordHitsContext(context.Background(), duplicateDocs, "alpha alpha", 5, false)
	if err != nil {
		t.Fatalf("keywordHitsContext: %v", err)
	}
	if len(wrapperHits) != len(contextHits) || len(wrapperHits) == 0 {
		t.Fatalf("keywordHits len = %d, context len = %d", len(wrapperHits), len(contextHits))
	}
	for i := range wrapperHits {
		if wrapperHits[i].Document.ID != contextHits[i].Document.ID ||
			math.Float64bits(wrapperHits[i].Score) != math.Float64bits(contextHits[i].Score) ||
			wrapperHits[i].Fallback != contextHits[i].Fallback {
			t.Fatalf("keywordHits[%d] = %+v, context = %+v", i, wrapperHits[i], contextHits[i])
		}
	}
}

func expectedKeywordIDs898(docs []Document, query string) []string {
	scores := legacyLexicalScores898(docs, query)
	type entry struct {
		id    string
		score float64
	}
	entries := make([]entry, 0, len(docs))
	for i, doc := range docs {
		if scores[i] > 0 {
			entries = append(entries, entry{id: doc.ID, score: scores[i]})
		}
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].score != entries[j].score {
			return entries[i].score > entries[j].score
		}
		return entries[i].id < entries[j].id
	})
	ids := make([]string, len(entries))
	for i, entry := range entries {
		ids[i] = entry.id
	}
	return ids
}

func TestKeywordQueryOrderingAndFiltersMatchLegacy898(t *testing.T) {
	ctx := context.Background()
	kb := NewKnowledgeBase(state.NewMemory(), "kb")
	docs := []Document{
		{ID: "a", Title: "alpha", Text: "alpha beta", Metadata: map[string]string{"channel": "ops", "tenant": "t1"}},
		{ID: "b", Text: "beta alpha", Metadata: map[string]string{"channel": "ops", "tenant": "t1"}},
		{ID: "c", Title: "alpha", Text: "gamma", Metadata: map[string]string{"channel": "other", "tenant": "t1"}},
	}
	for _, doc := range docs {
		if _, err := kb.Upsert(ctx, doc); err != nil {
			t.Fatalf("Upsert %s: %v", doc.ID, err)
		}
	}
	hits, err := kb.QueryWithOptions(ctx, QueryOptions{Text: "alpha alpha", Mode: RetrievalKeyword})
	if err != nil {
		t.Fatalf("Query keyword: %v", err)
	}
	wantIDs := expectedKeywordIDs898(docs, "alpha alpha")
	if len(hits) != len(wantIDs) {
		t.Fatalf("keyword hits = %d, want %d", len(hits), len(wantIDs))
	}
	wantScores := legacyLexicalScores898(docs, "alpha alpha")
	scoreByID := make(map[string]float64, len(docs))
	for i, doc := range docs {
		scoreByID[doc.ID] = wantScores[i]
	}
	for i, hit := range hits {
		if hit.Document.ID != wantIDs[i] {
			t.Fatalf("keyword order[%d] = %s, want %s", i, hit.Document.ID, wantIDs[i])
		}
		if math.Float64bits(hit.Score) != math.Float64bits(scoreByID[hit.Document.ID]) {
			t.Fatalf("keyword score for %s = %v, want %v", hit.Document.ID, hit.Score, scoreByID[hit.Document.ID])
		}
	}

	opsDocs := []Document{docs[0], docs[1]}
	filtered, err := kb.QueryWithOptions(ctx, QueryOptions{
		Text:    "alpha",
		Mode:    RetrievalKeyword,
		Filters: map[string]string{"channel": "ops"},
	})
	if err != nil {
		t.Fatalf("Query filtered: %v", err)
	}
	wantFilteredIDs := expectedKeywordIDs898(opsDocs, "alpha")
	if len(filtered) != len(wantFilteredIDs) {
		t.Fatalf("filtered hits = %d, want %d", len(filtered), len(wantFilteredIDs))
	}
	filteredScores := legacyLexicalScores898(opsDocs, "alpha")
	filteredScoreByID := map[string]float64{"a": filteredScores[0], "b": filteredScores[1]}
	for i, hit := range filtered {
		if hit.Document.ID != wantFilteredIDs[i] {
			t.Fatalf("filtered order[%d] = %s, want %s", i, hit.Document.ID, wantFilteredIDs[i])
		}
		if math.Float64bits(hit.Score) != math.Float64bits(filteredScoreByID[hit.Document.ID]) {
			t.Fatalf("filtered score for %s = %v, want %v", hit.Document.ID, hit.Score, filteredScoreByID[hit.Document.ID])
		}
	}
}

func TestHybridLexicalScoresMatchLegacyReference898(t *testing.T) {
	ctx := context.Background()
	kb := newHybridKB(t, state.NewMemory(), NewFakeEmbeddingProvider("m1", 4), EmbeddingOnErrorFail)
	inputs := []IngestRequest{
		{ID: "a", Title: "Alpha alpha", Format: FormatText, Content: []byte("alpha beta ALPHA")},
		{ID: "b", Title: "Beta", Format: FormatText, Content: []byte("beta alpha")},
		{ID: "c", Title: "", Format: FormatText, Content: []byte("gamma delta")},
	}
	for _, input := range inputs {
		if _, err := kb.Ingest(ctx, input); err != nil {
			t.Fatalf("Ingest %s: %v", input.ID, err)
		}
	}
	docs := make([]Document, 0, len(inputs))
	for _, input := range inputs {
		doc, err := kb.Get(ctx, input.ID)
		if err != nil {
			t.Fatalf("Get %s: %v", input.ID, err)
		}
		docs = append(docs, doc)
	}
	wantScores := legacyLexicalScores898(docs, "alpha alpha ALPHA")
	wantByID := make(map[string]float64, len(docs))
	for i, doc := range docs {
		wantByID[doc.ID] = wantScores[i]
	}
	hits, err := kb.QueryWithOptions(ctx, QueryOptions{Text: "alpha alpha ALPHA", Mode: RetrievalHybrid, Limit: 10})
	if err != nil {
		t.Fatalf("Query hybrid: %v", err)
	}
	if len(hits) == 0 {
		t.Fatal("hybrid query returned no hits")
	}
	for _, hit := range hits {
		if math.Float64bits(hit.LexicalScore) != math.Float64bits(wantByID[hit.Document.ID]) {
			t.Fatalf("hybrid lexical score for %s = %v, want %v", hit.Document.ID, hit.LexicalScore, wantByID[hit.Document.ID])
		}
	}
}

type armedCancelContext struct {
	context.Context
	mu        sync.Mutex
	armed     bool
	remaining int
	canceled  bool
	done      chan struct{}
}

func newArmedCancelContext() *armedCancelContext {
	return &armedCancelContext{Context: context.Background(), done: make(chan struct{})}
}

func (c *armedCancelContext) armAfter(n int) {
	c.mu.Lock()
	c.armed = true
	c.remaining = n
	c.mu.Unlock()
}

func (c *armedCancelContext) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.armed {
		return c.Context.Err()
	}
	if c.remaining > 0 {
		c.remaining--
		return nil
	}
	if !c.canceled {
		c.canceled = true
		close(c.done)
	}
	return context.Canceled
}

func (c *armedCancelContext) Done() <-chan struct{} {
	return c.done
}

// armOnListStore 在匹配前缀的 List 返回后触发 arm 回调，用于确定性地在扫描循环
// 中途取消上下文，不依赖时间或调度顺序。
type armOnListStore struct {
	state.Store
	prefix string
	arm    func(items int)
}

func (s *armOnListStore) List(ctx context.Context, namespace, prefix string, limit int) ([]state.KV, error) {
	items, err := s.Store.List(ctx, namespace, prefix, limit)
	if err != nil {
		return nil, err
	}
	if s.arm != nil && strings.HasPrefix(prefix, s.prefix) {
		if _, ok := ctx.(*armedCancelContext); ok {
			s.arm(len(items))
		}
	}
	return items, nil
}

func seedKnowledgeDocs898(t *testing.T, store state.Store, docs ...Document) {
	t.Helper()
	kb := NewKnowledgeBase(store, "kb")
	for _, doc := range docs {
		if _, err := kb.Upsert(context.Background(), doc); err != nil {
			t.Fatalf("Upsert %s: %v", doc.ID, err)
		}
	}
}

func TestKnowledgeListDecodeHonorsCancellation898(t *testing.T) {
	base := state.NewMemory()
	seedKnowledgeDocs898(t, base, Document{ID: "a", Text: "alpha"}, Document{ID: "b", Text: "beta"})
	ctx := newArmedCancelContext()
	store := &armOnListStore{
		Store:  base,
		prefix: "doc:",
		arm:    func(int) { ctx.armAfter(0) },
	}
	kb := NewKnowledgeBase(store, "kb")
	docs, err := kb.listUnlocked(ctx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("listUnlocked canceled error = %v, want context.Canceled", err)
	}
	if len(docs) != 0 {
		t.Fatalf("listUnlocked partial docs = %+v", docs)
	}
}

func TestKnowledgeSnapshotFilterHonorsCancellation898(t *testing.T) {
	base := state.NewMemory()
	seedKnowledgeDocs898(t, base, Document{ID: "a", Text: "alpha"}, Document{ID: "b", Text: "beta"})
	ctx := newArmedCancelContext()
	store := &armOnListStore{
		Store:  base,
		prefix: "doc:",
		arm:    func(items int) { ctx.armAfter(items) },
	}
	kb := NewKnowledgeBase(store, "kb")
	docs, denied, err := kb.snapshotDocs(ctx, nil, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("snapshotDocs canceled error = %v, want context.Canceled", err)
	}
	if len(docs) != 0 || denied != 0 {
		t.Fatalf("snapshotDocs partial result docs=%d denied=%d", len(docs), denied)
	}
}

func TestLexicalScoresHonorsCancellation898(t *testing.T) {
	docs := []Document{
		{ID: "a", Title: "alpha", Text: "alpha beta"},
		{ID: "b", Title: "beta", Text: "alpha"},
		{ID: "c", Title: "gamma", Text: "delta"},
	}
	t.Run("first pass", func(t *testing.T) {
		ctx := newArmedCancelContext()
		ctx.armAfter(1)
		scores, err := lexicalScoresContext(ctx, docs, "alpha")
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("lexicalScoresContext first pass error = %v, want context.Canceled", err)
		}
		if scores != nil {
			t.Fatalf("lexicalScoresContext partial scores = %v", scores)
		}
	})
	t.Run("second pass", func(t *testing.T) {
		ctx := newArmedCancelContext()
		ctx.armAfter(len(docs) + 1)
		scores, err := lexicalScoresContext(ctx, docs, "alpha")
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("lexicalScoresContext second pass error = %v, want context.Canceled", err)
		}
		if scores != nil {
			t.Fatalf("lexicalScoresContext partial scores = %v", scores)
		}
	})
	t.Run("keyword hits loop", func(t *testing.T) {
		ctx := newArmedCancelContext()
		ctx.armAfter(2*len(docs) + 1)
		hits, err := keywordHitsContext(ctx, docs, "alpha", 10, false)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("keywordHitsContext error = %v, want context.Canceled", err)
		}
		if hits != nil {
			t.Fatalf("keywordHitsContext partial hits = %+v", hits)
		}
	})
}

func TestKnowledgeStatsLoopsHonorCancellation898(t *testing.T) {
	t.Run("document hashes loop", func(t *testing.T) {
		base := state.NewMemory()
		seedKnowledgeDocs898(t, base, Document{ID: "a", Text: "alpha"}, Document{ID: "b", Text: "beta"})
		ctx := newArmedCancelContext()
		store := &armOnListStore{
			Store:  base,
			prefix: "doc:",
			arm:    func(items int) { ctx.armAfter(items) },
		}
		kb := NewKnowledgeBase(store, "kb")
		kb.index = nil // 隔离 Stats 文档哈希循环，避免后续索引调用再次检查 ctx。
		if _, err := kb.Stats(ctx); !errors.Is(err, context.Canceled) {
			t.Fatalf("Stats document loop error = %v, want context.Canceled", err)
		}
	})
	t.Run("stale loop", func(t *testing.T) {
		base := state.NewMemory()
		ctx := newArmedCancelContext()
		store := &armOnListStore{
			Store:  base,
			prefix: "idx:g:",
			arm:    func(items int) { ctx.armAfter(items) },
		}
		kb := newHybridKB(t, store, NewFakeEmbeddingProvider("m1", 4), EmbeddingOnErrorFail)
		for _, id := range []string{"a", "b"} {
			if _, err := kb.Ingest(context.Background(), IngestRequest{ID: id, Title: id, Format: FormatText, Content: []byte("alpha " + id)}); err != nil {
				t.Fatalf("Ingest %s: %v", id, err)
			}
		}
		if _, err := kb.Stats(ctx); !errors.Is(err, context.Canceled) {
			t.Fatalf("Stats stale loop error = %v, want context.Canceled", err)
		}
	})
}

func TestStateVectorIndexScansHonorCancellation898(t *testing.T) {
	meta := testIndexMeta()
	base := state.NewMemory()
	seed := NewStateVectorIndex(base, "kb")
	for _, doc := range []IndexDocument{
		testIndexDoc("a", "hash-a", []float64{1, 0}),
		testIndexDoc("b", "hash-b", []float64{0, 1}),
	} {
		if err := seed.PutDocument(context.Background(), meta, doc); err != nil {
			t.Fatalf("PutDocument %s: %v", doc.DocumentID, err)
		}
	}
	cases := []struct {
		name string
		call func(context.Context, *StateVectorIndex) error
	}{
		{
			name: "Stats",
			call: func(ctx context.Context, idx *StateVectorIndex) error {
				_, err := idx.Stats(ctx)
				return err
			},
		},
		{
			name: "ListDocuments",
			call: func(ctx context.Context, idx *StateVectorIndex) error {
				_, err := idx.ListDocuments(ctx)
				return err
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := newArmedCancelContext()
			store := &armOnListStore{
				Store:  base,
				prefix: "idx:g:",
				arm:    func(int) { ctx.armAfter(0) },
			}
			idx := NewStateVectorIndex(store, "kb")
			if err := tc.call(ctx, idx); !errors.Is(err, context.Canceled) {
				t.Fatalf("%s canceled error = %v, want context.Canceled", tc.name, err)
			}
		})
	}
}

type listCountStore struct {
	state.Store
	mu    sync.Mutex
	lists map[string]int
	gets  map[string]int
}

func newListCountStore(base state.Store) *listCountStore {
	return &listCountStore{Store: base, lists: map[string]int{}, gets: map[string]int{}}
}

func (s *listCountStore) List(ctx context.Context, namespace, prefix string, limit int) ([]state.KV, error) {
	s.mu.Lock()
	s.lists[prefix]++
	s.mu.Unlock()
	return s.Store.List(ctx, namespace, prefix, limit)
}

func (s *listCountStore) Get(ctx context.Context, namespace, key string) ([]byte, error) {
	s.mu.Lock()
	s.gets[key]++
	s.mu.Unlock()
	return s.Store.Get(ctx, namespace, key)
}

func (s *listCountStore) reset() {
	s.mu.Lock()
	s.lists = map[string]int{}
	s.gets = map[string]int{}
	s.mu.Unlock()
}

func (s *listCountStore) snapshot() (map[string]int, map[string]int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	lists := make(map[string]int, len(s.lists))
	maps.Copy(lists, s.lists)
	gets := make(map[string]int, len(s.gets))
	maps.Copy(gets, s.gets)
	return lists, gets
}

func TestKnowledgeHybridStatsSingleIndexScan898(t *testing.T) {
	ctx := context.Background()
	counting := newListCountStore(state.NewMemory())
	kb := newHybridKB(t, counting, NewFakeEmbeddingProvider("m1", 4), EmbeddingOnErrorFail)
	for _, req := range []IngestRequest{
		{ID: "a", Title: "alpha", Format: FormatText, Content: []byte("alpha beta")},
		{ID: "b", Title: "beta", Format: FormatText, Content: []byte("beta gamma")},
	} {
		if _, err := kb.Ingest(ctx, req); err != nil {
			t.Fatalf("Ingest %s: %v", req.ID, err)
		}
	}
	meta, err := kb.Index().Meta(ctx)
	if err != nil {
		t.Fatalf("Meta: %v", err)
	}
	if _, err := kb.Upsert(ctx, Document{ID: "a", Title: "alpha", Text: "alpha beta changed"}); err != nil {
		t.Fatalf("Upsert stale update: %v", err)
	}
	counting.reset()
	stats, err := kb.Stats(ctx)
	if err != nil {
		t.Fatalf("Stats: %v", err)
	}
	if stats.Documents != 2 || stats.StaleDocuments != 1 || stats.IndexState != IndexStateDegraded || stats.IndexCorrupt != 0 {
		t.Fatalf("stats = %+v, want 2 docs, 1 stale, degraded, no corruption", stats)
	}
	indexPrefix := indexGenerationPrefix(meta.Generation)
	lists, gets := counting.snapshot()
	if lists["doc:"] != 1 {
		t.Fatalf("document scan count = %d, want 1 (lists=%v)", lists["doc:"], lists)
	}
	if lists[indexPrefix] != 1 {
		t.Fatalf("index scan count for %q = %d, want 1 (lists=%v)", indexPrefix, lists[indexPrefix], lists)
	}
	if gets[indexMetaKey] != 1 {
		t.Fatalf("index meta read count = %d, want 1 (gets=%v)", gets[indexMetaKey], gets)
	}
}

func TestStateVectorIndexListDocumentsIndependentRecords898(t *testing.T) {
	ctx := context.Background()
	index := NewStateVectorIndex(state.NewMemory(), "kb")
	meta := testIndexMeta()
	original := testIndexDoc("a", "hash-a", []float64{1, 0})
	original.Chunks[0].Metadata = map[string]string{"key": "value"}
	if err := index.PutDocument(ctx, meta, original); err != nil {
		t.Fatalf("PutDocument: %v", err)
	}
	docs, err := index.ListDocuments(ctx)
	if err != nil || len(docs) != 1 {
		t.Fatalf("ListDocuments = %d docs, %v", len(docs), err)
	}
	docs[0].Chunks[0].Vector[0] = 99
	docs[0].Chunks[0].Metadata["key"] = "mutated"
	docs[0].Chunks[0].ID = "changed"
	again, err := index.ListDocuments(ctx)
	if err != nil || len(again) != 1 {
		t.Fatalf("ListDocuments second = %d docs, %v", len(again), err)
	}
	if again[0].Chunks[0].Vector[0] != 1 || again[0].Chunks[0].Metadata["key"] != "value" || again[0].Chunks[0].ID != original.Chunks[0].ID {
		t.Fatalf("ListDocuments aliased mutable record: %+v", again[0].Chunks[0])
	}
	got, ok, err := index.GetDocument(ctx, "a")
	if err != nil || !ok || got.Chunks[0].Vector[0] != 1 || got.Chunks[0].Metadata["key"] != "value" {
		t.Fatalf("GetDocument after mutation = %+v, ok=%v, err=%v", got, ok, err)
	}
}

func benchHybridKnowledgeBase1000(b *testing.B) *KnowledgeBase {
	b.Helper()
	ctx := context.Background()
	cfg := DefaultKnowledgeConfig()
	cfg.Embedding.Provider = NewFakeEmbeddingProvider("bench-fake", 64)
	kb, err := NewKnowledgeBaseWithConfig(state.NewMemory(), "ai.kb.bench1000", cfg)
	if err != nil {
		b.Fatal(err)
	}
	topics := []string{"deployment", "permissions", "rate limits", "message history", "media cache", "plugins"}
	for i := range 1000 {
		text := fmt.Sprintf("This document covers %s with operational details, rollout checks and troubleshooting steps for component %d.",
			topics[i%len(topics)], i)
		if _, err := kb.Ingest(ctx, IngestRequest{
			ID:      fmt.Sprintf("doc-%03d", i),
			Title:   fmt.Sprintf("%s guide %d", topics[i%len(topics)], i),
			Format:  FormatText,
			Content: []byte(text),
		}); err != nil {
			b.Fatal(err)
		}
	}
	return kb
}

// BenchmarkKnowledgeQuery1000Docs 测量关键词 BM25 查询：单个 goroutine，
// 1000 篇预置文档，3 词查询 top-5，测量文档快照/解码、分词、打分与排序。
func BenchmarkKnowledgeQuery1000Docs(b *testing.B) {
	kb := benchKnowledgeBase(b, 1000)
	ctx := context.Background()
	query := strings.Join([]string{"deployment", "rollout", "troubleshooting"}, " ")
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := kb.Query(ctx, query, 5); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkKnowledgeHybridQuery1000Docs 测量混合检索查询：单个 goroutine，
// 1000 篇预置文档（fake 64 维嵌入），3 词查询 top-5，测量文档快照、查询嵌入、
// 向量索引扫描与 BM25+余弦合并成本。
func BenchmarkKnowledgeHybridQuery1000Docs(b *testing.B) {
	kb := benchHybridKnowledgeBase1000(b)
	ctx := context.Background()
	query := strings.Join([]string{"deployment", "rollout", "troubleshooting"}, " ")
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := kb.QueryWithOptions(ctx, QueryOptions{Text: query, Mode: RetrievalHybrid, Limit: 5}); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkKnowledgeList1000Docs 测量有界列表：单个 goroutine，1000 篇预置
// 文档，default limit=20，测量全量文档解码、过滤、排序与摘要构造。
func BenchmarkKnowledgeList1000Docs(b *testing.B) {
	kb := benchKnowledgeBase(b, 1000)
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := kb.List(ctx, ListOptions{Limit: 20}); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkKnowledgeStats1000Docs 测量混合索引知识库统计：单个 goroutine，
// 1000 篇预置文档及 fake 64 维向量索引，测量文档扫描、哈希计算、索引单次
// 扫描计数与 stale 校验。
func BenchmarkKnowledgeStats1000Docs(b *testing.B) {
	kb := benchHybridKnowledgeBase1000(b)
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := kb.Stats(ctx); err != nil {
			b.Fatal(err)
		}
	}
}
