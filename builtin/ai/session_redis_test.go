package ai

import (
	"context"
	"crypto/rand"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/state/redisstore"
)

// openRedisTestStore 打开带唯一前缀的 Redis state.Store，并在 t.Cleanup 清理；
// 未设置 REDIS_URL 的本地/Windows 环境显式跳过（由 CI service 执行）。
func openRedisTestStore(t *testing.T, rawURL string) state.Store {
	t.Helper()
	if strings.TrimSpace(rawURL) == "" {
		t.Skip("REDIS_URL not set; Redis state integration skipped")
	}
	opt, err := redis.ParseURL(rawURL)
	if err != nil {
		t.Fatalf("ParseURL: %v", err)
	}
	client := redis.NewClient(opt)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := client.Ping(ctx).Err(); err != nil {
		_ = client.Close()
		t.Fatalf("Redis Ping: %v", err)
	}
	prefix := fmt.Sprintf("testai434:%d:%s:", os.Getpid(), rand.Text())
	store, err := redisstore.Open(context.Background(), redisstore.Config{
		Client: client,
		Prefix: prefix,
	})
	if err != nil {
		_ = client.Close()
		t.Fatalf("redisstore.Open: %v", err)
	}
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanupCancel()
		iter := client.Scan(cleanupCtx, 0, escapeRedisGlob(prefix)+"*", 256).Iterator()
		var keys []string
		for key := range iter.Vals(cleanupCtx) {
			keys = append(keys, key)
		}
		if len(keys) > 0 {
			_ = client.Del(cleanupCtx, keys...).Err()
		}
		_ = client.Close()
	})
	return store
}

func escapeRedisGlob(value string) string {
	var b strings.Builder
	for _, r := range value {
		switch r {
		case '*', '?', '[', ']', '\\':
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	return b.String()
}
