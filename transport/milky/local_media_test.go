package milky

import (
	"context"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func newLocalMediaAdapter(t *testing.T, baseURL string) *Adapter {
	t.Helper()
	a, err := New(Config{
		Account: identity.AccountRef{Tenant: "t", Platform: "milky", Account: "1"},
		BaseURL: baseURL,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return a
}

func writeMediaFile(t *testing.T, name string, data []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
	return path
}

func segmentWithPath(typ event.SegmentType, path string) event.Segment {
	raw, _ := jsonx.Marshal(path)
	return event.Segment{
		Type:  typ,
		Name:  filepath.Base(path),
		Extra: map[string]jsonx.RawMessage{"file_path": raw},
	}
}

type encodedMilkySegment struct {
	Type string         `json:"type"`
	Data map[string]any `json:"data"`
}

func encodeMilkySend(t *testing.T, a *Adapter, segs []event.Segment) (transport.RawCommand, []encodedMilkySegment) {
	t.Helper()
	cmd, err := a.Encode(effect.Effect{
		Action:  effect.ActionSend,
		Chat:    event.Chat{ID: "20002", IsGroup: true},
		Message: effect.Message{Segments: segs},
	})
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	var call struct {
		Method string `json:"method"`
		Params struct {
			Message []encodedMilkySegment `json:"message"`
		} `json:"params"`
	}
	if err := jsonx.Unmarshal(cmd.Payload, &call); err != nil {
		t.Fatalf("decode command: %v", err)
	}
	if call.Method != "send_group_message" {
		t.Fatalf("method = %q, want send_group_message", call.Method)
	}
	return cmd, call.Params.Message
}

// TestMilkyEncodeLocalImageUsesDataURI593 回归 #593：本地图片 file_path 必须
// 编码为 Milky 官方 uri 字段的 base64:// 数据，不能输出空 resource_id；
// Send 直接发送带 uri 的 send_group_message 载荷。
func TestMilkyEncodeLocalImageUsesDataURI593(t *testing.T) {
	content := []byte("\x89PNG\r\n\x1a\nlocal-image-593")
	path := writeMediaFile(t, "local image.png", content)
	a := newLocalMediaAdapter(t, "http://127.0.0.1:1")
	_, msg := encodeMilkySend(t, a, []event.Segment{segmentWithPath(event.SegmentImage, path)})
	if len(msg) != 1 || msg[0].Type != "image" {
		t.Fatalf("message = %+v", msg)
	}
	uri, _ := msg[0].Data["uri"].(string)
	if !strings.HasPrefix(uri, "base64://") {
		t.Fatalf("uri = %q, want base64:// data URI (data=%+v)", uri, msg[0].Data)
	}
	decoded, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(uri, "base64://"))
	if err != nil || string(decoded) != string(content) {
		t.Fatalf("decoded uri = %q err=%v, want original bytes", decoded, err)
	}
	if rid, ok := msg[0].Data["resource_id"]; ok && rid != "" {
		t.Fatalf("unexpected resource_id field in Milky outgoing image: %+v", msg[0].Data)
	}

	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/send_group_message" {
			t.Errorf("unexpected Milky API path %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		_ = jsonx.Unmarshal(raw, &got)
		_, _ = w.Write([]byte(`{"status":"ok","retcode":0,"data":{"message_seq":77}}`))
	}))
	t.Cleanup(srv.Close)
	sendAdapter := newLocalMediaAdapter(t, srv.URL)
	sendCmd, err := sendAdapter.Encode(effect.Effect{
		Action:  effect.ActionSend,
		Chat:    event.Chat{ID: "20002", IsGroup: true},
		Message: effect.Message{Segments: []event.Segment{segmentWithPath(event.SegmentImage, path)}},
	})
	if err != nil {
		t.Fatalf("Encode send: %v", err)
	}
	receipt, err := sendAdapter.Send(context.Background(), sendCmd)
	if err != nil || receipt != "77" {
		t.Fatalf("Send = %q %v, want 77", receipt, err)
	}
	raw, _ := jsonx.Marshal(got)
	if !strings.Contains(string(raw), `"uri":"base64://`) || strings.Contains(string(raw), `"resource_id"`) {
		t.Fatalf("sent payload = %s", raw)
	}

	// URL 图片保持 uri 原样编码。
	_, urlMsg := encodeMilkySend(t, a, []event.Segment{{Type: event.SegmentImage, URL: "https://cdn.example/a.png"}})
	if len(urlMsg) != 1 || urlMsg[0].Type != "image" || urlMsg[0].Data["uri"] != "https://cdn.example/a.png" {
		t.Fatalf("url image = %+v", urlMsg)
	}
	if _, ok := urlMsg[0].Data["resource_id"]; ok {
		t.Fatalf("url image unexpectedly encoded resource_id: %+v", urlMsg[0].Data)
	}
}

// TestMilkyEncodeLocalAudioVideoUseDataURI593 覆盖语音/视频本地路径同样使用
// uri 字段，而不是把本地路径塞进 resource_id 或输出空值。
func TestMilkyEncodeLocalAudioVideoUseDataURI593(t *testing.T) {
	a := newLocalMediaAdapter(t, "http://127.0.0.1:1")
	for _, tc := range []struct {
		name     string
		segType  event.SegmentType
		wantType string
		content  string
	}{
		{"local audio", event.SegmentAudio, "record", "audio-bytes"},
		{"local video", event.SegmentVideo, "video", "video-bytes"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := writeMediaFile(t, "clip.bin", []byte(tc.content))
			_, msg := encodeMilkySend(t, a, []event.Segment{segmentWithPath(tc.segType, path)})
			if len(msg) != 1 || msg[0].Type != tc.wantType {
				t.Fatalf("message = %+v, want type %s", msg, tc.wantType)
			}
			uri, _ := msg[0].Data["uri"].(string)
			if uri != "base64://"+base64.StdEncoding.EncodeToString([]byte(tc.content)) {
				t.Fatalf("uri = %q", uri)
			}
			if rid, ok := msg[0].Data["resource_id"]; ok && rid != "" {
				t.Fatalf("unexpected resource_id in %s", tc.name)
			}
		})
	}
}

// TestMilkyEncodeLocalMediaErrors593 验证缺失/目录/空/超限/畸形路径与既无
// URL 又无 file_path 的媒体段都在 Encode 返回可操作错误且不产生 payload。
func TestMilkyEncodeLocalMediaErrors593(t *testing.T) {
	a := newLocalMediaAdapter(t, "http://127.0.0.1:1")
	dir := t.TempDir()
	empty := filepath.Join(dir, "empty.png")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatalf("write empty: %v", err)
	}
	oversize := filepath.Join(dir, "huge.png")
	f, err := os.Create(oversize)
	if err != nil {
		t.Fatalf("create oversize: %v", err)
	}
	if err := f.Truncate(milkyMaxMediaBytes + 1); err != nil {
		_ = f.Close()
		t.Fatalf("truncate oversize: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close oversize: %v", err)
	}

	cases := []struct {
		name string
		seg  event.Segment
		want string
	}{
		{
			name: "missing local file",
			seg:  segmentWithPath(event.SegmentImage, filepath.Join(dir, "missing.png")),
			want: "open local image file",
		},
		{
			name: "directory path",
			seg:  segmentWithPath(event.SegmentImage, dir),
			want: "is a directory",
		},
		{
			name: "empty local file",
			seg:  segmentWithPath(event.SegmentImage, empty),
			want: "is empty",
		},
		{
			name: "oversize local file",
			seg:  segmentWithPath(event.SegmentImage, oversize),
			want: "exceeds",
		},
		{
			name: "malformed file_path",
			seg: event.Segment{Type: event.SegmentImage, Extra: map[string]jsonx.RawMessage{
				"file_path": jsonx.RawMessage(`123`),
			}},
			want: "invalid file_path",
		},
		{
			name: "empty file_path",
			seg: event.Segment{Type: event.SegmentImage, Extra: map[string]jsonx.RawMessage{
				"file_path": jsonx.RawMessage(`""`),
			}},
			want: "empty file_path",
		},
		{
			name: "no url or file_path",
			seg:  event.Segment{Type: event.SegmentImage},
			want: "requires url or file_path",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cmd, err := a.Encode(effect.Effect{
				Action:  effect.ActionSend,
				Chat:    event.Chat{ID: "20002", IsGroup: true},
				Message: effect.Message{Segments: []event.Segment{tc.seg}},
			})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Encode err = %v, want substring %q", err, tc.want)
			}
			if len(cmd.Payload) != 0 {
				t.Fatalf("failed encode produced payload: %s", cmd.Payload)
			}
		})
	}

	// 合并转发节点内的本地媒体错误也必须传播，不能静默发送无媒体 forward。
	missing := segmentWithPath(event.SegmentImage, filepath.Join(dir, "missing.png"))
	if _, err := a.Encode(effect.Effect{
		Action: effect.ActionSend,
		Chat:   event.Chat{ID: "20002", IsGroup: true},
		Message: effect.Message{Forward: []effect.ForwardNode{{
			Name:     "broken",
			Segments: []event.Segment{missing},
		}}},
	}); err == nil || !strings.Contains(err.Error(), "missing.png") {
		t.Fatalf("forward local media error = %v, want missing path", err)
	}
}

// TestMilkyEncodeLocalMediaConcurrent593 验证并发 Encode 同一本地文件输出
// 确定且无数据竞争（payload 互不污染）。
func TestMilkyEncodeLocalMediaConcurrent593(t *testing.T) {
	content := []byte("\x89PNG\r\n\x1a\nconcurrent-image")
	path := writeMediaFile(t, "concurrent.png", content)
	a := newLocalMediaAdapter(t, "http://127.0.0.1:1")
	wantURI := "base64://" + base64.StdEncoding.EncodeToString(content)
	const workers = 16
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for range workers {
		wg.Go(func() {
			cmd, err := a.Encode(effect.Effect{
				Action:  effect.ActionSend,
				Chat:    event.Chat{ID: "20002", IsGroup: true},
				Message: effect.Message{Segments: []event.Segment{segmentWithPath(event.SegmentImage, path)}},
			})
			if err != nil {
				errs <- err
				return
			}
			var call struct {
				Params struct {
					Message []encodedMilkySegment `json:"message"`
				} `json:"params"`
			}
			if err := jsonx.Unmarshal(cmd.Payload, &call); err != nil {
				errs <- err
				return
			}
			if len(call.Params.Message) != 1 || call.Params.Message[0].Data["uri"] != wantURI {
				errs <- errUnexpectedPayload
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent Encode error: %v", err)
		}
	}
}

var errUnexpectedPayload = &payloadError{}

type payloadError struct{}

func (*payloadError) Error() string { return "unexpected concurrent Milky payload" }
