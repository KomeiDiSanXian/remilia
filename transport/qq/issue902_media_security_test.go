package qq

// #902 安全回归：QQ 入站媒体 token 只发送给官方/可信白名单主机；任意
// Segment.URL（包括合并转发文本解析出的 URL）不会触发 token 获取或携带
// Authorization；重定向跨主机时凭据仍被剥离。

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

type qqRoundTripFunc func(*http.Request) (*http.Response, error)

func (f qqRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func qqNewDefaultMediaAdapter(t *testing.T, baseURL string, client *http.Client) *Adapter {
	t.Helper()
	cfg := Config{
		Account:   identity.AccountRef{Tenant: "t", Platform: "qq", Account: "1"},
		AppID:     "qq-app-902",
		AppSecret: "qq-secret-902",
		Mode:      "ws",
	}
	if baseURL != "" {
		cfg.BaseURL = baseURL
		cfg.TokenURL = baseURL + "/token"
	}
	if client != nil {
		cfg.HTTPClient = client
	}
	a, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return a
}

func TestQQMediaTokenNotSentToUntrustedHost902(t *testing.T) {
	var requests atomic.Int32
	var authHeader atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		authHeader.Store(r.Header.Get("Authorization"))
		if r.URL.Path == "/token" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"access_token":"qq-token-902","expires_in":3600}`))
			return
		}
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write([]byte("untrusted"))
	}))
	t.Cleanup(srv.Close)

	a := qqNewDefaultMediaAdapter(t, srv.URL, srv.Client())
	_, err := a.DownloadInboundMedia(context.Background(), transport.MediaDownloadRequest{
		URL: srv.URL + "/attachment.png",
	})
	if !errors.Is(err, transport.ErrMediaInvalid) {
		t.Fatalf("untrusted host err = %v, want ErrMediaInvalid", err)
	}
	if got := requests.Load(); got != 0 {
		t.Fatalf("untrusted host requests = %d, want 0 (no token/media request)", got)
	}
	if got, _ := authHeader.Load().(string); got != "" {
		t.Fatalf("untrusted host received Authorization %q", got)
	}
	if strings.Contains(err.Error(), "qq-token-902") || strings.Contains(err.Error(), "qq-secret-902") || strings.Contains(err.Error(), srv.URL) {
		t.Fatalf("untrusted host error leaked sensitive text: %v", err)
	}
}

func TestQQForwardedAttachmentURLDoesNotReceiveToken902(t *testing.T) {
	var requests atomic.Int32
	var gotAuth atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		gotAuth.Store(r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write([]byte("forwarded"))
	}))
	t.Cleanup(srv.Close)

	a := qqNewDefaultMediaAdapter(t, srv.URL, srv.Client())
	forwardedURL := srv.URL + "/forward.png"
	content := fmt.Sprintf("[聊天记录]\n=== 消息 1 ===\n[消息内容] 看附件\n[发送者] 攻击者\n[附件1] 类型:图片 文件名:a.png 尺寸:10x20 大小:1KB URL:%s", forwardedURL)
	payload := []byte(fmt.Sprintf(
		`{"id":"fwd-902","message_type":102,"content":%q,"timestamp":"2026-12-31T00:00:00Z","author":{"user_openid":"u1"}}`,
		content,
	))
	ev, err := a.Decode(transport.Delivery{
		Receipt: "r-fwd-902",
		Raw:     transport.RawEvent{Payload: payload, Headers: map[string]string{"t": "C2C_MESSAGE_CREATE", "id": "evt-fwd-902"}},
	})
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	var forwardURL string
	for _, seg := range ev.Segments {
		if seg.Type != event.SegmentForward {
			continue
		}
		var rec ForwardRecord
		if err := jsonx.Unmarshal(seg.Extra[event.SegmentExtraForwardNodes], &rec); err != nil {
			t.Fatalf("unmarshal forward_nodes: %v", err)
		}
		for _, node := range rec.Nodes {
			for _, nodeSeg := range node.Segments {
				if nodeSeg.URL != "" {
					forwardURL = nodeSeg.URL
				}
			}
		}
	}
	if forwardURL != forwardedURL {
		t.Fatalf("forward attachment URL = %q, want %q (segments=%+v)", forwardURL, forwardedURL, ev.Segments)
	}
	_, err = a.DownloadInboundMedia(context.Background(), transport.MediaDownloadRequest{URL: forwardURL})
	if !errors.Is(err, transport.ErrMediaInvalid) {
		t.Fatalf("forwarded untrusted URL err = %v, want ErrMediaInvalid", err)
	}
	if got := requests.Load(); got != 0 {
		t.Fatalf("forwarded untrusted URL requests = %d, want 0", got)
	}
	if got, _ := gotAuth.Load().(string); got != "" {
		t.Fatalf("forwarded untrusted URL received Authorization %q", got)
	}
}

func TestQQMediaTokenSentToOfficialHost902(t *testing.T) {
	payload := []byte("\x89PNG\r\n\x1a\nofficial-qq-media-902")
	const mediaURL = "https://multimedia.nt.qq.com.cn/download?appid=1406&fileid=abc&spec=0"
	var mu sync.Mutex
	var seen []string
	mediaAuth := ""
	tokenCalls := 0
	client := &http.Client{Transport: qqRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		mu.Lock()
		seen = append(seen, r.URL.String())
		mu.Unlock()
		switch {
		case r.URL.Host == "api.bot.qq.com" && strings.Contains(r.URL.Path, "getAppAccessToken"):
			mu.Lock()
			tokenCalls++
			mu.Unlock()
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"access_token":"qq-token-902","expires_in":3600}`)),
				Request:    r,
			}, nil
		case r.URL.Host == "multimedia.nt.qq.com.cn":
			mu.Lock()
			mediaAuth = r.Header.Get("Authorization")
			mu.Unlock()
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"image/png"}},
				Body:       io.NopCloser(bytes.NewReader(payload)),
				Request:    r,
			}, nil
		default:
			return nil, fmt.Errorf("unexpected request %s", r.URL.String())
		}
	})}
	a := qqNewDefaultMediaAdapter(t, "", client)
	res, err := a.DownloadInboundMedia(context.Background(), transport.MediaDownloadRequest{URL: mediaURL})
	if err != nil {
		t.Fatalf("official host DownloadInboundMedia: %v (requests=%v)", err, seen)
	}
	if res.Hash != qqHash(payload) || res.Size != int64(len(payload)) || res.MIME != "image/png" {
		t.Fatalf("official media result = %+v", res)
	}
	mu.Lock()
	defer mu.Unlock()
	if tokenCalls != 1 {
		t.Fatalf("token endpoint calls = %d, want 1", tokenCalls)
	}
	if mediaAuth != "QQBot qq-token-902" {
		t.Fatalf("official host Authorization = %q, want QQBot token", mediaAuth)
	}
}

func TestQQMediaLookalikeAndInvalidURLsDoNotFetchCredentials902(t *testing.T) {
	var calls atomic.Int32
	client := &http.Client{Transport: qqRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		return nil, fmt.Errorf("unexpected request %s", r.URL.String())
	})}
	a := qqNewDefaultMediaAdapter(t, "", client)
	untrusted := []string{
		"https://multimedia.nt.qq.com.cn.evil.example/x",
		"https://evil.example/?next=https://multimedia.nt.qq.com.cn/x",
		"https://multimedia.nt.qq.com.cn@evil.example/x",
		"http://multimedia.nt.qq.com.cn/x",
		"https://sub.multimedia.nt.qq.com.cn/x",
		"https://multimedia.nt.qq.com.cn:8443/x",
	}
	for _, target := range untrusted {
		_, err := a.DownloadInboundMedia(context.Background(), transport.MediaDownloadRequest{URL: target})
		if !errors.Is(err, transport.ErrMediaInvalid) {
			t.Fatalf("URL %q err = %v, want ErrMediaInvalid", target, err)
		}
	}
	if got := calls.Load(); got != 0 {
		t.Fatalf("untrusted lookalike calls = %d, want 0", got)
	}
}

func TestQQMediaRedirectStripsCredentialsAcrossHosts902(t *testing.T) {
	payload := []byte("redirected-media-902")
	var targetAuth atomic.Value
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetAuth.Store(r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(payload)
	}))
	t.Cleanup(target.Close)
	var initialAuth atomic.Value
	initial := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"access_token":"qq-token-902","expires_in":3600}`))
		case "/redirect.png":
			initialAuth.Store(r.Header.Get("Authorization"))
			http.Redirect(w, r, target.URL+"/final.png", http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(initial.Close)

	a, err := New(Config{
		Account:           identity.AccountRef{Tenant: "t", Platform: "qq", Account: "1"},
		AppID:             "qq-app-902",
		AppSecret:         "qq-secret-902",
		Mode:              "ws",
		BaseURL:           initial.URL,
		TokenURL:          initial.URL + "/token",
		TrustedMediaHosts: []string{"127.0.0.1"},
		HTTPClient:        initial.Client(),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	res, err := a.DownloadInboundMedia(context.Background(), transport.MediaDownloadRequest{URL: initial.URL + "/redirect.png"})
	if err != nil {
		t.Fatalf("redirect DownloadInboundMedia: %v", err)
	}
	if !bytes.Equal(res.Data, payload) {
		t.Fatalf("redirect payload = %q, want %q", res.Data, payload)
	}
	if got, _ := initialAuth.Load().(string); got != "QQBot qq-token-902" {
		t.Fatalf("trusted initial host Authorization = %q, want QQBot token", got)
	}
	if got, _ := targetAuth.Load().(string); got != "" {
		t.Fatalf("cross-host redirect target received Authorization %q", got)
	}
}

func TestQQTrustedMediaHostsConfigValidationAndWildcard902(t *testing.T) {
	for _, bad := range []string{"", "*", "*.com", "https://host/path", "ftp://host", "https://user:pass@host"} {
		cfg := Config{
			Account:           identity.AccountRef{Tenant: "t", Platform: "qq", Account: "1"},
			AppID:             "app",
			AppSecret:         "secret",
			Mode:              "ws",
			TrustedMediaHosts: []string{bad},
		}
		if _, err := New(cfg); err == nil {
			t.Fatalf("TrustedMediaHosts entry %q accepted, want error", bad)
		}
	}
	a, err := New(Config{
		Account:           identity.AccountRef{Tenant: "t", Platform: "qq", Account: "1"},
		AppID:             "app",
		AppSecret:         "secret",
		Mode:              "ws",
		TrustedMediaHosts: []string{"*.cdn.example.com", "127.0.0.1:8443"},
	})
	if err != nil {
		t.Fatalf("New wildcard config: %v", err)
	}
	cases := []struct {
		raw  string
		want bool
	}{
		{"https://media.cdn.example.com/a.png", true},
		{"https://cdn.example.com/a.png", false},
		{"https://evilcdn.example.com/a.png", false},
		{"https://media.cdn.example.com.evil.example/a.png", false},
		{"https://127.0.0.1:8443/a.png", true},
		{"https://127.0.0.1:9443/a.png", false},
		{"http://127.0.0.1:8443/a.png", true},
		{"http://127.0.0.1:9443/a.png", false},
	}
	for _, tc := range cases {
		parsed, err := url.Parse(tc.raw)
		if err != nil {
			t.Fatalf("url.Parse(%q): %v", tc.raw, err)
		}
		if got := a.isTrustedMediaURL(parsed); got != tc.want {
			t.Fatalf("isTrustedMediaURL(%q) = %v, want %v", tc.raw, got, tc.want)
		}
	}
}
