package conformance

// media.go 定义入站媒体下载/解密一致性样本（#433）。
//
// 每个声明 MediaDownload 的适配器至少登记一条 MediaFixture：套件启动本地
// httptest mock，用真实适配器执行下载/解密并校验 hash/MIME/filename/size
// 与字节内容；未声明能力的适配器必须返回 typed ErrNotSupported。

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"net/http"
	"strings"

	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

// MediaFixture 是一条入站媒体下载/解密契约样本。
type MediaFixture struct {
	// Name 是场景名。
	Name string
	// Serve 是本地 mock 服务处理函数；nil 表示无需网络。
	Serve http.HandlerFunc
	// Request 根据 mock 服务根地址构造下载请求。
	Request func(serverURL string) transport.MediaDownloadRequest
	// WantBytes 是期望的解密后字节；WantMIME / WantName 是期望元数据。
	WantBytes []byte
	WantMIME  string
	WantName  string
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
