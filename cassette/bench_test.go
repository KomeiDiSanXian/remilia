package cassette

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

type fixedResponseTransport struct {
	body string
}

func (f fixedResponseTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(f.body)),
		Request:    req,
	}, nil
}

type byteCountingBody struct {
	data []byte
	pos  int
}

func (b *byteCountingBody) Read(p []byte) (int, error) {
	if b.pos >= len(b.data) {
		return 0, io.EOF
	}
	n := copy(p, b.data[b.pos:])
	b.pos += n
	return n, nil
}

func (b *byteCountingBody) Close() error { return nil }

type rejectingBenchTransport struct{}

func (rejectingBenchTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("unexpected live network")
}

func newBenchRequest(method, url, body string) *http.Request {
	req, _ := http.NewRequest(method, url, &byteCountingBody{data: []byte(body)})
	req.Header.Set("Content-Type", "application/json")
	return req
}

// BenchmarkCassetteReplay 测量回放匹配与响应重建吞吐（负载 256 条预录条目、
// 单并发、目标为无网络、无分配的间接热点之外仅少量对象分配）。
func BenchmarkCassetteReplay(b *testing.B) {
	const entries = 256
	dir := b.TempDir()
	rec, err := New(Options{Dir: dir, Mode: ModeRecord, Base: fixedResponseTransport{body: `{"ok":true}`}})
	if err != nil {
		b.Fatalf("New record: %v", err)
	}
	for i := range entries {
		req := newBenchRequest(http.MethodGet, "https://api.example.test/v1/item/"+itoa(i), "")
		resp, err := rec.Client("openai").Do(req)
		if err != nil {
			b.Fatalf("record Do: %v", err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}
	if err := rec.Close(); err != nil {
		b.Fatalf("Close: %v", err)
	}
	replay, err := New(Options{Dir: dir, Mode: ModeReplay, Base: rejectingBenchTransport{}})
	if err != nil {
		b.Fatalf("New replay: %v", err)
	}
	defer func() { _ = replay.Close() }()
	client := replay.Client("openai")
	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		idx := i % entries
		req := newBenchRequest(http.MethodGet, "https://api.example.test/v1/item/"+itoa(idx), "")
		resp, err := client.Do(req)
		if err != nil {
			// 条目按出现次数消费；b.N 超过 256 时重新创建 Manager 以继续命中。
			replay, err = New(Options{Dir: dir, Mode: ModeReplay, Base: rejectingBenchTransport{}})
			if err != nil {
				b.Fatalf("New replay: %v", err)
			}
			client = replay.Client("openai")
			resp, err = client.Do(newBenchRequest(http.MethodGet, "https://api.example.test/v1/item/0", ""))
			if err != nil {
				b.Fatalf("replay Do: %v", err)
			}
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}
