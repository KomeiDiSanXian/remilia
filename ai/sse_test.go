package ai

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

func TestSSEDecoderFragmentationCRLFMultilineAndEOFFlush(t *testing.T) {
	body := strings.Join([]string{
		": keepalive",
		"event: alpha",
		"id: 1",
		"retry: 500",
		"unknown: ignored",
		"data: line1",
		"data: line2",
		"",
		"event: beta",
		"data:  leading-space",
		"",
		"event: final",
		"data: tail-without-blank-line",
	}, "\r\n")
	decode := func(data []byte, size int) ([]sseFrame, error) {
		decoder := newSSEDecoder(&chunkReader{data: data, size: size})
		var frames []sseFrame
		for {
			frame, err := decoder.Next(context.Background())
			if errors.Is(err, io.EOF) {
				return frames, nil
			}
			if err != nil {
				return frames, err
			}
			frames = append(frames, frame)
		}
	}
	want := []sseFrame{
		{Event: "alpha", Data: "line1\nline2", ID: "1"},
		{Event: "beta", Data: " leading-space", ID: "1"},
		{Event: "final", Data: "tail-without-blank-line", ID: "1"},
	}
	whole, err := decode([]byte(body), len(body))
	if err != nil {
		t.Fatalf("decode whole: %v", err)
	}
	if len(whole) != len(want) {
		t.Fatalf("frames = %+v, want %+v", whole, want)
	}
	for i := range want {
		if whole[i] != want[i] {
			t.Fatalf("frame[%d] = %+v, want %+v", i, whole[i], want[i])
		}
	}
	for _, size := range []int{1, 2, 3, 5, 17} {
		fragmented, err := decode([]byte(body), size)
		if err != nil {
			t.Fatalf("decode chunk %d: %v", size, err)
		}
		if len(fragmented) != len(want) {
			t.Fatalf("chunk %d frames = %+v", size, fragmented)
		}
		for i := range want {
			if fragmented[i] != want[i] {
				t.Fatalf("chunk %d frame[%d] = %+v, want %+v", size, i, fragmented[i], want[i])
			}
		}
	}
}

func TestSSEDecoderLimitsCancellationAndMalformedLines(t *testing.T) {
	decoder := newSSEDecoder(&chunkReader{data: []byte("data: " + strings.Repeat("x", 32) + "\n\n"), size: 4})
	decoder.maxLine = 16
	if _, err := decoder.Next(context.Background()); !errors.Is(err, errSSELineTooLong) || !strings.Contains(err.Error(), "token too long") {
		t.Fatalf("oversized line error = %v", err)
	}

	decoder = newSSEDecoder(strings.NewReader("data: 1234567890\ndata: 1234567890\n"))
	decoder.maxLine = 16
	if _, err := decoder.Next(context.Background()); !errors.Is(err, errSSELineTooLong) {
		t.Fatalf("oversized event data error = %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	decoder = newSSEDecoder(strings.NewReader("data: x\n\n"))
	if _, err := decoder.Next(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled decoder error = %v", err)
	}

	// 空 data/纯注释/单纯字段不产生事件；未知字段被忽略而非报错。
	decoder = newSSEDecoder(strings.NewReader(": c\nevent: only\ndata:\n\nfield-without-colon\ndata: ok\n\n"))
	frame, err := decoder.Next(context.Background())
	if err != nil || frame.Data != "" {
		// data: 后跟空值会形成一个 data="" 的帧（由上层跳过）。
		if err != nil || frame.Data != "" {
			t.Fatalf("empty data frame = (%+v, %v)", frame, err)
		}
	}
	frame, err = decoder.Next(context.Background())
	if err != nil || frame.Data != "ok" {
		t.Fatalf("second frame = (%+v, %v)", frame, err)
	}
	if _, err := decoder.Next(context.Background()); !errors.Is(err, io.EOF) {
		t.Fatalf("eof error = %v", err)
	}
}

func FuzzSSEDecoder(f *testing.F) {
	for _, seed := range [][]byte{
		[]byte("data: {\"x\":1}\n\n"),
		[]byte("event: alpha\r\ndata: a\r\ndata: b\r\n\r\n"),
		[]byte(": comment\nevent: x\ndata: tail"),
		[]byte("data: [DONE]\n\n"),
		[]byte("data:\n\n"),
		[]byte("garbage"),
		[]byte(""),
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 64<<10 {
			return
		}
		run := func() ([]sseFrame, bool) {
			decoder := newSSEDecoder(&chunkReader{data: data, size: 3})
			var frames []sseFrame
			for {
				frame, err := decoder.Next(context.Background())
				if errors.Is(err, io.EOF) {
					return frames, false
				}
				if err != nil {
					return frames, true
				}
				frames = append(frames, frame)
			}
		}
		frames1, err1 := run()
		frames2, err2 := run()
		if err1 != err2 || len(frames1) != len(frames2) {
			t.Fatalf("SSE decode not deterministic: (%v,%d) vs (%v,%d)", err1, len(frames1), err2, len(frames2))
		}
		for i := range frames1 {
			if frames1[i] != frames2[i] {
				t.Fatalf("frame %d differs: %+v vs %+v", i, frames1[i], frames2[i])
			}
		}
	})
}

func FuzzContentPartJSON(f *testing.F) {
	for _, seed := range []string{
		`{"type":"text","text":"hello"}`,
		`{"type":"image","url":"https://example.com/a.png","mime":"image/png","media_hash":"` + strings.Repeat("a", 64) + `"}`,
		`{"type":"audio","mime":"audio/mpeg","url":"https://example.com/a.mp3"}`,
		`{"type":"image","mime":"image/png","data":"AAAA"}`,
		`{"type":"image","mime":"image/png","base64":"AAAA"}`,
		`{"type":"image","mime":"image/png","bytes":[1,2]}`,
		`{"type":"text","text":""}`,
		`null`,
		`[]`,
		`{`,
	} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 64<<10 {
			return
		}
		var part ContentPart
		err1 := jsonx.Unmarshal(data, &part)
		var part2 ContentPart
		err2 := jsonx.Unmarshal(data, &part2)
		if (err1 == nil) != (err2 == nil) {
			t.Fatalf("unmarshal not deterministic: %v vs %v", err1, err2)
		}
		if err1 != nil {
			if errors.Is(err1, ErrRawMediaNotAllowed) {
				if part.Data != nil {
					t.Fatal("raw media payload populated Data")
				}
			}
			return
		}
		if len(part.Data) != 0 {
			t.Fatal("unmarshal populated Data from persisted JSON")
		}
		encoded, err := jsonx.Marshal(part)
		if err != nil {
			t.Fatalf("marshal successful unmarshal: %v", err)
		}
		if bytes.Contains(encoded, []byte(`"data"`)) || bytes.Contains(encoded, []byte(`"base64"`)) || bytes.Contains(encoded, []byte(`"bytes"`)) {
			t.Fatalf("persisted part contains raw media field: %s", encoded)
		}
		var roundTrip ContentPart
		if err := jsonx.Unmarshal(encoded, &roundTrip); err != nil {
			t.Fatalf("round-trip unmarshal: %v", err)
		}
		if roundTrip.Type != part.Type || roundTrip.Text != part.Text || roundTrip.URL != part.URL ||
			roundTrip.MediaHash != part.MediaHash || roundTrip.MIME != part.MIME || roundTrip.Name != part.Name || roundTrip.Size != part.Size {
			t.Fatalf("round-trip mismatch: %+v vs %+v", roundTrip, part)
		}
	})
}

func newFuzzAnthropicProvider(t *testing.T, body []byte, contentType string) *AnthropicProvider {
	t.Helper()
	provider, err := NewAnthropicProvider(AnthropicConfig{
		BaseURL: "http://127.0.0.1:1/v1",
		APIKey:  "fuzz-anthropic-key",
		Model:   "fuzz-model",
		Timeout: time.Second,
		HTTPClient: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			_, _ = io.Copy(io.Discard, io.LimitReader(r.Body, 1<<20))
			header := make(http.Header)
			if contentType != "" {
				header.Set("Content-Type", contentType)
			}
			return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Header: header, Body: io.NopCloser(bytes.NewReader(body))}, nil
		})},
	})
	if err != nil {
		t.Fatalf("NewAnthropicProvider: %v", err)
	}
	return provider
}

func FuzzAnthropicSSEStreams(f *testing.F) {
	for _, seed := range [][]byte{
		[]byte("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":1}}}\n\nevent: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\nevent: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"hi\"}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"),
		[]byte("event: message_start\ndata: {\"type\":\"message_start\"}\n\nevent: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"t1\",\"name\":\"f\",\"input\":{}}}\n\nevent: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"a\\\":\"}}\n\nevent: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"1}\"}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"),
		[]byte("event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"busy\"}}\n\n"),
		[]byte("event: content_block_delta\ndata: not-json\n\n"),
		[]byte("event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"),
		[]byte(""),
		[]byte("data: {\"type\":\"message_start\"}"),
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 64<<10 {
			return
		}
		provider := newFuzzAnthropicProvider(t, data, "text/event-stream")
		type outcome struct {
			content   string
			reasoning string
			calls     []ToolCall
			done      bool
			finals    int
			err       error
		}
		run := func() outcome {
			var out outcome
			var content, reasoning strings.Builder
			out.err = provider.Stream(context.Background(), Request{Messages: []Message{{Role: RoleUser, Content: "hi"}}}, func(d Delta) error {
				content.WriteString(d.Content)
				reasoning.WriteString(d.Reasoning)
				if len(d.ToolCalls) > 0 {
					out.calls = append([]ToolCall(nil), d.ToolCalls...)
				}
				if d.Done {
					out.done = true
					out.finals++
				}
				return nil
			})
			out.content = content.String()
			out.reasoning = reasoning.String()
			return out
		}
		first := run()
		second := run()
		if (first.err == nil) != (second.err == nil) || first.content != second.content ||
			first.reasoning != second.reasoning || first.done != second.done || first.finals != second.finals ||
			len(first.calls) != len(second.calls) {
			t.Fatalf("Anthropic stream not deterministic: %+v vs %+v", first, second)
		}
		for i := range first.calls {
			if first.calls[i].ID != second.calls[i].ID || first.calls[i].Name != second.calls[i].Name ||
				string(first.calls[i].Arguments) != string(second.calls[i].Arguments) {
				t.Fatalf("tool call %d differs: %+v vs %+v", i, first.calls[i], second.calls[i])
			}
			if !first.calls[i].Arguments.IsValid() {
				t.Fatalf("tool call[%d] arguments invalid: %q", i, first.calls[i].Arguments)
			}
		}
		if first.err == nil && (!first.done || first.finals != 1) {
			t.Fatalf("successful Anthropic stream must emit exactly one Done: %+v", first)
		}
	})
}
