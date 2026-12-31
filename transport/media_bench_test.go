package transport

// #897：8/16 MiB 负载下 owned 与防御性媒体下载结果构造的分配基准。

import (
	"bytes"
	"fmt"
	"runtime"
	"testing"
)

// BenchmarkNewMediaDownloadResult 测量单 goroutine、串行、8 MiB 与 16 MiB
// 固定负载下一次结果构造的耗时与分配量（B/op、allocs/op）：owned 变体应只
// 分配哈希元数据，defensive 变体额外分配一份完整负载副本（#897）。
func BenchmarkNewMediaDownloadResult(b *testing.B) {
	variants := []struct {
		name  string
		build func([]byte) MediaDownloadResult
	}{
		{
			name: "owned",
			build: func(data []byte) MediaDownloadResult {
				return NewOwnedMediaDownloadResult(data, "application/octet-stream", "a.bin")
			},
		},
		{
			name: "defensive",
			build: func(data []byte) MediaDownloadResult {
				return NewMediaDownloadResult(data, "application/octet-stream", "a.bin")
			},
		},
	}
	for _, size := range []int{8 << 20, 16 << 20} {
		for _, variant := range variants {
			b.Run(fmt.Sprintf("%s/%dMiB", variant.name, size>>20), func(b *testing.B) {
				data := bytes.Repeat([]byte{0x42}, size)
				b.SetBytes(int64(size))
				b.ReportAllocs()
				b.ResetTimer()
				var result MediaDownloadResult
				for i := 0; i < b.N; i++ {
					result = variant.build(data)
				}
				runtime.KeepAlive(result)
			})
		}
	}
}
