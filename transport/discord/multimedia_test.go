package discord

// multimedia_test.go 回归 #543：Discord ActionSend 的多本地附件、URL+本地混合、
// 超限/缺失/取消错误与 MultiMedia 能力一致性。全部使用本地 httptest mock，
// 不访问真实 Discord API，也不依赖时间猜测。

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

type encodedDiscordCall struct {
	Method string `json:"method"`
	Params struct {
		ChannelID string   `json:"channel_id"`
		Content   string   `json:"content"`
		FilePath  string   `json:"file_path"`
		FilePaths []string `json:"file_paths"`
		Token     string   `json:"token"`
	} `json:"params"`
}

func decodeEncodedDiscordCall(t *testing.T, raw transport.RawCommand) encodedDiscordCall {
	t.Helper()
	var call encodedDiscordCall
	if err := jsonx.Unmarshal(raw.Payload, &call); err != nil {
		t.Fatalf("解码 Encode payload 失败: %v (%s)", err, raw.Payload)
	}
	return call
}

func withLocalPath(t *testing.T, seg event.Segment, path string) event.Segment {
	t.Helper()
	raw, err := jsonx.Marshal(path)
	if err != nil {
		t.Fatalf("marshal file_path: %v", err)
	}
	seg.Extra = map[string]jsonx.RawMessage{"file_path": raw}
	return seg
}

func localPathSegment(t *testing.T, typ event.SegmentType, path string) event.Segment {
	t.Helper()
	return withLocalPath(t, event.Segment{Type: typ, Name: filepath.Base(path)}, path)
}

// TestEncodeMultiLocalMediaSegments543 验证 Encode 的本地文件、文本+多文件、
// URL+本地混合、重复路径与空/非法路径的确定语义。
func TestEncodeMultiLocalMediaSegments543(t *testing.T) {
	a := newAdapter(t)
	dir := t.TempDir()
	pathA := filepath.Join(dir, "a.png")
	pathB := filepath.Join(dir, "b.bin")
	const urlFirst, urlSecond = "https://cdn.example/one.png", "https://cdn.example/two.zip"

	cases := []struct {
		name             string
		segments         []event.Segment
		wantErrSubstr    string
		wantUnsupported  bool
		wantMethod       string
		wantContent      string
		wantFiles        []string
		wantFilePathOnly bool
	}{
		{
			name:             "single_local_unchanged",
			segments:         []event.Segment{localPathSegment(t, event.SegmentImage, pathA)},
			wantMethod:       "send_file",
			wantContent:      "",
			wantFiles:        []string{pathA},
			wantFilePathOnly: true,
		},
		{
			name: "two_local_files",
			segments: []event.Segment{
				localPathSegment(t, event.SegmentImage, pathA),
				localPathSegment(t, event.SegmentFile, pathB),
			},
			wantMethod:  "send_file",
			wantContent: "",
			wantFiles:   []string{pathA, pathB},
		},
		{
			name: "text_and_two_local_files",
			segments: []event.Segment{
				{Type: event.SegmentText, Text: "caption"},
				localPathSegment(t, event.SegmentImage, pathA),
				localPathSegment(t, event.SegmentFile, pathB),
			},
			wantMethod:  "send_file",
			wantContent: "caption",
			wantFiles:   []string{pathA, pathB},
		},
		{
			name: "url_and_local_mix",
			segments: []event.Segment{
				{Type: event.SegmentText, Text: "caption"},
				{Type: event.SegmentImage, URL: urlFirst},
				localPathSegment(t, event.SegmentImage, pathA),
				{Type: event.SegmentFile, URL: urlSecond},
				localPathSegment(t, event.SegmentFile, pathB),
			},
			wantMethod:  "send_file",
			wantContent: "caption\n" + urlFirst + "\n" + urlSecond,
			wantFiles:   []string{pathA, pathB},
		},
		{
			name: "url_only_unchanged",
			segments: []event.Segment{
				{Type: event.SegmentText, Text: "caption"},
				{Type: event.SegmentImage, URL: urlFirst},
				{Type: event.SegmentImage, URL: urlSecond},
			},
			wantMethod:  "send",
			wantContent: "caption\n" + urlFirst + "\n" + urlSecond,
			wantFiles:   nil,
		},
		{
			name: "duplicate_local_path_preserved",
			segments: []event.Segment{
				localPathSegment(t, event.SegmentImage, pathA),
				localPathSegment(t, event.SegmentImage, pathA),
			},
			wantMethod:  "send_file",
			wantContent: "",
			wantFiles:   []string{pathA, pathA},
		},
		{
			name: "local_path_takes_precedence_over_url",
			segments: []event.Segment{
				withLocalPath(t, event.Segment{Type: event.SegmentImage, URL: "https://cdn.example/ignored.png"}, pathA),
			},
			wantMethod:  "send_file",
			wantContent: "",
			wantFiles:   []string{pathA},
		},
		{
			name: "empty_file_path_rejected",
			segments: []event.Segment{
				withLocalPath(t, event.Segment{Type: event.SegmentImage}, ""),
			},
			wantErrSubstr: "empty file_path",
		},
		{
			name: "invalid_file_path_rejected",
			segments: []event.Segment{{
				Type:  event.SegmentImage,
				Extra: map[string]jsonx.RawMessage{"file_path": jsonx.RawMessage(`123`)},
			}},
			wantErrSubstr: "invalid file_path",
		},
		{
			name: "media_without_url_or_file_path_rejected",
			segments: []event.Segment{
				{Type: event.SegmentImage},
			},
			wantErrSubstr: "requires url or file_path",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := a.Encode(effect.Effect{
				Action:  effect.ActionSend,
				Chat:    event.Chat{ID: "c1"},
				Message: effect.Message{Segments: tc.segments},
			})
			if tc.wantErrSubstr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErrSubstr) {
					t.Fatalf("Encode err = %v, want substring %q", err, tc.wantErrSubstr)
				}
				if len(raw.Payload) != 0 {
					t.Fatalf("失败时不应产出 payload: %s", raw.Payload)
				}
				if tc.wantUnsupported && !errors.Is(err, transport.ErrNotSupported) {
					t.Fatalf("err = %v, want errors.Is(err, transport.ErrNotSupported)", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Encode: %v", err)
			}
			call := decodeEncodedDiscordCall(t, raw)
			if call.Method != tc.wantMethod {
				t.Fatalf("method = %q, want %q", call.Method, tc.wantMethod)
			}
			if call.Params.Content != tc.wantContent {
				t.Fatalf("content = %q, want %q", call.Params.Content, tc.wantContent)
			}
			if !reflect.DeepEqual(call.Params.FilePaths, tc.wantFiles) {
				t.Fatalf("file_paths = %#v, want %#v", call.Params.FilePaths, tc.wantFiles)
			}
			if len(tc.wantFiles) > 0 {
				if call.Params.FilePath != tc.wantFiles[0] {
					t.Fatalf("file_path = %q, want first path %q", call.Params.FilePath, tc.wantFiles[0])
				}
			} else if call.Params.FilePath != "" {
				t.Fatalf("无本地文件却编码了 file_path = %q", call.Params.FilePath)
			}
		})
	}
}

func TestEncodeLocalFileLimitReturnsTypedError543(t *testing.T) {
	a := newAdapter(t)
	dir := t.TempDir()
	segments := make([]event.Segment, 0, maxLocalFilesPerMessage+1)
	for i := range maxLocalFilesPerMessage {
		segments = append(segments, localPathSegment(t, event.SegmentImage, filepath.Join(dir, fmt.Sprintf("f%d.png", i))))
	}
	raw, err := a.Encode(effect.Effect{
		Action:  effect.ActionSend,
		Chat:    event.Chat{ID: "c1"},
		Message: effect.Message{Segments: segments},
	})
	if err != nil {
		t.Fatalf("恰好 %d 个本地文件应允许编码: %v", maxLocalFilesPerMessage, err)
	}
	call := decodeEncodedDiscordCall(t, raw)
	if len(call.Params.FilePaths) != maxLocalFilesPerMessage {
		t.Fatalf("file_paths 数量 = %d, want %d", len(call.Params.FilePaths), maxLocalFilesPerMessage)
	}

	over := append(append([]event.Segment(nil), segments...),
		localPathSegment(t, event.SegmentImage, filepath.Join(dir, "overflow.png")))
	raw, err = a.Encode(effect.Effect{
		Action:  effect.ActionSend,
		Chat:    event.Chat{ID: "c1"},
		Message: effect.Message{Segments: over},
	})
	if err == nil || !errors.Is(err, transport.ErrNotSupported) {
		t.Fatalf("超过上限 Encode err = %v, want typed ErrNotSupported", err)
	}
	if !strings.Contains(err.Error(), "at most 10") {
		t.Fatalf("超限错误信息不明确: %v", err)
	}
	if len(raw.Payload) != 0 {
		t.Fatalf("超限时不应产出 payload: %s", raw.Payload)
	}
}

func TestEncodeInteractionsFollowupMultiLocalFiles543(t *testing.T) {
	a, err := New(Config{
		Account:    identity.AccountRef{Tenant: "t", Platform: "discord", Account: "1"},
		Token:      "tok",
		Mode:       "interactions",
		ListenAddr: "127.0.0.1:0",
		PublicKey:  strings.Repeat("0", 64),
	})
	if err != nil {
		t.Fatalf("New interactions: %v", err)
	}
	a.putTicket("receipt-543", "itok")
	dir := t.TempDir()
	pathA := filepath.Join(dir, "a.png")
	pathB := filepath.Join(dir, "b.bin")
	raw, err := a.Encode(effect.Effect{
		Action:  effect.ActionSend,
		ReplyTo: "receipt-543",
		Chat:    event.Chat{ID: "c1"},
		Message: effect.Message{Segments: []event.Segment{
			{Type: event.SegmentText, Text: "reply"},
			localPathSegment(t, event.SegmentImage, pathA),
			localPathSegment(t, event.SegmentFile, pathB),
		}},
	})
	if err != nil {
		t.Fatalf("Encode followup: %v", err)
	}
	call := decodeEncodedDiscordCall(t, raw)
	if call.Method != "followup" || call.Params.Token != "itok" {
		t.Fatalf("followup method/token = %q/%q", call.Method, call.Params.Token)
	}
	if call.Params.Content != "reply" {
		t.Fatalf("followup content = %q, want reply", call.Params.Content)
	}
	if !reflect.DeepEqual(call.Params.FilePaths, []string{pathA, pathB}) {
		t.Fatalf("followup file_paths = %#v, want %#v", call.Params.FilePaths, []string{pathA, pathB})
	}
}

type discordUploadPart struct {
	Name string
	Body string
}

type discordUploadPayload struct {
	Content string `json:"content"`
	Flags   int64  `json:"flags"`
}

type discordUpload struct {
	Path   string
	Files  []discordUploadPart
	Params discordUploadPayload
}

type discordUploadRecorder struct {
	mu      sync.Mutex
	uploads []discordUpload
	total   atomic.Int64
	fail    atomic.Int32
}

func (r *discordUploadRecorder) add(u discordUpload) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.uploads = append(r.uploads, u)
}

func (r *discordUploadRecorder) snapshot() ([]discordUpload, int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]discordUpload(nil), r.uploads...), r.total.Load()
}

func captureDiscordUpload(t *testing.T, r *http.Request, rec *discordUploadRecorder) {
	t.Helper()
	upload := discordUpload{Path: r.URL.Path}
	mediaType, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "multipart/form-data" {
		t.Errorf("Content-Type = %q (%v), want multipart/form-data", r.Header.Get("Content-Type"), err)
		return
	}
	reader := multipart.NewReader(r.Body, params["boundary"])
	for {
		part, err := reader.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Errorf("读取 multipart 失败: %v", err)
			return
		}
		body, readErr := io.ReadAll(part)
		_ = part.Close()
		if readErr != nil {
			t.Errorf("读取 multipart part 失败: %v", readErr)
			return
		}
		switch name := part.FormName(); {
		case name == "payload_json":
			if err := jsonx.Unmarshal(body, &upload.Params); err != nil {
				t.Errorf("解析 payload_json 失败: %v (%s)", err, body)
			}
		case strings.HasPrefix(name, "files["):
			upload.Files = append(upload.Files, discordUploadPart{Name: part.FileName(), Body: string(body)})
		default:
			t.Errorf("意外的 multipart 字段 %q", name)
		}
	}
	rec.add(upload)
}

// newDiscordUploadTestServer 构造本地 fake Discord REST：解析 multipart 并记录
// payload_json 与全部 files[i]；支持测试切换 500 失败。
func newDiscordUploadTestServer(t *testing.T, rec *discordUploadRecorder) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.total.Add(1)
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v9/users/@me":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"app-1","username":"bot"}`)
		case r.Method == http.MethodPost && r.URL.Path == "/api/v9/channels/c1/messages":
			captureDiscordUpload(t, r, rec)
			if status := rec.fail.Load(); status != 0 {
				w.WriteHeader(int(status))
				_, _ = io.WriteString(w, `{"message":"forced failure","code":0}`)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"sent-multi","channel_id":"c1"}`)
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/api/v9/webhooks/app-1/itok"):
			captureDiscordUpload(t, r, rec)
			if status := rec.fail.Load(); status != 0 {
				w.WriteHeader(int(status))
				_, _ = io.WriteString(w, `{"message":"forced failure","code":0}`)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"follow-multi","channel_id":"c1"}`)
		default:
			t.Errorf("意外的 Discord REST 请求 %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func newDiscordSessionForServer(t *testing.T, srv *httptest.Server) *Adapter {
	t.Helper()
	a := newAdapter(t)
	s, err := discordgo.New("Bot tok")
	if err != nil {
		t.Fatalf("discordgo.New: %v", err)
	}
	s.Client = mockDiscordClient(t, srv)
	a.session = s
	t.Cleanup(func() { _ = a.Close(context.Background()) })
	return a
}

func writeLocalFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
	return path
}

// TestSendMultiLocalFilesUploadsAllAttachments543 验证真实 Send 路径通过一次
// multipart 请求上传全部本地附件，同时保留文本与 URL 内容。
func TestSendMultiLocalFilesUploadsAllAttachments543(t *testing.T) {
	dir := t.TempDir()
	pathA := writeLocalFile(t, dir, "alpha.png", "alpha-bytes")
	pathB := writeLocalFile(t, dir, "beta.bin", "beta-bytes")
	const urlFirst, urlSecond = "https://cdn.example/one.png", "https://cdn.example/two.zip"

	rec := &discordUploadRecorder{}
	srv := newDiscordUploadTestServer(t, rec)
	a := newDiscordSessionForServer(t, srv)
	raw, err := a.Encode(effect.Effect{
		Action: effect.ActionSend,
		Chat:   event.Chat{ID: "c1"},
		Message: effect.Message{Segments: []event.Segment{
			{Type: event.SegmentText, Text: "caption"},
			{Type: event.SegmentImage, URL: urlFirst},
			localPathSegment(t, event.SegmentImage, pathA),
			{Type: event.SegmentFile, URL: urlSecond},
			localPathSegment(t, event.SegmentFile, pathB),
		}},
	})
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	receipt, err := a.Send(context.Background(), raw)
	if err != nil || receipt != "sent-multi" {
		t.Fatalf("Send = %q %v, want sent-multi nil", receipt, err)
	}
	uploads, total := rec.snapshot()
	if total != 1 || len(uploads) != 1 {
		t.Fatalf("HTTP 请求 = %d，multipart 上传 = %d，want 1/1", total, len(uploads))
	}
	up := uploads[0]
	if up.Path != "/api/v9/channels/c1/messages" {
		t.Fatalf("上传路径 = %q", up.Path)
	}
	wantContent := "caption\n" + urlFirst + "\n" + urlSecond
	if up.Params.Content != wantContent {
		t.Fatalf("multipart content = %q, want %q", up.Params.Content, wantContent)
	}
	wantFiles := []discordUploadPart{
		{Name: "alpha.png", Body: "alpha-bytes"},
		{Name: "beta.bin", Body: "beta-bytes"},
	}
	if !reflect.DeepEqual(up.Files, wantFiles) {
		t.Fatalf("multipart files = %#v, want %#v", up.Files, wantFiles)
	}

	t.Run("duplicate_path_sent_twice", func(t *testing.T) {
		rec := &discordUploadRecorder{}
		srv := newDiscordUploadTestServer(t, rec)
		a := newDiscordSessionForServer(t, srv)
		raw, err := a.Encode(effect.Effect{
			Action: effect.ActionSend,
			Chat:   event.Chat{ID: "c1"},
			Message: effect.Message{Segments: []event.Segment{
				localPathSegment(t, event.SegmentImage, pathA),
				localPathSegment(t, event.SegmentImage, pathA),
			}},
		})
		if err != nil {
			t.Fatalf("Encode duplicate: %v", err)
		}
		if receipt, err := a.Send(context.Background(), raw); err != nil || receipt != "sent-multi" {
			t.Fatalf("Send duplicate = %q %v", receipt, err)
		}
		uploads, _ := rec.snapshot()
		if len(uploads) != 1 || len(uploads[0].Files) != 2 {
			t.Fatalf("重复路径发送的附件 = %+v, want 2", uploads)
		}
		for i, file := range uploads[0].Files {
			if file.Name != "alpha.png" || file.Body != "alpha-bytes" {
				t.Fatalf("files[%d] = %+v, want alpha.png/alpha-bytes", i, file)
			}
		}
	})
}

// TestSendInteractionsFollowupMultiLocalFiles543 验证 interactions/followup
// 同样通过一次 webhook multipart 上传全部本地附件。
func TestSendInteractionsFollowupMultiLocalFiles543(t *testing.T) {
	dir := t.TempDir()
	pathA := writeLocalFile(t, dir, "alpha.png", "alpha-bytes")
	pathB := writeLocalFile(t, dir, "beta.bin", "beta-bytes")
	rec := &discordUploadRecorder{}
	srv := newDiscordUploadTestServer(t, rec)
	a := newDiscordSessionForServer(t, srv)
	a.putTicket("receipt-543", "itok")
	raw, err := a.Encode(effect.Effect{
		Action:  effect.ActionSend,
		ReplyTo: "receipt-543",
		Chat:    event.Chat{ID: "c1"},
		Message: effect.Message{
			Ephemeral: true,
			Segments: []event.Segment{
				{Type: event.SegmentText, Text: "reply"},
				localPathSegment(t, event.SegmentImage, pathA),
				localPathSegment(t, event.SegmentFile, pathB),
			},
		},
	})
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	receipt, err := a.Send(context.Background(), raw)
	if err != nil || receipt != "follow-multi" {
		t.Fatalf("Send followup = %q %v, want follow-multi nil", receipt, err)
	}
	uploads, _ := rec.snapshot()
	if len(uploads) != 1 {
		t.Fatalf("webhook 上传次数 = %d, want 1", len(uploads))
	}
	up := uploads[0]
	if !strings.HasPrefix(up.Path, "/api/v9/webhooks/app-1/itok") {
		t.Fatalf("webhook path = %q", up.Path)
	}
	if up.Params.Content != "reply" || up.Params.Flags != int64(discordgo.MessageFlagsEphemeral) {
		t.Fatalf("webhook payload = %+v", up.Params)
	}
	wantFiles := []discordUploadPart{
		{Name: "alpha.png", Body: "alpha-bytes"},
		{Name: "beta.bin", Body: "beta-bytes"},
	}
	if !reflect.DeepEqual(up.Files, wantFiles) {
		t.Fatalf("webhook files = %#v, want %#v", up.Files, wantFiles)
	}
}

// TestSendMultiLocalFilesFailureRetriesAllAttachments543 验证上传失败不返回
// 成功 receipt，重试时重新发送全部附件而不是丢掉后续文件。
func TestSendMultiLocalFilesFailureRetriesAllAttachments543(t *testing.T) {
	dir := t.TempDir()
	pathA := writeLocalFile(t, dir, "alpha.png", "alpha-bytes")
	pathB := writeLocalFile(t, dir, "beta.bin", "beta-bytes")
	rec := &discordUploadRecorder{}
	rec.fail.Store(http.StatusInternalServerError)
	srv := newDiscordUploadTestServer(t, rec)
	a := newDiscordSessionForServer(t, srv)
	raw, err := a.Encode(effect.Effect{
		Action: effect.ActionSend,
		Chat:   event.Chat{ID: "c1"},
		Message: effect.Message{Segments: []event.Segment{
			{Type: event.SegmentText, Text: "retry"},
			localPathSegment(t, event.SegmentImage, pathA),
			localPathSegment(t, event.SegmentFile, pathB),
		}},
	})
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	receipt, err := a.Send(context.Background(), raw)
	if err == nil || receipt != "" {
		t.Fatalf("失败 Send = %q %v, want empty receipt + error", receipt, err)
	}
	uploads, _ := rec.snapshot()
	if len(uploads) != 1 || len(uploads[0].Files) != 2 {
		t.Fatalf("首次上传 = %+v, want 2 files", uploads)
	}
	rec.fail.Store(0)
	receipt, err = a.Send(context.Background(), raw)
	if err != nil || receipt != "sent-multi" {
		t.Fatalf("重试 Send = %q %v, want sent-multi nil", receipt, err)
	}
	uploads, _ = rec.snapshot()
	if len(uploads) != 2 {
		t.Fatalf("重试后上传次数 = %d, want 2", len(uploads))
	}
	for i, up := range uploads {
		if len(up.Files) != 2 || up.Files[0].Name != "alpha.png" || up.Files[1].Name != "beta.bin" {
			t.Fatalf("第 %d 次上传缺少附件: %+v", i+1, up.Files)
		}
	}
}

// TestSendMultiLocalFilesFailsBeforeUpload543 验证缺失后续文件、超限旧命令都
// 在发请求前失败，不产生部分成功。
func TestSendMultiLocalFilesFailsBeforeUpload543(t *testing.T) {
	dir := t.TempDir()
	pathA := writeLocalFile(t, dir, "alpha.png", "alpha-bytes")
	missing := filepath.Join(dir, "missing.bin")

	t.Run("missing_second_file", func(t *testing.T) {
		rec := &discordUploadRecorder{}
		srv := newDiscordUploadTestServer(t, rec)
		a := newDiscordSessionForServer(t, srv)
		raw, err := a.Encode(effect.Effect{
			Action: effect.ActionSend,
			Chat:   event.Chat{ID: "c1"},
			Message: effect.Message{Segments: []event.Segment{
				localPathSegment(t, event.SegmentImage, pathA),
				localPathSegment(t, event.SegmentFile, missing),
			}},
		})
		if err != nil {
			t.Fatalf("Encode: %v", err)
		}
		receipt, err := a.Send(context.Background(), raw)
		if err == nil || receipt != "" {
			t.Fatalf("缺失文件 Send = %q %v, want empty receipt + error", receipt, err)
		}
		if !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("缺失文件 err = %v, want os.ErrNotExist", err)
		}
		if _, total := rec.snapshot(); total != 0 {
			t.Fatalf("缺失文件仍发出了 %d 个 HTTP 请求", total)
		}
	})

	t.Run("raw_command_over_limit", func(t *testing.T) {
		rec := &discordUploadRecorder{}
		srv := newDiscordUploadTestServer(t, rec)
		a := newDiscordSessionForServer(t, srv)
		paths := make([]string, maxLocalFilesPerMessage+1)
		for i := range paths {
			paths[i] = filepath.Join(dir, fmt.Sprintf("f%d.png", i))
		}
		payload, err := jsonx.Marshal(map[string]any{
			"method": "send_file",
			"params": map[string]any{
				"channel_id": "c1",
				"content":    "",
				"file_paths": paths,
			},
			"message": effect.Message{},
		})
		if err != nil {
			t.Fatalf("marshal raw command: %v", err)
		}
		receipt, err := a.Send(context.Background(), transport.RawCommand{Payload: payload})
		if err == nil || !errors.Is(err, transport.ErrNotSupported) || receipt != "" {
			t.Fatalf("超限 RawCommand Send = %q %v, want empty receipt + ErrNotSupported", receipt, err)
		}
		if _, total := rec.snapshot(); total != 0 {
			t.Fatalf("超限 RawCommand 仍发出了 %d 个 HTTP 请求", total)
		}
	})
}

// TestSendMultiLocalFilesHonorsContextCancellation543 验证预取消与上传途中取消
// 都不会返回成功 receipt。
func TestSendMultiLocalFilesHonorsContextCancellation543(t *testing.T) {
	dir := t.TempDir()
	pathA := writeLocalFile(t, dir, "alpha.png", "alpha-bytes")
	pathB := writeLocalFile(t, dir, "beta.bin", "beta-bytes")
	rec := &discordUploadRecorder{}
	srv := newDiscordUploadTestServer(t, rec)
	a := newDiscordSessionForServer(t, srv)
	raw, err := a.Encode(effect.Effect{
		Action: effect.ActionSend,
		Chat:   event.Chat{ID: "c1"},
		Message: effect.Message{Segments: []event.Segment{
			localPathSegment(t, event.SegmentImage, pathA),
			localPathSegment(t, event.SegmentFile, pathB),
		}},
	})
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}

	t.Run("pre_canceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		receipt, err := a.Send(ctx, raw)
		if !errors.Is(err, context.Canceled) || receipt != "" {
			t.Fatalf("预取消 Send = %q %v, want empty receipt + context.Canceled", receipt, err)
		}
	})

	t.Run("cancel_during_upload", func(t *testing.T) {
		entered := make(chan struct{})
		release := make(chan struct{})
		var enteredOnce, releaseOnce sync.Once
		unblock := func() { releaseOnce.Do(func() { close(release) }) }
		defer unblock()
		blocked := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost {
				enteredOnce.Do(func() { close(entered) })
				select {
				case <-r.Context().Done():
				case <-release:
				}
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"app-1","username":"bot"}`)
		}))
		t.Cleanup(blocked.Close)
		adapter := newDiscordSessionForServer(t, blocked)
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			receipt, err := adapter.Send(ctx, raw)
			if receipt != "" {
				err = fmt.Errorf("unexpected receipt %q: %w", receipt, err)
			}
			done <- err
		}()
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			unblock()
			t.Fatal("上传请求未到达本地 mock server")
		}
		cancel()
		select {
		case err := <-done:
			unblock()
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("上传途中取消 err = %v, want context.Canceled", err)
			}
		case <-time.After(5 * time.Second):
			unblock()
			t.Fatal("Send 未响应上下文取消")
		}
	})
}

// TestConcurrentEncodeAndSendMultiLocalFiles543 验证并发 Encode/Send 下 payload
// 确定且不可变、每次 multipart 请求都携带全部本地附件。
func TestConcurrentEncodeAndSendMultiLocalFiles543(t *testing.T) {
	dir := t.TempDir()
	pathA := writeLocalFile(t, dir, "alpha.png", "alpha-bytes")
	pathB := writeLocalFile(t, dir, "beta.bin", "beta-bytes")
	rec := &discordUploadRecorder{}
	srv := newDiscordUploadTestServer(t, rec)
	a := newDiscordSessionForServer(t, srv)
	eff := effect.Effect{
		Action: effect.ActionSend,
		Chat:   event.Chat{ID: "c1"},
		Message: effect.Message{Segments: []event.Segment{
			{Type: event.SegmentText, Text: "concurrent"},
			localPathSegment(t, event.SegmentImage, pathA),
			localPathSegment(t, event.SegmentFile, pathB),
		}},
	}
	baseline, err := a.Encode(eff)
	if err != nil {
		t.Fatalf("Encode baseline: %v", err)
	}
	const workers = 8
	type workerResult struct {
		payload []byte
		receipt string
		err     error
	}
	results := make([]workerResult, workers)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			raw, err := a.Encode(eff)
			if err != nil {
				results[i].err = err
				return
			}
			results[i].payload = append([]byte(nil), raw.Payload...)
			receipt, err := a.Send(context.Background(), raw)
			results[i].receipt = string(receipt)
			results[i].err = err
		}(i)
	}
	wg.Wait()
	for i, res := range results {
		if res.err != nil {
			t.Fatalf("worker %d: %v", i, res.err)
		}
		if res.receipt != "sent-multi" {
			t.Fatalf("worker %d receipt = %q, want sent-multi", i, res.receipt)
		}
		if !bytes.Equal(res.payload, baseline.Payload) {
			t.Fatalf("worker %d payload 与基线不一致（并发编码非确定）", i)
		}
	}
	uploads, _ := rec.snapshot()
	if len(uploads) != workers {
		t.Fatalf("上传请求数 = %d, want %d", len(uploads), workers)
	}
	for i, up := range uploads {
		if len(up.Files) != 2 || up.Files[0].Name != "alpha.png" || up.Files[1].Name != "beta.bin" {
			t.Fatalf("第 %d 次上传附件 = %+v, want alpha.png+beta.bin", i, up.Files)
		}
		if up.Params.Content != "concurrent" {
			t.Fatalf("第 %d 次上传 content = %q, want concurrent", i, up.Params.Content)
		}
	}
}
