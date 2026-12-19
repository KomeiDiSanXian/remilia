package secret

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/httpguard"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

// Request 是 provider 解析请求。
type Request struct {
	Name    string
	Version string
}

// Value 是一次解析结果，可携带版本与过期时间元数据。
type Value struct {
	Value     string
	Version   string
	ExpiresAt time.Time
}

// Provider 是密钥提供者接口；外部 Vault/KMS/云实现必须满足以下契约：
//   - 只通过 name/version 查找，不读取配置映射中的明文；
//   - 尊重 ctx 取消与截止时间，超时返回可被 errors.Is(err, ErrTimeout) 识别的错误；
//   - 错误信息、返回的 Error() 不包含密钥值、认证头或响应正文；
//   - 缺失返回 ErrNotFound，拒绝访问返回 ErrDenied，暂不可用返回 ErrUnavailable；
//   - Check 只验证连通性/配置，不产生写副作用，并受 ctx 超时约束。
type Provider interface {
	Name() string
	Resolve(ctx context.Context, req Request) (Value, error)
	Check(ctx context.Context) error
}

// LocalProvider 标记不产生网络副作用的本地 provider（离线 doctor 可安全检查）。
type LocalProvider interface {
	Local() bool
}

// EnvProvider 从环境变量读取密钥。
//
// 版本化引用 NAME@v2 读取 NAME_V2（版本统一大写，非字母数字转下划线）。
// 可选过期时间由同名环境变量 <NAME>_EXPIRES_AT（RFC3339）提供。
type EnvProvider struct{}

// Name 实现 Provider。
func (EnvProvider) Name() string { return "env" }

// Local 实现 LocalProvider。
func (EnvProvider) Local() bool { return true }

// Resolve 实现 Provider。
func (EnvProvider) Resolve(ctx context.Context, req Request) (Value, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return Value{}, classifyCause("env", req, err)
		}
	}
	varName, err := envVarName(req)
	if err != nil {
		return Value{}, providerError("env", req, ErrInvalidProviderConfig, "invalid environment variable name", nil)
	}
	value, ok := os.LookupEnv(varName)
	if !ok {
		return Value{}, providerError("env", req, ErrNotFound, "environment variable is not set", nil)
	}
	expires, err := envExpiry(varName)
	if err != nil {
		return Value{}, providerError("env", req, ErrInvalidProviderConfig, "invalid expiry metadata", nil)
	}
	return Value{Value: value, Version: req.Version, ExpiresAt: expires}, nil
}

// Check 实现 Provider。
func (EnvProvider) Check(context.Context) error { return nil }

func envVarName(req Request) (string, error) {
	base := req.Name
	if !validEnvVarName(base) {
		return "", errors.New("invalid env name")
	}
	if req.Version == "" {
		return base, nil
	}
	var b strings.Builder
	b.WriteString(base)
	b.WriteByte('_')
	for i := 0; i < len(req.Version); i++ {
		c := req.Version[i]
		switch {
		case c >= 'a' && c <= 'z':
			b.WriteByte(c - 'a' + 'A')
		case c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
			b.WriteByte(c)
		default:
			if b.Len() == 0 || b.String()[b.Len()-1] != '_' {
				b.WriteByte('_')
			}
		}
	}
	out := strings.TrimRight(b.String(), "_")
	if !validEnvVarName(out) {
		return "", errors.New("invalid env name")
	}
	return out, nil
}

func validEnvVarName(name string) bool {
	if name == "" {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if i == 0 {
			if c != '_' && !isAlpha(c) {
				return false
			}
			continue
		}
		if c != '_' && !isAlpha(c) && !isDigit(c) {
			return false
		}
	}
	return true
}

func isAlpha(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

func envExpiry(varName string) (time.Time, error) {
	raw, ok := os.LookupEnv(varName + "_EXPIRES_AT")
	if !ok || strings.TrimSpace(raw) == "" {
		return time.Time{}, nil
	}
	t, err := time.Parse(time.RFC3339, strings.TrimSpace(raw))
	if err != nil {
		return time.Time{}, err
	}
	return t.UTC(), nil
}

// FileProvider 从目录中的文件读取密钥。
//
// 未版本化引用读取 <dir>/<name>；版本化引用读取 <dir>/<name>@<version>。
// 内容末尾的 CR/LF 会被去掉；可选过期时间位于同名 .expires 文件（RFC3339）。
type FileProvider struct {
	dir      string
	maxBytes int64
}

// NewFileProvider 构造文件 provider；目录为空时 Resolve/Check 返回配置错误。
func NewFileProvider(cfg FileConfig) (*FileProvider, error) {
	maxBytes, err := positiveBytesLimit(cfg.MaxBytes)
	if err != nil {
		return nil, fmt.Errorf("%w: providers.file: %v", ErrInvalidProviderConfig, err)
	}
	return &FileProvider{dir: strings.TrimSpace(cfg.Dir), maxBytes: maxBytes}, nil
}

// Name 实现 Provider。
func (*FileProvider) Name() string { return "file" }

// Local 实现 LocalProvider。
func (*FileProvider) Local() bool { return true }

// Resolve 实现 Provider。
func (p *FileProvider) Resolve(ctx context.Context, req Request) (Value, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return Value{}, classifyCause("file", req, err)
		}
	}
	path, err := p.path(req)
	if err != nil {
		return Value{}, err
	}
	data, err := readBoundedFile(path, p.maxBytes)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Value{}, providerError("file", req, ErrNotFound, "secret file does not exist", nil)
		}
		if errors.Is(err, ErrTooLarge) {
			return Value{}, providerError("file", req, ErrTooLarge, "secret file exceeds max_bytes", nil)
		}
		return Value{}, providerError("file", req, ErrUnavailable, "secret file is not readable", nil)
	}
	expires, err := fileExpiry(path)
	if err != nil {
		return Value{}, providerError("file", req, ErrInvalidProviderConfig, "invalid expiry metadata", nil)
	}
	return Value{
		Value:     strings.TrimRight(string(data), "\r\n"),
		Version:   req.Version,
		ExpiresAt: expires,
	}, nil
}

// Check 实现 Provider。
func (p *FileProvider) Check(ctx context.Context) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return classifyCause("file", Request{}, err)
		}
	}
	if p == nil || p.dir == "" {
		return providerError("file", Request{}, ErrInvalidProviderConfig, "providers.file.dir is required", nil)
	}
	info, err := os.Stat(p.dir)
	if err != nil {
		return providerError("file", Request{}, ErrUnavailable, "secret directory is not readable", nil)
	}
	if !info.IsDir() {
		return providerError("file", Request{}, ErrInvalidProviderConfig, "providers.file.dir is not a directory", nil)
	}
	return nil
}

func (p *FileProvider) path(req Request) (string, error) {
	if p == nil || p.dir == "" {
		return "", providerError("file", req, ErrInvalidProviderConfig, "providers.file.dir is required", nil)
	}
	rel := req.Name
	if req.Version != "" {
		rel += "@" + req.Version
	}
	// Ref 已拒绝绝对路径、".." 段与反斜杠；这里再做一次 containment 校验。
	if strings.Contains(rel, `\`) || filepath.IsAbs(filepath.FromSlash(rel)) {
		return "", providerError("file", req, ErrInvalidProviderConfig, "name must be a relative path", nil)
	}
	base, err := filepath.Abs(p.dir)
	if err != nil {
		return "", providerError("file", req, ErrInvalidProviderConfig, "invalid providers.file.dir", nil)
	}
	target := filepath.Join(base, filepath.FromSlash(rel))
	relCheck, err := filepath.Rel(base, target)
	if err != nil || relCheck == ".." || strings.HasPrefix(relCheck, ".."+string(filepath.Separator)) || filepath.IsAbs(relCheck) {
		return "", providerError("file", req, ErrInvalidProviderConfig, "name escapes providers.file.dir", nil)
	}
	return target, nil
}

func fileExpiry(path string) (time.Time, error) {
	raw, err := os.ReadFile(path + ".expires")
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return time.Time{}, nil
		}
		return time.Time{}, err
	}
	text := strings.TrimSpace(string(raw))
	if text == "" {
		return time.Time{}, nil
	}
	t, err := time.Parse(time.RFC3339, text)
	if err != nil {
		return time.Time{}, err
	}
	return t.UTC(), nil
}

func readBoundedFile(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, ErrTooLarge
	}
	return data, nil
}

// VaultProvider 是 Vault KV v2 / 通用 HTTP JSON 外部 provider。
//
// 请求：GET <url>/<name>[?version=<version>]，X-Vault-Token: <token>。
// 响应支持 {"value":"..."} 或 Vault KV v2 {"data":{"data":{"value":"..."},
// "metadata":{"version":...,"expiration_time":"..."}}}。
// 响应正文与 token 不会进入错误信息。
type VaultProvider struct {
	baseURL    string
	token      string
	healthPath string
	maxBytes   int64
	client     *http.Client
}

// errVaultRedirect 标记默认客户端的重定向策略拒绝；对调用方只暴露固定错误文本，
// 不保留目标 URL 或 Location 中的任何内容，避免凭据/查询参数进入错误链。
var errVaultRedirect = errors.New("secret: vault redirect rejected")

// newDefaultVaultHTTPClient 构造默认客户端：端点策略为 HTTPS 或显式回环 HTTP，
// 重定向只允许停留在同源地址（scheme/host/有效端口一致），并限制跳数。
// 调用方注入的 *http.Client 保持原样，由调用方自行负责其重定向策略。
func newDefaultVaultHTTPClient() *http.Client {
	return &http.Client{CheckRedirect: checkVaultRedirect}
}

func checkVaultRedirect(req *http.Request, via []*http.Request) error {
	reject := func(reason string) error {
		httpguard.ClearRequestHeaders(req)
		return fmt.Errorf("%w: %s", errVaultRedirect, reason)
	}
	if req == nil || req.URL == nil {
		return reject("invalid target")
	}
	if len(via) >= httpguard.MaxRedirects {
		return reject("too many redirects")
	}
	// 每一跳都重新执行与 VaultConfig.URL 相同的端点准入（HTTPS 或回环 HTTP）。
	if err := validateProviderURL(req.URL.String()); err != nil {
		return reject("unsafe target")
	}
	if len(via) > 0 {
		if first := via[0]; first != nil && first.URL != nil {
			if httpguard.IsHTTPSDowngrade(first.URL, req.URL) {
				return reject("https downgrade refused")
			}
			if !httpguard.SameOrigin(first.URL, req.URL) {
				return reject("cross-origin redirect refused")
			}
		}
		if last := via[len(via)-1]; last != nil && last.URL != nil {
			if httpguard.IsHTTPSDowngrade(last.URL, req.URL) {
				return reject("https downgrade refused")
			}
			if !httpguard.SameOrigin(last.URL, req.URL) {
				return reject("cross-origin redirect refused")
			}
		}
	}
	return nil
}

// withVaultCallTimeout 在调用方未提供 deadline 时施加默认超时；Resolver 注入的
// 配置超时（含最大 30s）继续生效。取消语义由父 context 传播。
func withVaultCallTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	if _, ok := ctx.Deadline(); ok {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, DefaultTimeout)
}

func vaultRedirectCause(err error) bool {
	return errors.Is(err, errVaultRedirect)
}

// NewVaultProvider 构造外部 HTTP provider。
func NewVaultProvider(cfg VaultConfig, client *http.Client) (*VaultProvider, error) {
	maxBytes, err := positiveBytesLimit(cfg.MaxBytes)
	if err != nil {
		return nil, fmt.Errorf("%w: providers.vault: %v", ErrInvalidProviderConfig, err)
	}
	base := strings.TrimRight(strings.TrimSpace(cfg.URL), "/")
	if base != "" {
		if err := validateProviderURL(base); err != nil {
			return nil, fmt.Errorf("%w: providers.vault.url: %v", ErrInvalidProviderConfig, err)
		}
	}
	health := strings.TrimSpace(cfg.HealthPath)
	if health != "" && !strings.HasPrefix(health, "/") {
		return nil, fmt.Errorf("%w: providers.vault.health_path must start with '/'", ErrInvalidProviderConfig)
	}
	if client == nil {
		client = newDefaultVaultHTTPClient()
	}
	return &VaultProvider{
		baseURL:    base,
		token:      strings.TrimSpace(cfg.Token),
		healthPath: health,
		maxBytes:   maxBytes,
		client:     client,
	}, nil
}

// Name 实现 Provider。
func (*VaultProvider) Name() string { return "vault" }

// Local 实现 LocalProvider（外部调用非本地）。
func (*VaultProvider) Local() bool { return false }

// Resolve 实现 Provider。
func (p *VaultProvider) Resolve(ctx context.Context, req Request) (Value, error) {
	if p == nil || p.baseURL == "" {
		return Value{}, providerError("vault", req, ErrInvalidProviderConfig, "providers.vault.url is required", nil)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return Value{}, classifyCause("vault", req, err)
	}
	ctx, cancelCall := withVaultCallTimeout(ctx)
	defer cancelCall()
	endpoint := p.baseURL + "/" + req.Name
	if req.Version != "" {
		endpoint += "?version=" + url.QueryEscape(req.Version)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return Value{}, providerError("vault", req, ErrInvalidProviderConfig, "build request failed", nil)
	}
	httpReq.Header.Set("Accept", "application/json")
	if p.token != "" {
		httpReq.Header.Set("X-Vault-Token", p.token)
	}
	resp, err := p.client.Do(httpReq)
	if err != nil {
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		if vaultRedirectCause(err) {
			return Value{}, providerError("vault", req, ErrUnavailable, "redirect rejected", nil)
		}
		return Value{}, classifyCause("vault", req, err)
	}
	defer func() { _ = resp.Body.Close() }()
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return Value{}, providerError("vault", req, ErrNotFound, "secret not found", nil)
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return Value{}, providerError("vault", req, ErrDenied, "request was rejected", nil)
	case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 || resp.StatusCode == http.StatusRequestTimeout:
		return Value{}, providerError("vault", req, ErrUnavailable, "status "+strconv.Itoa(resp.StatusCode), nil)
	case resp.StatusCode < 200 || resp.StatusCode >= 300:
		return Value{}, providerError("vault", req, ErrUnavailable, "status "+strconv.Itoa(resp.StatusCode), nil)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, p.maxBytes+1))
	if err != nil {
		return Value{}, classifyCause("vault", req, err)
	}
	if int64(len(body)) > p.maxBytes {
		return Value{}, providerError("vault", req, ErrTooLarge, "response exceeds max_bytes", nil)
	}
	value, err := parseVaultResponse(body, req)
	if err != nil {
		return Value{}, providerError("vault", req, ErrUnavailable, "invalid response payload", nil)
	}
	return value, nil
}

type vaultResponse struct {
	Value     *string `json:"value"`
	Version   any     `json:"version"`
	ExpiresAt string  `json:"expires_at"`
	Destroyed bool    `json:"destroyed"`
	Data      *struct {
		Data      map[string]any `json:"data"`
		Destroyed bool           `json:"destroyed"`
		Metadata  *struct {
			Version        any    `json:"version"`
			ExpirationTime string `json:"expiration_time"`
			Destroyed      bool   `json:"destroyed"`
		} `json:"metadata"`
	} `json:"data"`
}

func parseVaultResponse(body []byte, req Request) (Value, error) {
	var parsed vaultResponse
	if err := jsonx.Unmarshal(body, &parsed); err != nil {
		return Value{}, err
	}
	if parsed.Destroyed || (parsed.Data != nil && (parsed.Data.Destroyed || (parsed.Data.Metadata != nil && parsed.Data.Metadata.Destroyed))) {
		return Value{}, ErrNotFound
	}
	var value string
	switch {
	case parsed.Value != nil:
		value = *parsed.Value
	case parsed.Data != nil && parsed.Data.Data != nil:
		raw, ok := parsed.Data.Data["value"]
		if !ok {
			return Value{}, errors.New("missing value")
		}
		s, ok := raw.(string)
		if !ok {
			return Value{}, errors.New("value must be string")
		}
		value = s
	default:
		return Value{}, errors.New("missing value")
	}
	version := req.Version
	if parsed.Version != nil {
		version = fmt.Sprint(parsed.Version)
	}
	if parsed.Data != nil && parsed.Data.Metadata != nil && parsed.Data.Metadata.Version != nil {
		version = fmt.Sprint(parsed.Data.Metadata.Version)
	}
	expiresRaw := parsed.ExpiresAt
	if expiresRaw == "" && parsed.Data != nil && parsed.Data.Metadata != nil {
		expiresRaw = parsed.Data.Metadata.ExpirationTime
	}
	expires, err := parseExpiryAny(expiresRaw)
	if err != nil {
		return Value{}, err
	}
	return Value{Value: value, Version: version, ExpiresAt: expires}, nil
}

func parseExpiryAny(raw string) (time.Time, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "0" {
		return time.Time{}, nil
	}
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t.UTC(), nil
	}
	if unix, err := strconv.ParseInt(raw, 10, 64); err == nil && unix > 0 {
		return time.Unix(unix, 0).UTC(), nil
	}
	return time.Time{}, errors.New("invalid expiry")
}

// Check 实现 Provider；GET health_path 或根地址，只接受 2xx。
func (p *VaultProvider) Check(ctx context.Context) error {
	if p == nil || p.baseURL == "" {
		return providerError("vault", Request{}, ErrInvalidProviderConfig, "providers.vault.url is required", nil)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return classifyCause("vault", Request{}, err)
	}
	ctx, cancelCall := withVaultCallTimeout(ctx)
	defer cancelCall()
	endpoint := p.baseURL + p.healthPath
	if p.healthPath == "" {
		endpoint = p.baseURL
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return providerError("vault", Request{}, ErrInvalidProviderConfig, "build health request failed", nil)
	}
	if p.token != "" {
		req.Header.Set("X-Vault-Token", p.token)
	}
	resp, err := p.client.Do(req)
	if err != nil {
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		if vaultRedirectCause(err) {
			return providerError("vault", Request{}, ErrUnavailable, "redirect rejected", nil)
		}
		return classifyCause("vault", Request{}, err)
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 8<<10))
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return providerError("vault", Request{}, ErrDenied, "health request was rejected", nil)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return providerError("vault", Request{}, ErrUnavailable, "status "+strconv.Itoa(resp.StatusCode), nil)
	}
	return nil
}
