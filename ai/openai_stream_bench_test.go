package ai

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
)

// BenchmarkOpenAIStreamingLargeResponse 测量大规模 SSE 流解析：
// 单个 goroutine、一个约 1000 个 content 增量（每块 64 字节）的流式响应，
// 回调丢弃内容，测量 SSE 分帧、JSON 解码与回调分发延迟及分配（不包含调用方
// 累计展示文本的开销）。基准结果仅用于趋势观察，不作为正确性证明。
func BenchmarkOpenAIStreamingLargeResponse(b *testing.B) {
	const chunks = 1000
	chunkText := strings.Repeat("x", 64)
	var body strings.Builder
	for range chunks {
		body.WriteString("data: {\"choices\":[{\"delta\":{\"content\":\"")
		body.WriteString(chunkText)
		body.WriteString("\"}}]}\n\n")
	}
	body.WriteString("data: [DONE]\n\n")
	payload := []byte(body.String())
	provider, err := NewOpenAIProvider(OpenAIConfig{
		BaseURL: "http://127.0.0.1:1/v1",
		Model:   "bench-model",
		HTTPClient: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			_, _ = io.Copy(io.Discard, r.Body)
			header := make(http.Header)
			header.Set("Content-Type", "text/event-stream")
			return &http.Response{
				StatusCode: http.StatusOK,
				Status:     "200 OK",
				Header:     header,
				Body:       io.NopCloser(strings.NewReader(string(payload))),
			}, nil
		})},
	})
	if err != nil {
		b.Fatalf("NewOpenAIProvider: %v", err)
	}
	req := Request{Messages: []Message{{Role: RoleUser, Content: "bench"}}}
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		deltas := 0
		err := provider.Stream(ctx, req, func(d Delta) error {
			if d.Content != "" {
				deltas++
			}
			return nil
		})
		if err != nil {
			b.Fatalf("Stream: %v", err)
		}
		if deltas != chunks {
			b.Fatalf("deltas = %d, want %d", deltas, chunks)
		}
	}
}
