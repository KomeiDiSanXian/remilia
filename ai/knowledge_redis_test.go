package ai

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/state/redisstore"
)

// TestKnowledgeRedisBackendPersistenceAndIsolation 在提供 REDIS_URL 时验证
// 文档+索引在 Redis 后端的持久化查询与 state.Scoped 租户隔离；未配置环境时
// 显式跳过并在测试输出中说明原因，由 CI service 环境执行。
func TestKnowledgeRedisBackendPersistenceAndIsolation(t *testing.T) {
	raw := os.Getenv("REDIS_URL")
	if raw == "" {
		t.Skip("REDIS_URL not set; skipping Redis knowledgebase integration test")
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
	prefix := fmt.Sprintf("testkb:%d:%s:", os.Getpid(), rand.Text())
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
	if _, err := kb.Ingest(ctx, IngestRequest{
		ID:       "doc-1",
		Title:    "Deploy",
		Format:   FormatMarkdown,
		Content:  []byte("# Deploy\nalpha beta gamma"),
		Metadata: map[string]string{"channel": "ops"},
	}); err != nil {
		t.Fatalf("Ingest: %v", err)
	}
	first, err := kb.QueryWithOptions(ctx, QueryOptions{Text: "alpha", Mode: RetrievalHybrid, Filters: map[string]string{"channel": "ops"}})
	if err != nil || len(first) != 1 || first[0].Document.ID != "doc-1" || first[0].Fallback {
		t.Fatalf("Redis hybrid query = %+v, %v", first, err)
	}

	// 重新打开同一后端（共享 Redis client/prefix），文档与向量索引均持久化。
	reopenedStore, err := redisstore.Open(ctx, redisstore.Config{Client: client, Prefix: prefix})
	if err != nil {
		t.Fatalf("redisstore.Open reopen: %v", err)
	}
	reloaded := newHybridKB(t, reopenedStore, newSwitchEmbeddingProvider(16), EmbeddingOnErrorFail)
	second, err := reloaded.QueryWithOptions(ctx, QueryOptions{Text: "alpha", Mode: RetrievalHybrid})
	if err != nil || len(second) != 1 || second[0].Document.ID != first[0].Document.ID || second[0].Score != first[0].Score {
		t.Fatalf("Redis query after reopen = %+v, %v; want %+v", second, err, first)
	}
	stats, err := reloaded.Stats(ctx)
	if err != nil || stats.Documents != 1 || stats.Chunks == 0 || stats.IndexState != IndexStateReady {
		t.Fatalf("Redis stats after reopen = %+v, %v", stats, err)
	}

	// state.Scoped 租户隔离：其他 tenant 的 namespace 看不到文档与索引。
	otherTenant := newHybridKB(t, state.Scoped(store, "tenant/b"), newSwitchEmbeddingProvider(16), EmbeddingOnErrorFail)
	hits, err := otherTenant.QueryWithOptions(ctx, QueryOptions{Text: "alpha", Mode: RetrievalHybrid})
	if err != nil || len(hits) != 0 {
		t.Fatalf("cross-tenant Redis query = %+v, %v", hits, err)
	}
	if _, err := otherTenant.Get(ctx, "doc-1"); !errors.Is(err, ErrDocumentNotFound) {
		t.Fatalf("cross-tenant Redis Get = %v, want ErrDocumentNotFound", err)
	}
}
