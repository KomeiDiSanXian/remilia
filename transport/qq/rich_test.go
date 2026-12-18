package qq

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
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

type qqEncodedCall struct {
	Method string         `json:"method"`
	Path   string         `json:"path"`
	Params map[string]any `json:"params"`
}

func decodeQQCommand(t *testing.T, cmd transport.RawCommand) qqEncodedCall {
	t.Helper()
	var call qqEncodedCall
	if err := jsonx.Unmarshal(cmd.Payload, &call); err != nil {
		t.Fatalf("decode command: %v (%s)", err, cmd.Payload)
	}
	return call
}

// TestQQGuildSendKeepsImage 回归 #371：频道消息携带图片时不能静默退化成
// 只有 content/msg_type 的纯文本；图片 URL 必须进入频道消息的 image 字段，
// 无法通过频道 JSON 接口发送的本地图片/文件必须返回 typed ErrNotSupported。
func TestQQGuildSendKeepsImage(t *testing.T) {
	a, _ := newAdapter(t, &fakeQQ{})
	const mediaURL = "https://example.com/a.png"
	chat := event.Chat{ID: "c1", ParentID: "g1"}
	cmd, err := a.Encode(effect.Effect{
		Action: effect.ActionSend,
		Chat:   chat,
		Message: effect.Message{Segments: []event.Segment{
			{Type: event.SegmentText, Text: "看图"},
			{Type: event.SegmentImage, URL: mediaURL},
		}},
	})
	if err != nil {
		t.Fatalf("Encode guild image: %v", err)
	}
	call := decodeQQCommand(t, cmd)
	if call.Method != http.MethodPost || call.Path != "/channels/c1/messages" {
		t.Fatalf("guild image call = %s %s, want POST /channels/c1/messages", call.Method, call.Path)
	}
	if call.Params["image"] != mediaURL {
		t.Fatalf("guild image URL dropped: params=%+v", call.Params)
	}
	if call.Params["content"] != "看图" {
		t.Fatalf("guild content = %v, want 看图", call.Params["content"])
	}
	if _, ok := call.Params["msg_type"]; ok {
		t.Fatalf("guild message must not send msg_type: %+v", call.Params)
	}

	unsupported := []struct {
		name string
		seg  event.Segment
	}{
		{
			name: "local-image",
			seg: event.Segment{
				Type:  event.SegmentImage,
				Name:  "a.png",
				Extra: map[string]jsonx.RawMessage{"file_path": jsonx.RawMessage(strconv.Quote("C:/tmp/a.png"))},
			},
		},
		{
			name: "remote-file",
			seg:  event.Segment{Type: event.SegmentFile, URL: "https://example.com/a.bin", Name: "a.bin"},
		},
	}
	for _, tc := range unsupported {
		t.Run(tc.name, func(t *testing.T) {
			_, err := a.Encode(effect.Effect{
				Action:  effect.ActionSend,
				Chat:    chat,
				Message: effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: "看图"}, tc.seg}},
			})
			if !errors.Is(err, transport.ErrNotSupported) {
				t.Fatalf("err = %v, want ErrNotSupported", err)
			}
		})
	}
}

func TestEncodeMarkdownModes(t *testing.T) {
	a, _ := newAdapter(t, &fakeQQ{})
	a.putTicket("r", "m1", "", time.Minute)
	cases := []struct {
		name     string
		chat     event.Chat
		wantPath string
		guild    bool
	}{
		{"group", event.Chat{ID: "g1", IsGroup: true}, "/v2/groups/g1/messages", false},
		{"c2c", event.Chat{ID: "u1", IsDM: true}, "/v2/users/u1/messages", false},
		{"guild", event.Chat{ID: "c1", ParentID: "g1"}, "/channels/c1/messages", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cmd, err := a.Encode(effect.Effect{
				Action:  effect.ActionSend,
				ReplyTo: "r",
				Chat:    tc.chat,
				Message: effect.Message{
					Markdown: "# 标题\n**正文**",
					Buttons:  []effect.Button{{ID: "b1", Label: "ok", Style: effect.ButtonPrimary}},
				},
			})
			if err != nil {
				t.Fatalf("Encode: %v", err)
			}
			call := decodeQQCommand(t, cmd)
			if call.Method != http.MethodPost || call.Path != tc.wantPath {
				t.Fatalf("call = %s %s, want POST %s", call.Method, call.Path, tc.wantPath)
			}
			md, ok := call.Params["markdown"].(map[string]any)
			if !ok || md["content"] != "# 标题\n**正文**" {
				t.Fatalf("markdown = %+v", call.Params["markdown"])
			}
			if _, ok := call.Params["keyboard"]; !ok {
				t.Fatalf("markdown message should carry keyboard: %+v", call.Params)
			}
			if tc.guild {
				if _, ok := call.Params["msg_type"]; ok {
					t.Fatalf("guild message must not send msg_type: %+v", call.Params)
				}
			} else {
				if call.Params["msg_type"] != float64(2) {
					t.Fatalf("msg_type = %v, want 2", call.Params["msg_type"])
				}
				if call.Params["msg_id"] != "m1" {
					t.Fatalf("missing passive msg_id: %+v", call.Params)
				}
			}
		})
	}
}

func TestEncodeARKModes(t *testing.T) {
	a, _ := newAdapter(t, &fakeQQ{})
	a.putTicket("r", "m1", "", time.Minute)
	ark := &effect.ARKCard{
		TemplateID: 23,
		Fields: []effect.ARKField{
			{Key: "title", Value: "T"},
			{Key: "list", Objects: []effect.ARKObject{{Fields: []effect.ARKField{{Key: "text", Value: "a"}}}}},
		},
	}
	cases := []struct {
		name     string
		chat     event.Chat
		wantPath string
		guild    bool
	}{
		{"group", event.Chat{ID: "g1", IsGroup: true}, "/v2/groups/g1/messages", false},
		{"c2c", event.Chat{ID: "u1", IsDM: true}, "/v2/users/u1/messages", false},
		{"guild", event.Chat{ID: "c1", ParentID: "g1"}, "/channels/c1/messages", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cmd, err := a.Encode(effect.Effect{
				Action:  effect.ActionSend,
				ReplyTo: "r",
				Chat:    tc.chat,
				Message: effect.Message{ARK: ark},
			})
			if err != nil {
				t.Fatalf("Encode: %v", err)
			}
			call := decodeQQCommand(t, cmd)
			if call.Path != tc.wantPath {
				t.Fatalf("path = %s, want %s", call.Path, tc.wantPath)
			}
			payload, ok := call.Params["ark"].(map[string]any)
			if !ok || payload["template_id"] != float64(23) {
				t.Fatalf("ark = %+v", call.Params["ark"])
			}
			kv, ok := payload["kv"].([]any)
			if !ok || len(kv) != 2 {
				t.Fatalf("ark kv = %+v", payload["kv"])
			}
			second := kv[1].(map[string]any)
			if _, ok := second["obj"]; !ok {
				t.Fatalf("array field should encode obj: %+v", second)
			}
			if tc.guild {
				if _, ok := call.Params["msg_type"]; ok {
					t.Fatalf("guild message must not send msg_type: %+v", call.Params)
				}
			} else if call.Params["msg_type"] != float64(3) {
				t.Fatalf("msg_type = %v, want 3", call.Params["msg_type"])
			}
		})
	}
}

func TestEncodeMarkdownOversizeFallsBackToText(t *testing.T) {
	a, _ := newAdapter(t, &fakeQQ{})
	a.putTicket("r", "m1", "", time.Minute)
	cmd, err := a.Encode(effect.Effect{
		Action:  effect.ActionSend,
		ReplyTo: "r",
		Chat:    event.Chat{ID: "g1", IsGroup: true},
		Message: effect.Message{Markdown: "# " + strings.Repeat("长", maxMarkdownBytes)},
	})
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	call := decodeQQCommand(t, cmd)
	if _, ok := call.Params["markdown"]; ok {
		t.Fatalf("oversize markdown must not be sent as markdown: %+v", call.Params)
	}
	if call.Params["msg_type"] != float64(0) {
		t.Fatalf("msg_type = %v, want text (0)", call.Params["msg_type"])
	}
	content, _ := call.Params["content"].(string)
	if content == "" || strings.Contains(content, "#") || len(content) > maxMarkdownBytes {
		t.Fatalf("fallback content = %q (len %d)", content, len(content))
	}
}

func TestEncodeARKFallsBackWhenInvalid(t *testing.T) {
	a, _ := newAdapter(t, &fakeQQ{})
	a.putTicket("r", "m1", "", time.Minute)
	cmd, err := a.Encode(effect.Effect{
		Action:  effect.ActionSend,
		ReplyTo: "r",
		Chat:    event.Chat{ID: "g1", IsGroup: true},
		Message: effect.Message{ARK: &effect.ARKCard{}, Markdown: "fallback"},
	})
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	call := decodeQQCommand(t, cmd)
	if _, ok := call.Params["ark"]; ok {
		t.Fatalf("invalid ARK should be ignored: %+v", call.Params)
	}
	if call.Params["msg_type"] != float64(2) {
		t.Fatalf("msg_type = %v, want markdown fallback (2)", call.Params["msg_type"])
	}
}

func TestEncodeReactionGuild(t *testing.T) {
	a, _ := newAdapter(t, &fakeQQ{})
	chat := event.Chat{ID: "c1", ParentID: "g1"}
	cmd, err := a.Encode(effect.Effect{
		Action:  effect.ActionReact,
		Chat:    chat,
		Message: effect.Message{MessageID: "m1", Segments: []event.Segment{{Type: event.SegmentFace, FaceID: "21"}}},
	})
	if err != nil {
		t.Fatalf("Encode face reaction: %v", err)
	}
	call := decodeQQCommand(t, cmd)
	if call.Method != http.MethodPut || call.Path != "/channels/c1/messages/m1/reactions/1/21" {
		t.Fatalf("face reaction = %s %s", call.Method, call.Path)
	}

	cmd, err = a.Encode(effect.Effect{
		Action:  effect.ActionReact,
		Chat:    chat,
		Message: effect.Message{MessageID: "m1", ReactionRemove: true, Segments: []event.Segment{{Type: event.SegmentText, Text: "👍"}}},
	})
	if err != nil {
		t.Fatalf("Encode unicode reaction: %v", err)
	}
	call = decodeQQCommand(t, cmd)
	decodedPath, err := url.PathUnescape(call.Path)
	if err != nil {
		t.Fatalf("unescape path: %v", err)
	}
	if call.Method != http.MethodDelete || decodedPath != "/channels/c1/messages/m1/reactions/2/👍" {
		t.Fatalf("unicode reaction = %s %s", call.Method, decodedPath)
	}

	if _, err := a.Encode(effect.Effect{
		Action:  effect.ActionReact,
		Chat:    event.Chat{ID: "g1", IsGroup: true},
		Message: effect.Message{MessageID: "m1", Segments: []event.Segment{{Type: event.SegmentText, Text: "👍"}}},
	}); !errors.Is(err, transport.ErrNotSupported) {
		t.Fatalf("group reaction err = %v, want ErrNotSupported", err)
	}
}

func TestSendChannelReaction(t *testing.T) {
	var (
		mu     sync.Mutex
		method string
		path   string
		body   []byte
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/getAppAccessToken") {
			_, _ = w.Write([]byte(`{"access_token":"tok","expires_in":"7200"}`))
			return
		}
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		method, path, body = r.Method, r.URL.Path, raw
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	a, err := New(Config{
		Account: identity.AccountRef{Tenant: "t", Platform: "qq", Account: "1"},
		AppID:   "app", AppSecret: "secret", BaseURL: srv.URL, TokenURL: srv.URL + "/app/getAppAccessToken", ListenAddr: "127.0.0.1:0",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	cmd, err := a.Encode(effect.Effect{
		Action:  effect.ActionReact,
		Chat:    event.Chat{ID: "c1", ParentID: "g1"},
		Message: effect.Message{MessageID: "m1", Segments: []event.Segment{{Type: event.SegmentFace, FaceID: "21"}}},
	})
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	if _, err := a.Send(context.Background(), cmd); err != nil {
		t.Fatalf("Send: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if method != http.MethodPut || path != "/channels/c1/messages/m1/reactions/1/21" || len(body) != 0 {
		t.Fatalf("reaction request = %s %s body=%q", method, path, body)
	}
}

func TestQQCapabilitiesRichFields(t *testing.T) {
	account := identity.AccountRef{Tenant: "t", Platform: "qq", Account: "1"}
	for _, mode := range []string{"webhook", "ws"} {
		t.Run(mode, func(t *testing.T) {
			cfg := Config{Account: account, AppID: "app", AppSecret: "secret", Mode: mode}
			if mode == "webhook" {
				cfg.ListenAddr = "127.0.0.1:0"
			}
			a, err := New(cfg)
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			caps := a.Capabilities()
			if !caps.Markdown || !caps.ARK || !caps.Materials || !caps.ChannelReactions {
				t.Fatalf("caps = %+v", caps)
			}
			if !caps.Actions.Supports(transport.CapReact) {
				t.Fatalf("CapReact missing: %+v", caps.Actions)
			}
			if caps.MaxTextBytes != maxMarkdownBytes {
				t.Fatalf("MaxTextBytes = %d", caps.MaxTextBytes)
			}
		})
	}
}

func materialPNG() []byte {
	return []byte{0x89, 'P', 'N', 'G', 0x0D, 0x0A, 0x1A, 0x0A, 1, 2, 3, 4}
}

func TestMaterialUploadListGetDelete(t *testing.T) {
	var (
		mu           sync.Mutex
		prepareBody  map[string]any
		completeBody map[string]any
		listCalls    int
		deletedPath  string
		putType      string
		srv          *httptest.Server
	)
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/getAppAccessToken"):
			_, _ = w.Write([]byte(`{"access_token":"tok","expires_in":"7200"}`))
		case r.URL.Path == "/v2/media-images/prepare":
			raw, _ := io.ReadAll(r.Body)
			mu.Lock()
			_ = jsonx.Unmarshal(raw, &prepareBody)
			mu.Unlock()
			_, _ = w.Write([]byte(`{"upload_id":"up-1","presigned_url":"` + srv.URL + `/presigned"}`))
		case r.URL.Path == "/presigned":
			mu.Lock()
			putType = r.Header.Get("Content-Type")
			mu.Unlock()
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("ETag", `"etag-1"`)
			_, _ = w.Write([]byte(`{}`))
		case r.URL.Path == "/v2/media-images/complete":
			raw, _ := io.ReadAll(r.Body)
			mu.Lock()
			_ = jsonx.Unmarshal(raw, &completeBody)
			mu.Unlock()
			_, _ = w.Write([]byte(`{"image_id":"img-1","url":"qqbot-media://image/v1/tok","ttl":7776000}`))
		case r.URL.Path == "/v2/media-images" && r.Method == http.MethodGet:
			mu.Lock()
			listCalls++
			mu.Unlock()
			_, _ = w.Write([]byte(`{"images":[{"image_id":"img-1","url":"qqbot-media://image/v1/tok","file_name":"chart.png","created_at":1700000000,"expires_at":1700000100}],"next_cursor":"","total":1}`))
		case r.URL.Path == "/v2/media-images/img-1/delete" && r.Method == http.MethodDelete:
			mu.Lock()
			deletedPath = r.URL.Path
			mu.Unlock()
			_, _ = w.Write([]byte(`{}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	a, err := New(Config{
		Account: identity.AccountRef{Tenant: "t", Platform: "qq", Account: "1"},
		AppID:   "app", AppSecret: "secret", BaseURL: srv.URL, TokenURL: srv.URL + "/app/getAppAccessToken", ListenAddr: "127.0.0.1:0",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx := context.Background()
	material, err := a.UploadMaterial(ctx, transport.MaterialUpload{Data: materialPNG(), Name: "chart"})
	if err != nil {
		t.Fatalf("UploadMaterial: %v", err)
	}
	if material.ID != "img-1" || material.URL == "" || material.Name != "chart.png" ||
		material.MIME != "image/png" || material.Size != int64(len(materialPNG())) ||
		material.CreatedAt.IsZero() || !material.ExpiresAt.After(material.CreatedAt) {
		t.Fatalf("material = %+v", material)
	}
	mu.Lock()
	if prepareBody["file_name"] != "chart.png" || prepareBody["content_type"] != "image/png" ||
		prepareBody["file_size"] != float64(len(materialPNG())) || prepareBody["md5"] == "" || prepareBody["sha1"] == "" {
		mu.Unlock()
		t.Fatalf("prepare = %+v", prepareBody)
	}
	if completeBody["upload_id"] != "up-1" || completeBody["md5"] != "etag-1" {
		mu.Unlock()
		t.Fatalf("complete = %+v", completeBody)
	}
	if putType != "image/png" {
		mu.Unlock()
		t.Fatalf("PUT content type = %q", putType)
	}
	mu.Unlock()

	list, err := a.ListMaterials(ctx)
	if err != nil {
		t.Fatalf("ListMaterials: %v", err)
	}
	if len(list) != 1 || list[0].ID != "img-1" || list[0].MIME != "image/png" ||
		list[0].CreatedAt.Unix() != 1700000000 || list[0].ExpiresAt.Unix() != 1700000100 {
		t.Fatalf("list = %+v", list)
	}
	got, err := a.GetMaterial(ctx, "img-1")
	if err != nil || got.ID != "img-1" {
		t.Fatalf("GetMaterial = %+v %v", got, err)
	}
	if _, err := a.GetMaterial(ctx, "missing"); err == nil {
		t.Fatal("GetMaterial(missing) should fail")
	}
	if err := a.DeleteMaterial(ctx, "img-1"); err != nil {
		t.Fatalf("DeleteMaterial: %v", err)
	}
	mu.Lock()
	if deletedPath != "/v2/media-images/img-1/delete" {
		mu.Unlock()
		t.Fatalf("delete path = %q", deletedPath)
	}
	mu.Unlock()
	if err := a.DeleteMaterial(ctx, ""); err == nil {
		t.Fatal("DeleteMaterial(empty) should fail")
	}
}

func TestMaterialRejectsUnsupportedAndOversize(t *testing.T) {
	a, _ := newAdapter(t, &fakeQQ{})
	ctx := context.Background()
	if _, err := a.UploadMaterial(ctx, transport.MaterialUpload{Data: []byte("not an image")}); err == nil || !strings.Contains(err.Error(), "unsupported") {
		t.Fatalf("unsupported err = %v", err)
	}
	big := make([]byte, materialMaxImageBytes+1)
	copy(big, materialPNG())
	if _, err := a.UploadMaterial(ctx, transport.MaterialUpload{Data: big, Name: "big.png"}); err == nil || !strings.Contains(err.Error(), "10MB") {
		t.Fatalf("oversize err = %v", err)
	}
	if _, err := a.UploadMaterial(ctx, transport.MaterialUpload{}); err == nil {
		t.Fatal("empty material should fail")
	}
}

func TestMaterialTypedNotSupported(t *testing.T) {
	ctx := context.Background()
	if _, err := (&Adapter{}).ListMaterials(ctx); !errors.Is(err, transport.ErrNotSupported) {
		t.Fatalf("unconfigured adapter err = %v", err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/getAppAccessToken") {
			_, _ = w.Write([]byte(`{"access_token":"tok","expires_in":"7200"}`))
			return
		}
		http.Error(w, `{"message":"not supported"}`, http.StatusNotFound)
	}))
	defer srv.Close()
	a, err := New(Config{
		Account: identity.AccountRef{Tenant: "t", Platform: "qq", Account: "1"},
		AppID:   "app", AppSecret: "secret", BaseURL: srv.URL, TokenURL: srv.URL + "/app/getAppAccessToken", ListenAddr: "127.0.0.1:0",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := a.ListMaterials(ctx); !errors.Is(err, transport.ErrNotSupported) {
		t.Fatalf("404 list err = %v, want ErrNotSupported", err)
	}
}
