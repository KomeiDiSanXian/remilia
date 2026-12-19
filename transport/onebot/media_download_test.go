package onebot

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func oneBotMediaAdapter(t *testing.T, mode, apiURL string, client *http.Client) *Adapter {
	t.Helper()
	cfg := Config{
		Account:     identity.AccountRef{Tenant: "t", Platform: "onebot", Account: "1"},
		Mode:        mode,
		AccessToken: "onebot-access-secret-557",
		HTTPClient:  client,
	}
	if mode == "http_post" {
		cfg.ListenAddr = "127.0.0.1:0"
		cfg.APIURL = apiURL
	}
	if mode == "reverse" {
		cfg.ListenAddr = "127.0.0.1:0"
	}
	a, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return a
}

func testSHA(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// TestDownloadInboundMediaURLAndResolution557 覆盖 OneBot URL 直接下载、get_file
// URL 解析、get_record 回退、base64 返回、错误分类与访问令牌脱敏。
func TestDownloadInboundMediaURLAndResolution557(t *testing.T) {
	payload := []byte("\x89PNG\r\n\x1a\nonebot-media-557")
	var apiActions []string
	var authHeaders []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			authHeaders = append(authHeaders, r.Header.Get("Authorization"))
			var call struct {
				Action string         `json:"action"`
				Params map[string]any `json:"params"`
			}
			raw, _ := io.ReadAll(r.Body)
			_ = jsonx.Unmarshal(raw, &call)
			apiActions = append(apiActions, call.Action)
			switch call.Action {
			case "get_file":
				switch call.Params["file"] {
				case "file-ok":
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"status":"ok","retcode":0,"data":{"url":"http://` + r.Host + `/resolved.png","file_name":"resolved.png"}}`))
				case "file-denied":
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"status":"failed","retcode":403,"message":"onebot-access-secret-557 denied"}`))
				default:
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"status":"failed","retcode":1404,"message":"unsupported action"}`))
				}
			case "get_record":
				w.Header().Set("Content-Type", "application/json")
				b64 := base64.StdEncoding.EncodeToString(payload)
				_, _ = w.Write([]byte(`{"status":"ok","retcode":0,"data":{"base64":"` + b64 + `","file_name":"voice.png"}}`))
			default:
				w.WriteHeader(http.StatusNotImplemented)
			}
			return
		}
		switch r.URL.Path {
		case "/direct.png":
			if r.Header.Get("Authorization") != "" {
				http.Error(w, "unexpected auth", http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(payload)
		case "/resolved.png":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(payload)
		case "/forbidden.png":
			http.Error(w, "denied", http.StatusForbidden)
		case "/slow":
			<-r.Context().Done()
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	a := oneBotMediaAdapter(t, "http_post", srv.URL, srv.Client())
	res, err := a.DownloadInboundMedia(context.Background(), transport.MediaDownloadRequest{
		URL:     srv.URL + "/direct.png",
		Headers: map[string]string{"Authorization": "Bearer caller"},
	})
	if err != nil {
		t.Fatalf("direct DownloadInboundMedia: %v", err)
	}
	if res.Hash != testSHA(payload) || res.Size != int64(len(payload)) || res.MIME != "image/png" || res.Filename != "direct.png" {
		t.Fatalf("direct result = %+v", res)
	}

	resolved, err := a.DownloadInboundMedia(context.Background(), transport.MediaDownloadRequest{MediaID: "file-ok"})
	if err != nil {
		t.Fatalf("resolved DownloadInboundMedia: %v", err)
	}
	if resolved.Hash != testSHA(payload) || resolved.Filename != "resolved.png" {
		t.Fatalf("resolved result = %+v", resolved)
	}
	if len(apiActions) == 0 || apiActions[0] != "get_file" {
		t.Fatalf("api actions = %v, want get_file first", apiActions)
	}
	for _, header := range authHeaders {
		if header != "Bearer onebot-access-secret-557" {
			t.Fatalf("HTTP API Authorization = %q", header)
		}
	}

	// get_file 不支持时按 MIME 提示回退 get_record，并解码 base64。
	apiActions = nil
	audio, err := a.DownloadInboundMedia(context.Background(), transport.MediaDownloadRequest{
		MediaID: "record-1",
		MIME:    "audio/amr",
	})
	if err != nil {
		t.Fatalf("record DownloadInboundMedia: %v", err)
	}
	if audio.Hash != testSHA(payload) || audio.Filename != "voice.png" {
		t.Fatalf("record result = %+v", audio)
	}
	if len(apiActions) == 0 || apiActions[0] != "get_record" {
		t.Fatalf("audio api actions = %v", apiActions)
	}

	// API 拒绝认证：typed ErrMediaInvalid，且不回显 token 或服务端正文。
	_, err = a.DownloadInboundMedia(context.Background(), transport.MediaDownloadRequest{MediaID: "file-denied"})
	if !errors.Is(err, transport.ErrMediaInvalid) {
		t.Fatalf("denied err = %v, want ErrMediaInvalid", err)
	}
	if strings.Contains(err.Error(), "onebot-access-secret-557") || strings.Contains(err.Error(), "denied") {
		t.Fatalf("denied error leaked secret/body: %v", err)
	}

	// HTTP 403 与取消/超时 typed error。
	if _, err := a.DownloadInboundMedia(context.Background(), transport.MediaDownloadRequest{URL: srv.URL + "/forbidden.png"}); !errors.Is(err, transport.ErrMediaInvalid) {
		t.Fatalf("http forbidden err = %v, want ErrMediaInvalid", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := a.DownloadInboundMedia(ctx, transport.MediaDownloadRequest{URL: srv.URL + "/direct.png"}); !errors.Is(err, transport.ErrMediaDownload) {
		t.Fatalf("canceled err = %v, want ErrMediaDownload", err)
	}
	if _, err := a.DownloadInboundMedia(context.Background(), transport.MediaDownloadRequest{
		URL: srv.URL + "/slow", Timeout: 30 * time.Millisecond,
	}); !errors.Is(err, transport.ErrMediaDownload) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("timeout err = %v, want ErrMediaDownload + DeadlineExceeded", err)
	}

	// 未连接的反向适配器无法调用 OneBot API：typed ErrNotSupported（不静默回退）。
	reverse := oneBotMediaAdapter(t, "reverse", "", nil)
	if _, err := reverse.DownloadInboundMedia(context.Background(), transport.MediaDownloadRequest{MediaID: "file-ok"}); !errors.Is(err, transport.ErrNotSupported) {
		t.Fatalf("reverse unresolved err = %v, want ErrNotSupported", err)
	}
	if _, err := a.DownloadInboundMedia(context.Background(), transport.MediaDownloadRequest{}); !errors.Is(err, transport.ErrMediaInvalid) {
		t.Fatalf("empty request err = %v, want ErrMediaInvalid", err)
	}

	// 拒绝将本地路径当 URL 读取。
	pathReq := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok","retcode":0,"data":{"file":"C:/secret.txt"}}`))
	}))
	t.Cleanup(pathReq.Close)
	aPath := oneBotMediaAdapter(t, "http_post", pathReq.URL, pathReq.Client())
	if _, err := aPath.DownloadInboundMedia(context.Background(), transport.MediaDownloadRequest{MediaID: "x"}); err == nil || !errors.Is(err, transport.ErrMediaDownload) {
		t.Fatalf("local path response err = %v, want ErrMediaDownload", err)
	}
}
