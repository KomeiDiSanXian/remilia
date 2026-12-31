package conformance

// #902 系统与故障回归：所有对外监听的入站 HTTP 服务器（OneBot reverse/http_post、
// Telegram、Satori、QQ、WeChat、Discord interactions、connector webhook）必须设置
// ReadHeaderTimeout/ReadTimeout/IdleTimeout，并让慢请求在显式短超时内被终止，
// 不能无界占用连接/goroutine。测试使用 80ms 显式超时边界 + 5s 死锁守卫，
// 不依赖 time.Sleep 或耗时断言。

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/connector"
	connectorwebhook "github.com/KomeiDiSanXian/remilia/v2/connector/webhook"
	"github.com/KomeiDiSanXian/remilia/v2/egress"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/leaktest"
	"github.com/KomeiDiSanXian/remilia/v2/transport/discord"
	"github.com/KomeiDiSanXian/remilia/v2/transport/onebot"
	"github.com/KomeiDiSanXian/remilia/v2/transport/qq"
	"github.com/KomeiDiSanXian/remilia/v2/transport/satori"
	"github.com/KomeiDiSanXian/remilia/v2/transport/telegram"
	"github.com/KomeiDiSanXian/remilia/v2/transport/wechat"
)

type closableSource interface {
	Close(context.Context) error
}

func closeInboundSource902(t *testing.T, src closableSource) {
	t.Helper()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = src.Close(ctx)
	})
}

func waitConnectionDone902(t *testing.T, conn net.Conn, label string) {
	t.Helper()
	done := make(chan struct{}, 1)
	go func() {
		_, _ = io.ReadAll(conn)
		done <- struct{}{}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		_ = conn.Close()
		t.Fatalf("%s: request was not bounded by server timeout/body deadline", label)
	}
}

func assertSlowBodyBounded902(t *testing.T, addr, path string, headers map[string]string) {
	t.Helper()
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("dial %s: %v", addr, err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	var b strings.Builder
	fmt.Fprintf(&b, "POST %s HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n", path, addr)
	for name, value := range headers {
		fmt.Fprintf(&b, "%s: %s\r\n", name, value)
	}
	b.WriteString("Content-Length: 64\r\n\r\n{")
	if _, err := conn.Write([]byte(b.String())); err != nil {
		t.Fatalf("write slow request to %s: %v", addr, err)
	}
	waitConnectionDone902(t, conn, "slow-body "+addr+path)
}

func assertSlowHeaderBounded902(t *testing.T, addr, label string) {
	t.Helper()
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("dial %s: %v", addr, err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if _, err := conn.Write([]byte("GET / HTTP/1.1\r\nHost: slow-header\r\n")); err != nil {
		t.Fatalf("write slow header to %s: %v", addr, err)
	}
	waitConnectionDone902(t, conn, label)
}

// assertChunkedOverLimitStalled902 发送 chunked 超限请求体并在 chunk 中途停滞：
// 声明 declaredChunk 字节的 chunk，只发送 sentBytes（> maxBodyBytes）后不再发送。
// 服务器必须返回 413 并在配置超时/立即关闭连接，不得在 post-handler drain 中
// 无限等待客户端补齐 chunk（#902 评审阻塞项）。
func assertChunkedOverLimitStalled902(t *testing.T, addr, path string, headers map[string]string, declaredChunk, sentBytes int) {
	t.Helper()
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("dial %s: %v", addr, err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	var b strings.Builder
	fmt.Fprintf(&b, "POST %s HTTP/1.1\r\nHost: %s\r\nTransfer-Encoding: chunked\r\n", path, addr)
	for name, value := range headers {
		fmt.Fprintf(&b, "%s: %s\r\n", name, value)
	}
	fmt.Fprintf(&b, "\r\n%x\r\n", declaredChunk)
	b.WriteString(strings.Repeat("a", sentBytes))
	if _, err := conn.Write([]byte(b.String())); err != nil {
		t.Fatalf("write stalled chunked request to %s: %v", addr, err)
	}
	readDone := make(chan []byte, 1)
	go func() {
		raw, _ := io.ReadAll(conn)
		readDone <- raw
	}()
	select {
	case raw := <-readDone:
		if !strings.Contains(string(raw), "413") {
			t.Fatalf("chunked over-limit response = %q, want 413", string(raw))
		}
	case <-time.After(5 * time.Second):
		_ = conn.Close()
		t.Fatal("chunked over-limit stalled request was not bounded; server blocked in post-handler drain")
	}
}

func TestInboundHTTPChunkedOverLimitStalledBody902(t *testing.T) {
	leaktest.Check(t)
	const (
		shortTimeout = 150 * time.Millisecond
		idleTimeout  = 120 * time.Millisecond
	)
	fixedNow := time.Unix(1700000000, 0)
	ts := strconv.FormatInt(fixedNow.Unix(), 10)
	src, err := connectorwebhook.New(connectorwebhook.Config{
		Account:           identity.AccountRef{Tenant: "t", Platform: "webhook", Account: "902"},
		Name:              "chunked-overlimit",
		ListenAddr:        "127.0.0.1:0",
		Secret:            "connector-secret-902",
		MaxBodyBytes:      1024,
		Now:               func() time.Time { return fixedNow },
		ReadHeaderTimeout: shortTimeout,
		ReadTimeout:       shortTimeout,
		IdleTimeout:       idleTimeout,
		Mapping: connector.Mapping{
			Kind: "notice", ChatID: "c", UserID: "u", Text: "t", NativeID: "id",
		},
	})
	if err != nil {
		t.Fatalf("connector webhook.New: %v", err)
	}
	if err := src.Connect(t.Context()); err != nil {
		t.Fatalf("connector webhook.Connect: %v", err)
	}
	closeInboundSource902(t, src)
	assertChunkedOverLimitStalled902(t, src.Addr(), "/", map[string]string{
		"Content-Type":         "application/json",
		egress.HeaderTimestamp: ts,
		egress.HeaderSignature: "sha256=" + strings.Repeat("0", 64),
	}, 0x800, 1025)
}

func TestInboundHTTPServersBoundSlowRequests902(t *testing.T) {
	const (
		shortTimeout = 80 * time.Millisecond
		idleTimeout  = 120 * time.Millisecond
	)
	fixedNow := time.Unix(1700000000, 0)
	now := func() time.Time { return fixedNow }
	ts := strconv.FormatInt(fixedNow.Unix(), 10)
	hexSig64 := hex.EncodeToString(make([]byte, 64))
	hexPub32 := hex.EncodeToString(make([]byte, 32))
	zeroSig := "sha256=" + strings.Repeat("0", 64)
	account := func(platform string) identity.AccountRef {
		return identity.AccountRef{Tenant: "t", Platform: platform, Account: "902"}
	}

	t.Run("onebot-reverse-slow-header", func(t *testing.T) {
		a, err := onebot.New(onebot.Config{
			Account:           account("onebot"),
			Mode:              "reverse",
			ListenAddr:        "127.0.0.1:0",
			ReadHeaderTimeout: shortTimeout,
			ReadTimeout:       2 * shortTimeout,
			IdleTimeout:       idleTimeout,
		})
		if err != nil {
			t.Fatalf("onebot.New: %v", err)
		}
		if err := a.Connect(t.Context()); err != nil {
			t.Fatalf("onebot.Connect: %v", err)
		}
		closeInboundSource902(t, a)
		assertSlowHeaderBounded902(t, a.Addr(), "onebot reverse slow header")
	})

	t.Run("onebot-http-post-slow-body", func(t *testing.T) {
		a, err := onebot.New(onebot.Config{
			Account:           account("onebot"),
			Mode:              "http_post",
			ListenAddr:        "127.0.0.1:0",
			APIURL:            "http://127.0.0.1:1",
			ReadHeaderTimeout: shortTimeout,
			ReadTimeout:       shortTimeout,
			IdleTimeout:       idleTimeout,
		})
		if err != nil {
			t.Fatalf("onebot.New: %v", err)
		}
		if err := a.Connect(t.Context()); err != nil {
			t.Fatalf("onebot.Connect: %v", err)
		}
		closeInboundSource902(t, a)
		assertSlowBodyBounded902(t, a.Addr(), "/", map[string]string{"Content-Type": "application/json"})
	})

	t.Run("telegram-webhook-slow-body", func(t *testing.T) {
		api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true,"result":{"id":1,"username":"bot"}}`))
		}))
		t.Cleanup(api.Close)
		a, err := telegram.New(telegram.Config{
			Account:           account("telegram"),
			Token:             "tg-token",
			BaseURL:           api.URL,
			Mode:              "webhook",
			ListenAddr:        "127.0.0.1:0",
			WebhookSecret:     "tg-secret",
			ReadHeaderTimeout: shortTimeout,
			ReadTimeout:       shortTimeout,
			IdleTimeout:       idleTimeout,
		})
		if err != nil {
			t.Fatalf("telegram.New: %v", err)
		}
		if err := a.Connect(t.Context()); err != nil {
			t.Fatalf("telegram.Connect: %v", err)
		}
		closeInboundSource902(t, a)
		assertSlowBodyBounded902(t, a.Addr(), "/telegram/webhook", map[string]string{
			"Content-Type":                    "application/json",
			"X-Telegram-Bot-Api-Secret-Token": "tg-secret",
		})
	})

	t.Run("satori-webhook-slow-body", func(t *testing.T) {
		a, err := satori.New(satori.Config{
			Account:           account("satori"),
			ServerURL:         "http://127.0.0.1:1",
			Token:             "satori-token",
			Mode:              "webhook",
			ListenAddr:        "127.0.0.1:0",
			Path:              "/satori/webhook",
			ReadHeaderTimeout: shortTimeout,
			ReadTimeout:       shortTimeout,
			IdleTimeout:       idleTimeout,
		})
		if err != nil {
			t.Fatalf("satori.New: %v", err)
		}
		if err := a.Connect(t.Context()); err != nil {
			t.Fatalf("satori.Connect: %v", err)
		}
		closeInboundSource902(t, a)
		assertSlowBodyBounded902(t, a.Addr(), "/satori/webhook", map[string]string{
			"Content-Type":  "application/json",
			"Authorization": "Bearer satori-token",
			"Satori-Opcode": "0",
		})
	})

	t.Run("qq-webhook-slow-body", func(t *testing.T) {
		a, err := qq.New(qq.Config{
			Account:           account("qq"),
			AppID:             "qq-app",
			AppSecret:         "qq-secret",
			Mode:              "webhook",
			ListenAddr:        "127.0.0.1:0",
			Path:              "/qq/webhook",
			Now:               now,
			ReadHeaderTimeout: shortTimeout,
			ReadTimeout:       shortTimeout,
			IdleTimeout:       idleTimeout,
		})
		if err != nil {
			t.Fatalf("qq.New: %v", err)
		}
		if err := a.Connect(t.Context()); err != nil {
			t.Fatalf("qq.Connect: %v", err)
		}
		closeInboundSource902(t, a)
		assertSlowBodyBounded902(t, a.Addr(), "/qq/webhook", map[string]string{
			"Content-Type":          "application/json",
			"X-Signature-Timestamp": ts,
			"X-Signature-Ed25519":   hexSig64,
		})
	})

	t.Run("wechat-webhook-slow-body", func(t *testing.T) {
		aesKey := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{1}, 32))
		a, err := wechat.New(wechat.Config{
			Account:           account("wechat"),
			BotID:             "wechat-bot",
			Mode:              wechat.ModeWebhook,
			Token:             "wechat-token",
			EncodingAESKey:    aesKey,
			ListenAddr:        "127.0.0.1:0",
			Path:              "/wechat/webhook",
			Now:               now,
			ReadHeaderTimeout: shortTimeout,
			ReadTimeout:       shortTimeout,
			IdleTimeout:       idleTimeout,
		})
		if err != nil {
			t.Fatalf("wechat.New: %v", err)
		}
		if err := a.Connect(t.Context()); err != nil {
			t.Fatalf("wechat.Connect: %v", err)
		}
		closeInboundSource902(t, a)
		path := "/wechat/webhook?timestamp=" + ts + "&nonce=nonce&msg_signature=" + strings.Repeat("0", 40)
		assertSlowBodyBounded902(t, a.Addr(), path, map[string]string{"Content-Type": "application/json"})
	})

	t.Run("discord-interactions-slow-body", func(t *testing.T) {
		a, err := discord.New(discord.Config{
			Account:           account("discord"),
			Token:             "discord-token",
			Mode:              "interactions",
			ListenAddr:        "127.0.0.1:0",
			Path:              "/discord/interactions",
			PublicKey:         hexPub32,
			Now:               now,
			ReadHeaderTimeout: shortTimeout,
			ReadTimeout:       shortTimeout,
			IdleTimeout:       idleTimeout,
		})
		if err != nil {
			t.Fatalf("discord.New: %v", err)
		}
		if err := a.Connect(t.Context()); err != nil {
			t.Fatalf("discord.Connect: %v", err)
		}
		closeInboundSource902(t, a)
		assertSlowBodyBounded902(t, a.Addr(), "/discord/interactions", map[string]string{
			"Content-Type":          "application/json",
			"X-Signature-Timestamp": ts,
			"X-Signature-Ed25519":   hexSig64,
		})
	})

	t.Run("connector-webhook-slow-body", func(t *testing.T) {
		src, err := connectorwebhook.New(connectorwebhook.Config{
			Account:           account("webhook"),
			Name:              "slow",
			ListenAddr:        "127.0.0.1:0",
			Secret:            "connector-secret",
			Now:               now,
			ReadHeaderTimeout: shortTimeout,
			ReadTimeout:       shortTimeout,
			IdleTimeout:       idleTimeout,
			Mapping: connector.Mapping{
				Kind: "notice", ChatID: "c", UserID: "u", Text: "t", NativeID: "id",
			},
		})
		if err != nil {
			t.Fatalf("connector webhook.New: %v", err)
		}
		if err := src.Connect(t.Context()); err != nil {
			t.Fatalf("connector webhook.Connect: %v", err)
		}
		closeInboundSource902(t, src)
		assertSlowBodyBounded902(t, src.Addr(), "/", map[string]string{
			"Content-Type":         "application/json",
			egress.HeaderTimestamp: ts,
			egress.HeaderSignature: zeroSig,
		})
	})
}
