package wechat

// media.go 实现企业微信长连接模式下的分片素材上传。
//
// 企业微信出站不能直接发 URL 或 base64：必须先
// aibot_upload_media_init → chunk × N → aibot_upload_media_finish 换取
// media_id，再发送 image/voice/video/file 消息。分片上限 512KB，最多 100 片，
// 上传会话 30 分钟内有效；URL 回调模式没有上传命令。

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/md5"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	mediacache "github.com/KomeiDiSanXian/remilia/v2/media"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

const (
	mediaChunkSize           = 512 << 10
	mediaMaxChunks           = 100
	mediaUploadTimeout       = 120 * time.Second
	mediaDownloadLimit int64 = 20 << 20
)

var mediaLimits = map[string]int64{
	"image": 10 << 20,
	"voice": 2 << 20,
	"video": 10 << 20,
	"file":  20 << 20,
}

type uploadInitRequest struct {
	Type        string `json:"type"`
	Filename    string `json:"filename"`
	TotalSize   int    `json:"total_size"`
	TotalChunks int    `json:"total_chunks"`
	MD5         string `json:"md5,omitempty"`
}

type uploadChunkRequest struct {
	UploadID   string `json:"upload_id"`
	ChunkIndex int    `json:"chunk_index"`
	Base64Data string `json:"base64_data"`
}

type uploadFinishRequest struct {
	UploadID string `json:"upload_id"`
}

type uploadInitResponse struct {
	UploadID string `json:"upload_id"`
}

type uploadFinishResponse struct {
	MediaID string `json:"media_id"`
}

// UploadMedia 实现 transport.MediaUploader：上传一份素材并返回 media_id。
// 只在长连接模式可用。
//
// 配置 MediaCache 时，相同 (platform, account, kind, filename, sha256)
// 会命中上传缓存；企业微信 media_id 绑定上传类型与文件名，因此不同
// kind/filename 不复用同一缓存条目（#594）。缓存为 nil 时行为与旧版一致。
func (a *Adapter) UploadMedia(ctx context.Context, media transport.Media) (string, error) {
	if a.ResolveMode() != ModeWS {
		return "", fmt.Errorf("%w: wechat media upload requires ws mode", transport.ErrNotSupported)
	}
	data := media.Data
	if len(data) == 0 && media.URL != "" {
		kind := mediaKindFromMIME(media.MIME, media.Name)
		raw, err := a.fetchMedia(ctx, media.URL, mediaLimits[kind])
		if err != nil {
			return "", err
		}
		data = raw
	}
	return a.uploadMediaCached(ctx, mediaKindFromMIME(media.MIME, media.Name), media.Name, data)
}

// uploadMediaCached 在启用 MediaCache 时按内容哈希与上传维度复用上传结果；
// 否则直接上传。scope/metadata 包含 kind 与 filename，且命中时校验元数据，
// 旧的无元数据缓存条目会按未命中重新上传。
func (a *Adapter) uploadMediaCached(ctx context.Context, kind, filename string, data []byte) (string, error) {
	if len(data) == 0 {
		return "", errors.New("wechat: empty media")
	}
	kind = normalizeUploadKind(kind)
	if filename == "" {
		filename = "file"
	}
	if a.cfg.MediaCache == nil {
		return a.uploadMediaRaw(ctx, kind, filename, data)
	}
	scope := kind + "\x00" + filename
	wrapper, err := mediacache.NewUploader(mediacache.UploaderConfig{
		Store: a.cfg.MediaCache.Store,
		Cache: a.cfg.MediaCache.Uploads,
		Uploader: mediacache.UploaderFunc(func(ctx context.Context, m transport.Media) (string, error) {
			return a.uploadMediaRaw(ctx, kind, filename, m.Data)
		}),
		CacheMeta: func(string, transport.Media) mediacache.UploadCacheMeta {
			return mediacache.UploadCacheMeta{Scope: scope, Kind: kind, Name: filename}
		},
	})
	if err != nil {
		return "", err
	}
	return wrapper.Upload(ctx, a.cfg.Account.Platform, a.cfg.Account.Account, transport.Media{
		Data: data,
		Name: filename,
	})
}

func normalizeUploadKind(kind string) string {
	switch kind {
	case "image", "voice", "video", "file":
		return kind
	default:
		return "file"
	}
}

// uploadMediaRaw 执行实际的分片上传；不查询缓存，供包装器回调。
func (a *Adapter) uploadMediaRaw(ctx context.Context, kind, filename string, data []byte) (string, error) {
	client := a.currentWS()
	if client == nil {
		return "", errors.New("wechat: long connection is not ready")
	}
	if len(data) == 0 {
		return "", errors.New("wechat: empty media")
	}
	kind = normalizeUploadKind(kind)
	limit := mediaLimits[kind]
	if int64(len(data)) > limit {
		return "", fmt.Errorf("wechat: %s media %d bytes exceeds %d limit", kind, len(data), limit)
	}
	if filename == "" {
		filename = "file"
	}
	total := (len(data) + mediaChunkSize - 1) / mediaChunkSize
	if total > mediaMaxChunks {
		return "", fmt.Errorf("wechat: media needs %d chunks, exceeds %d", total, mediaMaxChunks)
	}
	uploadCtx, cancel := context.WithTimeout(ctx, mediaUploadTimeout)
	defer cancel()

	frame, err := client.request(uploadCtx, cmdUploadInit, uploadInitRequest{
		Type:        kind,
		Filename:    filename,
		TotalSize:   len(data),
		TotalChunks: total,
		MD5:         md5Hex(data),
	})
	if err != nil {
		return "", fmt.Errorf("wechat: upload init: %w", err)
	}
	if !frame.ok() {
		return "", &frameError{cmd: cmdUploadInit, code: frame.errorCode(), msg: frame.ErrMsg}
	}
	var initRes uploadInitResponse
	if err := jsonUnmarshal(frame.Body, &initRes); err != nil || initRes.UploadID == "" {
		return "", errors.New("wechat: upload init returned no upload_id")
	}
	for i := range total {
		start := i * mediaChunkSize
		end := min(start+mediaChunkSize, len(data))
		frame, err := client.request(uploadCtx, cmdUploadChunk, uploadChunkRequest{
			UploadID:   initRes.UploadID,
			ChunkIndex: i,
			Base64Data: base64.StdEncoding.EncodeToString(data[start:end]),
		})
		if err != nil {
			return "", fmt.Errorf("wechat: upload chunk %d/%d: %w", i+1, total, err)
		}
		if !frame.ok() {
			return "", &frameError{cmd: cmdUploadChunk, code: frame.errorCode(), msg: frame.ErrMsg}
		}
	}
	frame, err = client.request(uploadCtx, cmdUploadFinish, uploadFinishRequest(initRes))
	if err != nil {
		return "", fmt.Errorf("wechat: upload finish: %w", err)
	}
	if !frame.ok() {
		return "", &frameError{cmd: cmdUploadFinish, code: frame.errorCode(), msg: frame.ErrMsg}
	}
	var finishRes uploadFinishResponse
	if err := jsonUnmarshal(frame.Body, &finishRes); err != nil || finishRes.MediaID == "" {
		return "", errors.New("wechat: upload finish returned no media_id")
	}
	return finishRes.MediaID, nil
}

func (a *Adapter) fetchMedia(ctx context.Context, url string, limit int64) ([]byte, error) {
	payload, err := a.fetchMediaPayload(ctx, url, limit, mediaUploadTimeout, nil)
	if err != nil {
		return nil, err
	}
	return payload.Data, nil
}

// fetchMediaPayload 走共享的适配器 HTTP 策略：仅 http/https、拒绝 HTTPS→HTTP
// 降级、跨主机重定向剥离敏感头、TLS >=1.2、有界读取与超时。
func (a *Adapter) fetchMediaPayload(ctx context.Context, rawURL string, limit int64, timeout time.Duration, headers map[string]string) (transport.HTTPMediaPayload, error) {
	if limit <= 0 {
		limit = mediaDownloadLimit
	}
	if timeout <= 0 {
		timeout = mediaUploadTimeout
	}
	payload, err := transport.HTTPMediaDownload(ctx, transport.HTTPMediaDownloadOptions{
		Client:   a.client,
		URL:      rawURL,
		MaxBytes: limit,
		Timeout:  timeout,
		Headers:  headers,
	})
	if err != nil {
		return transport.HTTPMediaPayload{}, fmt.Errorf("wechat: download media: %w", err)
	}
	return payload, nil
}

func mediaKindFromMIME(mime, name string) string {
	mime = strings.ToLower(mime)
	switch {
	case strings.HasPrefix(mime, "image/"):
		return "image"
	case strings.HasPrefix(mime, "audio/"), strings.HasPrefix(mime, "video/ogg"):
		return "voice"
	case strings.HasPrefix(mime, "video/"):
		return "video"
	}
	switch strings.ToLower(filepath.Ext(name)) {
	case ".png", ".jpg", ".jpeg", ".gif", ".webp", ".bmp":
		return "image"
	case ".mp3", ".amr", ".silk", ".wav", ".ogg":
		return "voice"
	case ".mp4", ".mov", ".m4v":
		return "video"
	default:
		return "file"
	}
}

func md5Hex(data []byte) string {
	sum := md5.Sum(data)
	return hex.EncodeToString(sum[:])
}

// DownloadMedia 下载入站媒体并按消息自带的 aeskey 解密。
// aesKey 为空时原样返回（部分老回调未加密）。
func (a *Adapter) DownloadMedia(ctx context.Context, url, aesKey string) ([]byte, error) {
	if strings.TrimSpace(url) == "" {
		return nil, errors.New("wechat: media url is required")
	}
	raw, err := a.fetchMedia(ctx, url, mediaDownloadLimit)
	if err != nil {
		return nil, err
	}
	return DecryptMedia(raw, aesKey)
}

// DownloadInboundMedia 实现 transport.MediaDownloader（#433）。
//
// 企业微信入站媒体在事件段中携带 URL 与 aeskey；本方法按适配器 HTTP 策略
// 下载并按 aeskey 解密（空密钥视为明文）。失败不返回未解密/截断内容，且
// 错误文本不包含 aeskey 或响应正文。
func (a *Adapter) DownloadInboundMedia(ctx context.Context, req transport.MediaDownloadRequest) (transport.MediaDownloadResult, error) {
	rawURL := strings.TrimSpace(req.URL)
	if rawURL == "" {
		rawURL = strings.TrimSpace(req.MediaID)
	}
	if rawURL == "" {
		return transport.MediaDownloadResult{}, fmt.Errorf("%w: wechat media url is required", transport.ErrMediaInvalid)
	}
	limit := mediaDownloadLimit
	if req.MaxBytes > 0 && req.MaxBytes < limit {
		limit = req.MaxBytes
	}
	timeout := mediaUploadTimeout
	if req.Timeout > 0 && req.Timeout < timeout {
		timeout = req.Timeout
	}
	payload, err := a.fetchMediaPayload(ctx, rawURL, limit, timeout, req.Headers)
	if err != nil {
		return transport.MediaDownloadResult{}, err
	}
	plain, err := decryptMediaStrict(payload.Data, req.AESKey)
	if err != nil {
		return transport.MediaDownloadResult{}, err
	}
	if int64(len(plain)) > limit {
		return transport.MediaDownloadResult{}, fmt.Errorf("%w", transport.ErrMediaTooLarge)
	}
	mimeType := req.MIME
	if mimeType == "" && payload.MIME != "" && payload.MIME != "application/octet-stream" {
		mimeType = payload.MIME
	}
	if mimeType == "" && len(plain) > 0 {
		mimeType = http.DetectContentType(plain)
	}
	filename := req.Filename
	if filename == "" {
		filename = payload.Filename
	}
	return transport.NewMediaDownloadResult(plain, mimeType, filename), nil
}

// decryptMediaStrict 是入站媒体接口使用的严格解密：密文必须按 AES 块对齐，
// 且 PKCS#7（32 字节块）填充必须合法；密钥/填充错误统一返回 ErrMediaDecrypt。
// 遗留的 DecryptMedia 保持宽松行为以兼容历史调用。
func decryptMediaStrict(data []byte, aesKey string) ([]byte, error) {
	if aesKey == "" {
		return data, nil
	}
	key, err := decodeMediaKey(aesKey)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid media decrypt key", transport.ErrMediaDecrypt)
	}
	if len(data) == 0 {
		return []byte{}, nil
	}
	if len(data)%aes.BlockSize != 0 {
		return nil, fmt.Errorf("%w: ciphertext is not block aligned", transport.ErrMediaDecrypt)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("%w: cipher init failed", transport.ErrMediaDecrypt)
	}
	out := make([]byte, len(data))
	cipher.NewCBCDecrypter(block, key[:aes.BlockSize]).CryptBlocks(out, data)
	unpadded, err := unpad(out, wecomPadBlockSize)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid padding", transport.ErrMediaDecrypt)
	}
	return unpadded, nil
}

// DecryptMedia 用单条消息自带的 aeskey 解密媒体。
func DecryptMedia(data []byte, aesKey string) ([]byte, error) {
	if aesKey == "" {
		return data, nil
	}
	key, err := decodeMediaKey(aesKey)
	if err != nil {
		return nil, err
	}
	if len(data) == 0 {
		return nil, nil
	}
	if rem := len(data) % aes.BlockSize; rem != 0 {
		padded := make([]byte, len(data)+aes.BlockSize-rem)
		copy(padded, data)
		data = padded
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	out := make([]byte, len(data))
	cipher.NewCBCDecrypter(block, key[:aes.BlockSize]).CryptBlocks(out, data)
	if unpadded, err := unpad(out, wecomPadBlockSize); err == nil {
		return unpadded, nil
	}
	return out, nil
}

func decodeMediaKey(s string) ([]byte, error) {
	s = strings.TrimSpace(s)
	if pad := len(s) % 4; pad != 0 {
		s += strings.Repeat("=", 4-pad)
	}
	key, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return nil, fmt.Errorf("wechat: invalid media aeskey: %w", err)
	}
	if len(key) != 32 {
		return nil, fmt.Errorf("wechat: media aeskey must decode to 32 bytes, got %d", len(key))
	}
	return key, nil
}
