package media

import (
	"bytes"
	"context"
	"testing"
)

// BenchmarkHashBytes 测量内容寻址 sha256 哈希：单个 goroutine，分别对 4 KiB
// 与 64 KiB 字节切片执行 HashBytes，测量哈希 + 十六进制编码延迟与分配。
func BenchmarkHashBytes(b *testing.B) {
	for _, size := range []int{4 << 10, 64 << 10} {
		data := bytes.Repeat([]byte("x"), size)
		b.Run(sizeName(size), func(b *testing.B) {
			b.SetBytes(int64(size))
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				_ = HashBytes(data)
			}
		})
	}
}

// BenchmarkFileStorePutDedup 测量 FileStore 对已存在对象的 Put 路径：
// 单个 goroutine，1 KiB 固定字节重复写入，测量哈希校验、元数据刷新与 index.json
// 持久化成本；不把磁盘扩容数量算入负载。
func BenchmarkFileStorePutDedup(b *testing.B) {
	ctx := context.Background()
	store, err := Open(Config{Dir: b.TempDir()})
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	data := bytes.Repeat([]byte("m"), 1<<10)
	if _, err := store.Put(ctx, data, Meta{MIME: "image/png", Name: "a.png"}); err != nil {
		b.Fatal(err)
	}
	b.SetBytes(int64(len(data)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := store.Put(ctx, data, Meta{MIME: "image/png", Name: "a.png"}); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkFileStoreGet 测量 FileStore.Get 读取 1 KiB 已缓存对象：单个
// goroutine，测量索引查找、访问时间更新与文件读取成本。
func BenchmarkFileStoreGet(b *testing.B) {
	ctx := context.Background()
	store, err := Open(Config{Dir: b.TempDir()})
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	data := bytes.Repeat([]byte("g"), 1<<10)
	ref, err := store.Put(ctx, data, Meta{MIME: "application/octet-stream"})
	if err != nil {
		b.Fatal(err)
	}
	b.SetBytes(int64(len(data)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := store.Get(ctx, ref); err != nil {
			b.Fatal(err)
		}
	}
}

func sizeName(n int) string {
	switch n {
	case 4 << 10:
		return "4KiB"
	case 64 << 10:
		return "64KiB"
	default:
		return "other"
	}
}
