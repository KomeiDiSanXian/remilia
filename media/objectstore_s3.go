package media

// S3 兼容对象存储后端（#432）。
//
// 只依赖标准库实现 S3-compatible HTTP API（AWS Signature Version 4）：
//   - 内容寻址对象：<prefix>objects/ab/cd/<sha256>
//   - ListObjectsV2 用于按 hash 前缀列出内容对象
//   - HEAD bucket 用于只读健康检查 / doctor --online
//
// 安全约束：
//   - 默认要求 https；http 只允许显式 allow_insecure_http 或回环地址；
//   - 错误文本只包含操作类型/HTTP 状态/错误分类，不包含 endpoint、bucket 路径、
//     凭据、签名或响应正文；
//   - 不跟随重定向（避免凭据被转发或 HTTPS 降级到 HTTP）。

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	defaultObjectRegion       = "us-east-1"
	defaultObjectTimeout      = 30 * time.Second
	defaultObjectMaxBytes     = int64(256 << 20)
	defaultObjectRetryBackoff = 200 * time.Millisecond
	defaultObjectMaxBackoff   = 5 * time.Second
	defaultKeyResponseLimit   = int64(16 << 20)
	maxObjectRetriesLimit     = 10
	maxListKeys               = 100000
	listPageSize              = 1000
	// maxEncryptMirrorOverhead 是加密镜像对象（magic + GCM nonce/tag）相对明文
	// 大小上限的额外空间；S3Backend 作为 media.Backend 镜像时需兼容密文字节。
	maxEncryptMirrorOverhead = 256
)

// ObjectStoreConfig 是 S3 兼容对象存储配置（#432）。
//
// 该配置由 app/doctor/test 构造；NewS3Backend 只做静态校验和客户端初始化，
// 不发起任何网络请求。零值字段由 applyObjectStoreDefaults 补齐（MaxRetries 例外：
// 0 表示不重试；YAML 配置层默认值为 3）。
type ObjectStoreConfig struct {
	Endpoint      string
	Bucket        string
	Region        string
	Prefix        string
	AccessKey     string
	SecretKey     string
	SessionToken  string
	VirtualHost   bool
	AllowInsecure bool
	Timeout       time.Duration
	MaxRetries    int
	RetryBackoff  time.Duration
	MaxBackoff    time.Duration
	MaxBytes      int64
	// HTTPClient 覆盖 HTTP 客户端（测试/doctor 注入）；nil 时创建专用 transport。
	// 无论是否注入，重定向都会被拒绝。
	HTTPClient *http.Client
	// Now 覆盖签名时间戳与测试时钟。
	Now func() time.Time
	// Sleep 覆盖重试退避等待（测试注入；nil 时使用 context-aware timer）。
	Sleep func(ctx context.Context, d time.Duration) error
}

// BackendStats 是对象存储客户端的累计请求统计（有界标签，便于 metrics）。
type BackendStats struct {
	Requests uint64 `json:"requests"`
	Errors   uint64 `json:"errors"`
	Retries  uint64 `json:"retries"`
	Healthy  bool   `json:"healthy"`
}

// ObjectInfo 也通过 internal key client 返回（见 keyClient）。
type keyObject struct {
	Data []byte
	Info ObjectInfo
}

// keyClient 是对象存储内部 key 操作接口；S3Backend 实现它，测试可用 fake。
// key 是相对配置 prefix 的 key（例如 records/ab/cd/<hash>）。
type keyClient interface {
	putKey(ctx context.Context, key string, data []byte, meta map[string]string) error
	// putKeyIfMatch 在 ifMatch 非空时携带 If-Match 条件写入（rekey 并发保护， #583）。
	putKeyIfMatch(ctx context.Context, key string, data []byte, meta map[string]string, ifMatch string) error
	getKey(ctx context.Context, key string, limit int64) (keyObject, error)
	getKeyRange(ctx context.Context, key string, start, end int64) (keyObject, error)
	headKey(ctx context.Context, key string) (ObjectInfo, error)
	deleteKey(ctx context.Context, key string, ifMatch string) error
	listKeys(ctx context.Context, prefix string) ([]ObjectInfo, error)
	health(ctx context.Context) error
	close() error
	backendStats() BackendStats
}

// S3Backend 是 S3 兼容对象存储客户端，实现 Backend 与 ObjectBackend。
type S3Backend struct {
	cfg        ObjectStoreConfig
	endpoint   *url.URL
	host       string
	basePath   string
	prefix     string
	client     *http.Client
	ownClient  bool
	now        func() time.Time
	sleep      func(context.Context, time.Duration) error
	closeOnce  sync.Once
	closed     atomic.Bool
	lastHealth atomic.Bool

	requests atomic.Uint64
	errors   atomic.Uint64
	retries  atomic.Uint64
}

var _ ObjectBackend = (*S3Backend)(nil)
var _ keyClient = (*S3Backend)(nil)

// NewS3Backend 创建 S3 兼容后端；不发起网络请求。
func NewS3Backend(cfg ObjectStoreConfig) (*S3Backend, error) {
	parsed, basePath, err := normalizeObjectStoreConfig(&cfg)
	if err != nil {
		return nil, err
	}
	b := &S3Backend{
		cfg:       cfg,
		endpoint:  parsed,
		host:      parsed.Host,
		basePath:  basePath,
		prefix:    cfg.Prefix,
		now:       cfg.Now,
		sleep:     cfg.Sleep,
		ownClient: cfg.HTTPClient == nil,
	}
	if b.now == nil {
		b.now = time.Now
	}
	if b.sleep == nil {
		b.sleep = sleepContext
	}
	if cfg.HTTPClient != nil {
		clone := *cfg.HTTPClient
		clone.CheckRedirect = rejectRedirects
		b.client = &clone
	} else {
		transport := http.DefaultTransport.(*http.Transport).Clone()
		tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12}
		if transport.TLSClientConfig != nil {
			tlsConfig = transport.TLSClientConfig.Clone()
			if tlsConfig.MinVersion < tls.VersionTLS12 {
				tlsConfig.MinVersion = tls.VersionTLS12
			}
		}
		transport.TLSClientConfig = tlsConfig
		b.client = &http.Client{Transport: transport, CheckRedirect: rejectRedirects}
	}
	return b, nil
}

func rejectRedirects(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}

func sleepContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// normalizeObjectStoreConfig 校验并补齐默认值（不访问网络/文件系统）。
func normalizeObjectStoreConfig(cfg *ObjectStoreConfig) (parsed *url.URL, basePath string, err error) {
	if cfg == nil {
		return nil, "", fmt.Errorf("%w: object_store config is required", ErrInvalidConfig)
	}
	rawEndpoint := strings.TrimSpace(cfg.Endpoint)
	if rawEndpoint == "" {
		return nil, "", fmt.Errorf("%w: object_store.endpoint is required", ErrInvalidConfig)
	}
	parsed, err = url.Parse(rawEndpoint)
	if err != nil {
		return nil, "", fmt.Errorf("%w: object_store.endpoint is not a valid URL", ErrInvalidConfig)
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "https" && scheme != "http" {
		return nil, "", fmt.Errorf("%w: object_store.endpoint must use https (or loopback http)", ErrInvalidConfig)
	}
	if parsed.Host == "" || parsed.Hostname() == "" {
		return nil, "", fmt.Errorf("%w: object_store.endpoint requires a host", ErrInvalidConfig)
	}
	if parsed.User != nil {
		return nil, "", fmt.Errorf("%w: object_store.endpoint must not embed credentials", ErrInvalidConfig)
	}
	if parsed.RawQuery != "" || parsed.Fragment != "" {
		return nil, "", fmt.Errorf("%w: object_store.endpoint must not contain query or fragment", ErrInvalidConfig)
	}
	if scheme == "http" && !cfg.AllowInsecure && !isLoopbackObjectHost(parsed.Hostname()) {
		return nil, "", fmt.Errorf("%w: object_store.endpoint requires https unless allow_insecure_http is set for loopback", ErrInvalidConfig)
	}
	basePath = strings.TrimRight(parsed.EscapedPath(), "/")
	if basePath != "" && !strings.HasPrefix(basePath, "/") {
		return nil, "", fmt.Errorf("%w: object_store.endpoint path is invalid", ErrInvalidConfig)
	}
	cfg.Endpoint = rawEndpoint

	bucket := strings.TrimSpace(cfg.Bucket)
	if bucket == "" {
		return nil, "", fmt.Errorf("%w: object_store.bucket is required", ErrInvalidConfig)
	}
	if len(bucket) > 255 || !validBucketName(bucket) {
		return nil, "", fmt.Errorf("%w: object_store.bucket is invalid", ErrInvalidConfig)
	}
	cfg.Bucket = bucket

	if strings.TrimSpace(cfg.Region) == "" {
		cfg.Region = defaultObjectRegion
	} else {
		cfg.Region = strings.TrimSpace(cfg.Region)
	}
	if !validObjectRegion(cfg.Region) {
		return nil, "", fmt.Errorf("%w: object_store.region is invalid", ErrInvalidConfig)
	}
	if strings.TrimSpace(cfg.AccessKey) == "" {
		return nil, "", fmt.Errorf("%w: object_store.access_key is required", ErrInvalidConfig)
	}
	if strings.TrimSpace(cfg.SecretKey) == "" {
		return nil, "", fmt.Errorf("%w: object_store.secret_key is required", ErrInvalidConfig)
	}
	if cfg.Timeout < 0 {
		return nil, "", fmt.Errorf("%w: object_store.timeout must be >= 0", ErrInvalidConfig)
	}
	if cfg.Timeout == 0 {
		cfg.Timeout = defaultObjectTimeout
	}
	if cfg.MaxRetries < 0 || cfg.MaxRetries > maxObjectRetriesLimit {
		return nil, "", fmt.Errorf("%w: object_store.max_retries must be between 0 and %d", ErrInvalidConfig, maxObjectRetriesLimit)
	}
	if cfg.RetryBackoff < 0 {
		return nil, "", fmt.Errorf("%w: object_store.retry_backoff must be >= 0", ErrInvalidConfig)
	}
	if cfg.RetryBackoff == 0 {
		cfg.RetryBackoff = defaultObjectRetryBackoff
	}
	if cfg.MaxBackoff < 0 {
		return nil, "", fmt.Errorf("%w: object_store.max_backoff must be >= 0", ErrInvalidConfig)
	}
	if cfg.MaxBackoff == 0 {
		cfg.MaxBackoff = defaultObjectMaxBackoff
	}
	if cfg.MaxBackoff < cfg.RetryBackoff {
		cfg.MaxBackoff = cfg.RetryBackoff
	}
	if cfg.MaxBytes < 0 {
		return nil, "", fmt.Errorf("%w: object_store.max_bytes must be >= 0", ErrInvalidConfig)
	}
	if cfg.MaxBytes == 0 {
		cfg.MaxBytes = defaultObjectMaxBytes
	}
	cfg.Prefix = normalizeObjectPrefix(cfg.Prefix)
	if cfg.Prefix != "" && strings.Contains(cfg.Prefix, "..") {
		return nil, "", fmt.Errorf("%w: object_store.prefix must not contain '..'", ErrInvalidConfig)
	}
	if cfg.VirtualHost && (isLoopbackObjectHost(parsed.Hostname()) || net.ParseIP(parsed.Hostname()) != nil) {
		return nil, "", fmt.Errorf("%w: object_store.virtual_host cannot be used with an IP or loopback endpoint", ErrInvalidConfig)
	}
	return parsed, basePath, nil
}

func isLoopbackObjectHost(host string) bool {
	h := strings.TrimSpace(host)
	if before, ok := strings.CutSuffix(h, "."); ok {
		h = before
	}
	if strings.EqualFold(h, "localhost") {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

func validBucketName(bucket string) bool {
	for i := 0; i < len(bucket); i++ {
		c := bucket[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '.', c == '_', c == '-':
		default:
			return false
		}
	}
	return bucket != "." && bucket != ".."
}

// validObjectRegion 校验 SigV4 region 只含安全字符，防止拼接 scope 时注入分隔符。
func validObjectRegion(region string) bool {
	if len(region) == 0 || len(region) > 64 {
		return false
	}
	for i := 0; i < len(region); i++ {
		c := region[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' {
			continue
		}
		return false
	}
	return true
}

func normalizeObjectPrefix(prefix string) string {
	prefix = strings.TrimSpace(prefix)
	prefix = strings.TrimLeft(prefix, "/")
	if prefix == "" {
		return ""
	}
	if !strings.HasSuffix(prefix, "/") {
		prefix += "/"
	}
	return prefix
}

// ValidateObjectStoreConfig 做纯静态校验并把默认值写入 cfg（不访问网络/凭据文件）。
// 用于配置校验/doctor 离线检查与测试。
func ValidateObjectStoreConfig(cfg *ObjectStoreConfig) error {
	_, _, err := normalizeObjectStoreConfig(cfg)
	return err
}

// Close 关闭空闲连接；幂等，不启动任何后台 goroutine。
func (b *S3Backend) Close() error {
	if b == nil {
		return nil
	}
	b.closed.Store(true)
	b.closeOnce.Do(func() {
		if b.ownClient && b.client != nil {
			b.client.CloseIdleConnections()
		}
	})
	return nil
}

func (b *S3Backend) close() error { return b.Close() }

func (b *S3Backend) backendStats() BackendStats {
	return BackendStats{
		Requests: b.requests.Load(),
		Errors:   b.errors.Load(),
		Retries:  b.retries.Load(),
		Healthy:  b.lastHealth.Load(),
	}
}

// BackendStats 返回对象存储客户端累计请求/错误/重试/健康状态统计。
func (b *S3Backend) BackendStats() BackendStats {
	if b == nil {
		return BackendStats{}
	}
	return b.backendStats()
}

func (b *S3Backend) fail(err error) error {
	if err != nil && !errors.Is(err, context.Canceled) {
		b.errors.Add(1)
	}
	return err
}

func contentObjectKey(hash string) string {
	return "objects/" + hash[:2] + "/" + hash[2:4] + "/" + hash
}

// rawEncryptedObject 判断是否为 FileStore 写入的 AES-GCM 密文镜像对象。
// media.Backend 契约要求镜像按 Ref.Hash 原样保存 at-rest 字节，而密文无法再与
// 明文 hash 比对，因此 S3Backend 对密文只校验大小、不校验 sha256，由解密层
// (GCM 认证) 校验完整性；明文对象仍严格校验内容哈希。
func rawEncryptedObject(data []byte) bool {
	return bytes.HasPrefix(data, encryptMagic) || bytes.HasPrefix(data, encryptMagicV2)
}

// rawEscapedPlaintextObject 判断是否为未加密 FileStore 写入的转义明文镜像对象
// （#906）：内容以 RMEDIAP1 开头，语义 hash 是剥离一层转义前缀后的 sha256。
func rawEscapedPlaintextObject(data []byte) bool {
	return bytes.HasPrefix(data, plaintextEscapeMagic)
}

// rawObjectHashValid 校验镜像对象的语义内容 hash。
//
// 密文对象无法在不知道密钥的情况下比对明文 hash，保持只校验大小的既有契约；
// 转义明文对象（#906）必须先剥离 RMEDIAP1 再比对原始内容 hash；普通明文对象
// 直接比对字节 hash。
func rawObjectHashValid(data []byte, expectedHash string) bool {
	if rawEncryptedObject(data) {
		return true
	}
	if rawEscapedPlaintextObject(data) {
		return HashBytes(unescapePlaintext(data)) == expectedHash
	}
	return HashBytes(data) == expectedHash
}

func (b *S3Backend) allowsRawObjectSize(data []byte) bool {
	limit := b.cfg.MaxBytes
	switch {
	case rawEncryptedObject(data):
		limit += maxEncryptMirrorOverhead
	case rawEscapedPlaintextObject(data):
		// 转义明文镜像比原始内容多一层 RMEDIAP1 前缀（#906）。
		limit += int64(len(plaintextEscapeMagic))
	}
	return int64(len(data)) <= limit
}

func (b *S3Backend) rawReadLimit() int64 {
	return b.cfg.MaxBytes + maxEncryptMirrorOverhead
}

func (b *S3Backend) objectURL(key string, query url.Values) string {
	var path string
	if b.cfg.VirtualHost {
		path = b.basePath + "/" + awsEncodeKey(key)
	} else {
		path = b.basePath + "/" + awsEncode(b.cfg.Bucket, true)
		if key != "" {
			path += "/" + awsEncodeKey(key)
		}
	}
	host := b.host
	if b.cfg.VirtualHost {
		host = b.cfg.Bucket + "." + host
	}
	if len(query) == 0 {
		return b.endpoint.Scheme + "://" + host + path
	}
	return b.endpoint.Scheme + "://" + host + path + "?" + canonicalQuery(query)
}

// Put 写入内容寻址对象；相同 hash 幂等覆盖，并校验 ref.Hash 与字节一致。
func (b *S3Backend) Put(ctx context.Context, ref Ref, data []byte) error {
	if b == nil {
		return ErrClosed
	}
	if err := b.checkReady(ctx); err != nil {
		return err
	}
	normalized, err := normalizeRef(ref)
	if err != nil {
		return err
	}
	if !b.allowsRawObjectSize(data) {
		return b.fail(ErrTooLarge)
	}
	if !rawObjectHashValid(data, normalized.Hash) {
		return b.fail(fmt.Errorf("%w: ref hash does not match content", ErrHashMismatch))
	}
	if err := b.putKey(ctx, contentObjectKey(normalized.Hash), data, nil); err != nil {
		return err
	}
	return nil
}

// Get 读取内容寻址对象并校验 sha256；缺失返回 ErrNotFound，内容损坏返回 ErrCorrupt。
func (b *S3Backend) Get(ctx context.Context, ref Ref) ([]byte, error) {
	if b == nil {
		return nil, ErrClosed
	}
	if err := b.checkReady(ctx); err != nil {
		return nil, err
	}
	normalized, err := normalizeRef(ref)
	if err != nil {
		return nil, err
	}
	obj, err := b.getKey(ctx, contentObjectKey(normalized.Hash), b.rawReadLimit())
	if err != nil {
		return nil, err
	}
	if !b.allowsRawObjectSize(obj.Data) {
		return nil, b.fail(ErrTooLarge)
	}
	if !rawObjectHashValid(obj.Data, normalized.Hash) {
		return nil, b.fail(fmt.Errorf("%w: stored bytes do not match sha256", ErrCorrupt))
	}
	return obj.Data, nil
}

// Delete 删除内容寻址对象；对象不存在时保持幂等（返回 nil）。
func (b *S3Backend) Delete(ctx context.Context, ref Ref) error {
	if b == nil {
		return ErrClosed
	}
	if err := b.checkReady(ctx); err != nil {
		return err
	}
	normalized, err := normalizeRef(ref)
	if err != nil {
		return err
	}
	return b.deleteKey(ctx, contentObjectKey(normalized.Hash), "")
}

// Stat 返回内容寻址对象元数据；缺失返回 ErrNotFound。
func (b *S3Backend) Stat(ctx context.Context, ref Ref) (ObjectInfo, error) {
	if b == nil {
		return ObjectInfo{}, ErrClosed
	}
	if err := b.checkReady(ctx); err != nil {
		return ObjectInfo{}, err
	}
	normalized, err := normalizeRef(ref)
	if err != nil {
		return ObjectInfo{}, err
	}
	info, err := b.headKey(ctx, contentObjectKey(normalized.Hash))
	if err != nil {
		return ObjectInfo{}, err
	}
	info.Ref = normalized
	info.Ref.Size = info.Size
	info.Key = normalized.Hash
	return info, nil
}

// List 按 hash 前缀列出内容寻址对象。
func (b *S3Backend) List(ctx context.Context, prefix string) ([]ObjectInfo, error) {
	if b == nil {
		return nil, ErrClosed
	}
	if err := b.checkReady(ctx); err != nil {
		return nil, err
	}
	prefix = strings.ToLower(strings.TrimSpace(prefix))
	if len(prefix) > sha256HexSize {
		return nil, ErrInvalidHash
	}
	for i := 0; i < len(prefix); i++ {
		c := prefix[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return nil, ErrInvalidHash
		}
	}
	all, err := b.listKeys(ctx, "objects/")
	if err != nil {
		return nil, err
	}
	out := make([]ObjectInfo, 0, len(all))
	for _, info := range all {
		hash := hashFromContentKey(info.Key)
		if hash == "" || !strings.HasPrefix(hash, prefix) {
			continue
		}
		info.Key = hash
		info.Ref = Ref{Hash: hash, Size: info.Size}
		out = append(out, info)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out, nil
}

func hashFromContentKey(key string) string {
	key = strings.TrimPrefix(key, "objects/")
	parts := strings.Split(key, "/")
	if len(parts) != 3 {
		return ""
	}
	hash := parts[2]
	if normalized, err := NormalizeHash(hash); err != nil || normalized != hash {
		return ""
	}
	if parts[0] != hash[:2] || parts[1] != hash[2:4] {
		return ""
	}
	return hash
}

// Health 执行只读 HEAD bucket 检查；仅用于连通性/凭据检查，不读写内容对象。
func (b *S3Backend) Health(ctx context.Context) error {
	if b == nil {
		return ErrClosed
	}
	if err := b.checkReady(ctx); err != nil {
		return err
	}
	err := b.health(ctx)
	if err != nil {
		b.lastHealth.Store(false)
		return err
	}
	b.lastHealth.Store(true)
	return nil
}

func (b *S3Backend) health(ctx context.Context) error {
	_, err := b.do(ctx, http.MethodHead, "", nil, nil, nil, 0, false)
	if errors.Is(err, ErrNotFound) {
		return b.fail(fmt.Errorf("%w: bucket not found: %w", ErrBackendUnavailable, ErrNotFound))
	}
	return err
}

func (b *S3Backend) checkReady(ctx context.Context) error {
	if b == nil || b.closed.Load() {
		return ErrClosed
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return objectContextError(err)
	}
	return nil
}

func objectContextError(err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%w: %w", ErrBackendTimeout, context.DeadlineExceeded)
	}
	return err
}

// putKey 写入任意 key；meta 写入 x-amz-meta-* 头，参与 SigV4 签名。
func (b *S3Backend) fullKey(key string) string {
	return b.prefix + key
}

func (b *S3Backend) putKey(ctx context.Context, key string, data []byte, meta map[string]string) error {
	return b.putKeyIfMatch(ctx, key, data, meta, "")
}

func (b *S3Backend) putKeyIfMatch(ctx context.Context, key string, data []byte, meta map[string]string, ifMatch string) error {
	if err := b.checkReady(ctx); err != nil {
		return err
	}
	if key == "" && b.prefix == "" {
		return fmt.Errorf("%w: object key is required", ErrInvalidConfig)
	}
	if !b.allowsRawObjectSize(data) {
		return b.fail(ErrTooLarge)
	}
	headers := make(map[string]string, len(meta)+1)
	for k, v := range meta {
		name := "x-amz-meta-" + strings.ToLower(strings.TrimSpace(k))
		headers[name] = v
	}
	if ifMatch != "" {
		headers["If-Match"] = ifMatch
	}
	_, err := b.do(ctx, http.MethodPut, b.fullKey(key), nil, headers, data, 0, false)
	return err
}

func (b *S3Backend) getKey(ctx context.Context, key string, limit int64) (keyObject, error) {
	if err := b.checkReady(ctx); err != nil {
		return keyObject{}, err
	}
	if limit <= 0 {
		limit = defaultKeyResponseLimit
	}
	resp, err := b.do(ctx, http.MethodGet, b.fullKey(key), nil, nil, nil, limit, false)
	if err != nil {
		return keyObject{}, err
	}
	info := objectInfoFromResponse(key, resp)
	if !b.allowsRawObjectSize(resp.body) {
		return keyObject{}, b.fail(ErrTooLarge)
	}
	return keyObject{Data: resp.body, Info: info}, nil
}

func (b *S3Backend) getKeyRange(ctx context.Context, key string, start, end int64) (keyObject, error) {
	if err := b.checkReady(ctx); err != nil {
		return keyObject{}, err
	}
	if start < 0 || end < start {
		return keyObject{}, fmt.Errorf("%w: invalid byte range", ErrBackendProtocol)
	}
	headers := map[string]string{"Range": fmt.Sprintf("bytes=%d-%d", start, end)}
	limit := end - start + 1
	resp, err := b.do(ctx, http.MethodGet, b.fullKey(key), nil, headers, nil, limit, false)
	if err != nil {
		return keyObject{}, err
	}
	info := objectInfoFromResponse(key, resp)
	if resp.status == http.StatusOK {
		if int64(len(resp.body)) > limit {
			return keyObject{}, b.fail(ErrBackendProtocol)
		}
	}
	if int64(len(resp.body)) != limit {
		return keyObject{}, b.fail(fmt.Errorf("%w: unexpected range response length", ErrBackendProtocol))
	}
	return keyObject{Data: resp.body, Info: info}, nil
}

func (b *S3Backend) headKey(ctx context.Context, key string) (ObjectInfo, error) {
	if err := b.checkReady(ctx); err != nil {
		return ObjectInfo{}, err
	}
	resp, err := b.do(ctx, http.MethodHead, b.fullKey(key), nil, nil, nil, 0, false)
	if err != nil {
		return ObjectInfo{}, err
	}
	return objectInfoFromResponse(key, resp), nil
}

// deleteKey 删除 key；ifMatch 非空时发送 If-Match 条件删除（GC/上传缓存并发保护）。
func (b *S3Backend) deleteKey(ctx context.Context, key string, ifMatch string) error {
	if err := b.checkReady(ctx); err != nil {
		return err
	}
	var headers map[string]string
	if ifMatch != "" {
		headers = map[string]string{"If-Match": ifMatch}
	}
	if _, err := b.do(ctx, http.MethodDelete, b.fullKey(key), nil, headers, nil, 0, true); err != nil {
		return err
	}
	return nil
}

func (b *S3Backend) listKeys(ctx context.Context, prefix string) ([]ObjectInfo, error) {
	if err := b.checkReady(ctx); err != nil {
		return nil, err
	}
	var out []ObjectInfo
	token := ""
	for range maxListKeys/listPageSize + 1 {
		query := url.Values{
			"list-type": {"2"},
			"max-keys":  {strconv.Itoa(listPageSize)},
		}
		if b.prefix+prefix != "" {
			query.Set("prefix", b.prefix+prefix)
		}
		if token != "" {
			query.Set("continuation-token", token)
		}
		resp, err := b.do(ctx, http.MethodGet, "", query, nil, nil, defaultKeyResponseLimit, false)
		if err != nil {
			return nil, err
		}
		var result listBucketResult
		if err := xml.Unmarshal(resp.body, &result); err != nil {
			return nil, b.fail(fmt.Errorf("%w: invalid list response", ErrBackendProtocol))
		}
		for _, item := range result.Contents {
			rel := item.Key
			if b.prefix != "" {
				if !strings.HasPrefix(rel, b.prefix) {
					continue
				}
				rel = strings.TrimPrefix(rel, b.prefix)
			}
			modified, _ := time.Parse(time.RFC3339, item.LastModified)
			out = append(out, ObjectInfo{
				Key:          rel,
				Size:         item.Size,
				LastModified: modified,
				ETag:         item.ETag,
			})
			if len(out) > maxListKeys {
				return nil, b.fail(fmt.Errorf("%w: list result exceeds %d objects", ErrTooLarge, maxListKeys))
			}
		}
		if !result.IsTruncated {
			return out, nil
		}
		if result.NextContinuationToken == "" || result.NextContinuationToken == token {
			return nil, b.fail(fmt.Errorf("%w: list response truncated without continuation token", ErrBackendProtocol))
		}
		token = result.NextContinuationToken
	}
	return nil, b.fail(fmt.Errorf("%w: list result exceeds page limit", ErrTooLarge))
}

type listBucketResult struct {
	XMLName               xml.Name `xml:"ListBucketResult"`
	IsTruncated           bool     `xml:"IsTruncated"`
	NextContinuationToken string   `xml:"NextContinuationToken"`
	Contents              []struct {
		Key          string `xml:"Key"`
		Size         int64  `xml:"Size"`
		LastModified string `xml:"LastModified"`
		ETag         string `xml:"ETag"`
	} `xml:"Contents"`
}

type objectResponse struct {
	status int
	header http.Header
	body   []byte
}

func objectInfoFromResponse(key string, resp objectResponse) ObjectInfo {
	info := ObjectInfo{Key: key, ETag: resp.header.Get("ETag")}
	if length := resp.header.Get("Content-Length"); length != "" {
		if n, err := strconv.ParseInt(length, 10, 64); err == nil && n >= 0 {
			info.Size = n
		}
	} else if resp.status != http.StatusNoContent && resp.status != http.StatusNotModified {
		info.Size = int64(len(resp.body))
	}
	if modified := resp.header.Get("Last-Modified"); modified != "" {
		if t, err := http.ParseTime(modified); err == nil {
			info.LastModified = t
		}
	}
	meta := map[string]string{}
	for name, values := range resp.header {
		lower := strings.ToLower(name)
		if !strings.HasPrefix(lower, "x-amz-meta-") || len(values) == 0 {
			continue
		}
		meta[strings.TrimPrefix(lower, "x-amz-meta-")] = values[0]
	}
	if len(meta) > 0 {
		info.Metadata = meta
	}
	return info
}

// do 执行一次带 SigV4 签名、超时、重试与错误脱敏的 S3 请求。
func (b *S3Backend) do(ctx context.Context, method, key string, query url.Values, headers map[string]string, body []byte, limit int64, allowNotFound bool) (objectResponse, error) {
	if err := b.checkReady(ctx); err != nil {
		return objectResponse{}, err
	}
	if limit <= 0 {
		limit = defaultKeyResponseLimit
	}
	rawURL := b.objectURL(key, query)
	payloadHash := sha256Hex(body)
	attempts := max(b.cfg.MaxRetries+1, 1)
	var lastErr error
	for attempt := range attempts {
		if err := ctx.Err(); err != nil {
			return objectResponse{}, objectContextError(err)
		}
		attemptCtx := ctx
		cancel := func() {}
		if b.cfg.Timeout > 0 {
			attemptCtx, cancel = context.WithTimeout(ctx, b.cfg.Timeout)
		}
		req, err := http.NewRequestWithContext(attemptCtx, method, rawURL, bytes.NewReader(body))
		if err != nil {
			cancel()
			return objectResponse{}, b.fail(fmt.Errorf("%w: request build failed", ErrBackendProtocol))
		}
		req.ContentLength = int64(len(body))
		for name, value := range headers {
			req.Header.Set(name, value)
		}
		b.signRequest(req, payloadHash, headers, b.now())
		b.requests.Add(1)
		resp, err := b.client.Do(req)
		if err != nil {
			cancel()
			if ctx.Err() != nil {
				return objectResponse{}, objectContextError(ctx.Err())
			}
			kind := classifyTransportError(err, attemptCtx.Err())
			lastErr = kind
			if attempt+1 < attempts {
				if sleepErr := b.backoff(ctx, attempt); sleepErr != nil {
					return objectResponse{}, objectContextError(sleepErr)
				}
				continue
			}
			return objectResponse{}, b.fail(kind)
		}
		readLimit := limit
		if method == http.MethodHead || resp.StatusCode == http.StatusNoContent {
			readLimit = 0
		}
		var data []byte
		var readErr error
		if readLimit > 0 {
			data, readErr = io.ReadAll(io.LimitReader(resp.Body, readLimit+1))
		} else {
			_, _ = io.CopyN(io.Discard, resp.Body, 4096)
		}
		closeErr := resp.Body.Close()
		cancel()
		if readErr == nil && closeErr != nil {
			readErr = closeErr
		}
		if readErr != nil {
			if ctx.Err() != nil {
				return objectResponse{}, objectContextError(ctx.Err())
			}
			kind := classifyTransportError(readErr, attemptCtx.Err())
			lastErr = kind
			if attempt+1 < attempts {
				if sleepErr := b.backoff(ctx, attempt); sleepErr != nil {
					return objectResponse{}, objectContextError(sleepErr)
				}
				continue
			}
			return objectResponse{}, b.fail(kind)
		}
		if int64(len(data)) > limit {
			return objectResponse{}, b.fail(ErrTooLarge)
		}
		status := resp.StatusCode
		switch {
		case status >= 200 && status < 300:
			return objectResponse{status: status, header: resp.Header, body: data}, nil
		case status == http.StatusNotFound:
			if allowNotFound {
				return objectResponse{status: status, header: resp.Header}, nil
			}
			return objectResponse{}, ErrNotFound
		case status == http.StatusUnauthorized || status == http.StatusForbidden:
			return objectResponse{}, b.fail(fmt.Errorf("%w: HTTP %d", ErrBackendAuth, status))
		case status == http.StatusPreconditionFailed:
			return objectResponse{}, ErrPreconditionFailed
		case retryableObjectStatus(status):
			lastErr = fmt.Errorf("%w: HTTP %d", ErrBackendUnavailable, status)
			if attempt+1 < attempts {
				if sleepErr := b.backoff(ctx, attempt); sleepErr != nil {
					return objectResponse{}, objectContextError(sleepErr)
				}
				continue
			}
			return objectResponse{}, b.fail(lastErr)
		case status >= 300 && status < 400:
			return objectResponse{}, b.fail(fmt.Errorf("%w: redirects are not allowed (HTTP %d)", ErrBackendProtocol, status))
		default:
			return objectResponse{}, b.fail(fmt.Errorf("%w: HTTP %d", ErrBackendProtocol, status))
		}
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("%w: request failed", ErrBackendUnavailable)
	}
	return objectResponse{}, b.fail(lastErr)
}

func retryableObjectStatus(status int) bool {
	switch status {
	case http.StatusRequestTimeout, http.StatusTooManyRequests,
		http.StatusInternalServerError, http.StatusBadGateway,
		http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	default:
		return false
	}
}

func classifyTransportError(err error, ctxErr error) error {
	if errors.Is(ctxErr, context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%w: %w", ErrBackendTimeout, context.DeadlineExceeded)
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return fmt.Errorf("%w: %w", ErrBackendTimeout, context.DeadlineExceeded)
	}
	return fmt.Errorf("%w: request failed", ErrBackendUnavailable)
}

func (b *S3Backend) backoff(ctx context.Context, attempt int) error {
	delay := b.cfg.RetryBackoff
	for range attempt {
		if delay >= b.cfg.MaxBackoff/2 {
			delay = b.cfg.MaxBackoff
			break
		}
		delay *= 2
	}
	if delay > b.cfg.MaxBackoff {
		delay = b.cfg.MaxBackoff
	}
	b.retries.Add(1)
	return b.sleep(ctx, delay)
}

func (b *S3Backend) signRequest(req *http.Request, payloadHash string, extra map[string]string, now time.Time) {
	now = now.UTC()
	amzDate := now.Format("20060102T150405Z")
	shortDate := now.Format("20060102")
	scope := shortDate + "/" + b.cfg.Region + "/s3/aws4_request"

	req.Header.Set("x-amz-content-sha256", payloadHash)
	req.Header.Set("x-amz-date", amzDate)
	if b.cfg.SessionToken != "" {
		req.Header.Set("x-amz-security-token", b.cfg.SessionToken)
	}
	headersToSign := make(map[string]string, len(extra)+5)
	headersToSign["host"] = req.URL.Host
	headersToSign["x-amz-content-sha256"] = payloadHash
	headersToSign["x-amz-date"] = amzDate
	if b.cfg.SessionToken != "" {
		headersToSign["x-amz-security-token"] = b.cfg.SessionToken
	}
	for name, value := range extra {
		lower := strings.ToLower(name)
		headersToSign[lower] = trimHeaderValue(value)
	}
	names := make([]string, 0, len(headersToSign))
	for name := range headersToSign {
		names = append(names, name)
	}
	sort.Strings(names)
	var canonicalHeaders strings.Builder
	for _, name := range names {
		canonicalHeaders.WriteString(name)
		canonicalHeaders.WriteByte(':')
		canonicalHeaders.WriteString(headersToSign[name])
		canonicalHeaders.WriteByte('\n')
	}
	signedHeaders := strings.Join(names, ";")
	canonicalURI := req.URL.EscapedPath()
	if canonicalURI == "" {
		canonicalURI = "/"
	}
	canonicalQuery := canonicalQuery(req.URL.Query())
	canonicalRequest := strings.Join([]string{
		req.Method,
		canonicalURI,
		canonicalQuery,
		canonicalHeaders.String(),
		signedHeaders,
		payloadHash,
	}, "\n")
	canonicalHash := sha256.Sum256([]byte(canonicalRequest))
	stringToSign := strings.Join([]string{
		"AWS4-HMAC-SHA256",
		amzDate,
		scope,
		hex.EncodeToString(canonicalHash[:]),
	}, "\n")
	signingKey := hmacSHA256([]byte("AWS4"+b.cfg.SecretKey), shortDate)
	signingKey = hmacSHA256(signingKey, b.cfg.Region)
	signingKey = hmacSHA256(signingKey, "s3")
	signingKey = hmacSHA256(signingKey, "aws4_request")
	signature := hmacSHA256(signingKey, stringToSign)
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential="+b.cfg.AccessKey+"/"+scope+
		", SignedHeaders="+signedHeaders+", Signature="+hex.EncodeToString(signature))
}

func trimHeaderValue(value string) string {
	return strings.Join(strings.Fields(value), " ")
}

func hmacSHA256(key []byte, value string) []byte {
	h := hmac.New(sha256.New, key)
	_, _ = io.WriteString(h, value)
	return h.Sum(nil)
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func canonicalQuery(query url.Values) string {
	if len(query) == 0 {
		return ""
	}
	keys := make([]string, 0, len(query))
	for k := range query {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var parts []string
	for _, key := range keys {
		values := append([]string(nil), query[key]...)
		sort.Strings(values)
		for _, value := range values {
			parts = append(parts, awsEncode(key, true)+"="+awsEncode(value, true))
		}
	}
	return strings.Join(parts, "&")
}

func awsEncodeKey(key string) string {
	segments := strings.Split(key, "/")
	for i, segment := range segments {
		segments[i] = awsEncode(segment, true)
	}
	return strings.Join(segments, "/")
}

// awsEncode 按 AWS SigV4 RFC3986 规则编码。
func awsEncode(s string, encodeSlash bool) string {
	var out strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z', c >= '0' && c <= '9',
			c == '-', c == '_', c == '.', c == '~':
			out.WriteByte(c)
		case c == '/' && !encodeSlash:
			out.WriteByte(c)
		default:
			out.WriteByte('%')
			out.WriteString(strings.ToUpper(hex.EncodeToString([]byte{c})))
		}
	}
	return out.String()
}
