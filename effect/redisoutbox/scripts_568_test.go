package redisoutbox

import (
	"os"
	"strings"
	"testing"
)

// TestEpochWatermarkLuaGuards568 确定性锁定 #568 的 Lua 分支契约：
// enqueue/requeue/claim/renew/finish/recordFailure/dead-letter 必须在任何
// 队列/状态写入前读取持久水位键并拒绝旧 epoch，且水位只增不减、不带 TTL。
// 真实 Redis 行为由 REDIS_URL 环境下的集成测试验证；本测试在没有 Redis 的
// 本地环境也能抓住删除/绕过水位分支的错误实现。
func TestEpochWatermarkLuaGuards568(t *testing.T) {
	raw, err := os.ReadFile("scripts.go")
	if err != nil {
		t.Fatalf("read scripts.go: %v", err)
	}
	src := string(raw)
	guards := []string{
		// enqueueScript：水位键 KEYS[6]，旧 epoch 返回 {-2, water}，成功观察时更新。
		"local rawWater = redis.call('GET', KEYS[6])",
		"if epoch < water then\n  return {-2, water}\nend",
		"if epoch > water then\n  redis.call('SET', KEYS[6], epoch)\nend",
		// requeueScript：水位键 KEYS[7]，旧 epoch 返回 -2。
		"local rawWater = redis.call('GET', KEYS[7])",
		"local epoch = tonumber(ARGV[7]) or 0\nif epoch < water then\n  return -2\nend",
		"redis.call('SET', KEYS[7], epoch)",
		// claimTurnScript：水位键 KEYS[2]；无 TURN / TURN 过期后仍先检查水位，
		// 有 TURN 时旧 keyspace 从 curEpoch 提升水位，再判断抢占/同实例重入。
		"local rawWater = redis.call('GET', KEYS[2])",
		"local epoch = tonumber(ARGV[2]) or 0\nif epoch < water then\n  return -1\nend",
		"if not cur then\n  redis.call('SET', KEYS[1], ARGV[1], 'PX', ARGV[3])\n  if epoch > water then redis.call('SET', KEYS[2], epoch) end\n  return 1",
		"if curEpoch > water then\n  water = curEpoch\n  redis.call('SET', KEYS[2], water)\nend\nif epoch < water then\n  return -1\nend",
		"if curInstance == ARGV[4] and curEpoch == epoch then",
		"if epoch > curEpoch then\n  redis.call('SET', KEYS[1], ARGV[1], 'PX', ARGV[3])\n  if epoch > water then redis.call('SET', KEYS[2], epoch) end\n  return 2",
		// renewTurnScript：水位键 KEYS[2]，旧 epoch 不能续约/继续发送。
		"if epoch < water then return 0 end",
		// finishHeadScript：TURN token（#634，KEYS[4]/ARGV[3]）后校验水位键
		// KEYS[5]/ARGV[4]，旧 epoch 不能 commit（-1）。
		"local rawWater = redis.call('GET', KEYS[5])",
		"local epoch = tonumber(ARGV[4]) or 0\n  if epoch < water then\n    return -1\n  end",
		// recordFailureScript：TURN token（#634，KEYS[2]/ARGV[4]）后校验水位键
		// KEYS[3]/ARGV[5]，旧 epoch 不能写重试状态。
		"local rawWater = redis.call('GET', KEYS[3])",
		"local epoch = tonumber(ARGV[5]) or 0\n  if epoch < water then\n    return -1\n  end",
		// deadLetterScript：TURN token（#634，KEYS[5]/ARGV[9]）后校验水位键
		// KEYS[6]/ARGV[6]，旧 epoch 不能写 DLQ/弹出队首。
		"local rawWater = redis.call('GET', KEYS[6])",
		"local epoch = tonumber(ARGV[6]) or 0\n  if epoch < water then\n    return -1\n  end",
	}
	for _, guard := range guards {
		if !strings.Contains(src, guard) {
			t.Fatalf("epoch watermark guard missing from scripts.go: %q", guard)
		}
	}
	// 水位键没有 TTL：脚本里除 TURN/dedup/effect 外不得 expire 水位键。
	for _, forbidden := range []string{
		"PEXPIRE', KEYS[2], ARGV[3]\nend\nlocal rawWater",
		"EXPIRE', KEYS[7]",
		"PEXPIRE', KEYS[6]",
	} {
		if strings.Contains(src, forbidden) {
			t.Fatalf("scripts.go unexpectedly expires watermark key: %q", forbidden)
		}
	}
}
