// Package testutil 提供测试用的确定性命名与隔离辅助。
package testutil

import (
	"crypto/rand"
	"fmt"
	"os"
	"strings"
	"sync/atomic"
	"testing"
)

var namespaceSeq atomic.Uint64

// UniqueName 生成跨进程、跨测试、跨并发调用不冲突的命名空间。
//
// 组成包含测试名清理结果、进程号、进程内原子序号与随机后缀；
// 不使用墙钟时间，避免粗粒度时钟或并发测试产生碰撞。
func UniqueName(t *testing.T, prefix string) string {
	t.Helper()
	var b strings.Builder
	for _, r := range t.Name() {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	name := strings.Trim(b.String(), "_")
	if name == "" {
		name = "test"
	}
	if len(name) > 48 {
		name = name[:48]
	}
	return fmt.Sprintf("%s%s-%d-%d-%s", prefix, name, os.Getpid(), namespaceSeq.Add(1), rand.Text())
}
