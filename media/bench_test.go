package media

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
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
// 同步持久化成本；不把磁盘扩容数量算入负载。结构变更在 #896 后仍同步落盘。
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
// goroutine，测量索引查找、内存访问时间/命中计数更新与本地文件读取成本；
// #896 后读命中不重写或 fsync index.json。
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

func newBenchmarkFileStore(b *testing.B, entries int) (*FileStore, Ref, []byte) {
	b.Helper()
	dir := b.TempDir()
	created := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	idx := indexFile{Version: indexVersion, Entries: make(map[string]Entry, entries)}
	var ref Ref
	var target []byte
	for i := range entries {
		data := bytes.Repeat([]byte{byte(i), byte(i >> 8)}, 512)
		hash := HashBytes(data)
		path := filepath.Join(dir, hash[:shardLen], hash[shardLen:shardLen*shardParts], hash)
		if err := os.MkdirAll(filepath.Dir(path), dirPerm); err != nil {
			b.Fatalf("MkdirAll entry %d: %v", i, err)
		}
		if err := os.WriteFile(path, data, filePerm); err != nil {
			b.Fatalf("write entry %d: %v", i, err)
		}
		entryRef := Ref{Hash: hash, Size: int64(len(data)), MIME: "application/octet-stream"}
		idx.Entries[hash] = Entry{Ref: entryRef, Created: created, Accessed: created}
		if i == 0 {
			ref = entryRef
			target = data
		}
	}
	raw, err := jsonx.Marshal(idx)
	if err != nil {
		b.Fatalf("marshal index: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, indexFileName), raw, filePerm); err != nil {
		b.Fatalf("write index: %v", err)
	}
	store, err := Open(Config{Dir: dir})
	if err != nil {
		b.Fatalf("Open: %v", err)
	}
	b.Cleanup(func() { _ = store.Close() })
	return store, ref, target
}

// BenchmarkFileStoreReadScaling 测量 Get/Stat/Open 在 1 与 1000 条目下的单
// goroutine 读命中路径：setup 在计时外，目标对象 1 KiB；结果用于观察读路径是否
// 随条目数增长（#896 前每次命中重写/fsync 全量索引）。
func BenchmarkFileStoreReadScaling(b *testing.B) {
	ctx := context.Background()
	for _, entries := range []int{1, 1000} {
		b.Run(fmt.Sprintf("entries=%d", entries), func(b *testing.B) {
			store, ref, data := newBenchmarkFileStore(b, entries)
			b.Run("get", func(b *testing.B) {
				b.SetBytes(int64(len(data)))
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					if _, err := store.Get(ctx, ref); err != nil {
						b.Fatal(err)
					}
				}
			})
			b.Run("stat", func(b *testing.B) {
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					if _, err := store.Stat(ctx, ref); err != nil {
						b.Fatal(err)
					}
				}
			})
			b.Run("open", func(b *testing.B) {
				b.SetBytes(int64(len(data)))
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					rc, err := store.Open(ctx, ref)
					if err != nil {
						b.Fatal(err)
					}
					if _, err := io.ReadAll(rc); err != nil {
						_ = rc.Close()
						b.Fatal(err)
					}
					if err := rc.Close(); err != nil {
						b.Fatal(err)
					}
				}
			})
		})
	}
}

// BenchmarkFileStoreGetParallel 测量并发 Get 命中：b.RunParallel 默认并发度为
// GOMAXPROCS，所有 goroutine 读取同一 1 KiB 对象，测量读锁、内存计数更新与本地
// 文件读取的聚合吞吐。
func BenchmarkFileStoreGetParallel(b *testing.B) {
	ctx := context.Background()
	store, ref, data := newBenchmarkFileStore(b, 1)
	b.SetBytes(int64(len(data)))
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if _, err := store.Get(ctx, ref); err != nil {
				b.Errorf("Get: %v", err)
				return
			}
		}
	})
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
