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
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	mediacache "github.com/KomeiDiSanXian/remilia/v2/media"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

const (
	mediaChunkSize     = 512 << 10
	mediaMaxChunks     = 100
	mediaUploadTimeout = 120 * time.Second
	mediaDownloadLimit = 20 << 20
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
// 配置 MediaCache 时，相同 (platform, account, sha256) 会命中上传缓存，
// 不重复执行分片上传；缓存为 nil 时行为与旧版一致。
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

// uploadMediaCached 在启用 MediaCache 时按内容哈希复用上传结果；否则直接上传。
func (a *Adapter) uploadMediaCached(ctx context.Context, kind, filename string, data []byte) (string, error) {
	if len(data) == 0 {
		return "", errors.New("wechat: empty media")
	}
	if a.cfg.MediaCache == nil {
		return a.uploadMediaRaw(ctx, kind, filename, data)
	}
	wrapper, err := mediacache.NewUploader(mediacache.UploaderConfig{
		Store: a.cfg.MediaCache.Store,
		Cache: a.cfg.MediaCache.Uploads,
		Uploader: mediacache.UploaderFunc(func(ctx context.Context, m transport.Media) (string, error) {
			return a.uploadMediaRaw(ctx, kind, filename, m.Data)
		}),
	})
	if err != nil {
		return "", err
	}
	return wrapper.Upload(ctx, a.cfg.Account.Platform, a.cfg.Account.Account, transport.Media{
		Data: data,
		Name: filename,
	})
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
	limit := mediaLimits[kind]
	if limit == 0 {
		kind = "file"
		limit = mediaLimits[kind]
	}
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
	if limit <= 0 {
		limit = mediaDownloadLimit
	}
	dlCtx, cancel := context.WithTimeout(ctx, mediaUploadTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(dlCtx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("wechat: download media: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("wechat: download media status %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, fmt.Errorf("wechat: read media: %w", err)
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("wechat: media exceeds %d bytes", limit)
	}
	return data, nil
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
	if url == "" {
		return nil, errors.New("wechat: media url is required")
	}
	raw, err := a.fetchMedia(ctx, url, mediaDownloadLimit)
	if err != nil {
		return nil, err
	}
	return DecryptMedia(raw, aesKey)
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
