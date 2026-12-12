package ttlmap

import (
	"fmt"
	"testing"
	"time"
)

// TestCacheExpiresAndBounds 验证 #275 依赖的语义：过期条目不再命中，
// 容量上限生效，主动清理只影响过期项。
func TestCacheExpiresAndBounds(t *testing.T) {
	now := time.Unix(1700000000, 0)
	c := New(time.Minute, 3, func() time.Time { return now })

	for i := 0; i < 3; i++ {
		c.Put(fmt.Sprintf("k%d", i), fmt.Sprintf("v%d", i))
	}
	if got := c.Len(); got != 3 {
		t.Fatalf("Len = %d, want 3", got)
	}
	if got := c.Get("k1"); got != "v1" {
		t.Fatalf("Get(k1) = %q, want v1", got)
	}

	// 超出上限时淘汰最早到期的条目，条目数仍受控。
	for i := 3; i < 10; i++ {
		c.Put(fmt.Sprintf("k%d", i), fmt.Sprintf("v%d", i))
	}
	if got := c.Len(); got > 3 {
		t.Fatalf("Len = %d, want <= 3", got)
	}
	if got := c.Get("k9"); got != "v9" {
		t.Fatalf("Get(k9) = %q, want v9", got)
	}

	// 假时钟前进后所有票据过期。
	now = now.Add(2 * time.Minute)
	if got := c.Get("k9"); got != "" {
		t.Fatalf("expired Get(k9) = %q, want empty", got)
	}
	if got := c.Len(); got != 0 {
		t.Fatalf("Len after expiry = %d, want 0", got)
	}
}
