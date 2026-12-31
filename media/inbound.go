package media

// 入站媒体下载/解密与内容寻址缓存的集成（#433）。
//
// 适配器实现 transport.MediaDownloader，负责平台鉴权、下载、解密与安全策略；
// 本文件负责：
//   - 先查内容缓存（已知 hash 或同一来源键），命中时不重复下载；
//   - 对并发重复下载做同来源去重；
//   - 有界读取并校验适配器返回的 size/hash，失败或截断时不写入缓存；
//   - 成功时按 sha256 写入 Store，返回稳定 Ref（hash/size/mime/name）；
//   - 媒体字节只进入 Store，不进入调用方的事件/状态序列化。

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

var (
	// ErrHashMismatch 表示适配器声明的 hash 与实际字节不一致，或下载内容
	// 与调用方已知 Hash 不一致（不会写入缓存）；来源缓存命中但 hash 与调用方
	// 预期不符时也不会作为命中返回，而是按未命中重新下载校验（#569）。
	ErrHashMismatch = errors.New("media: inbound media hash mismatch")
	// ErrIncomplete 表示适配器声明的 size 与实际读取字节数不一致（截断响应）。
	ErrIncomplete = errors.New("media: inbound media is incomplete")
)

const (
	// inboundReadFallbackLimit 是未配置请求上限与缓存 max_bytes 时的读取兜底上限。
	inboundReadFallbackLimit int64 = 512 << 20
)

// InboundRequest 是一次“适配器下载/解密 -> 内容缓存”的请求。
type InboundRequest struct {
	// Platform / Account 是来源身份；为空时使用 InboundDownloader 的默认值。
	Platform string
	Account  string
	// MediaID / URL 至少一个非空，含义见 transport.MediaDownloadRequest。
	MediaID string
	URL     string
	AESKey  string
	// Filename / MIME 是可选元数据提示。
	Filename string
	MIME     string
	// MaxBytes / Timeout 会透传给适配器；<=0 时使用 InboundDownloader 默认值。
	MaxBytes int64
	Timeout  time.Duration
	Headers  map[string]string
	// Hash 是调用方已知的内容引用（例如 event.Segment.MediaHash）：
	// 命中缓存时直接返回稳定 Ref，不触发下载；缓存未命中时下载后校验内容 hash。
	Hash string
}

// InboundDownloader 将 transport.MediaDownloader 与内容缓存组合起来。
//
// 同一实例内并发请求相同来源（platform/account/mediaID 或 URL + 密钥指纹）
// 会合并为一次适配器下载；不同实例仍由 Store 的去重/原子写入保证幂等。
type InboundDownloader struct {
	Store      Store
	Downloader transport.MediaDownloader
	// Platform / Account 是默认来源身份。
	Platform string
	Account  string
	// MaxBytes / Timeout 是默认上限；请求中的非零值优先。
	MaxBytes int64
	Timeout  time.Duration

	mu       sync.Mutex
	inflight map[string]*inboundFlight

	// flightWaitHook 仅供测试观察 follower 进入等待（nil 时无行为变化）。
	flightWaitHook func()
}

type inboundFlight struct {
	done chan struct{}
	ref  Ref
	err  error
}

// NewInboundDownloader 创建入站下载缓存包装器。
func NewInboundDownloader(store Store, downloader transport.MediaDownloader) (*InboundDownloader, error) {
	if store == nil {
		return nil, errors.New("media: inbound downloader requires a store")
	}
	if downloader == nil {
		return nil, errors.New("media: inbound downloader requires a transport.MediaDownloader")
	}
	return &InboundDownloader{Store: store, Downloader: downloader}, nil
}

// DownloadInbound 是包级便捷入口：用临时 InboundDownloader 下载并写入内容缓存。
//
// 需要跨调用并发去重时请复用 NewInboundDownloader 返回的实例。
func DownloadInbound(ctx context.Context, store Store, downloader transport.MediaDownloader, req InboundRequest) (Ref, error) {
	wrapper, err := NewInboundDownloader(store, downloader)
	if err != nil {
		return Ref{}, err
	}
	return wrapper.Download(ctx, req)
}

// Cache 返回绑定到该缓存的包级下载入口。
func (c *Cache) DownloadInbound(ctx context.Context, downloader transport.MediaDownloader, req InboundRequest) (Ref, error) {
	if c == nil || c.Store == nil {
		return Ref{}, errors.New("media: cache has no store")
	}
	if downloader == nil {
		return Ref{}, errors.New("media: inbound downloader requires a transport.MediaDownloader")
	}
	// #628：Cache 为同一 downloader 实例保留一个 InboundDownloader，使跨调用
	// 的同源并发下载可以共享 in-flight 去重；不再每次调用创建一次性包装器。
	c.inboundMu.Lock()
	if c.inbound == nil || !sameMediaDownloader(c.inboundDownloader, downloader) {
		wrapper, err := NewInboundDownloader(c.Store, downloader)
		if err != nil {
			c.inboundMu.Unlock()
			return Ref{}, err
		}
		c.inboundDownloader = downloader
		c.inbound = wrapper
	}
	wrapper := c.inbound
	c.inboundMu.Unlock()
	return wrapper.Download(ctx, req)
}

// sameMediaDownloader 判断两个 downloader 是否指向同一实现实例。
// 不可比较的动态类型仅在指针/函数等可用 Pointer 判等时比较，其他情况
// 保守返回 false（按调用创建新包装器）避免 panic。
func sameMediaDownloader(a, b transport.MediaDownloader) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	ta, tb := reflect.TypeOf(a), reflect.TypeOf(b)
	if ta != tb {
		return false
	}
	if ta.Comparable() {
		return a == b
	}
	va, vb := reflect.ValueOf(a), reflect.ValueOf(b)
	switch va.Kind() {
	case reflect.Chan, reflect.Func, reflect.Map, reflect.Pointer, reflect.Slice, reflect.UnsafePointer:
		return va.Pointer() == vb.Pointer()
	default:
		return false
	}
}

// Download 下载/解密入站媒体并写入内容寻址缓存，返回稳定 Ref。
func (d *InboundDownloader) Download(ctx context.Context, req InboundRequest) (Ref, error) {
	if d == nil || d.Store == nil {
		return Ref{}, errors.New("media: inbound downloader requires a store")
	}
	if d.Downloader == nil {
		return Ref{}, errors.New("media: inbound downloader requires a transport.MediaDownloader")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	d.recordInboundAttempt()
	fail := func(err error) (Ref, error) {
		d.recordInboundFailure()
		return Ref{}, err
	}
	if err := ctx.Err(); err != nil {
		return fail(err)
	}
	platform := firstNonEmpty(req.Platform, d.Platform)
	account := firstNonEmpty(req.Account, d.Account)
	mediaID := strings.TrimSpace(req.MediaID)
	rawURL := strings.TrimSpace(req.URL)
	if mediaID == "" && rawURL == "" && strings.TrimSpace(req.Hash) == "" {
		return fail(fmt.Errorf("%w: media id or url is required", transport.ErrMediaInvalid))
	}

	expectedHash := ""
	if strings.TrimSpace(req.Hash) != "" {
		normalized, err := NormalizeHash(req.Hash)
		if err != nil {
			return fail(err)
		}
		expectedHash = normalized
		entry, err := d.Store.Stat(ctx, Ref{Hash: normalized})
		if err == nil {
			d.recordInboundSuccess(0)
			d.recordInboundCacheHit()
			return entryRef(entry), nil
		}
		if !errors.Is(err, ErrNotFound) {
			return fail(err)
		}
	}

	sourceKey := inboundSourceKey(platform, account, mediaID, rawURL, req.AESKey)
	if sourceKey != "" {
		if finder, ok := d.Store.(interface {
			LookupKey(context.Context, string) (Ref, bool)
		}); ok {
			if ref, found := finder.LookupKey(ctx, sourceKey); found && (expectedHash == "" || ref.Hash == expectedHash) {
				d.recordInboundSuccess(0)
				d.recordInboundCacheHit()
				return ref, nil
			}
			// 来源键命中但 hash 与调用方预期不一致：不能返回不匹配的 ref，
			// 也不能计为缓存命中；继续走下载/校验路径（#569）。
		}
	}

	flightKey := sourceKey
	if flightKey == "" {
		flightKey = "hash:" + expectedHash
	}
	flight, leader := d.acquireFlight(flightKey)
	if !leader {
		if d.flightWaitHook != nil {
			d.flightWaitHook()
		}
		select {
		case <-flight.done:
			if flight.err != nil {
				return fail(flight.err)
			}
			if expectedHash != "" && flight.ref.Hash != expectedHash {
				return fail(fmt.Errorf("%w: expected %s, got %s", ErrHashMismatch, expectedHash, flight.ref.Hash))
			}
			d.recordInboundSuccess(0)
			return flight.ref, nil
		case <-ctx.Done():
			return fail(ctx.Err())
		}
	}
	var (
		ref        Ref
		downloaded int64
		err        error
	)
	defer func() {
		d.releaseFlight(flightKey, flight, ref, err)
	}()
	ref, downloaded, err = d.downloadMiss(ctx, req, platform, account, mediaID, rawURL, sourceKey, expectedHash)
	if err != nil {
		return fail(err)
	}
	d.recordInboundSuccess(downloaded)
	return ref, nil
}

// downloadMiss 执行一次实际的适配器下载、校验与写缓存。
func (d *InboundDownloader) downloadMiss(
	ctx context.Context,
	req InboundRequest,
	platform, account, mediaID, rawURL, sourceKey, expectedHash string,
) (Ref, int64, error) {
	treq := transport.MediaDownloadRequest{
		MediaID:  mediaID,
		URL:      rawURL,
		AESKey:   req.AESKey,
		Filename: req.Filename,
		MIME:     req.MIME,
		MaxBytes: firstPositive(req.MaxBytes, d.MaxBytes),
		Timeout:  firstDuration(req.Timeout, d.Timeout),
		Headers:  req.Headers,
	}
	result, err := d.Downloader.DownloadInboundMedia(ctx, treq)
	if err != nil {
		if errors.Is(err, transport.ErrMediaTooLarge) {
			return Ref{}, 0, fmt.Errorf("%w: %w", ErrTooLarge, err)
		}
		return Ref{}, 0, err
	}
	limit := firstPositive(req.MaxBytes, d.MaxBytes)
	if limit <= 0 {
		if max := d.Store.Stats().MaxBytes; max > 0 {
			limit = max
		} else {
			limit = inboundReadFallbackLimit
		}
	}
	if result.Size < 0 {
		return Ref{}, 0, fmt.Errorf("%w: negative media size", transport.ErrMediaInvalid)
	}
	if result.Size > limit {
		return Ref{}, 0, fmt.Errorf("%w: %w", ErrTooLarge, transport.ErrMediaTooLarge)
	}
	// 有界缓冲结果直接复用 result.Data，避免 io.ReadAll 再复制一份完整媒体；
	// Open 非 nil 时仍按接口约定优先走流式读取，Data 为 nil 时保持 Reader 报错语义（#897）。
	var data []byte
	if result.Open == nil && result.Data != nil {
		data = result.Data
	} else {
		reader, err := result.Reader(ctx)
		if err != nil {
			return Ref{}, 0, err
		}
		var readErr, closeErr error
		data, readErr = io.ReadAll(io.LimitReader(reader, limit+1))
		closeErr = reader.Close()
		if readErr != nil {
			return Ref{}, 0, readErr
		}
		if closeErr != nil {
			return Ref{}, 0, closeErr
		}
	}
	if int64(len(data)) > limit {
		return Ref{}, 0, fmt.Errorf("%w: %w", ErrTooLarge, transport.ErrMediaTooLarge)
	}
	if result.Size != int64(len(data)) {
		return Ref{}, 0, fmt.Errorf("%w: declared size %d, read %d", ErrIncomplete, result.Size, len(data))
	}
	actualHash := HashBytes(data)
	if result.Hash != "" {
		declared, normErr := NormalizeHash(result.Hash)
		if normErr != nil || declared != actualHash {
			return Ref{}, 0, fmt.Errorf("%w: declared hash does not match content", ErrHashMismatch)
		}
	}
	if expectedHash != "" && expectedHash != actualHash {
		return Ref{}, 0, fmt.Errorf("%w: expected %s, got %s", ErrHashMismatch, expectedHash, actualHash)
	}
	mimeType := firstNonEmpty(result.MIME, req.MIME)
	if mimeType == "" && len(data) > 0 {
		mimeType = http.DetectContentType(data)
	}
	name := firstNonEmpty(result.Filename, req.Filename, inboundURLFilename(rawURL))
	ref, err := d.Store.Put(ctx, data, Meta{
		MIME:      mimeType,
		Name:      name,
		SourceKey: sourceKey,
	})
	if err != nil {
		return Ref{}, 0, err
	}
	return ref, int64(len(data)), nil
}

func (d *InboundDownloader) acquireFlight(key string) (*inboundFlight, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.inflight == nil {
		d.inflight = make(map[string]*inboundFlight)
	}
	if flight, ok := d.inflight[key]; ok {
		return flight, false
	}
	flight := &inboundFlight{done: make(chan struct{})}
	d.inflight[key] = flight
	return flight, true
}

func (d *InboundDownloader) releaseFlight(key string, flight *inboundFlight, ref Ref, err error) {
	flight.ref = ref
	flight.err = err
	close(flight.done)
	d.mu.Lock()
	if d.inflight[key] == flight {
		delete(d.inflight, key)
	}
	d.mu.Unlock()
}

// inboundSourceKey 生成不含明文媒体 ID/URL/密钥的来源索引键。
//
// 同一 platform/account + mediaID/URL + AESKey 指纹对应稳定摘要；密钥本身
// 以 sha256 截断指纹参与，不写入缓存索引。
func inboundSourceKey(platform, account, mediaID, rawURL, aesKey string) string {
	id := strings.TrimSpace(mediaID)
	kind := "id"
	if id == "" {
		id = strings.TrimSpace(rawURL)
		kind = "url"
	}
	if id == "" {
		return ""
	}
	sum := sha256.New()
	_, _ = io.WriteString(sum, "remilia-inbound-v1\x00")
	_, _ = io.WriteString(sum, platform)
	_, _ = io.WriteString(sum, "\x00")
	_, _ = io.WriteString(sum, account)
	_, _ = io.WriteString(sum, "\x00")
	_, _ = io.WriteString(sum, kind)
	_, _ = io.WriteString(sum, "\x00")
	_, _ = io.WriteString(sum, id)
	if aesKey != "" {
		keySum := sha256.Sum256([]byte(aesKey))
		_, _ = io.WriteString(sum, "\x00key:")
		_, _ = io.WriteString(sum, hex.EncodeToString(keySum[:8]))
	}
	return "in:" + hex.EncodeToString(sum.Sum(nil))
}

func inboundURLFilename(rawURL string) string {
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || parsed.Path == "" {
		return ""
	}
	base := path.Base(parsed.Path)
	if base == "." || base == "/" {
		return ""
	}
	return base
}

func entryRef(entry Entry) Ref {
	return Ref{Hash: entry.Hash, Size: entry.Size, MIME: entry.MIME, Name: entry.Name}
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func firstPositive(values ...int64) int64 {
	for _, v := range values {
		if v > 0 {
			return v
		}
	}
	return 0
}

func firstDuration(values ...time.Duration) time.Duration {
	for _, v := range values {
		if v > 0 {
			return v
		}
	}
	return 0
}

// 入站统计内部钩子：FileStore 实现；自定义 Store 没有指标时静默跳过。
func (d *InboundDownloader) recordInboundAttempt() {
	if r, ok := d.Store.(interface{ inboundAttempt() }); ok {
		r.inboundAttempt()
	}
}

func (d *InboundDownloader) recordInboundSuccess(bytes int64) {
	if r, ok := d.Store.(interface{ inboundSuccess(int64) }); ok {
		r.inboundSuccess(bytes)
	}
}

func (d *InboundDownloader) recordInboundFailure() {
	if r, ok := d.Store.(interface{ inboundFailure() }); ok {
		r.inboundFailure()
	}
}

func (d *InboundDownloader) recordInboundCacheHit() {
	if r, ok := d.Store.(interface{ inboundCacheHit() }); ok {
		r.inboundCacheHit()
	}
}
