package media

// #897：入站媒体 owned result 快路径在 8/16 MiB 负载下的分配与吞吐基准。

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

type inboundBenchStore struct{}

func (inboundBenchStore) Put(_ context.Context, data []byte, meta Meta) (Ref, error) {
	return Ref{
		Hash: HashBytes(data),
		Size: int64(len(data)),
		MIME: meta.MIME,
		Name: meta.Name,
	}, nil
}

func (inboundBenchStore) Get(context.Context, Ref) ([]byte, error)         { return nil, ErrNotFound }
func (inboundBenchStore) Open(context.Context, Ref) (io.ReadCloser, error) { return nil, ErrNotFound }
func (inboundBenchStore) Stat(context.Context, Ref) (Entry, error)         { return Entry{}, ErrNotFound }
func (inboundBenchStore) Delete(context.Context, Ref) error                { return nil }
func (inboundBenchStore) GC(context.Context, time.Time) (GCResult, error)  { return GCResult{}, nil }
func (inboundBenchStore) Stats() Stats                                     { return Stats{} }

// BenchmarkInboundDownloaderOwnedResult 测量单 goroutine、串行、8 MiB 与 16 MiB
// 固定 owned 负载下 InboundDownloader.Download 的耗时与分配量（B/op、
// allocs/op）；内存 Store 隔离磁盘 I/O，owned result 快路径应避免 8/16 MiB
// 的 ReadAll 副本分配（#897）。
func BenchmarkInboundDownloaderOwnedResult(b *testing.B) {
	for _, size := range []int{8 << 20, 16 << 20} {
		b.Run(fmt.Sprintf("%dMiB", size>>20), func(b *testing.B) {
			data := bytes.Repeat([]byte{0x4d}, size)
			dl := inboundDownloaderFunc(func(context.Context, transport.MediaDownloadRequest) (transport.MediaDownloadResult, error) {
				return transport.NewOwnedMediaDownloadResult(data, "application/octet-stream", "owned.bin"), nil
			})
			wrapper, err := NewInboundDownloader(inboundBenchStore{}, dl)
			if err != nil {
				b.Fatal(err)
			}
			ctx := context.Background()
			req := InboundRequest{
				Platform: "bench", Account: "1", URL: "https://bench.example/owned.bin",
			}
			b.SetBytes(int64(size))
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				ref, err := wrapper.Download(ctx, req)
				if err != nil {
					b.Fatal(err)
				}
				if ref.Size != int64(size) {
					b.Fatalf("ref size = %d, want %d", ref.Size, size)
				}
			}
		})
	}
}
