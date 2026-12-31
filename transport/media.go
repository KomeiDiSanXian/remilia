package transport

// 入站媒体下载/解密可选接口（#433）。
//
// 与 MediaUploader/MediaResolver 对称：适配器自行完成平台 API 调用、鉴权、
// 重定向/TLS 策略与解密；调用方通过 MediaDownloader 把结果交给 media 包的
// 内容寻址缓存，只保留 hash/mime/filename/size 引用，媒体字节不进入
// event/effect/spool/outbox/WAL/state。
//
// 未实现该能力的适配器必须返回包装 ErrNotSupported 的错误，不能静默回退到
// 通用 HTTP 下载或把平台媒体 URL 当作成功结果返回。

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"reflect"
	"time"
)

var (
	// ErrMediaTooLarge 表示入站媒体超过请求或适配器的硬上限。
	ErrMediaTooLarge = errors.New("transport: inbound media exceeds size limit")
	// ErrMediaInvalid 表示媒体标识/URL 无效、已过期或被平台拒绝。
	ErrMediaInvalid = errors.New("transport: invalid or expired inbound media")
	// ErrMediaDecrypt 表示平台入站媒体解密失败（密钥错误或密文损坏）。
	ErrMediaDecrypt = errors.New("transport: inbound media decryption failed")
	// ErrMediaDownload 表示下载链路失败（网络、重定向/TLS 策略、截断响应等）。
	ErrMediaDownload = errors.New("transport: inbound media download failed")
)

// MediaDownloadRequest 描述一次入站媒体下载/解密请求。
//
// MediaID 是平台媒体标识（例如 Telegram file_id）；URL 是事件中直接携带的
// 媒体地址（例如企业微信回调的加密 URL、Satori 资源链接）。二者至少提供一个，
// 同时提供时由适配器决定优先级。
type MediaDownloadRequest struct {
	// MediaID 是平台媒体标识。
	MediaID string
	// URL 是平台事件中携带的直接媒体地址。
	URL string
	// AESKey 是平台事件携带的单条媒体解密密钥（例如企业微信 aeskey）；
	// 为空表示明文。密钥只能用于解密，不得出现在错误文本、日志或缓存索引中。
	AESKey string
	// Filename / MIME 是可选的调用方提示；适配器可用响应元数据补全。
	Filename string
	MIME     string
	// MaxBytes 是解密后内容允许的最大字节数；<=0 使用适配器默认上限。
	// 调用方只能收紧上限，不能绕过适配器的硬上限。
	MaxBytes int64
	// Timeout 是平台解析、下载与解密的总时间上限，各阶段共享同一预算，
	// 不得按阶段重置；<=0 使用适配器默认超时。
	Timeout time.Duration
	// Headers 是可选的附加请求头；适配器负责认证头与跨域重定向时的剥离。
	Headers map[string]string
}

// MediaDownloadResult 是入站媒体下载/解密的结果。
//
// Hash 是解密后内容的 sha256 小写十六进制摘要，必须与字节一致；Size 是解密
// 后字节数。Data 是有界缓冲实现；流式实现可以设置 Open 并让 Data 为 nil。
// 调用方优先使用 Reader，并在用完后关闭返回的流。
type MediaDownloadResult struct {
	Hash     string
	MIME     string
	Filename string
	Size     int64
	Data     []byte
	// Open 是可选的流式读取入口；非 nil 时优先于 Data。
	Open func(context.Context) (io.ReadCloser, error)
}

// NewMediaDownloadResult 根据解密后的字节构造结果，计算 sha256 并补默认 MIME。
//
// 本函数会克隆 data 以隔离调用方后续修改；当调用方需要避免额外拷贝时使用
// NewOwnedMediaDownloadResult 转移缓冲所有权。
func NewMediaDownloadResult(data []byte, mimeType, filename string) MediaDownloadResult {
	return NewOwnedMediaDownloadResult(bytes.Clone(data), mimeType, filename)
}

// NewOwnedMediaDownloadResult 根据调用方转移所有权的字节构造结果，计算 sha256
// 并补默认 MIME。
//
// 本函数不复制 data：调用方必须把 data 的所有权转移给返回值，调用后不得再修改
// 或复用该切片；nil 会规范化为非 nil 的空切片以保持与 NewMediaDownloadResult
// 一致的空值语义。适用于适配器从网络/解密得到的新分配缓冲，可避免重复拷贝（#897）。
func NewOwnedMediaDownloadResult(data []byte, mimeType, filename string) MediaDownloadResult {
	if data == nil {
		data = []byte{}
	}
	if mimeType == "" && len(data) > 0 {
		mimeType = http.DetectContentType(data)
	}
	sum := sha256.Sum256(data)
	return MediaDownloadResult{
		Hash:     hex.EncodeToString(sum[:]),
		MIME:     mimeType,
		Filename: filename,
		Size:     int64(len(data)),
		Data:     data,
	}
}

// Reader 返回解密后媒体字节的读取器；调用方必须 Close。
func (r MediaDownloadResult) Reader(ctx context.Context) (io.ReadCloser, error) {
	if r.Open != nil {
		return r.Open(ctx)
	}
	if r.Data != nil {
		return io.NopCloser(bytes.NewReader(r.Data)), nil
	}
	return nil, errors.New("transport: media download result has no bytes")
}

// MediaDownloader 是平台可选的入站媒体下载/解密能力。
//
// 实现必须：
//   - 只使用平台已有下载路径（含平台鉴权、重定向与 TLS 策略），不静默回退；
//   - 对 req.MaxBytes、req.Timeout 与 ctx 取消生效；
//   - 由适配器完成平台解密（例如企业微信 aeskey）；
//   - 返回与字节一致的 Hash/MIME/Filename/Size；
//   - 错误可用 errors.Is 识别（ErrNotSupported、ErrMediaTooLarge、
//     ErrMediaInvalid、ErrMediaDecrypt、ErrMediaDownload 等），且不包含密钥、
//     认证头或媒体内容。
type MediaDownloader interface {
	DownloadInboundMedia(ctx context.Context, req MediaDownloadRequest) (MediaDownloadResult, error)
}

// MediaUploadCache 是适配器可注入的上传缓存端口（#627）。
//
// transport 适配器只依赖该接口，不再直接导入 concrete media 包（解除
// media <-> transport 组级循环）；*media.Cache 通过实现 UploadCached
// 满足该接口，既有调用方仍可直接传入。
type MediaUploadCache interface {
	// UploadCached 先查 (platform, account, hash, scope/kind/name) 上传缓存，
	// 未命中时经 upload 执行真实上传并记录结果。
	UploadCached(ctx context.Context, platform, account string, m Media, scope, kind, name string, upload MediaUploader) (string, error)
}

// MediaUploadCacheAvailable 判断可选上传缓存接口是否非 nil（同时识别 typed nil
// 指针，保持 *media.Cache 时代 nil 指针等价于未配置的兼容语义）。
func MediaUploadCacheAvailable(cache MediaUploadCache) bool {
	if cache == nil {
		return false
	}
	v := reflect.ValueOf(cache)
	switch v.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return !v.IsNil()
	default:
		return true
	}
}

// MediaUploaderFunc 把函数适配为 MediaUploader。
type MediaUploaderFunc func(ctx context.Context, m Media) (string, error)

// UploadMedia 实现 MediaUploader。
func (f MediaUploaderFunc) UploadMedia(ctx context.Context, m Media) (string, error) {
	if f == nil {
		return "", errors.New("transport: media uploader func is nil")
	}
	return f(ctx, m)
}
