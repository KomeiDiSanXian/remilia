package conformance

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ed25519"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
	"github.com/KomeiDiSanXian/remilia/v2/transport/discord"
	"github.com/KomeiDiSanXian/remilia/v2/transport/qq"
	"github.com/KomeiDiSanXian/remilia/v2/transport/wechat"
)

// TestWebhookReplayWindowConformance682 是 Discord interactions / QQ webhook /
// WeChat webhook 的组件契约测试：注入固定时钟与 60s 窗口后，过期签名请求必须返回
// 401/403 且不写 spool；新鲜签名请求保持既有 ACK 与 durable append 语义。
func TestWebhookReplayWindowConformance682(t *testing.T) {
	const nowUnix = int64(1700000000)
	now := time.Unix(nowUnix, 0)
	window := time.Minute
	staleTS := "1699999939"
	freshTS := "1700000000"
	httpClient := &http.Client{Timeout: 5 * time.Second}

	t.Run("discord-interactions", func(t *testing.T) {
		pub, priv, err := ed25519.GenerateKey(nil)
		if err != nil {
			t.Fatalf("GenerateKey: %v", err)
		}
		sp := spool.NewMemory()
		a, err := discord.New(discord.Config{
			Account:         identity.AccountRef{Tenant: "default", Platform: "discord", Account: "conformance"},
			Token:           "conformance-token",
			Mode:            "interactions",
			ListenAddr:      "127.0.0.1:0",
			Path:            "/discord/interactions",
			PublicKey:       hex.EncodeToString(pub),
			ReplayWindow:    window,
			Now:             func() time.Time { return now },
			EventBufferSize: 4,
			Spool:           sp,
		})
		if err != nil {
			t.Fatalf("discord.New: %v", err)
		}
		if err := a.Connect(t.Context()); err != nil {
			t.Fatalf("discord.Connect: %v", err)
		}
		t.Cleanup(func() {
			closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = a.Close(closeCtx)
		})
		endpoint := "http://" + a.Addr() + "/discord/interactions"
		body := `{"id":"conf-i1","type":2,"token":"itok","channel_id":"c1","guild_id":"g1","member":{"user":{"id":"u1","username":"alice"}},"data":{"id":"cmd","name":"ping","type":1}}`
		signed := func(ts string) *http.Request {
			req, err := http.NewRequest(http.MethodPost, endpoint, strings.NewReader(body))
			if err != nil {
				t.Fatalf("request: %v", err)
			}
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Signature-Timestamp", ts)
			req.Header.Set("X-Signature-Ed25519", hex.EncodeToString(ed25519.Sign(priv, []byte(ts+body))))
			return req
		}
		post := func(ts string) (int, string) {
			resp, err := httpClient.Do(signed(ts))
			if err != nil {
				t.Fatalf("POST discord: %v", err)
			}
			raw, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			return resp.StatusCode, string(raw)
		}
		if code, body := post(staleTS); code != http.StatusUnauthorized {
			t.Fatalf("stale discord interactions status = %d body=%q, want 401", code, body)
		}
		if got := sp.Stats().Appended; got != 0 {
			t.Fatalf("stale discord interactions appended spool = %d, want 0", got)
		}
		if code, body := post(freshTS); code != http.StatusOK || body != `{"type":5}` {
			t.Fatalf("fresh discord interactions = %d %q, want 200 deferred ACK", code, body)
		}
		if got := sp.Stats().Appended; got != 1 {
			t.Fatalf("fresh discord interactions appended spool = %d, want 1", got)
		}
		items, err := a.Recv(t.Context())
		if err != nil || len(items) != 1 {
			t.Fatalf("discord Recv = %d %v, want 1", len(items), err)
		}
	})

	t.Run("qq-webhook", func(t *testing.T) {
		sp := spool.NewMemory()
		a, err := qq.New(qq.Config{
			Account:         identity.AccountRef{Tenant: "default", Platform: "qq", Account: "conformance"},
			AppID:           "conformance-app",
			AppSecret:       "conformance-secret",
			Mode:            "webhook",
			ListenAddr:      "127.0.0.1:0",
			Path:            "/qq/webhook",
			ReplayWindow:    window,
			Now:             func() time.Time { return now },
			EventBufferSize: 4,
			Spool:           sp,
		})
		if err != nil {
			t.Fatalf("qq.New: %v", err)
		}
		if err := a.Connect(t.Context()); err != nil {
			t.Fatalf("qq.Connect: %v", err)
		}
		t.Cleanup(func() {
			closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = a.Close(closeCtx)
		})
		endpoint := "http://" + a.Addr() + "/qq/webhook"
		body := []byte(`{"op":0,"t":"GROUP_AT_MESSAGE_CREATE","id":"conf-evt-1","d":{"id":"conf-msg-1","content":"hi","timestamp":"2023-11-15T06:13:20Z","group_openid":"g1","author":{"member_openid":"u1"}}}`)
		key := conformanceQQKey()
		signed := func(ts string) *http.Request {
			req, err := http.NewRequest(http.MethodPost, endpoint, bytes.NewReader(body))
			if err != nil {
				t.Fatalf("request: %v", err)
			}
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Signature-Timestamp", ts)
			req.Header.Set("X-Signature-Ed25519", hex.EncodeToString(ed25519.Sign(key, append([]byte(ts), body...))))
			return req
		}
		post := func(ts string) (int, string) {
			resp, err := httpClient.Do(signed(ts))
			if err != nil {
				t.Fatalf("POST qq: %v", err)
			}
			raw, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			return resp.StatusCode, string(raw)
		}
		if code, respBody := post(staleTS); code != http.StatusUnauthorized {
			t.Fatalf("stale qq webhook status = %d body=%q, want 401", code, respBody)
		}
		if got := sp.Stats().Appended; got != 0 {
			t.Fatalf("stale qq webhook appended spool = %d, want 0", got)
		}
		if code, respBody := post(freshTS); code != http.StatusOK || !strings.Contains(respBody, `"op":12`) {
			t.Fatalf("fresh qq webhook = %d %q, want 200 op=12", code, respBody)
		}
		if got := sp.Stats().Appended; got != 1 {
			t.Fatalf("fresh qq webhook appended spool = %d, want 1", got)
		}
		items, err := a.Recv(t.Context())
		if err != nil || len(items) != 1 {
			t.Fatalf("qq Recv = %d %v, want 1", len(items), err)
		}
	})

	t.Run("wechat-webhook", func(t *testing.T) {
		sp := spool.NewMemory()
		a, err := wechat.New(wechat.Config{
			Account:         identity.AccountRef{Tenant: "default", Platform: "wechat", Account: "conformance"},
			BotID:           "conformance-bot",
			Mode:            wechat.ModeWebhook,
			Token:           wechatConformanceToken,
			EncodingAESKey:  wechatConformanceAESKey,
			ListenAddr:      "127.0.0.1:0",
			Path:            "/wechat/webhook",
			ReplayWindow:    window,
			Now:             func() time.Time { return now },
			EventBufferSize: 4,
			Spool:           sp,
		})
		if err != nil {
			t.Fatalf("wechat.New: %v", err)
		}
		if err := a.Connect(t.Context()); err != nil {
			t.Fatalf("wechat.Connect: %v", err)
		}
		t.Cleanup(func() {
			closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = a.Close(closeCtx)
		})
		endpoint := "http://" + a.Addr() + "/wechat/webhook"
		payload := `{"msgid":"conf-m1","create_time":1700000000,"chatid":"g1","chattype":"group","from":{"userid":"u1"},"response_url":"https://conformance.example/response","msgtype":"text","text":{"content":"/ping"}}`
		post := func(ts string) (int, string) {
			encrypted, signature, nonce := encryptWeChatPayloadAt(t, payload, ts)
			body, err := jsonx.Marshal(map[string]string{"encrypt": encrypted})
			if err != nil {
				t.Fatalf("marshal envelope: %v", err)
			}
			q := url.Values{}
			q.Set("msg_signature", signature)
			q.Set("timestamp", ts)
			q.Set("nonce", nonce)
			req, err := http.NewRequest(http.MethodPost, endpoint+"?"+q.Encode(), bytes.NewReader(body))
			if err != nil {
				t.Fatalf("request: %v", err)
			}
			req.Header.Set("Content-Type", "application/json")
			resp, err := httpClient.Do(req)
			if err != nil {
				t.Fatalf("POST wechat: %v", err)
			}
			raw, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			return resp.StatusCode, string(raw)
		}
		if code, respBody := post(staleTS); code != http.StatusForbidden {
			t.Fatalf("stale wechat webhook status = %d body=%q, want 403", code, respBody)
		}
		if got := sp.Stats().Appended; got != 0 {
			t.Fatalf("stale wechat webhook appended spool = %d, want 0", got)
		}
		if code, respBody := post(freshTS); code != http.StatusOK {
			t.Fatalf("fresh wechat webhook = %d %q, want 200", code, respBody)
		}
		if got := sp.Stats().Appended; got != 1 {
			t.Fatalf("fresh wechat webhook appended spool = %d, want 1", got)
		}
		items, err := a.Recv(t.Context())
		if err != nil || len(items) != 1 {
			t.Fatalf("wechat Recv = %d %v, want 1", len(items), err)
		}
	})
}

func conformanceQQKey() ed25519.PrivateKey {
	seed := []byte("conformance-secret")
	for len(seed) < ed25519.SeedSize {
		seed = append(seed, seed...)
	}
	return ed25519.NewKeyFromSeed(seed[:ed25519.SeedSize])
}

func encryptWeChatPayloadAt(t *testing.T, plain, since string) (encrypted, signature, nonce string) {
	t.Helper()
	key, err := base64.StdEncoding.DecodeString(wechatConformanceAESKey)
	if err != nil || len(key) != 32 {
		t.Fatalf("encoding aes key 非法: %v", err)
	}
	body := make([]byte, 0, 16+4+len(plain)+32)
	body = append(body, bytes.Repeat([]byte{0x42}, 16)...)
	var length [4]byte
	binary.BigEndian.PutUint32(length[:], uint32(len(plain)))
	body = append(body, length[:]...)
	body = append(body, plain...)
	if pad := 32 - len(body)%32; pad != 0 {
		body = append(body, bytes.Repeat([]byte{byte(pad)}, pad)...)
	} else {
		body = append(body, bytes.Repeat([]byte{32}, 32)...)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatalf("aes: %v", err)
	}
	out := make([]byte, len(body))
	cipher.NewCBCEncrypter(block, key[:aes.BlockSize]).CryptBlocks(out, body)
	encrypted = base64.StdEncoding.EncodeToString(out)

	nonce = "conformance-nonce"
	parts := []string{wechatConformanceToken, since, nonce, encrypted}
	sort.Strings(parts)
	sum := sha1.Sum([]byte(strings.Join(parts, "")))
	return encrypted, hex.EncodeToString(sum[:]), nonce
}
