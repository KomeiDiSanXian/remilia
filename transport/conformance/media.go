package conformance

// media.go 定义入站媒体下载/解密一致性样本（#433）。
//
// 每个声明 MediaDownload 的适配器至少登记一条 MediaFixture：套件启动本地
// httptest mock，用真实适配器执行下载/解密并校验 hash/MIME/filename/size
// 与字节内容；未声明能力的适配器必须返回 typed ErrNotSupported。

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

// MediaFixture 是一条入站媒体下载/解密契约样本。
//
// WantErr 非 nil 时该样本验证失败路径：DownloadInboundMedia 必须返回
// errors.Is(err, WantErr) 且不包含 Forbid 中的任何敏感文本。
type MediaFixture struct {
	// Name 是场景名。
	Name string
	// Serve 是本地 mock 服务处理函数；nil 表示无需网络。
	Serve http.HandlerFunc
	// Request 根据 mock 服务根地址构造下载请求。
	Request func(serverURL string) transport.MediaDownloadRequest
	// Context 可选：基于父 context 构造请求 context（取消/超时样本）。
	Context func(context.Context) (context.Context, context.CancelFunc)
	// WantBytes 是期望的解密后字节；WantMIME / WantName 是期望元数据。
	WantBytes []byte
	WantMIME  string
	WantName  string
	// WantErr 非 nil 表示失败样本期望的 typed error。
	WantErr error
	// Forbid 是错误文本中不得出现的敏感字符串（如密钥/token）。
	Forbid []string
}

func wechatMediaFixture() MediaFixture {
	plain := []byte("\x89PNG\r\n\x1a\nconformance-wechat-media-payload")
	key, err := base64.StdEncoding.DecodeString(wechatConformanceAESKey)
	if err != nil || len(key) != 32 {
		panic("conformance: invalid wechat media fixture key")
	}
	padded := append([]byte(nil), plain...)
	if rem := len(padded) % 32; rem != 0 {
		pad := 32 - rem
		padded = append(padded, bytes.Repeat([]byte{byte(pad)}, pad)...)
	} else {
		padded = append(padded, bytes.Repeat([]byte{32}, 32)...)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		panic("conformance: wechat media fixture cipher")
	}
	encrypted := make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, key[:aes.BlockSize]).CryptBlocks(encrypted, padded)
	return MediaFixture{
		Name: "wechat-aes-key-decrypt",
		Serve: func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/photo.png" {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write(encrypted)
		},
		Request: func(serverURL string) transport.MediaDownloadRequest {
			return transport.MediaDownloadRequest{
				URL:    serverURL + "/photo.png",
				AESKey: wechatConformanceAESKey,
			}
		},
		WantBytes: plain,
		WantMIME:  "image/png",
		WantName:  "photo.png",
	}
}

func telegramMediaFixture() MediaFixture {
	plain := []byte("\xff\xd8\xff\xe0conformance-telegram-media")
	return MediaFixture{
		Name: "telegram-getfile-download",
		Serve: func(w http.ResponseWriter, r *http.Request) {
			switch {
			case strings.HasSuffix(r.URL.Path, "/getFile"):
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"ok":true,"result":{"file_path":"photos/a.jpg"}}`))
			case strings.HasSuffix(r.URL.Path, "/file/botconformance-token/photos/a.jpg"):
				w.Header().Set("Content-Type", "image/jpeg")
				_, _ = w.Write(plain)
			default:
				http.NotFound(w, r)
			}
		},
		Request: func(string) transport.MediaDownloadRequest {
			return transport.MediaDownloadRequest{MediaID: "conformance-file-1"}
		},
		WantBytes: plain,
		WantMIME:  "image/jpeg",
		WantName:  "a.jpg",
	}
}

func satoriMediaFixture() MediaFixture {
	plain := []byte("\x89PNG\r\n\x1a\nconformance-satori-media")
	return MediaFixture{
		Name: "satori-proxy-download",
		Serve: func(w http.ResponseWriter, r *http.Request) {
			if !strings.HasPrefix(r.URL.Path, "/v1/proxy/") ||
				r.Header.Get("Authorization") != "Bearer conformance-token" {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(plain)
		},
		Request: func(string) transport.MediaDownloadRequest {
			return transport.MediaDownloadRequest{URL: "https://cdn.example.com/a.png"}
		},
		WantBytes: plain,
		WantMIME:  "image/png",
		WantName:  "a.png",
	}
}

func mediaFixtureHash(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

const (
	conformanceDiscordToken = "conformance-token"
	conformanceMilkyToken   = "conformance-token"
	conformanceQQToken      = "conformance-qq-token"
)

func directMediaSuccessFixture(name, filePath string, payload []byte, mimeType, requestMIME string) MediaFixture {
	return MediaFixture{
		Name: name,
		Serve: func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != filePath {
				http.NotFound(w, r)
				return
			}
			if mimeType != "" {
				w.Header().Set("Content-Type", mimeType)
			}
			_, _ = w.Write(payload)
		},
		Request: func(serverURL string) transport.MediaDownloadRequest {
			return transport.MediaDownloadRequest{URL: serverURL + filePath, MIME: requestMIME}
		},
		WantBytes: payload,
		WantMIME:  mimeType,
		WantName:  strings.TrimPrefix(filePath, "/"),
	}
}

func directMediaFailureFixtures(prefix, filePath string) []MediaFixture {
	plain := []byte("\x89PNG\r\n\x1a\n" + prefix + "-failure-media")
	return []MediaFixture{
		{
			Name: prefix + "-oversize-rejected",
			Serve: func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != filePath {
					http.NotFound(w, r)
					return
				}
				w.Header().Set("Content-Length", "4096")
				w.Header().Set("Content-Type", "image/png")
				_, _ = w.Write(bytes.Repeat([]byte("x"), 128))
			},
			Request: func(serverURL string) transport.MediaDownloadRequest {
				return transport.MediaDownloadRequest{URL: serverURL + filePath, MaxBytes: 16}
			},
			WantErr: transport.ErrMediaTooLarge,
		},
		{
			Name: prefix + "-timeout-bounded",
			Serve: func(w http.ResponseWriter, r *http.Request) {
				<-r.Context().Done()
			},
			Request: func(serverURL string) transport.MediaDownloadRequest {
				return transport.MediaDownloadRequest{URL: serverURL + filePath, Timeout: 30 * time.Millisecond}
			},
			WantErr: transport.ErrMediaDownload,
		},
		{
			Name: prefix + "-precanceled",
			Serve: func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != filePath {
					http.NotFound(w, r)
					return
				}
				_, _ = w.Write(plain)
			},
			Context: func(parent context.Context) (context.Context, context.CancelFunc) {
				ctx, cancel := context.WithCancel(parent)
				cancel()
				return ctx, func() {}
			},
			Request: func(serverURL string) transport.MediaDownloadRequest {
				return transport.MediaDownloadRequest{URL: serverURL + filePath}
			},
			WantErr: transport.ErrMediaDownload,
		},
		{
			Name: prefix + "-auth-rejected",
			Serve: func(w http.ResponseWriter, r *http.Request) {
				http.Error(w, "denied conformance-secret", http.StatusForbidden)
			},
			Request: func(serverURL string) transport.MediaDownloadRequest {
				return transport.MediaDownloadRequest{URL: serverURL + filePath}
			},
			WantErr: transport.ErrMediaInvalid,
			Forbid:  []string{"conformance-secret", filePath},
		},
	}
}

func discordMediaFixtures() []MediaFixture {
	plain := []byte("\x89PNG\r\n\x1a\nconformance-discord-attachment")
	out := []MediaFixture{{
		Name: "discord-attachment-url-download",
		Serve: func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/attachments/42/image.png" ||
				r.Header.Get("Authorization") != "" {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(plain)
		},
		Request: func(serverURL string) transport.MediaDownloadRequest {
			return transport.MediaDownloadRequest{
				URL: serverURL + "/attachments/42/image.png",
				Headers: map[string]string{
					"Authorization": "Bearer caller-override-must-not-leak",
				},
			}
		},
		WantBytes: plain,
		WantMIME:  "image/png",
		WantName:  "image.png",
	}}
	out = append(out, directMediaFailureFixtures("discord", "/attachments/42/fail.png")...)
	return out
}

func onebotMediaFixtures(resolve bool) []MediaFixture {
	plain := []byte("\x89PNG\r\n\x1a\nconformance-onebot-media")
	if resolve {
		// http_post 模式可通过 HTTP API 解析 get_file 返回的下载地址。
		out := []MediaFixture{{
			Name: "onebot-get-file-url-resolution",
			Serve: func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost {
					var call struct {
						Action string         `json:"action"`
						Params map[string]any `json:"params"`
					}
					_ = jsonx.Unmarshal(readRequestBody(r), &call)
					if call.Action != "get_file" || call.Params["file"] != "file-id-1" {
						http.Error(w, "unexpected action", http.StatusBadRequest)
						return
					}
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"status":"ok","retcode":0,"data":{"url":"` + "http://" + r.Host + `/resolved.png","file_name":"resolved.png"}}`))
					return
				}
				if r.URL.Path != "/resolved.png" {
					http.NotFound(w, r)
					return
				}
				w.Header().Set("Content-Type", "image/png")
				_, _ = w.Write(plain)
			},
			Request: func(string) transport.MediaDownloadRequest {
				return transport.MediaDownloadRequest{MediaID: "file-id-1"}
			},
			WantBytes: plain,
			WantMIME:  "image/png",
			WantName:  "resolved.png",
		}}
		out = append(out, directMediaFailureFixtures("onebot", "/fail.png")...)
		return out
	}
	out := []MediaFixture{directMediaSuccessFixture("onebot-event-url-download", "/onebot.png", plain, "image/png", "")}
	out = append(out, directMediaFailureFixtures("onebot", "/fail.png")...)
	return out
}

func milkyMediaFixtures() []MediaFixture {
	plain := []byte("\x89PNG\r\n\x1a\nconformance-milky-media")
	resourcePlain := []byte("\xff\xd8\xff\xe0conformance-milky-resource")
	out := []MediaFixture{
		directMediaSuccessFixture("milky-temp-url-download", "/temp.png", plain, "image/png", ""),
		{
			Name: "milky-resource-id-resolution",
			Serve: func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/get_resource_temp_url":
					if r.Header.Get("Authorization") != "Bearer "+conformanceMilkyToken {
						http.Error(w, "unauthorized", http.StatusUnauthorized)
						return
					}
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"status":"ok","retcode":0,"data":{"url":"http://` + r.Host + `/resource.jpg"}}`))
				case "/resource.jpg":
					w.Header().Set("Content-Type", "image/jpeg")
					_, _ = w.Write(resourcePlain)
				default:
					http.NotFound(w, r)
				}
			},
			Request: func(string) transport.MediaDownloadRequest {
				return transport.MediaDownloadRequest{MediaID: "resource-1"}
			},
			WantBytes: resourcePlain,
			WantMIME:  "image/jpeg",
			WantName:  "resource.jpg",
		},
		{
			Name: "milky-resource-api-auth-rejected",
			Serve: func(w http.ResponseWriter, r *http.Request) {
				http.Error(w, "conformance-secret denied", http.StatusUnauthorized)
			},
			Request: func(string) transport.MediaDownloadRequest {
				return transport.MediaDownloadRequest{MediaID: "resource-denied"}
			},
			WantErr: transport.ErrMediaInvalid,
			Forbid:  []string{"conformance-token", "conformance-secret"},
		},
	}
	out = append(out, directMediaFailureFixtures("milky", "/fail.png")...)
	return out
}

func qqMediaFixtures() []MediaFixture {
	plain := []byte("\xff\xd8\xff\xe0conformance-qq-attachment")
	tokenHandler := func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/token" || r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"` + conformanceQQToken + `","expires_in":3600}`))
	}
	out := []MediaFixture{{
		Name: "qq-attachment-url-auth-download",
		Serve: func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/token" {
				tokenHandler(w, r)
				return
			}
			if r.URL.Path != "/attachment.png" ||
				r.Header.Get("Authorization") != "QQBot "+conformanceQQToken {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(plain)
		},
		Request: func(serverURL string) transport.MediaDownloadRequest {
			return transport.MediaDownloadRequest{URL: serverURL + "/attachment.png"}
		},
		WantBytes: plain,
		WantMIME:  "image/jpeg",
		WantName:  "attachment.png",
	}, {
		Name: "qq-token-auth-rejected",
		Serve: func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/token" {
				http.Error(w, "conformance-secret forbidden", http.StatusForbidden)
				return
			}
			http.NotFound(w, r)
		},
		Request: func(serverURL string) transport.MediaDownloadRequest {
			return transport.MediaDownloadRequest{URL: serverURL + "/attachment.png"}
		},
		WantErr: transport.ErrMediaInvalid,
		Forbid:  []string{"conformance-secret", "conformance-token"},
	}, {
		Name: "qq-untrusted-host-rejected-without-credentials",
		Request: func(string) transport.MediaDownloadRequest {
			return transport.MediaDownloadRequest{URL: "https://untrusted.invalid/attachment.png"}
		},
		WantErr: transport.ErrMediaInvalid,
		Forbid:  []string{conformanceQQToken, "conformance-secret", "untrusted.invalid"},
	}}
	out = append(out, directMediaFailureFixturesWithToken("qq", "/fail.png", tokenHandler)...)
	return out
}

// directMediaFailureFixturesWithToken 为需要先获取 access token 的适配器提供失败样本。
func directMediaFailureFixturesWithToken(prefix, filePath string, tokenHandler http.HandlerFunc) []MediaFixture {
	failures := directMediaFailureFixtures(prefix, filePath)
	for i := range failures {
		original := failures[i].Serve
		failures[i].Serve = func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/token" {
				tokenHandler(w, r)
				return
			}
			original(w, r)
		}
	}
	return failures
}

func wechatMediaDecryptFailureFixture() MediaFixture {
	return MediaFixture{
		Name: "wechat-wrong-aeskey-decrypt-failure",
		Serve: func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write(bytes.Repeat([]byte{0x5a}, 32))
		},
		Request: func(serverURL string) transport.MediaDownloadRequest {
			return transport.MediaDownloadRequest{
				URL:    serverURL + "/wrong.png",
				AESKey: wechatConformanceAESKey,
			}
		},
		WantErr: transport.ErrMediaDecrypt,
		Forbid:  []string{wechatConformanceAESKey},
	}
}

func readRequestBody(r *http.Request) []byte {
	raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	return raw
}
