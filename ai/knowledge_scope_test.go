package ai

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/state/filestore"
	"github.com/KomeiDiSanXian/remilia/v2/state/redisstore"
	"github.com/KomeiDiSanXian/remilia/v2/state/sqlitestore"
)

func scopeHitIDs(hits []Hit) []string {
	ids := make([]string, 0, len(hits))
	for _, hit := range hits {
		ids = append(ids, hit.Document.ID)
	}
	sort.Strings(ids)
	return ids
}

func scopeTestEventTime() time.Time {
	return time.Date(2026, 12, 20, 2, 0, 0, 0, time.UTC)
}

// TestKnowledgeScopeValidationNormalizationAndDefaults556 覆盖 #556：
// scope 校验/规范化/严格 JSON 解析、默认 public 兼容策略、schema 版本持久化、
// 摄入更新 scope 保留内容哈希与索引、legacy 记录读取与默认策略。
func TestKnowledgeScopeValidationNormalizationAndDefaults556(t *testing.T) {
	if got := DefaultKnowledgeConfig().Scope.DefaultVisibility; got != ScopeVisibilityPublic {
		t.Fatalf("default scope visibility = %q, want public", got)
	}

	normalized, err := NormalizeDocumentScope(DocumentScope{
		Visibility: ScopeVisibilityRestricted,
		Namespaces: []string{" ns2 ", "ns1", "ns1"},
		Chats:      []string{" g2", "g1 ", "g1"},
		Users:      []string{"u2", " u1"},
		Roles:      []string{"Admin", "admin", "MOD"},
	}, ScopeVisibilityPublic)
	if err != nil {
		t.Fatalf("NormalizeDocumentScope: %v", err)
	}
	if normalized.Visibility != ScopeVisibilityRestricted ||
		!slices.Equal(normalized.Namespaces, []string{"ns1", "ns2"}) ||
		!slices.Equal(normalized.Chats, []string{"g1", "g2"}) ||
		!slices.Equal(normalized.Users, []string{"u1", "u2"}) ||
		!slices.Equal(normalized.Roles, []string{"admin", "mod"}) {
		t.Fatalf("normalized scope = %+v", normalized)
	}
	if got := normalized.Format(); got != "restricted(namespaces=ns1,ns2;chats=g1,g2;users=u1,u2;roles=admin,mod)" {
		t.Fatalf("Format = %q", got)
	}
	if public, err := NormalizeDocumentScope(DocumentScope{}, ScopeVisibilityRestricted); err != nil || public.Visibility != ScopeVisibilityRestricted {
		t.Fatalf("empty scope with restricted policy = (%+v, %v)", public, err)
	}
	if public, err := NormalizeDocumentScope(DocumentScope{}, ""); err != nil || public.Visibility != ScopeVisibilityPublic {
		t.Fatalf("empty scope with empty default = (%+v, %v)", public, err)
	}
	if got := (DocumentScope{Visibility: ScopeVisibilityPublic}).Format(); got != "public" {
		t.Fatalf("public Format = %q", got)
	}

	tooMany := make([]string, maxScopeEntries+1)
	for i := range tooMany {
		tooMany[i] = fmt.Sprintf("chat-%02d", i)
	}
	invalidScopes := []struct {
		name  string
		scope DocumentScope
	}{
		{"unknown visibility", DocumentScope{Visibility: "secret"}},
		{"public with chat ACL", DocumentScope{Visibility: ScopeVisibilityPublic, Chats: []string{"g"}}},
		{"empty list item", DocumentScope{Visibility: ScopeVisibilityRestricted, Chats: []string{" "}}},
		{"control character", DocumentScope{Visibility: ScopeVisibilityRestricted, Users: []string{"u\n1"}}},
		{"invalid utf8", DocumentScope{Visibility: ScopeVisibilityRestricted, Users: []string{string([]byte{0xff, 0xfe})}}},
		{"too long", DocumentScope{Visibility: ScopeVisibilityRestricted, Roles: []string{strings.Repeat("r", maxScopeValueRunes+1)}}},
		{"too many entries", DocumentScope{Visibility: ScopeVisibilityRestricted, Chats: tooMany}},
	}
	for _, tc := range invalidScopes {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := NormalizeDocumentScope(tc.scope, ScopeVisibilityPublic); !errors.Is(err, ErrInvalidScope) {
				t.Fatalf("NormalizeDocumentScope error = %v, want ErrInvalidScope", err)
			}
		})
	}

	parsed, err := ParseDocumentScopeJSON([]byte(`{"visibility":"restricted","chats":["g1"],"roles":["Admin"]}`))
	if err != nil || parsed.Visibility != ScopeVisibilityRestricted || !slices.Equal(parsed.Chats, []string{"g1"}) {
		t.Fatalf("ParseDocumentScopeJSON = (%+v, %v)", parsed, err)
	}
	for _, raw := range []string{
		``,
		`[]`,
		`{"visibility":`,
		`{"visibility":"public","unknown":1}`,
		`{"visibility":1}`,
		`{"chats":"not-a-list"}`,
	} {
		if _, err := ParseDocumentScopeJSON([]byte(raw)); !errors.Is(err, ErrInvalidScope) {
			t.Fatalf("ParseDocumentScopeJSON(%q) error = %v, want ErrInvalidScope", raw, err)
		}
	}

	ctx := context.Background()
	base := state.NewMemory()
	kb, err := NewKnowledgeBaseWithConfig(base, "kb", KnowledgeConfig{})
	if err != nil {
		t.Fatalf("NewKnowledgeBaseWithConfig: %v", err)
	}
	kb.now = scopeTestEventTime
	doc, err := kb.Upsert(ctx, Document{ID: "default", Title: "Default", Text: "alpha default"})
	if err != nil {
		t.Fatalf("Upsert default: %v", err)
	}
	if doc.SchemaVersion != DocumentSchemaVersion || doc.Scope == nil || doc.Scope.Visibility != ScopeVisibilityPublic {
		t.Fatalf("default upsert metadata = %+v", doc)
	}
	raw, err := base.Get(ctx, "kb", "doc:default")
	if err != nil {
		t.Fatalf("read stored doc: %v", err)
	}
	var stored struct {
		SchemaVersion int            `json:"schema_version"`
		Scope         *DocumentScope `json:"scope"`
	}
	if err := jsonx.Unmarshal(raw, &stored); err != nil {
		t.Fatalf("decode stored doc: %v", err)
	}
	if stored.SchemaVersion != DocumentSchemaVersion || stored.Scope == nil || stored.Scope.Visibility != ScopeVisibilityPublic {
		t.Fatalf("stored schema/scope = %+v raw=%s", stored, raw)
	}
	if _, err := kb.Upsert(ctx, Document{ID: "bad", Title: "Bad", Text: "x", Scope: &DocumentScope{Visibility: "nope"}}); !errors.Is(err, ErrInvalidScope) {
		t.Fatalf("invalid Upsert error = %v, want ErrInvalidScope", err)
	}
	if count, err := kb.Count(ctx); err != nil || count != 1 {
		t.Fatalf("count after rejected scope = %d/%v, want 1", count, err)
	}

	first, err := kb.Ingest(ctx, IngestRequest{
		ID:       "scoped",
		Title:    "Scoped",
		Format:   FormatText,
		Content:  []byte("alpha beta gamma"),
		Metadata: map[string]string{"source": "docs/scoped.md"},
		Scope:    &DocumentScope{Visibility: ScopeVisibilityRestricted, Chats: []string{"g1"}},
	})
	if err != nil {
		t.Fatalf("Ingest scoped: %v", err)
	}
	if first.Document.SchemaVersion != DocumentSchemaVersion || first.Document.Scope == nil || !slices.Equal(first.Document.Scope.Chats, []string{"g1"}) {
		t.Fatalf("ingested scope = %+v", first.Document)
	}
	firstHash := first.Document.ContentHash
	firstUpdatedAt := first.Document.UpdatedAt
	replayed, err := kb.Ingest(ctx, IngestRequest{
		ID:       "scoped",
		Title:    "Scoped",
		Format:   FormatText,
		Content:  []byte("alpha beta gamma"),
		Scope:    &DocumentScope{Visibility: ScopeVisibilityRestricted, Chats: []string{"g2"}},
		Metadata: map[string]string{"source": "docs/scoped.md"},
	})
	if err != nil {
		t.Fatalf("Ingest scope update: %v", err)
	}
	if replayed.Unchanged || !replayed.Updated || replayed.Created {
		t.Fatalf("scope update result = %+v", replayed)
	}
	if replayed.Document.ContentHash != firstHash || !replayed.Document.UpdatedAt.Equal(firstUpdatedAt) {
		t.Fatalf("scope update mutated content metadata: %+v want hash=%s updated=%s", replayed.Document, firstHash, firstUpdatedAt)
	}
	if replayed.Document.Scope == nil || !slices.Equal(replayed.Document.Scope.Chats, []string{"g2"}) {
		t.Fatalf("scope update scope = %+v", replayed.Document.Scope)
	}
	unchanged, err := kb.Ingest(ctx, IngestRequest{
		ID:       "scoped",
		Title:    "Scoped",
		Format:   FormatText,
		Content:  []byte("alpha beta gamma"),
		Metadata: map[string]string{"source": "docs/scoped.md"},
		Scope:    &DocumentScope{Visibility: ScopeVisibilityRestricted, Chats: []string{"g2"}},
	})
	if err != nil || !unchanged.Unchanged {
		t.Fatalf("repeat ingest after scope update = (%+v, %v), want unchanged", unchanged, err)
	}
	if _, err := kb.Ingest(ctx, IngestRequest{
		ID:      "bad-scope",
		Title:   "Bad",
		Format:  FormatText,
		Content: []byte("x"),
		Scope:   &DocumentScope{Visibility: ScopeVisibilityPublic, Users: []string{"u"}},
	}); !errors.Is(err, ErrInvalidScope) {
		t.Fatalf("invalid Ingest scope error = %v, want ErrInvalidScope", err)
	}
	jsonScoped, err := kb.Ingest(ctx, IngestRequest{
		Format:  FormatJSON,
		Content: []byte(`{"id":"json-scoped","title":"JSON","text":"json alpha","scope":{"visibility":"restricted","users":["vip"]}}`),
	})
	if err != nil {
		t.Fatalf("Ingest JSON scope: %v", err)
	}
	if jsonScoped.Document.Scope == nil || !slices.Equal(jsonScoped.Document.Scope.Users, []string{"vip"}) {
		t.Fatalf("JSON doc scope = %+v", jsonScoped.Document.Scope)
	}
	if _, err := kb.Ingest(ctx, IngestRequest{
		Format:  FormatJSON,
		Content: []byte(`{"id":"json-bad","title":"JSON","text":"x","scope":{"visibility":"public","chats":["g"]}}`),
	}); !errors.Is(err, ErrInvalidScope) {
		t.Fatalf("JSON invalid scope error = %v, want ErrInvalidScope", err)
	}

	// 旧记录（无 schema_version/scope）保持可读，默认 public 兼容；restricted
	// 策略下同一旧记录默认不可见。
	legacyRaw := []byte(`{"schema_version":1,"id":"legacy","title":"Legacy","text":"legacyonly old","metadata":{"source":"old.md"}}`)
	if err := base.Put(ctx, "kb", "doc:legacy", legacyRaw); err != nil {
		t.Fatalf("put legacy: %v", err)
	}
	legacy, err := kb.Get(ctx, "legacy")
	if err != nil {
		t.Fatalf("Get legacy: %v", err)
	}
	if legacy.SchemaVersion != 1 || legacy.Scope != nil || kb.EffectiveScope(legacy).Visibility != ScopeVisibilityPublic {
		t.Fatalf("legacy metadata = %+v effective=%+v", legacy, kb.EffectiveScope(legacy))
	}
	hits, err := kb.QueryWithOptions(ctx, QueryOptions{Text: "legacyonly", Mode: RetrievalKeyword})
	if err != nil || len(hits) != 1 || hits[0].Document.ID != "legacy" {
		t.Fatalf("legacy query = %+v/%v", hits, err)
	}
	legacyCitation := hits[0].Citation
	if legacyCitation.DocumentID != "legacy" || legacyCitation.Source != "old.md" ||
		legacyCitation.Namespace != "kb" || legacyCitation.Scope.Visibility != ScopeVisibilityPublic ||
		legacyCitation.Score != hits[0].Score {
		t.Fatalf("legacy citation = %+v", legacyCitation)
	}
	if trace := legacyCitation.Trace(); !strings.Contains(trace, "document_id=legacy") ||
		!strings.Contains(trace, "source=old.md") || !strings.Contains(trace, "namespace=kb") ||
		!strings.Contains(trace, "scope=public") || !strings.Contains(trace, "score=") {
		t.Fatalf("citation trace = %q", trace)
	}

	restrictedKB, err := NewKnowledgeBaseWithConfig(base, "kb", KnowledgeConfig{
		Scope: ScopePolicy{DefaultVisibility: ScopeVisibilityRestricted},
	})
	if err != nil {
		t.Fatalf("restricted policy KB: %v", err)
	}
	if got := restrictedKB.EffectiveScope(legacy).Visibility; got != ScopeVisibilityRestricted {
		t.Fatalf("legacy effective scope under restricted policy = %q", got)
	}
	if hits, err := restrictedKB.QueryWithOptions(ctx, QueryOptions{Text: "legacyonly", Mode: RetrievalKeyword}); err != nil || len(hits) != 0 {
		t.Fatalf("restricted policy legacy query = %+v/%v, want hidden", hits, err)
	}
	publicDoc, err := restrictedKB.Upsert(ctx, Document{ID: "explicit-public", Title: "Public", Text: "legacyonly public", Scope: &DocumentScope{Visibility: ScopeVisibilityPublic}})
	if err != nil || publicDoc.Scope == nil || publicDoc.Scope.Visibility != ScopeVisibilityPublic {
		t.Fatalf("explicit public under restricted policy = (%+v, %v)", publicDoc, err)
	}
	if hits, err := restrictedKB.QueryWithOptions(ctx, QueryOptions{Text: "legacyonly", Mode: RetrievalKeyword}); err != nil || len(hits) != 1 || hits[0].Document.ID != "explicit-public" {
		t.Fatalf("restricted policy explicit public query = %+v/%v", hits, err)
	}
	if _, err := NewKnowledgeBaseWithConfig(base, "kb", KnowledgeConfig{Scope: ScopePolicy{DefaultVisibility: "invalid"}}); !errors.Is(err, ErrInvalidScope) {
		t.Fatalf("invalid policy visibility error = %v, want ErrInvalidScope", err)
	}
}

// TestKnowledgeScopeIsolationAcrossCallersAndRetrievalModes556 覆盖 #556：
// chat/user/role/namespace/AND 组合 ACL 隔离、public/legacy 兼容、keyword/hybrid
// 与嵌入失败回退、citation 元数据、隐藏结果不泄漏存在性、scoped/denied 指标。
func TestKnowledgeScopeIsolationAcrossCallersAndRetrievalModes556(t *testing.T) {
	ctx := context.Background()
	store := state.NewMemory()
	provider := newSwitchEmbeddingProvider(16)
	kb := newHybridKB(t, store, provider, EmbeddingOnErrorFail)
	kb.now = scopeTestEventTime
	cfg := func(scopeVisibility string, lists map[string][]string) *DocumentScope {
		scope := DocumentScope{Visibility: ScopeVisibility(scopeVisibility)}
		if lists != nil {
			scope.Namespaces = lists["namespaces"]
			scope.Chats = lists["chats"]
			scope.Users = lists["users"]
			scope.Roles = lists["roles"]
		}
		return &scope
	}
	ingest := func(id, text string, scope *DocumentScope) {
		t.Helper()
		_, err := kb.Ingest(ctx, IngestRequest{
			ID:       id,
			Title:    strings.ToUpper(id),
			Format:   FormatText,
			Content:  []byte(text),
			Metadata: map[string]string{"source": "docs/" + id + ".md"},
			Scope:    scope,
		})
		if err != nil {
			t.Fatalf("Ingest %s: %v", id, err)
		}
	}
	ingest("public", "alpha public shared", cfg("public", nil))
	if err := store.Put(ctx, "kb", "doc:legacy", []byte(`{"schema_version":1,"id":"legacy","title":"LEGACY","text":"alpha legacy shared","metadata":{"source":"docs/legacy.md"}}`)); err != nil {
		t.Fatalf("put legacy: %v", err)
	}
	ingest("chat", "alpha chatonlyterm chatsecret", cfg("restricted", map[string][]string{"chats": {"chat-a"}}))
	ingest("user", "alpha useronlyterm usersecret", cfg("restricted", map[string][]string{"users": {"vip"}}))
	ingest("role", "alpha roleonlyterm rolesecret", cfg("restricted", map[string][]string{"roles": {"Admin"}}))
	ingest("namespace", "alpha nsonlyterm nssecret", cfg("restricted", map[string][]string{"namespaces": {"ops"}}))
	ingest("combo", "alpha comboterm combosecret", cfg("restricted", map[string][]string{
		"chats": {"chat-a"}, "users": {"vip"}, "roles": {"admin"},
	}))
	ingest("empty", "alpha emptyterm emptysecret", cfg("restricted", nil))

	cases := []struct {
		name string
		ctx  *ScopeContext
		want []string
	}{
		{"nil context", nil, []string{"legacy", "public"}},
		{"empty context", &ScopeContext{}, []string{"legacy", "public"}},
		{"chat-a member", &ScopeContext{ChatID: "chat-a", UserID: "u1", Roles: []string{"member"}, Namespaces: []string{"ai.kb", "t/p/a"}}, []string{"chat", "legacy", "public"}},
		{"vip user", &ScopeContext{ChatID: "chat-b", UserID: "vip", Roles: []string{"member"}}, []string{"legacy", "public", "user"}},
		{"group admin", &ScopeContext{ChatID: "chat-b", UserID: "u2", Roles: []string{"ADMIN"}}, []string{"legacy", "public", "role"}},
		{"ops namespace", &ScopeContext{ChatID: "chat-b", UserID: "u3", Roles: []string{"member"}, Namespaces: []string{"ops"}}, []string{"legacy", "namespace", "public"}},
		{"combined AND", &ScopeContext{ChatID: "chat-a", UserID: "vip", Roles: []string{"admin"}}, []string{"chat", "combo", "legacy", "public", "role", "user"}},
	}
	modes := []RetrievalMode{RetrievalKeyword, RetrievalHybrid, RetrievalAuto}
	beforeStats, err := kb.Stats(ctx)
	if err != nil {
		t.Fatalf("Stats before: %v", err)
	}
	for _, mode := range modes {
		for _, tc := range cases {
			t.Run(string(mode)+"/"+tc.name, func(t *testing.T) {
				hits, err := kb.QueryWithOptions(ctx, QueryOptions{Text: "alpha", Limit: 20, Mode: mode, Scope: tc.ctx})
				if err != nil {
					t.Fatalf("QueryWithOptions: %v", err)
				}
				if ids := scopeHitIDs(hits); !slices.Equal(ids, tc.want) {
					t.Fatalf("visible IDs = %v, want %v", ids, tc.want)
				}
				for _, hit := range hits {
					if hit.Citation.DocumentID != hit.Document.ID ||
						hit.Citation.Source != hit.Document.Metadata["source"] ||
						hit.Citation.Namespace != "kb" ||
						hit.Citation.Score != hit.Score {
						t.Fatalf("hit citation = %+v hit=%+v", hit.Citation, hit)
					}
					if !scopeAllows(hit.Citation.Scope, tc.ctx) {
						t.Fatalf("returned document %s violates caller scope: %+v", hit.Document.ID, hit.Citation.Scope)
					}
					if hit.Citation.Scope.Visibility == ScopeVisibilityPublic {
						if len(hit.Citation.Scope.Chats)+len(hit.Citation.Scope.Users)+len(hit.Citation.Scope.Roles)+len(hit.Citation.Scope.Namespaces) != 0 {
							t.Fatalf("public citation has ACL entries: %+v", hit.Citation.Scope)
						}
					}
					if !strings.Contains(hit.Citation.Trace(), "document_id="+hit.Document.ID) {
						t.Fatalf("citation trace missing id: %q", hit.Citation.Trace())
					}
				}
			})
		}
	}

	// 隐藏文档与不存在查询的返回形状一致（无存在性泄漏）。
	chatBCaller := &ScopeContext{ChatID: "chat-b", UserID: "u1", Roles: []string{"member"}}
	hiddenHits, err := kb.QueryWithOptions(ctx, QueryOptions{Text: "chatonlyterm", Mode: RetrievalKeyword, Scope: chatBCaller})
	if err != nil || len(hiddenHits) != 0 {
		t.Fatalf("hidden-only query visible to chat-b = %+v/%v", hiddenHits, err)
	}
	emptyHits, err := kb.QueryWithOptions(ctx, QueryOptions{Text: "doesnotexistterm", Mode: RetrievalKeyword, Scope: chatBCaller})
	if err != nil || len(emptyHits) != 0 {
		t.Fatalf("absent-term query = %+v/%v", emptyHits, err)
	}
	if len(hiddenHits) != len(emptyHits) || (hiddenHits == nil) != (emptyHits == nil) {
		t.Fatalf("hidden and absent query results differ: hidden=%+v nonexistent=%+v", hiddenHits, emptyHits)
	}
	chatAHits, err := kb.QueryWithOptions(ctx, QueryOptions{
		Text: "chatonlyterm", Mode: RetrievalKeyword,
		Scope: &ScopeContext{ChatID: "chat-a", UserID: "u1", Roles: []string{"member"}},
	})
	if err != nil || len(chatAHits) != 1 || chatAHits[0].Document.ID != "chat" ||
		chatAHits[0].Citation.Scope.Format() != "restricted(chats=chat-a)" {
		t.Fatalf("authorized chat query = %+v/%v", chatAHits, err)
	}
	// 未显式传 Scope 的直接 Query 仍兼容 public/legacy，但 hidden restricted 不泄漏。
	if hits, err := kb.Query(ctx, "alpha", 20); err != nil || !slices.Equal(scopeHitIDs(hits), []string{"legacy", "public"}) {
		t.Fatalf("unscoped Query = %v/%v, want public+legacy", scopeHitIDs(hits), err)
	}

	// 嵌入失败回退关键词仍严格应用 scope；恢复后可回到 hybrid。
	provider.setFail(errors.New("embedding outage"))
	fallbackHits, err := kb.QueryWithOptions(ctx, QueryOptions{
		Text: "alpha", Limit: 20, Mode: RetrievalHybrid,
		Scope: &ScopeContext{ChatID: "chat-a", UserID: "u1", Roles: []string{"member"}},
	})
	if err != nil || len(fallbackHits) == 0 {
		t.Fatalf("fallback query = %+v/%v", fallbackHits, err)
	}
	if ids := scopeHitIDs(fallbackHits); !slices.Equal(ids, []string{"chat", "legacy", "public"}) {
		t.Fatalf("fallback visible IDs = %v", ids)
	}
	for _, hit := range fallbackHits {
		if !hit.Fallback || hit.RetrievalMode != "keyword" {
			t.Fatalf("fallback hit = %+v, want keyword fallback", hit)
		}
	}
	provider.setFail(nil)
	afterStats, err := kb.Stats(ctx)
	if err != nil {
		t.Fatalf("Stats after: %v", err)
	}
	if afterStats.ScopedQueries <= beforeStats.ScopedQueries {
		t.Fatalf("scoped queries metric did not increase: before=%d after=%d", beforeStats.ScopedQueries, afterStats.ScopedQueries)
	}
	if afterStats.ScopeDenied <= beforeStats.ScopeDenied {
		t.Fatalf("scope denied metric did not increase: before=%d after=%d", beforeStats.ScopeDenied, afterStats.ScopeDenied)
	}

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := kb.QueryWithOptions(canceled, QueryOptions{Text: "alpha", Scope: chatBCaller}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled query error = %v, want context.Canceled", err)
	}
}

// TestKnowledgeScopeCorruptLegacyFaultAndMigrationPartial556 覆盖 #556：
// 损坏/非法 scope/future schema 隔离且不影响其他文档；存储故障 fail closed；
// 迁移 dry-run/limit/幂等/中断重跑与损坏记录跳过。
func TestKnowledgeScopeCorruptLegacyFaultAndMigrationPartial556(t *testing.T) {
	ctx := context.Background()
	base := state.NewMemory()
	kb := NewKnowledgeBase(base, "kb")
	kb.now = scopeTestEventTime
	if _, err := kb.Ingest(ctx, IngestRequest{ID: "good", Title: "Good", Format: FormatText, Content: []byte("alpha good")}); err != nil {
		t.Fatalf("ingest good: %v", err)
	}
	if _, err := kb.Ingest(ctx, IngestRequest{
		ID: "scoped-good", Title: "ScopedGood", Format: FormatText, Content: []byte("alpha scoped"),
		Scope: &DocumentScope{Visibility: ScopeVisibilityRestricted, Chats: []string{"chat-a"}},
	}); err != nil {
		t.Fatalf("ingest scoped-good: %v", err)
	}
	putRaw := func(key string, raw []byte) {
		t.Helper()
		if err := base.Put(ctx, "kb", key, raw); err != nil {
			t.Fatalf("put %s: %v", key, err)
		}
	}
	putRaw("doc:corrupt", []byte(`{not-json`))
	putRaw("doc:legacy", []byte(`{"schema_version":1,"id":"legacy","title":"Legacy","text":"alpha legacy","metadata":{"source":"old.md"}}`))
	badScopeRaw, err := jsonx.Marshal(Document{ID: "bad-scope", Title: "Bad", Text: "alpha bad", SchemaVersion: DocumentSchemaVersion, Scope: &DocumentScope{Visibility: "weird"}})
	if err != nil {
		t.Fatalf("marshal bad-scope: %v", err)
	}
	putRaw("doc:bad-scope", badScopeRaw)
	publicACLRaw, err := jsonx.Marshal(Document{ID: "public-acl", Title: "BadACL", Text: "alpha badacl", SchemaVersion: DocumentSchemaVersion, Scope: &DocumentScope{Visibility: ScopeVisibilityPublic, Chats: []string{"g"}}})
	if err != nil {
		t.Fatalf("marshal public-acl: %v", err)
	}
	putRaw("doc:public-acl", publicACLRaw)
	futureRaw, err := jsonx.Marshal(Document{ID: "future", Title: "Future", Text: "alpha future", SchemaVersion: DocumentSchemaVersion + 1})
	if err != nil {
		t.Fatalf("marshal future: %v", err)
	}
	putRaw("doc:future", futureRaw)

	if count, err := kb.Count(ctx); err != nil || count != 3 {
		t.Fatalf("Count with corrupt docs = %d/%v, want 3 valid", count, err)
	}
	list, err := kb.List(ctx, ListOptions{Limit: 10})
	if err != nil || list.Total != 3 {
		t.Fatalf("List with corrupt docs = %+v/%v", list, err)
	}
	for _, doc := range list.Documents {
		if doc.ID == "corrupt" || doc.ID == "bad-scope" || doc.ID == "public-acl" || doc.ID == "future" {
			t.Fatalf("invalid document leaked in List: %+v", doc)
		}
	}
	if _, err := kb.QueryWithOptions(ctx, QueryOptions{Text: "alpha", Limit: 20}); err != nil {
		t.Fatalf("Query with corrupt docs: %v", err)
	}
	if hits, err := kb.QueryWithOptions(ctx, QueryOptions{
		Text: "alpha", Limit: 20,
		Scope: &ScopeContext{ChatID: "chat-a", UserID: "u", Roles: []string{"member"}},
	}); err != nil || !slices.Equal(scopeHitIDs(hits), []string{"good", "legacy", "scoped-good"}) {
		t.Fatalf("scoped query with corrupt docs = %v/%v", scopeHitIDs(hits), err)
	}
	if _, err := kb.Get(ctx, "corrupt"); err == nil || !strings.Contains(err.Error(), "decode knowledgebase document") {
		t.Fatalf("Get corrupt error = %v", err)
	}
	if _, err := kb.Get(ctx, "bad-scope"); !errors.Is(err, ErrInvalidScope) {
		t.Fatalf("Get bad-scope error = %v, want ErrInvalidScope", err)
	}
	if _, err := kb.Get(ctx, "public-acl"); !errors.Is(err, ErrInvalidScope) {
		t.Fatalf("Get public-acl error = %v, want ErrInvalidScope", err)
	}
	if _, err := kb.Get(ctx, "future"); !errors.Is(err, ErrDocumentSchemaIncompatible) {
		t.Fatalf("Get future error = %v, want ErrDocumentSchemaIncompatible", err)
	}

	// 损坏元数据隔离：迁移跳过损坏记录，其他记录迁移成功；重复执行幂等。
	dry, err := kb.MigrateScopes(ctx, ScopeMigrationOptions{DryRun: true})
	if err != nil {
		t.Fatalf("MigrateScopes dry-run: %v", err)
	}
	if dry.Scanned != 7 || dry.Migrated != 1 || dry.Unchanged != 2 || dry.Skipped != 4 || dry.Remaining != 0 ||
		!slices.Equal(dry.IDs, []string{"legacy"}) || !dry.DryRun {
		t.Fatalf("dry-run migration = %+v", dry)
	}
	legacyBefore, err := base.Get(ctx, "kb", "doc:legacy")
	if err != nil || legacyBefore == nil {
		t.Fatalf("read legacy before migration: %v", err)
	}
	migrated, err := kb.MigrateScopes(ctx, ScopeMigrationOptions{})
	if err != nil {
		t.Fatalf("MigrateScopes: %v", err)
	}
	if migrated.Scanned != 7 || migrated.Migrated != 1 || migrated.Unchanged != 2 || migrated.Skipped != 4 ||
		migrated.Remaining != 0 || !slices.Equal(migrated.IDs, []string{"legacy"}) {
		t.Fatalf("migration = %+v", migrated)
	}
	legacyDoc, err := kb.Get(ctx, "legacy")
	if err != nil || legacyDoc.SchemaVersion != DocumentSchemaVersion || legacyDoc.Scope == nil ||
		legacyDoc.Scope.Visibility != ScopeVisibilityPublic {
		t.Fatalf("migrated legacy = %+v/%v", legacyDoc, err)
	}
	legacyAfter, _ := base.Get(ctx, "kb", "doc:legacy")
	if string(legacyAfter) == string(legacyBefore) {
		t.Fatal("legacy raw record unchanged after actual migration")
	}
	again, err := kb.MigrateScopes(ctx, ScopeMigrationOptions{})
	if err != nil || again.Migrated != 0 || again.Unchanged != 3 || again.Skipped != 4 {
		t.Fatalf("second migration = %+v/%v", again, err)
	}
	// 损坏记录内容保持原样（未被静默删除/覆盖）。
	for _, key := range []string{"doc:corrupt", "doc:bad-scope", "doc:public-acl", "doc:future"} {
		if _, err := base.Get(ctx, "kb", key); err != nil {
			t.Fatalf("corrupt record %s removed: %v", key, err)
		}
	}

	// 存储故障 fail closed：读写/列表失败返回错误且不改变旧状态。
	backendErr := errors.New("scope backend failure")
	base2 := state.NewMemory()
	if _, err := NewKnowledgeBase(base2, "kb").Upsert(ctx, Document{ID: "stable", Title: "Stable", Text: "alpha stable"}); err != nil {
		t.Fatalf("seed stable: %v", err)
	}
	legacyFaultRaw, err := jsonx.Marshal(Document{ID: "legacy-fault", Title: "LegacyFault", Text: "alpha legacy fault", SchemaVersion: 1})
	if err != nil {
		t.Fatalf("marshal legacy fault: %v", err)
	}
	if err := base2.Put(ctx, "kb", "doc:legacy-fault", legacyFaultRaw); err != nil {
		t.Fatalf("put legacy fault: %v", err)
	}
	stableBefore, err := base2.Get(ctx, "kb", "doc:stable")
	if err != nil {
		t.Fatalf("read stable: %v", err)
	}
	faulty := &knowledgeFaultStore{Store: base2}
	faultKB := NewKnowledgeBase(faulty, "kb")
	faulty.getErr = backendErr
	if _, err := faultKB.SetDocumentScope(ctx, "stable", DocumentScope{Visibility: ScopeVisibilityRestricted, Chats: []string{"g"}}); !errors.Is(err, backendErr) {
		t.Fatalf("SetDocumentScope read failure = %v, want backend error", err)
	}
	if _, err := faultKB.DeleteDocumentScope(ctx, "stable"); !errors.Is(err, backendErr) {
		t.Fatalf("DeleteDocumentScope read failure = %v, want backend error", err)
	}
	faulty.getErr = nil
	faulty.putErr = backendErr
	if _, err := faultKB.SetDocumentScope(ctx, "stable", DocumentScope{Visibility: ScopeVisibilityRestricted, Chats: []string{"g"}}); !errors.Is(err, backendErr) {
		t.Fatalf("SetDocumentScope write failure = %v, want backend error", err)
	}
	stableAfter, _ := base2.Get(ctx, "kb", "doc:stable")
	if string(stableAfter) != string(stableBefore) {
		t.Fatal("failed SetDocumentScope mutated stored record")
	}
	if _, err := faultKB.MigrateScopes(ctx, ScopeMigrationOptions{}); !errors.Is(err, backendErr) {
		t.Fatalf("MigrateScopes write failure = %v, want backend error", err)
	}
	faulty.putErr = nil
	faulty.lsErr = backendErr
	if _, err := faultKB.QueryWithOptions(ctx, QueryOptions{Text: "alpha", Scope: &ScopeContext{ChatID: "g"}}); !errors.Is(err, backendErr) {
		t.Fatalf("Query list failure = %v, want backend error", err)
	}
	if _, err := faultKB.MigrateScopes(ctx, ScopeMigrationOptions{}); !errors.Is(err, backendErr) {
		t.Fatalf("MigrateScopes list failure = %v, want backend error", err)
	}
	faulty.lsErr = nil

	// 迁移中途失败（第二篇写入失败）：返回错误，已写部分保留；重跑幂等完成。
	base3 := state.NewMemory()
	for _, id := range []string{"a", "b"} {
		legacyRaw, marshalErr := jsonx.Marshal(Document{ID: id, Title: id, Text: "alpha " + id, SchemaVersion: 1})
		if marshalErr != nil {
			t.Fatalf("marshal legacy %s: %v", id, marshalErr)
		}
		if err := base3.Put(ctx, "kb", "doc:"+id, legacyRaw); err != nil {
			t.Fatalf("put legacy %s: %v", id, err)
		}
	}
	var mu sync.Mutex
	putCalls := 0
	hook := &atomicHookPutStore{Store: base3, beforePut: func(call int, _, _ string) error {
		mu.Lock()
		defer mu.Unlock()
		putCalls++
		if putCalls == 2 {
			return backendErr
		}
		return nil
	}}
	partialKB := NewKnowledgeBase(hook, "kb")
	partial, err := partialKB.MigrateScopes(ctx, ScopeMigrationOptions{})
	if !errors.Is(err, backendErr) {
		t.Fatalf("partial migration error = %v, want backend error", err)
	}
	if partial.Migrated != 1 || !slices.Equal(partial.IDs, []string{"a"}) {
		t.Fatalf("partial migration result = %+v", partial)
	}
	hook.beforePut = nil
	rerun, err := partialKB.MigrateScopes(ctx, ScopeMigrationOptions{})
	if err != nil || rerun.Migrated != 1 || rerun.Unchanged != 1 || !slices.Equal(rerun.IDs, []string{"b"}) {
		t.Fatalf("rerun migration = %+v/%v", rerun, err)
	}
	third, err := partialKB.MigrateScopes(ctx, ScopeMigrationOptions{})
	if err != nil || third.Migrated != 0 || third.Unchanged != 2 {
		t.Fatalf("third migration = %+v/%v", third, err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := partialKB.MigrateScopes(canceled, ScopeMigrationOptions{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled migration error = %v, want context.Canceled", err)
	}
}

// TestKnowledgeScopeAdminUpdateDeleteAndMigrationPolicy556 覆盖 #556：
// 管理员 API 更新/删除 scope 的校验/幂等/取消、public 与 restricted 默认策略、
// 迁移 dry-run/limit/显式覆盖可见性。
func TestKnowledgeScopeAdminUpdateDeleteAndMigrationPolicy556(t *testing.T) {
	ctx := context.Background()
	base := state.NewMemory()
	for _, id := range []string{"a", "b"} {
		raw, err := jsonx.Marshal(Document{ID: id, Title: id, Text: "alpha " + id, SchemaVersion: 1})
		if err != nil {
			t.Fatalf("marshal legacy %s: %v", id, err)
		}
		if err := base.Put(ctx, "kb", "doc:"+id, raw); err != nil {
			t.Fatalf("put legacy %s: %v", id, err)
		}
	}
	kb := NewKnowledgeBase(base, "kb")
	dry, err := kb.MigrateScopes(ctx, ScopeMigrationOptions{Limit: 1, DryRun: true})
	if err != nil || dry.Migrated != 1 || dry.Remaining != 1 || !slices.Equal(dry.IDs, []string{"a"}) {
		t.Fatalf("limited dry-run = %+v/%v", dry, err)
	}
	rawA, _ := base.Get(ctx, "kb", "doc:a")
	var decodedA Document
	if err := jsonx.Unmarshal(rawA, &decodedA); err != nil || decodedA.SchemaVersion != 1 {
		t.Fatalf("dry-run mutated doc a: %+v/%v", decodedA, err)
	}
	first, err := kb.MigrateScopes(ctx, ScopeMigrationOptions{Limit: 1})
	if err != nil || first.Migrated != 1 || first.Remaining != 1 || !slices.Equal(first.IDs, []string{"a"}) {
		t.Fatalf("first limited migration = %+v/%v", first, err)
	}
	second, err := kb.MigrateScopes(ctx, ScopeMigrationOptions{Limit: 1})
	if err != nil || second.Migrated != 1 || second.Remaining != 0 || second.Unchanged != 1 || !slices.Equal(second.IDs, []string{"b"}) {
		t.Fatalf("second limited migration = %+v/%v", second, err)
	}
	if all, err := kb.MigrateScopes(ctx, ScopeMigrationOptions{}); err != nil || all.Migrated != 0 || all.Unchanged != 2 {
		t.Fatalf("idempotent migration = %+v/%v", all, err)
	}

	// SetDocumentScope/DeleteDocumentScope 语义与校验。
	updated, err := kb.SetDocumentScope(ctx, "a", DocumentScope{Visibility: ScopeVisibilityRestricted, Chats: []string{"chat-a"}})
	if err != nil || updated.Scope == nil || updated.Scope.Format() != "restricted(chats=chat-a)" {
		t.Fatalf("SetDocumentScope = (%+v, %v)", updated, err)
	}
	if hits, err := kb.QueryWithOptions(ctx, QueryOptions{Text: "alpha", Scope: &ScopeContext{ChatID: "chat-b", UserID: "u"}}); err != nil || !slices.Equal(scopeHitIDs(hits), []string{"b"}) {
		t.Fatalf("query after re-scope chat-b = %v/%v", scopeHitIDs(hits), err)
	}
	if hits, err := kb.QueryWithOptions(ctx, QueryOptions{Text: "alpha", Scope: &ScopeContext{ChatID: "chat-a", UserID: "u"}}); err != nil || !slices.Equal(scopeHitIDs(hits), []string{"a", "b"}) {
		t.Fatalf("query after re-scope chat-a = %v/%v", scopeHitIDs(hits), err)
	}
	beforeInvalid, _ := base.Get(ctx, "kb", "doc:a")
	if _, err := kb.SetDocumentScope(ctx, "a", DocumentScope{Visibility: ScopeVisibilityPublic, Chats: []string{"chat-a"}}); !errors.Is(err, ErrInvalidScope) {
		t.Fatalf("invalid SetDocumentScope error = %v, want ErrInvalidScope", err)
	}
	afterInvalid, _ := base.Get(ctx, "kb", "doc:a")
	if string(afterInvalid) != string(beforeInvalid) {
		t.Fatal("invalid SetDocumentScope mutated document")
	}
	if _, err := kb.SetDocumentScope(ctx, "missing", DocumentScope{Visibility: ScopeVisibilityPublic}); !errors.Is(err, ErrDocumentNotFound) {
		t.Fatalf("missing SetDocumentScope error = %v, want ErrDocumentNotFound", err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := kb.SetDocumentScope(canceled, "a", DocumentScope{Visibility: ScopeVisibilityPublic}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled SetDocumentScope error = %v, want context.Canceled", err)
	}
	againUpdated, err := kb.SetDocumentScope(ctx, "a", DocumentScope{Visibility: ScopeVisibilityRestricted, Chats: []string{"chat-a"}})
	if err != nil || againUpdated.Scope.Format() != "restricted(chats=chat-a)" {
		t.Fatalf("idempotent SetDocumentScope = (%+v, %v)", againUpdated, err)
	}
	deleted, err := kb.DeleteDocumentScope(ctx, "a")
	if err != nil || deleted.Scope != nil || deleted.SchemaVersion != DocumentSchemaVersion {
		t.Fatalf("DeleteDocumentScope = (%+v, %v)", deleted, err)
	}
	rawDeleted, _ := base.Get(ctx, "kb", "doc:a")
	deletedAgain, err := kb.DeleteDocumentScope(ctx, "a")
	if err != nil || deletedAgain.Scope != nil {
		t.Fatalf("idempotent DeleteDocumentScope = (%+v, %v)", deletedAgain, err)
	}
	rawDeletedAgain, _ := base.Get(ctx, "kb", "doc:a")
	if string(rawDeleted) != string(rawDeletedAgain) {
		t.Fatal("idempotent DeleteDocumentScope rewrote record")
	}
	if hits, err := kb.QueryWithOptions(ctx, QueryOptions{Text: "alpha", Scope: &ScopeContext{ChatID: "chat-b", UserID: "u"}}); err != nil || !slices.Equal(scopeHitIDs(hits), []string{"a", "b"}) {
		t.Fatalf("query after scope delete = %v/%v", scopeHitIDs(hits), err)
	}
	if _, err := kb.DeleteDocumentScope(ctx, "missing"); !errors.Is(err, ErrDocumentNotFound) {
		t.Fatalf("missing DeleteDocumentScope error = %v, want ErrDocumentNotFound", err)
	}

	// restricted 默认策略：legacy 默认隐藏；迁移补写 restricted 空 ACL；显式
	// public scope 可恢复可见；删除 scope 回到 restricted；迁移显式覆盖 public。
	baseRestricted := state.NewMemory()
	rawLegacy, _ := jsonx.Marshal(Document{ID: "legacy", Title: "Legacy", Text: "alpha legacy", SchemaVersion: 1})
	if err := baseRestricted.Put(ctx, "kb", "doc:legacy", rawLegacy); err != nil {
		t.Fatalf("put restricted legacy: %v", err)
	}
	restrictedKB, err := NewKnowledgeBaseWithConfig(baseRestricted, "kb", KnowledgeConfig{
		Scope: ScopePolicy{DefaultVisibility: ScopeVisibilityRestricted},
	})
	if err != nil {
		t.Fatalf("restricted KB: %v", err)
	}
	if hits, err := restrictedKB.QueryWithOptions(ctx, QueryOptions{Text: "alpha", Scope: &ScopeContext{ChatID: "chat-a", UserID: "u"}}); err != nil || len(hits) != 0 {
		t.Fatalf("legacy under restricted policy visible = %+v/%v", hits, err)
	}
	migratedRestricted, err := restrictedKB.MigrateScopes(ctx, ScopeMigrationOptions{})
	if err != nil || migratedRestricted.Migrated != 1 {
		t.Fatalf("restricted migration = %+v/%v", migratedRestricted, err)
	}
	migratedDoc, err := restrictedKB.Get(ctx, "legacy")
	if err != nil || migratedDoc.Scope == nil || migratedDoc.Scope.Visibility != ScopeVisibilityRestricted {
		t.Fatalf("migrated restricted legacy = %+v/%v", migratedDoc, err)
	}
	if hits, err := restrictedKB.QueryWithOptions(ctx, QueryOptions{Text: "alpha", Scope: &ScopeContext{ChatID: "chat-a", UserID: "u"}}); err != nil || len(hits) != 0 {
		t.Fatalf("restricted empty ACL visible = %+v/%v", hits, err)
	}
	if _, err := restrictedKB.SetDocumentScope(ctx, "legacy", DocumentScope{Visibility: ScopeVisibilityPublic}); err != nil {
		t.Fatalf("set legacy public: %v", err)
	}
	if hits, err := restrictedKB.QueryWithOptions(ctx, QueryOptions{Text: "alpha", Scope: &ScopeContext{ChatID: "chat-a", UserID: "u"}}); err != nil || len(hits) != 1 || hits[0].Document.ID != "legacy" {
		t.Fatalf("explicit public under restricted policy = %+v/%v", hits, err)
	}
	if _, err := restrictedKB.DeleteDocumentScope(ctx, "legacy"); err != nil {
		t.Fatalf("delete scope under restricted policy: %v", err)
	}
	if hits, err := restrictedKB.QueryWithOptions(ctx, QueryOptions{Text: "alpha", Scope: &ScopeContext{ChatID: "chat-a", UserID: "u"}}); err != nil || len(hits) != 0 {
		t.Fatalf("deleted scope should fall back to restricted = %+v/%v", hits, err)
	}

	baseOverride := state.NewMemory()
	rawOverride, _ := jsonx.Marshal(Document{ID: "override", Title: "Override", Text: "alpha override", SchemaVersion: 1})
	if err := baseOverride.Put(ctx, "kb", "doc:override", rawOverride); err != nil {
		t.Fatalf("put override legacy: %v", err)
	}
	overrideKB, err := NewKnowledgeBaseWithConfig(baseOverride, "kb", KnowledgeConfig{
		Scope: ScopePolicy{DefaultVisibility: ScopeVisibilityRestricted},
	})
	if err != nil {
		t.Fatalf("override KB: %v", err)
	}
	if _, err := overrideKB.MigrateScopes(ctx, ScopeMigrationOptions{DefaultVisibility: ScopeVisibilityPublic}); err != nil {
		t.Fatalf("override visibility migration: %v", err)
	}
	overrideDoc, err := overrideKB.Get(ctx, "override")
	if err != nil || overrideDoc.Scope == nil || overrideDoc.Scope.Visibility != ScopeVisibilityPublic {
		t.Fatalf("override migrated doc = %+v/%v", overrideDoc, err)
	}
	if _, err := overrideKB.MigrateScopes(ctx, ScopeMigrationOptions{DefaultVisibility: "bogus"}); !errors.Is(err, ErrInvalidScope) {
		t.Fatalf("invalid migration visibility error = %v, want ErrInvalidScope", err)
	}
}

// TestKnowledgeScopeBackendMatrixPersistence556 覆盖 #556 组件契约：
// memory/file/sqlite（+Redis 环境变量门控）后端持久化 scope/citation、重启后
// 隔离与迁移幂等；Redis 未配置时显式跳过并说明原因。
func TestKnowledgeScopeBackendMatrixPersistence556(t *testing.T) {
	ctx := context.Background()
	type backend struct {
		name string
		open func(t *testing.T) (state.Store, func() state.Store, func())
	}
	backends := []backend{
		{
			name: "memory",
			open: func(t *testing.T) (state.Store, func() state.Store, func()) {
				store := state.NewMemory()
				return store, func() state.Store { return store }, func() {}
			},
		},
		{
			name: "filestore",
			open: func(t *testing.T) (state.Store, func() state.Store, func()) {
				dir := t.TempDir()
				store, err := filestore.Open(filestore.Config{Dir: dir})
				if err != nil {
					t.Fatalf("filestore.Open: %v", err)
				}
				return store, func() state.Store {
					reopened, err := filestore.Open(filestore.Config{Dir: dir})
					if err != nil {
						t.Fatalf("filestore.Open reopen: %v", err)
					}
					return reopened
				}, func() {}
			},
		},
		{
			name: "sqlite",
			open: func(t *testing.T) (state.Store, func() state.Store, func()) {
				path := filepath.Join(t.TempDir(), "state.db")
				store, err := sqlitestore.Open(sqlitestore.Config{Path: path})
				if err != nil {
					t.Fatalf("sqlitestore.Open: %v", err)
				}
				var closeOnce sync.Once
				current := store
				closeCurrent := func() { closeOnce.Do(func() { _ = current.Close() }) }
				t.Cleanup(closeCurrent)
				return store, func() state.Store {
					closeCurrent()
					reopened, err := sqlitestore.Open(sqlitestore.Config{Path: path})
					if err != nil {
						t.Fatalf("sqlitestore.Open reopen: %v", err)
					}
					current = reopened
					closeOnce = sync.Once{}
					t.Cleanup(func() { _ = reopened.Close() })
					return reopened
				}, closeCurrent
			},
		},
	}
	for _, b := range backends {
		t.Run(b.name, func(t *testing.T) {
			store, reopen, _ := b.open(t)
			kb := newHybridKB(t, store, newSwitchEmbeddingProvider(16), EmbeddingOnErrorFail)
			kb.now = scopeTestEventTime
			legacyRaw := []byte(`{"schema_version":1,"id":"legacy","title":"Legacy","text":"alpha legacy matrix","metadata":{"source":"docs/legacy.md"}}`)
			if err := store.Put(ctx, "kb", "doc:legacy", legacyRaw); err != nil {
				t.Fatalf("put legacy: %v", err)
			}
			if _, err := kb.Ingest(ctx, IngestRequest{
				ID: "public", Title: "Public", Format: FormatText,
				Content:  []byte("alpha public matrix"),
				Metadata: map[string]string{"source": "docs/public.md"},
				Scope:    &DocumentScope{Visibility: ScopeVisibilityPublic},
			}); err != nil {
				t.Fatalf("ingest public: %v", err)
			}
			if _, err := kb.Ingest(ctx, IngestRequest{
				ID: "restricted", Title: "Restricted", Format: FormatText,
				Content:  []byte("alpha restricted matrix"),
				Metadata: map[string]string{"source": "docs/restricted.md"},
				Scope:    &DocumentScope{Visibility: ScopeVisibilityRestricted, Chats: []string{"chat-a"}},
			}); err != nil {
				t.Fatalf("ingest restricted: %v", err)
			}
			migrate, err := kb.MigrateScopes(ctx, ScopeMigrationOptions{})
			if err != nil || migrate.Migrated != 1 || !slices.Equal(migrate.IDs, []string{"legacy"}) {
				t.Fatalf("migration = %+v/%v", migrate, err)
			}
			if _, err := kb.SetDocumentScope(ctx, "legacy", DocumentScope{Visibility: ScopeVisibilityRestricted, Users: []string{"vip"}}); err != nil {
				t.Fatalf("set legacy scope: %v", err)
			}
			before := func() {
				hits, err := kb.QueryWithOptions(ctx, QueryOptions{
					Text: "alpha", Limit: 20, Mode: RetrievalHybrid,
					Scope: &ScopeContext{ChatID: "chat-a", UserID: "vip", Roles: []string{"member"}},
				})
				if err != nil || !slices.Equal(scopeHitIDs(hits), []string{"legacy", "public", "restricted"}) {
					t.Fatalf("authorized hybrid query = %v/%v", scopeHitIDs(hits), err)
				}
				unauth, err := kb.QueryWithOptions(ctx, QueryOptions{
					Text: "alpha", Limit: 20, Mode: RetrievalHybrid,
					Scope: &ScopeContext{ChatID: "chat-b", UserID: "member1", Roles: []string{"member"}},
				})
				if err != nil || !slices.Equal(scopeHitIDs(unauth), []string{"public"}) {
					t.Fatalf("unauthorized hybrid query = %v/%v", scopeHitIDs(unauth), err)
				}
				for _, hit := range hits {
					if hit.Citation.Namespace != "kb" || hit.Citation.DocumentID != hit.Document.ID || hit.Citation.Scope.Visibility == "" {
						t.Fatalf("citation after restart = %+v", hit.Citation)
					}
				}
			}
			before()

			reopened := reopen()
			reloaded := newHybridKB(t, reopened, newSwitchEmbeddingProvider(16), EmbeddingOnErrorFail)
			reloaded.now = scopeTestEventTime
			reloadedHits, err := reloaded.QueryWithOptions(ctx, QueryOptions{
				Text: "alpha", Limit: 20, Mode: RetrievalHybrid,
				Scope: &ScopeContext{ChatID: "chat-a", UserID: "vip", Roles: []string{"member"}},
			})
			if err != nil || !slices.Equal(scopeHitIDs(reloadedHits), []string{"legacy", "public", "restricted"}) {
				t.Fatalf("reloaded authorized query = %v/%v", scopeHitIDs(reloadedHits), err)
			}
			legacyDoc, err := reloaded.Get(ctx, "legacy")
			if err != nil || legacyDoc.Scope == nil || !slices.Equal(legacyDoc.Scope.Users, []string{"vip"}) ||
				legacyDoc.SchemaVersion != DocumentSchemaVersion {
				t.Fatalf("reloaded legacy scope = %+v/%v", legacyDoc, err)
			}
			reloadedUnauth, err := reloaded.QueryWithOptions(ctx, QueryOptions{
				Text: "alpha", Limit: 20, Mode: RetrievalHybrid,
				Scope: &ScopeContext{ChatID: "chat-b", UserID: "member1", Roles: []string{"member"}},
			})
			if err != nil || !slices.Equal(scopeHitIDs(reloadedUnauth), []string{"public"}) {
				t.Fatalf("reloaded unauthorized query = %v/%v", scopeHitIDs(reloadedUnauth), err)
			}
			idempotent, err := reloaded.MigrateScopes(ctx, ScopeMigrationOptions{})
			if err != nil || idempotent.Migrated != 0 || idempotent.Unchanged != 3 {
				t.Fatalf("reloaded migration = %+v/%v", idempotent, err)
			}
		})
	}
}

func TestKnowledgeScopeRedisBackendContract556(t *testing.T) {
	raw := os.Getenv("REDIS_URL")
	if raw == "" {
		t.Skip("REDIS_URL not set; skipping Redis scope contract integration test (#556)")
	}
	opt, err := redis.ParseURL(raw)
	if err != nil {
		t.Fatalf("redis.ParseURL: %v", err)
	}
	client := redis.NewClient(opt)
	pingCtx, pingCancel := context.WithTimeout(context.Background(), 5*time.Second)
	err = client.Ping(pingCtx).Err()
	pingCancel()
	if err != nil {
		_ = client.Close()
		t.Fatalf("redis Ping: %v", err)
	}
	prefix := fmt.Sprintf("testkb556:%d:%s:", os.Getpid(), rand.Text())
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		iter := client.Scan(cleanupCtx, 0, prefix+"*", 256).Iterator()
		var keys []string
		for key := range iter.Vals(cleanupCtx) {
			keys = append(keys, key)
		}
		if len(keys) > 0 {
			_ = client.Del(cleanupCtx, keys...).Err()
		}
		_ = client.Close()
	})
	ctx := context.Background()
	store, err := redisstore.Open(ctx, redisstore.Config{Client: client, Prefix: prefix})
	if err != nil {
		t.Fatalf("redisstore.Open: %v", err)
	}
	kb := newHybridKB(t, store, newSwitchEmbeddingProvider(16), EmbeddingOnErrorFail)
	kb.now = scopeTestEventTime
	if err := store.Put(ctx, "kb", "doc:legacy", []byte(`{"schema_version":1,"id":"legacy","title":"Legacy","text":"alpha legacy redis"}`)); err != nil {
		t.Fatalf("put legacy: %v", err)
	}
	if _, err := kb.Ingest(ctx, IngestRequest{
		ID: "restricted", Title: "Restricted", Format: FormatText,
		Content:  []byte("alpha restricted redis"),
		Metadata: map[string]string{"source": "docs/redis.md"},
		Scope:    &DocumentScope{Visibility: ScopeVisibilityRestricted, Chats: []string{"chat-a"}},
	}); err != nil {
		t.Fatalf("ingest restricted: %v", err)
	}
	if _, err := kb.MigrateScopes(ctx, ScopeMigrationOptions{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	reopenedStore, err := redisstore.Open(ctx, redisstore.Config{Client: client, Prefix: prefix})
	if err != nil {
		t.Fatalf("redisstore.Open reopen: %v", err)
	}
	reloaded := newHybridKB(t, reopenedStore, newSwitchEmbeddingProvider(16), EmbeddingOnErrorFail)
	hits, err := reloaded.QueryWithOptions(ctx, QueryOptions{
		Text: "alpha", Limit: 20, Mode: RetrievalHybrid,
		Scope: &ScopeContext{ChatID: "chat-a", UserID: "u", Roles: []string{"member"}},
	})
	if err != nil || !slices.Equal(scopeHitIDs(hits), []string{"legacy", "restricted"}) {
		t.Fatalf("redis scoped query = %v/%v", scopeHitIDs(hits), err)
	}
	unauth, err := reloaded.QueryWithOptions(ctx, QueryOptions{
		Text: "alpha", Limit: 20, Mode: RetrievalHybrid,
		Scope: &ScopeContext{ChatID: "chat-b", UserID: "u", Roles: []string{"member"}},
	})
	if err != nil || !slices.Equal(scopeHitIDs(unauth), []string{"legacy"}) {
		t.Fatalf("redis unauthorized query = %v/%v", scopeHitIDs(unauth), err)
	}
}

// TestKnowledgeScopeConcurrentIngestQueryRescopeAndCancel556 覆盖 #556 并发/
// 取消行为：并发 ingest、scope 更新、query/delete 无数据竞争，返回结果的
// citation scope 始终与调用方可见性一致；取消不留下部分写入。
func TestKnowledgeScopeConcurrentIngestQueryRescopeAndCancel556(t *testing.T) {
	ctx := context.Background()
	store := state.NewMemory()
	kb, err := NewKnowledgeBaseWithConfig(store, "kb", KnowledgeConfig{})
	if err != nil {
		t.Fatalf("NewKnowledgeBaseWithConfig: %v", err)
	}
	kb.now = scopeTestEventTime
	if _, err := kb.Upsert(ctx, Document{ID: "public", Title: "Public", Text: "alpha public concurrent", Scope: &DocumentScope{Visibility: ScopeVisibilityPublic}}); err != nil {
		t.Fatalf("seed public: %v", err)
	}
	if _, err := kb.Upsert(ctx, Document{
		ID: "mutable", Title: "Mutable", Text: "alpha mutable concurrent",
		Scope: &DocumentScope{Visibility: ScopeVisibilityRestricted, Chats: []string{"chat-a"}},
	}); err != nil {
		t.Fatalf("seed mutable: %v", err)
	}
	const workers = 8
	const iterations = 60
	start := make(chan struct{})
	var wg sync.WaitGroup
	errCh := make(chan error, workers*2)
	callers := []*ScopeContext{
		{ChatID: "chat-a", UserID: "u1", Roles: []string{"member"}},
		{ChatID: "chat-b", UserID: "u2", Roles: []string{"member"}},
	}
	for i := range workers {
		caller := callers[i%len(callers)]
		wg.Add(1)
		go func(idx int, caller *ScopeContext) {
			defer wg.Done()
			<-start
			for n := range iterations {
				hits, queryErr := kb.QueryWithOptions(ctx, QueryOptions{Text: "alpha", Limit: 10, Scope: caller})
				if queryErr != nil {
					errCh <- fmt.Errorf("worker %d iteration %d query: %w", idx, n, queryErr)
					return
				}
				for _, hit := range hits {
					if !scopeAllows(hit.Citation.Scope, caller) {
						errCh <- fmt.Errorf("worker %d leaked doc %s scope %s to caller %+v", idx, hit.Document.ID, hit.Citation.Scope.Format(), *caller)
						return
					}
					if hit.Citation.DocumentID != hit.Document.ID || hit.Citation.Namespace != "kb" {
						errCh <- fmt.Errorf("worker %d bad citation %+v", idx, hit.Citation)
						return
					}
				}
			}
		}(i, caller)
	}
	for i := range 2 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			scopes := []DocumentScope{
				{Visibility: ScopeVisibilityRestricted, Chats: []string{"chat-a"}},
				{Visibility: ScopeVisibilityRestricted, Chats: []string{"chat-b"}},
				{Visibility: ScopeVisibilityPublic},
			}
			for n := range iterations {
				scope := scopes[(n+idx)%len(scopes)]
				if _, ingestErr := kb.Ingest(ctx, IngestRequest{
					ID:      "mutable",
					Title:   "Mutable",
					Format:  FormatText,
					Content: []byte("alpha mutable concurrent"),
					Scope:   &scope,
				}); ingestErr != nil {
					errCh <- fmt.Errorf("writer %d iteration %d ingest: %w", idx, n, ingestErr)
					return
				}
				if _, err := kb.SetDocumentScope(ctx, "mutable", scopes[(n+idx+1)%len(scopes)]); err != nil {
					errCh <- fmt.Errorf("writer %d iteration %d set scope: %w", idx, n, err)
					return
				}
			}
		}(i)
	}
	close(start)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	// 取消查询/更新/摄入不留下部分元数据。
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := kb.QueryWithOptions(canceled, QueryOptions{Text: "alpha", Scope: callers[0]}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled query = %v, want context.Canceled", err)
	}
	beforeRaw, err := store.Get(ctx, "kb", "doc:mutable")
	if err != nil {
		t.Fatalf("read mutable before canceled update: %v", err)
	}
	if _, err := kb.SetDocumentScope(canceled, "mutable", DocumentScope{Visibility: ScopeVisibilityPublic}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled SetDocumentScope = %v, want context.Canceled", err)
	}
	afterRaw, _ := store.Get(ctx, "kb", "doc:mutable")
	if string(afterRaw) != string(beforeRaw) {
		t.Fatal("canceled SetDocumentScope mutated record")
	}
	if _, err := kb.Ingest(canceled, IngestRequest{
		ID: "canceled-new", Title: "Canceled", Format: FormatText, Content: []byte("alpha"),
		Scope: &DocumentScope{Visibility: ScopeVisibilityPublic},
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled Ingest = %v, want context.Canceled", err)
	}
	if _, err := kb.Get(ctx, "canceled-new"); !errors.Is(err, ErrDocumentNotFound) {
		t.Fatalf("canceled Ingest created document: %v", err)
	}
}
