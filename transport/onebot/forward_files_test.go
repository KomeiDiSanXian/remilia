package onebot

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

type capturedCall struct {
	Action string
	Params map[string]jsonx.RawMessage
}

// fakeOneBotAPI 是记录请求并返回固定 action 响应的 OneBot HTTP API。
type fakeOneBotAPI struct {
	srv   *httptest.Server
	mu    sync.Mutex
	calls []capturedCall
}

func newFakeOneBotAPI(t *testing.T, respond func(capturedCall) string) *fakeOneBotAPI {
	t.Helper()
	f := &fakeOneBotAPI{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req struct {
			Action string                      `json:"action"`
			Params map[string]jsonx.RawMessage `json:"params"`
		}
		_ = jsonx.Unmarshal(raw, &req)
		call := capturedCall{Action: req.Action, Params: req.Params}
		f.mu.Lock()
		f.calls = append(f.calls, call)
		f.mu.Unlock()
		body := ""
		if respond != nil {
			body = respond(call)
		}
		if body == "" {
			body = `{"status":"ok","retcode":0,"data":{}}`
		}
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeOneBotAPI) snapshot() []capturedCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]capturedCall(nil), f.calls...)
}

func (f *fakeOneBotAPI) callsFor(action string) []capturedCall {
	var out []capturedCall
	for _, c := range f.snapshot() {
		if c.Action == action {
			out = append(out, c)
		}
	}
	return out
}

func paramString(call capturedCall, key string) string {
	raw, ok := call.Params[key]
	if !ok {
		return ""
	}
	var s string
	if jsonx.Unmarshal(raw, &s) == nil {
		return s
	}
	return string(raw)
}

func newHTTPAPIAdapter(t *testing.T, apiURL string, enrichQuote bool) *Adapter {
	t.Helper()
	a, err := New(Config{
		Account:     identity.AccountRef{Tenant: "t", Platform: "onebot", Account: "10001"},
		Mode:        "http_post",
		ListenAddr:  "127.0.0.1:0",
		APIURL:      apiURL,
		APITimeout:  time.Second,
		EnrichQuote: enrichQuote,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return a
}

// TestEncodeForwardGroupAndPrivate 覆盖 #182 出站合并转发：群/私聊 action、
// node 段结构、有段节点按段编码、空段节点按 Name 文本兜底。
func TestEncodeForwardGroupAndPrivate(t *testing.T) {
	a := testAdapter(t)
	nodes := []effect.ForwardNode{
		{
			UserID: "123",
			Name:   "alice",
			Segments: []event.Segment{
				{Type: event.SegmentText, Text: "hello"},
				{Type: event.SegmentImage, URL: "https://example.com/a.png"},
			},
		},
		{Name: "fallback text"},
	}
	cases := []struct {
		name    string
		group   bool
		action  string
		idKey   string
		idValue string
	}{
		{"group", true, "send_group_forward_msg", "group_id", "20002"},
		{"private", false, "send_private_forward_msg", "user_id", "30003"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cmd, err := a.Encode(effect.Effect{
				Action:  effect.ActionSend,
				Chat:    event.Chat{ID: tc.idValue, IsGroup: tc.group},
				Message: effect.Message{Forward: nodes},
			})
			if err != nil {
				t.Fatalf("Encode: %v", err)
			}
			var call struct {
				Action string `json:"action"`
				Params struct {
					GroupID string `json:"group_id"`
					UserID  string `json:"user_id"`
					Message []struct {
						Type string `json:"type"`
						Data struct {
							UserID   string `json:"user_id"`
							Nickname string `json:"nickname"`
							Content  []struct {
								Type string            `json:"type"`
								Data map[string]string `json:"data"`
							} `json:"content"`
						} `json:"data"`
					} `json:"messages"`
				} `json:"params"`
			}
			if err := jsonx.Unmarshal(cmd.Payload, &call); err != nil {
				t.Fatalf("decode command: %v", err)
			}
			if call.Action != tc.action {
				t.Fatalf("action = %q, want %q", call.Action, tc.action)
			}
			gotID := call.Params.GroupID
			if tc.idKey == "user_id" {
				gotID = call.Params.UserID
			}
			if gotID != tc.idValue {
				t.Fatalf("%s = %q, want %q", tc.idKey, gotID, tc.idValue)
			}
			if len(call.Params.Message) != 2 {
				t.Fatalf("messages = %+v", call.Params.Message)
			}
			first := call.Params.Message[0]
			if first.Type != "node" || first.Data.UserID != "123" || first.Data.Nickname != "alice" {
				t.Fatalf("first node = %+v", first)
			}
			if len(first.Data.Content) != 2 ||
				first.Data.Content[0].Type != "text" || first.Data.Content[0].Data["text"] != "hello" ||
				first.Data.Content[1].Type != "image" || first.Data.Content[1].Data["file"] != "https://example.com/a.png" {
				t.Fatalf("first content = %+v", first.Data.Content)
			}
			second := call.Params.Message[1]
			if len(second.Data.Content) != 1 ||
				second.Data.Content[0].Type != "text" || second.Data.Content[0].Data["text"] != "fallback text" {
				t.Fatalf("second content = %+v", second.Data.Content)
			}
		})
	}
}

// TestResolveForward 覆盖 get_forward_msg 展开：标准 node 段、go-cqhttp 扁平
// 节点、CQ 码 content 都要转成平台无关节点。
func TestResolveForward(t *testing.T) {
	api := newFakeOneBotAPI(t, func(c capturedCall) string {
		if c.Action != "get_forward_msg" {
			return ""
		}
		return `{"status":"ok","retcode":0,"data":{"message":[
			{"type":"node","data":{"user_id":123,"nickname":"alice","content":[
				{"type":"text","data":{"text":"hello"}},
				{"type":"image","data":{"url":"https://example.com/a.png"}}
			]}},
			{"content":[{"type":"text","data":{"text":"flat"}}],"sender":{"user_id":456,"nickname":"bob"},"time":1700000000},
			{"type":"node","data":{"user_id":"789","nickname":"carol","content":"[CQ:at,qq=10001] hi"}},
			{"type":"node","data":{"user_id":"999","nickname":"dave","content":{"type":"text","data":{"text":"single"}}}}
		]}}`
	})
	a := newHTTPAPIAdapter(t, api.srv.URL, false)
	nodes, err := a.ResolveForward(context.Background(), "fwd-1")
	if err != nil {
		t.Fatalf("ResolveForward: %v", err)
	}
	if len(nodes) != 4 {
		t.Fatalf("nodes = %+v", nodes)
	}
	if nodes[0].UserID != "123" || nodes[0].Name != "alice" || len(nodes[0].Segments) != 2 ||
		nodes[0].Segments[0].Text != "hello" ||
		nodes[0].Segments[1].Type != event.SegmentImage || nodes[0].Segments[1].URL != "https://example.com/a.png" {
		t.Fatalf("node[0] = %+v", nodes[0])
	}
	if nodes[1].UserID != "456" || nodes[1].Name != "bob" ||
		len(nodes[1].Segments) != 1 || nodes[1].Segments[0].Text != "flat" {
		t.Fatalf("node[1] = %+v", nodes[1])
	}
	if nodes[2].UserID != "789" || nodes[2].Name != "carol" || len(nodes[2].Segments) != 2 ||
		nodes[2].Segments[0].Type != event.SegmentMention || nodes[2].Segments[0].UserID != "10001" {
		t.Fatalf("node[2] = %+v", nodes[2])
	}
	if nodes[3].UserID != "999" || nodes[3].Name != "dave" || len(nodes[3].Segments) != 1 ||
		nodes[3].Segments[0].Text != "single" {
		t.Fatalf("node[3] = %+v", nodes[3])
	}
	calls := api.callsFor("get_forward_msg")
	if len(calls) != 1 || paramString(calls[0], "id") != "fwd-1" {
		t.Fatalf("calls = %+v", calls)
	}
}

// TestResolveForwardUnsupported 回归可降级路径：未连接/无 API 时必须返回
// transport.ErrNotSupported，而不是普通错误。
func TestResolveForwardUnsupported(t *testing.T) {
	a := testAdapter(t)
	_, err := a.ResolveForward(context.Background(), "fwd-1")
	if !errors.Is(err, transport.ErrNotSupported) {
		t.Fatalf("err = %v, want ErrNotSupported", err)
	}
	if _, err := a.ResolveForward(context.Background(), ""); err == nil {
		t.Fatal("empty forward id must fail")
	}
}

// TestDecodeQuoteEnrichment 覆盖引用附件回查：quoted 段数组、sender、time。
func TestDecodeQuoteEnrichment(t *testing.T) {
	api := newFakeOneBotAPI(t, func(c capturedCall) string {
		if c.Action != "get_msg" {
			return ""
		}
		return `{"status":"ok","retcode":0,"data":{
			"message_id":41,"time":1700000001,"group_id":20002,"user_id":7,
			"message":[
				{"type":"text","data":{"text":"quoted text"}},
				{"type":"image","data":{"url":"https://example.com/q.png"}}
			],
			"sender":{"user_id":7,"nickname":"carol"}
		}}`
	})
	a := newHTTPAPIAdapter(t, api.srv.URL, true)
	e, err := a.Decode(transport.Delivery{Receipt: "r", Raw: transport.RawEvent{Payload: []byte(groupEvent)}})
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	reply := e.Segments[3]
	if reply.Type != event.SegmentReply || reply.ReplyToID != "41" {
		t.Fatalf("reply = %+v", reply)
	}
	raw, ok := reply.Extra["quoted"]
	if !ok {
		t.Fatalf("missing quoted extra: %+v", reply.Extra)
	}
	var quoted []event.Segment
	if err := jsonx.Unmarshal(raw, &quoted); err != nil {
		t.Fatalf("quoted extra: %v", err)
	}
	if len(quoted) != 2 || quoted[0].Text != "quoted text" ||
		quoted[1].Type != event.SegmentImage || quoted[1].URL != "https://example.com/q.png" {
		t.Fatalf("quoted = %+v", quoted)
	}
	var sender event.User
	if err := jsonx.Unmarshal(reply.Extra["quoted_sender"], &sender); err != nil {
		t.Fatalf("quoted_sender: %v", err)
	}
	if sender.ID != "7" || sender.DisplayName != "carol" {
		t.Fatalf("sender = %+v", sender)
	}
	var quotedTime string
	if err := jsonx.Unmarshal(reply.Extra["quoted_time"], &quotedTime); err != nil {
		t.Fatalf("quoted_time: %v", err)
	}
	if want := time.Unix(1700000001, 0).UTC().Format(time.RFC3339); quotedTime != want {
		t.Fatalf("quoted_time = %q, want %q", quotedTime, want)
	}
	if calls := api.callsFor("get_msg"); len(calls) != 1 {
		t.Fatalf("get_msg calls = %d, want 1", len(calls))
	}
}

// TestDecodeQuoteEnrichmentDisabledByDefault 确认默认不多发 get_msg。
func TestDecodeQuoteEnrichmentDisabledByDefault(t *testing.T) {
	api := newFakeOneBotAPI(t, func(c capturedCall) string {
		return `{"status":"ok","retcode":0,"data":{"message":[{"type":"text","data":{"text":"x"}}]}}`
	})
	a := newHTTPAPIAdapter(t, api.srv.URL, false)
	e, err := a.Decode(transport.Delivery{Receipt: "r", Raw: transport.RawEvent{Payload: []byte(groupEvent)}})
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if e.Segments[3].Extra != nil {
		t.Fatalf("unexpected quoted extra: %+v", e.Segments[3].Extra)
	}
	if calls := api.callsFor("get_msg"); len(calls) != 0 {
		t.Fatalf("get_msg calls = %d, want 0", len(calls))
	}
}

// TestDecodeQuoteEnrichmentFailureDoesNotFailDecode 确认回查失败只丢弃附件。
func TestDecodeQuoteEnrichmentFailureDoesNotFailDecode(t *testing.T) {
	api := newFakeOneBotAPI(t, func(c capturedCall) string {
		if c.Action == "get_msg" {
			return `{"status":"failed","retcode":1404,"message":"unsupported action"}`
		}
		return ""
	})
	a := newHTTPAPIAdapter(t, api.srv.URL, true)
	e, err := a.Decode(transport.Delivery{Receipt: "r", Raw: transport.RawEvent{Payload: []byte(groupEvent)}})
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if e.Chat.ID != "20002" || len(e.Segments) != 4 {
		t.Fatalf("event = %+v", e)
	}
	if _, ok := e.Segments[3].Extra["quoted"]; ok {
		t.Fatalf("unexpected quoted extra: %+v", e.Segments[3].Extra)
	}
}

// TestGroupFileAPIs 覆盖群文件列表/上传/下载链接/删除的请求与响应映射。
func TestGroupFileAPIs(t *testing.T) {
	api := newFakeOneBotAPI(t, func(c capturedCall) string {
		switch c.Action {
		case "get_group_root_files", "get_group_files_by_folder":
			return `{"status":"ok","retcode":0,"data":{
				"files":[{"file_id":"f1","file_name":"a.txt","file_size":123,"upload_time":1700000000,
					"uploader":5,"uploader_name":"uploader","busid":102}],
				"folders":[{"folder_id":"dir-1","folder_name":"dir"}]
			}}`
		case "get_group_file_url":
			return `{"status":"ok","retcode":0,"data":{"url":"https://example.com/f1"}}`
		}
		return ""
	})
	a := newHTTPAPIAdapter(t, api.srv.URL, false)
	ctx := context.Background()

	files, err := a.ListGroupFiles(ctx, "20002", "")
	if err != nil {
		t.Fatalf("ListGroupFiles root: %v", err)
	}
	if len(files) != 1 || files[0].ID != "f1" || files[0].Name != "a.txt" ||
		files[0].Size != 123 || files[0].Uploader != "5" || files[0].BusID != 102 ||
		!files[0].UploadTime.Equal(time.Unix(1700000000, 0)) {
		t.Fatalf("files = %+v", files)
	}
	rootCalls := api.callsFor("get_group_root_files")
	if len(rootCalls) != 1 || paramString(rootCalls[0], "group_id") != "20002" {
		t.Fatalf("root calls = %+v", rootCalls)
	}

	if _, err := a.ListGroupFiles(ctx, "20002", "dir-1"); err != nil {
		t.Fatalf("ListGroupFiles folder: %v", err)
	}
	folderCalls := api.callsFor("get_group_files_by_folder")
	if len(folderCalls) != 1 || paramString(folderCalls[0], "folder_id") != "dir-1" {
		t.Fatalf("folder calls = %+v", folderCalls)
	}

	if err := a.UploadGroupFile(ctx, "20002", transport.GroupFileUpload{Path: "C:/tmp/a.txt"}); err != nil {
		t.Fatalf("UploadGroupFile path: %v", err)
	}
	uploadCalls := api.callsFor("upload_group_file")
	if len(uploadCalls) != 1 ||
		paramString(uploadCalls[0], "file") != "C:/tmp/a.txt" ||
		paramString(uploadCalls[0], "name") != "a.txt" {
		t.Fatalf("upload path = %+v", uploadCalls)
	}
	if err := a.UploadGroupFile(ctx, "20002", transport.GroupFileUpload{URL: "https://example.com/b.txt", Name: "b.txt"}); err != nil {
		t.Fatalf("UploadGroupFile url: %v", err)
	}
	if err := a.UploadGroupFile(ctx, "20002", transport.GroupFileUpload{Data: []byte("bytes"), Name: "c.bin"}); err != nil {
		t.Fatalf("UploadGroupFile data: %v", err)
	}
	// FolderID 映射到 OneBot v11 的 folder 参数（#185）。
	if err := a.UploadGroupFile(ctx, "20002", transport.GroupFileUpload{URL: "https://example.com/d.txt", Name: "d.txt", FolderID: "dir-2"}); err != nil {
		t.Fatalf("UploadGroupFile folder: %v", err)
	}
	uploadCalls = api.callsFor("upload_group_file")
	if len(uploadCalls) != 4 {
		t.Fatalf("upload calls = %+v", uploadCalls)
	}
	if got := paramString(uploadCalls[3], "folder"); got != "dir-2" {
		t.Fatalf("folder = %q", got)
	}
	if got := paramString(uploadCalls[1], "file"); got != "https://example.com/b.txt" {
		t.Fatalf("url file = %q", got)
	}
	dataFile := paramString(uploadCalls[2], "file")
	if !strings.HasPrefix(dataFile, base64FilePrefix) {
		t.Fatalf("data file = %q", dataFile)
	}
	decoded, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(dataFile, base64FilePrefix))
	if err != nil || string(decoded) != "bytes" {
		t.Fatalf("decoded = %q %v", decoded, err)
	}

	url, err := a.GetGroupFileURL(ctx, "20002", "f1")
	if err != nil || url != "https://example.com/f1" {
		t.Fatalf("GetGroupFileURL = %q %v", url, err)
	}
	if err := a.DeleteGroupFile(ctx, "20002", "f1"); err != nil {
		t.Fatalf("DeleteGroupFile: %v", err)
	}
	deleteCalls := api.callsFor("delete_group_file")
	if len(deleteCalls) != 1 || paramString(deleteCalls[0], "file_id") != "f1" {
		t.Fatalf("delete calls = %+v", deleteCalls)
	}

	if err := a.UploadGroupFile(ctx, "20002", transport.GroupFileUpload{}); err == nil {
		t.Fatal("empty upload source must fail")
	}
	if _, err := a.GetGroupFileURL(ctx, "20002", ""); err == nil {
		t.Fatal("empty file id must fail")
	}
}

// TestGroupFileAndOCRUnsupported 覆盖实现方不认识 action 时的 typed error。
func TestGroupFileAndOCRUnsupported(t *testing.T) {
	api := newFakeOneBotAPI(t, func(c capturedCall) string {
		return `{"status":"failed","retcode":1404,"message":"unsupported action"}`
	})
	a := newHTTPAPIAdapter(t, api.srv.URL, false)
	ctx := context.Background()
	if _, err := a.ListGroupFiles(ctx, "20002", ""); !errors.Is(err, transport.ErrNotSupported) {
		t.Fatalf("ListGroupFiles err = %v, want ErrNotSupported", err)
	}
	if _, err := a.OCRImage(ctx, "https://example.com/a.png"); !errors.Is(err, transport.ErrNotSupported) {
		t.Fatalf("OCRImage err = %v, want ErrNotSupported", err)
	}

	offline := testAdapter(t)
	if _, err := offline.ListGroupFiles(ctx, "20002", ""); !errors.Is(err, transport.ErrNotSupported) {
		t.Fatalf("offline ListGroupFiles err = %v, want ErrNotSupported", err)
	}
	if _, err := offline.OCRImage(ctx, "a.png"); !errors.Is(err, transport.ErrNotSupported) {
		t.Fatalf("offline OCRImage err = %v, want ErrNotSupported", err)
	}
}

// TestOCRImage 覆盖 ocr_image 成功路径与空结果。
func TestOCRImage(t *testing.T) {
	api := newFakeOneBotAPI(t, func(c capturedCall) string {
		if c.Action != "ocr_image" {
			return ""
		}
		return `{"status":"ok","retcode":0,"data":{"texts":[
			{"text":"hello","confidence":0.9},
			{"text":" ","confidence":0.1},
			{"text":"world","confidence":0.8}
		]}}`
	})
	a := newHTTPAPIAdapter(t, api.srv.URL, false)
	text, err := a.OCRImage(context.Background(), "https://example.com/a.png")
	if err != nil || text != "hello\nworld" {
		t.Fatalf("OCRImage = %q %v", text, err)
	}
	calls := api.callsFor("ocr_image")
	if len(calls) != 1 || paramString(calls[0], "image") != "https://example.com/a.png" {
		t.Fatalf("calls = %+v", calls)
	}

	empty := newFakeOneBotAPI(t, func(c capturedCall) string {
		return `{"status":"ok","retcode":0,"data":{"texts":[]}}`
	})
	emptyAdapter := newHTTPAPIAdapter(t, empty.srv.URL, false)
	if text, err := emptyAdapter.OCRImage(context.Background(), "a.png"); err != nil || text != "" {
		t.Fatalf("empty OCRImage = %q %v", text, err)
	}
}

// TestCapabilitiesForwardFilesOCR 锁定 #182 的能力声明与可选接口实现一致。
func TestCapabilitiesForwardFilesOCR(t *testing.T) {
	a := testAdapter(t)
	caps := a.Capabilities()
	if !caps.Forward {
		t.Error("Forward = false, Encode implements *_forward_msg")
	}
	if !caps.GroupFiles {
		t.Error("GroupFiles = false, GroupFileManager is implemented")
	}
	if !caps.OCR {
		t.Error("OCR = false, OCRService is implemented")
	}
	if caps.QuoteEnrich {
		t.Error("QuoteEnrich = true by default, expected opt-in")
	}
	if _, ok := transport.As[transport.ForwardResolver](a); !ok {
		t.Error("adapter is not a transport.ForwardResolver")
	}
	if _, ok := transport.As[transport.GroupFileManager](a); !ok {
		t.Error("adapter is not a transport.GroupFileManager")
	}
	if _, ok := transport.As[transport.OCRService](a); !ok {
		t.Error("adapter is not a transport.OCRService")
	}

	enriched, err := New(Config{
		Account:     identity.AccountRef{Tenant: "t", Platform: "onebot", Account: "10001"},
		ListenAddr:  "127.0.0.1:0",
		EnrichQuote: true,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if !enriched.Capabilities().QuoteEnrich {
		t.Error("QuoteEnrich = false with EnrichQuote enabled")
	}
}
