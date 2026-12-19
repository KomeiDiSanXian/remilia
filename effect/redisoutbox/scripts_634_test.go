package redisoutbox

import (
	"os"
	"strings"
	"testing"
)

// TestTurnFencedScriptsRequireToken634 锁定 #634 的 Lua 原子 fencing 契约：
// finish / recordFailure / deadLetter 必须在任何 LIST/HASH/ZSET/DLQ 变更前
// 校验当前 TURN token。真实 Redis 行为测试在 REDIS_URL 环境下执行。
func TestTurnFencedScriptsRequireToken634(t *testing.T) {
	raw, err := os.ReadFile("scripts.go")
	if err != nil {
		t.Fatalf("read scripts.go: %v", err)
	}
	src := string(raw)
	guards := []string{
		"if redis.call('GET', KEYS[4]) ~= ARGV[3] then\n  return -1\nend",
		"if redis.call('GET', KEYS[2]) ~= ARGV[4] then\n  return -1\nend",
		"if redis.call('GET', KEYS[5]) ~= ARGV[9] then\n  return -1\nend",
	}
	for _, guard := range guards {
		if !strings.Contains(src, guard) {
			t.Fatalf("turn token guard missing from scripts.go: %q", guard)
		}
	}
}
