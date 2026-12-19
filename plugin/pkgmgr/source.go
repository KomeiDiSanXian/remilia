package pkgmgr

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/httpguard"
)

const (
	maxRetryAfter   = 30 * time.Second
	baseRetryDelay  = 200 * time.Millisecond
	maxRedirects    = 10
	maxErrorDrain   = 8 << 10
	userAgentString = "remilia-pkgmgr/1"
)

// transport 负责索引/清单/制品的本地与 HTTPS 读取、重试和错误脱敏。
type transport struct {
	cfg        Config
	timeout    time.Duration
	injected   *http.Client
	clients    map[string]*http.Client
	baseClient *http.Client
	baseTr     *http.Transport
	sleep      func(context.Context, time.Duration) error
	env        func(string) (string, bool)
	now        func() time.Time
	secrets    []string
}

type transportOptions struct {
	Client *http.Client
	Sleep  func(context.Context, time.Duration) error
	Env    func(string) (string, bool)
	Now    func() time.Time
	// Secrets are extra values redacted from transport errors (tests/CLI).
	Secrets []string
}

func newTransport(cfg Config, opts transportOptions) (*transport, error) {
	t := &transport{
		cfg:      cfg,
		timeout:  cfg.ParseTimeout(),
		injected: opts.Client,
		clients:  make(map[string]*http.Client, len(cfg.Sources)),
		sleep:    opts.Sleep,
		env:      opts.Env,
		now:      opts.Now,
		secrets:  append([]string(nil), opts.Secrets...),
	}
	if t.sleep == nil {
		t.sleep = sleepContext
	}
	if t.env == nil {
		t.env = os.LookupEnv
	}
	if t.now == nil {
		t.now = time.Now
	}
	if t.injected != nil {
		// 注入的测试客户端同样强制注册表重定向策略，避免绕过同源/HTTPS 守卫。
		t.injected = withRegistryRedirectGuard(t.injected)
		return t, nil
	}
	baseTr := newHTTPTransport()
	t.baseTr = baseTr
	t.baseClient = &http.Client{Transport: baseTr, Timeout: t.timeout, CheckRedirect: httpsOnlyRedirect}
	for _, source := range cfg.Sources {
		if strings.ToLower(strings.TrimSpace(source.Type)) != "https" {
			continue
		}
		if strings.TrimSpace(source.CAFile) == "" {
			t.clients[source.Name] = t.baseClient
			continue
		}
		ca, err := loadCAFile(source.CAFile)
		if err != nil {
			t.CloseIdleConnections()
			return nil, fmt.Errorf("plugin pkgmgr: source %q ca_file: %w", source.Name, err)
		}
		tr := newHTTPTransport()
		tr.TLSClientConfig = &tls.Config{RootCAs: ca, MinVersion: tls.VersionTLS12}
		t.clients[source.Name] = &http.Client{Transport: tr, Timeout: t.timeout, CheckRedirect: httpsOnlyRedirect}
	}
	return t, nil
}

func newHTTPTransport() *http.Transport {
	return &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   5 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		TLSHandshakeTimeout:   5 * time.Second,
		MaxIdleConns:          8,
		MaxIdleConnsPerHost:   4,
		IdleConnTimeout:       90 * time.Second,
		ForceAttemptHTTP2:     true,
		ExpectContinueTimeout: time.Second,
	}
}

// errUnsafeRegistryRedirect 标记注册表默认客户端的重定向策略拒绝；对调用方
// 只暴露固定分类与原因，不保留目标 URL/Location 中的查询串或凭据。
var errUnsafeRegistryRedirect = errors.New("plugin pkgmgr: registry redirect rejected")

// httpsOnlyRedirect 校验注册表的每一跳重定向：只允许 HTTPS，且必须停留在
// 初始/上一跳的同源地址（scheme/host/有效端口一致），拒绝跨主机、跨端口与
// HTTPS→HTTP 降级，并限制跳数。任何拒绝都会先清空请求头，确保 registry
// bearer token 不会跨源或明文转发；错误文本不包含目标 URL 或 Location。
func httpsOnlyRedirect(req *http.Request, via []*http.Request) error {
	reject := func(reason string) error {
		httpguard.ClearRequestHeaders(req)
		return fmt.Errorf("%w: %s", errUnsafeRegistryRedirect, reason)
	}
	if req == nil || req.URL == nil {
		return reject("invalid target")
	}
	if len(via) >= maxRedirects {
		return reject("too many redirects")
	}
	u := req.URL
	if u.Host == "" || u.Hostname() == "" || u.User != nil || u.Opaque != "" {
		return reject("invalid target")
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return reject("non-HTTPS target")
	}
	checkFrom := func(from *url.URL) error {
		if from == nil {
			return nil
		}
		if httpguard.IsHTTPSDowngrade(from, u) {
			return reject("HTTPS downgrade refused")
		}
		if !httpguard.SameOrigin(from, u) {
			return reject("cross-origin redirect refused")
		}
		return nil
	}
	if len(via) > 0 {
		if first := via[0]; first != nil {
			if err := checkFrom(first.URL); err != nil {
				return err
			}
		}
		if last := via[len(via)-1]; last != nil {
			if err := checkFrom(last.URL); err != nil {
				return err
			}
		}
	}
	return nil
}

// withRegistryRedirectGuard 返回客户端浅拷贝，在保留调用方 Transport/Timeout/Jar
// 与既有 CheckRedirect 的同时叠加注册表重定向策略；返回错误时清空请求头。
func withRegistryRedirectGuard(hc *http.Client) *http.Client {
	if hc == nil {
		hc = http.DefaultClient
	}
	clone := *hc
	prev := hc.CheckRedirect
	clone.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if err := httpsOnlyRedirect(req, via); err != nil {
			return err
		}
		if prev != nil {
			if err := prev(req, via); err != nil {
				httpguard.ClearRequestHeaders(req)
				return err
			}
		}
		return nil
	}
	return &clone
}

// validateRegistryRequestURL 在发出请求/附加 token 之前确认目标为绝对 HTTPS
// 且与配置的源 URL 同源；错误不包含原始 URL 或凭据。
func validateRegistryRequestURL(source SourceConfig, rawURL string) error {
	sourceURL, err := url.Parse(strings.TrimSpace(source.URL))
	if err != nil || !strings.EqualFold(sourceURL.Scheme, "https") || sourceURL.Hostname() == "" || sourceURL.User != nil || sourceURL.Opaque != "" {
		return fmt.Errorf("%w: source %q has an invalid HTTPS URL", ErrInvalidIndex, source.Name)
	}
	target, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || !strings.EqualFold(target.Scheme, "https") || target.Hostname() == "" || target.User != nil || target.Opaque != "" {
		return fmt.Errorf("%w: registry request URL must be absolute HTTPS", ErrInvalidIndex)
	}
	if !httpguard.SameOrigin(sourceURL, target) {
		return fmt.Errorf("%w: cross-origin registry request refused for source %q", ErrInvalidIndex, source.Name)
	}
	return nil
}

func loadCAFile(path string) (*x509.CertPool, error) {
	data, err := os.ReadFile(strings.TrimSpace(path))
	if err != nil {
		return nil, fmt.Errorf("read CA file %s: %w", path, err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(data) {
		return nil, fmt.Errorf("CA file %s contains no valid PEM certificates", path)
	}
	return pool, nil
}

func (t *transport) clientFor(source SourceConfig) *http.Client {
	if t.injected != nil {
		return t.injected
	}
	if client, ok := t.clients[source.Name]; ok {
		return client
	}
	return t.baseClient
}

// CloseIdleConnections 关闭自建传输的空闲连接。
func (t *transport) CloseIdleConnections() {
	if t == nil || t.injected != nil {
		return
	}
	if t.baseTr != nil {
		t.baseTr.CloseIdleConnections()
	}
	for name, client := range t.clients {
		if client == t.baseClient {
			continue
		}
		if tr, ok := client.Transport.(*http.Transport); ok {
			tr.CloseIdleConnections()
		}
		delete(t.clients, name)
	}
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

// fetchIndex 读取并校验一个源（本地目录或 HTTPS）的索引。
func (t *transport) fetchIndex(ctx context.Context, source SourceConfig) (*parsedIndex, string, error) {
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	switch strings.ToLower(strings.TrimSpace(source.Type)) {
	case "directory":
		indexPath, root, err := localIndexLocation(source.Path)
		if err != nil {
			return nil, "", fmt.Errorf("plugin pkgmgr: source %q: %w", source.Name, err)
		}
		data, err := readLocalFileLimited(indexPath, t.cfg.MaxIndexBytes)
		if err != nil {
			return nil, "", redactError(fmt.Errorf("plugin pkgmgr: source %q index %s: %w", source.Name, indexPath, err), t.secrets)
		}
		_, view, err := parseIndex(data)
		if err != nil {
			return nil, "", fmt.Errorf("plugin pkgmgr: source %q index %s: %w", source.Name, indexPath, err)
		}
		return view, root, nil
	case "https":
		var finalURL string
		data, err := t.fetchBytes(ctx, source, source.URL, t.cfg.MaxIndexBytes, &finalURL)
		if err != nil {
			return nil, "", err
		}
		if strings.TrimSpace(finalURL) == "" {
			finalURL = source.URL
		}
		_, view, err := parseIndex(data)
		if err != nil {
			return nil, "", fmt.Errorf("plugin pkgmgr: source %q index %s: %w", source.Name, RedactedURL(source.URL), err)
		}
		if err := t.validateIndexRefsForSource(source, finalURL, view); err != nil {
			return nil, "", err
		}
		return view, finalURL, nil
	default:
		return nil, "", fmt.Errorf("plugin pkgmgr: source %q: unsupported source type %q", source.Name, source.Type)
	}
}

// validateIndexRefsForSource 在解析索引后立即确认所有 manifest/artifact 引用
// 都解析到源 URL 同源；跨源绝对引用在发出任何文件请求前按 invalid index 拒绝。
func (t *transport) validateIndexRefsForSource(source SourceConfig, base string, view *parsedIndex) error {
	if view == nil {
		return nil
	}
	for _, pkg := range view.packages {
		for _, pv := range pkg.versions {
			for _, ref := range []string{pv.entry.Manifest, pv.entry.Artifact} {
				if _, _, err := t.resolveRef(source, base, ref); err != nil {
					return t.redactSourceError(fmt.Errorf("plugin pkgmgr: source %q package %q version %q index reference: %w", source.Name, pkg.name, pv.entry.Version, err), source)
				}
			}
		}
	}
	return nil
}

func localIndexLocation(raw string) (indexPath, root string, err error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", "", errors.New("path is required")
	}
	if strings.Contains(trimmed, "://") {
		return "", "", fmt.Errorf("unsupported scheme in path %q", trimmed)
	}
	clean := filepath.Clean(trimmed)
	if strings.HasSuffix(strings.ToLower(clean), ".json") {
		return clean, filepath.Dir(clean), nil
	}
	return filepath.Join(clean, "index.json"), clean, nil
}

func readLocalFileLimited(path string, max int64) ([]byte, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if info.IsDir() {
		return nil, fmt.Errorf("%s is a directory", path)
	}
	if info.Size() > max {
		return nil, fmt.Errorf("%w: file %s is %d bytes, limit %d", ErrLimitExceeded, path, info.Size(), max)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > max {
		return nil, fmt.Errorf("%w: file %s exceeds %d bytes", ErrLimitExceeded, path, max)
	}
	return data, nil
}

// readRef 读取注册表中的一个引用（manifest 等小文件）到内存。
func (t *transport) readRef(ctx context.Context, source SourceConfig, base, ref string, max int64) ([]byte, error) {
	resolved, kind, err := t.resolveRef(source, base, ref)
	if err != nil {
		return nil, t.redactSourceError(err, source)
	}
	if kind == "local" {
		data, err := readLocalFileLimited(resolved, max)
		if err != nil {
			return nil, t.redactSourceError(fmt.Errorf("plugin pkgmgr: source %q read %s: %w", source.Name, ref, err), source)
		}
		return data, nil
	}
	data, err := t.fetchBytes(ctx, source, resolved, max, nil)
	if err != nil {
		return nil, err
	}
	return data, nil
}

// downloadRef 将制品流式下载/复制到 dest，返回下载字节的 sha256 与大小。
func (t *transport) downloadRef(ctx context.Context, source SourceConfig, base, ref, dest string, max int64) (string, int64, error) {
	resolved, kind, err := t.resolveRef(source, base, ref)
	if err != nil {
		return "", 0, t.redactSourceError(err, source)
	}
	if kind == "local" {
		sum, n, err := copyLocalFileLimited(resolved, dest, max)
		if err != nil {
			return "", 0, t.redactSourceError(fmt.Errorf("plugin pkgmgr: source %q read artifact %s: %w", source.Name, ref, err), source)
		}
		return sum, n, nil
	}
	return t.downloadHTTPS(ctx, source, resolved, dest, max)
}

func (t *transport) resolveRef(source SourceConfig, base, ref string) (resolved, kind string, err error) {
	refURL, parseErr := url.Parse(ref)
	hasScheme := parseErr == nil && refURL.Scheme != ""
	switch strings.ToLower(strings.TrimSpace(source.Type)) {
	case "directory":
		if hasScheme {
			return "", "", fmt.Errorf("plugin pkgmgr: source %q is local and cannot fetch %s", source.Name, RedactedURL(ref))
		}
		if err := validateRef(ref); err != nil {
			return "", "", fmt.Errorf("%w: %v", ErrInvalidIndex, err)
		}
		rootAbs, err := filepath.Abs(base)
		if err != nil {
			return "", "", err
		}
		target := filepath.Join(base, filepath.FromSlash(ref))
		targetAbs, err := filepath.Abs(target)
		if err != nil {
			return "", "", err
		}
		rel, err := filepath.Rel(rootAbs, targetAbs)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
			return "", "", fmt.Errorf("%w: reference escapes local registry root", ErrInvalidIndex)
		}
		return target, "local", nil
	case "https":
		if err := validateRef(ref); err != nil {
			return "", "", fmt.Errorf("%w: %v", ErrInvalidIndex, err)
		}
		sourceURL, err := url.Parse(strings.TrimSpace(source.URL))
		if err != nil || !strings.EqualFold(sourceURL.Scheme, "https") || sourceURL.Hostname() == "" || sourceURL.User != nil || sourceURL.Opaque != "" {
			return "", "", fmt.Errorf("%w: source %q has an invalid HTTPS URL", ErrInvalidIndex, source.Name)
		}
		baseURL, err := url.Parse(base)
		if err != nil || baseURL.Scheme == "" || baseURL.Hostname() == "" || baseURL.User != nil || baseURL.Opaque != "" {
			return "", "", fmt.Errorf("plugin pkgmgr: source %q has an invalid index URL", source.Name)
		}
		if !strings.EqualFold(baseURL.Scheme, "https") || !httpguard.SameOrigin(sourceURL, baseURL) {
			return "", "", fmt.Errorf("%w: registry base URL is outside source %q origin", ErrInvalidIndex, source.Name)
		}
		refURL, err := url.Parse(ref)
		if err != nil {
			return "", "", fmt.Errorf("%w: reference is not a valid path or URL", ErrInvalidIndex)
		}
		var target *url.URL
		if refURL.Scheme != "" {
			target = refURL
		} else {
			target = baseURL.ResolveReference(refURL)
		}
		if !strings.EqualFold(target.Scheme, "https") || target.Hostname() == "" || target.User != nil || target.Opaque != "" {
			return "", "", fmt.Errorf("%w: reference must resolve to an HTTPS URL without credentials", ErrInvalidIndex)
		}
		if !httpguard.SameOrigin(sourceURL, target) || !httpguard.SameOrigin(baseURL, target) {
			return "", "", fmt.Errorf("%w: cross-origin reference refused (must match registry source origin)", ErrInvalidIndex)
		}
		return target.String(), "https", nil
	default:
		return "", "", fmt.Errorf("plugin pkgmgr: source %q: unsupported source type %q", source.Name, source.Type)
	}
}

func copyLocalFileLimited(src, dest string, max int64) (string, int64, error) {
	info, err := os.Stat(src)
	if err != nil {
		return "", 0, err
	}
	if info.IsDir() {
		return "", 0, fmt.Errorf("%s is a directory", src)
	}
	if info.Size() > max {
		return "", 0, fmt.Errorf("%w: artifact is %d bytes, limit %d", ErrLimitExceeded, info.Size(), max)
	}
	in, err := os.Open(src)
	if err != nil {
		return "", 0, err
	}
	defer in.Close()
	out, err := os.OpenFile(dest, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return "", 0, err
	}
	ok := false
	defer func() {
		_ = out.Close()
		if !ok {
			_ = os.Remove(dest)
		}
	}()
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(out, h), io.LimitReader(in, max+1))
	if err != nil {
		return "", 0, err
	}
	if n > max {
		return "", 0, fmt.Errorf("%w: artifact exceeds %d bytes", ErrLimitExceeded, max)
	}
	if err := out.Sync(); err != nil {
		return "", 0, err
	}
	if err := out.Close(); err != nil {
		return "", 0, err
	}
	ok = true
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

func (t *transport) tokenFor(source SourceConfig) (string, error) {
	envName := strings.TrimSpace(source.TokenEnv)
	if envName == "" {
		return "", nil
	}
	token, ok := t.env(envName)
	if !ok || strings.TrimSpace(token) == "" {
		return "", fmt.Errorf("plugin pkgmgr: source %q token_env %s is not set", source.Name, envName)
	}
	return strings.TrimSpace(token), nil
}

// fetchBytes 通过 HTTPS GET 读取有界响应体，按配置重试可重试错误。
func (t *transport) fetchBytes(ctx context.Context, source SourceConfig, rawURL string, max int64, finalURL *string) ([]byte, error) {
	var out []byte
	err := t.doWithRetry(ctx, source, rawURL, func(resp *http.Response) error {
		if finalURL != nil && resp.Request != nil && resp.Request.URL != nil {
			*finalURL = resp.Request.URL.String()
		}
		if resp.ContentLength > max {
			return fmt.Errorf("%w: response is %d bytes, limit %d", ErrLimitExceeded, resp.ContentLength, max)
		}
		data, err := io.ReadAll(io.LimitReader(resp.Body, max+1))
		if err != nil {
			return err
		}
		if int64(len(data)) > max {
			return fmt.Errorf("%w: response exceeds %d bytes", ErrLimitExceeded, max)
		}
		out = data
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (t *transport) downloadHTTPS(ctx context.Context, source SourceConfig, rawURL, dest string, max int64) (string, int64, error) {
	var sum string
	var size int64
	err := t.doWithRetry(ctx, source, rawURL, func(resp *http.Response) error {
		if resp.ContentLength > max {
			return fmt.Errorf("%w: artifact is %d bytes, limit %d", ErrLimitExceeded, resp.ContentLength, max)
		}
		f, err := os.OpenFile(dest, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		ok := false
		defer func() {
			_ = f.Close()
			if !ok {
				_ = os.Remove(dest)
			}
		}()
		h := sha256.New()
		n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(resp.Body, max+1))
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if n > max {
			return fmt.Errorf("%w: artifact exceeds %d bytes", ErrLimitExceeded, max)
		}
		if err := f.Sync(); err != nil {
			return err
		}
		if err := f.Close(); err != nil {
			return err
		}
		ok = true
		sum = hex.EncodeToString(h.Sum(nil))
		size = n
		return nil
	})
	if err != nil {
		_ = os.Remove(dest)
		return "", 0, err
	}
	return sum, size, nil
}

func (t *transport) doWithRetry(ctx context.Context, source SourceConfig, rawURL string, handle func(*http.Response) error) error {
	// 在任何请求与 token 读取/附加之前校验同源 HTTPS；跨源引用不会被发送。
	if err := validateRegistryRequestURL(source, rawURL); err != nil {
		return t.redactSourceError(err, source)
	}
	token, err := t.tokenFor(source)
	if err != nil {
		return err
	}
	client := t.clientFor(source)
	redactSecrets := append(append([]string(nil), t.secrets...), token)
	attempts := max(t.cfg.Retries+1, 1)
	var lastErr error
	for attempt := range attempts {
		if err := ctx.Err(); err != nil {
			return err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
		if err != nil {
			return fmt.Errorf("plugin pkgmgr: source %q build request: %s", source.Name, RedactString(err.Error(), redactSecrets...))
		}
		req.Header.Set("User-Agent", userAgentString)
		if token != "" {
			// rawURL 已确认与 source.URL 同源；重定向守卫拒绝跨源/降级，token 仅到源站。
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, reqErr := client.Do(req)
		if reqErr != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			requestErr := redactTransportError(fmt.Errorf("plugin pkgmgr: source %q request %s: %w", source.Name, RedactedURL(rawURL), unwrapURLError(reqErr)), rawURL, redactSecrets)
			// 重定向策略拒绝是确定性安全错误，不重试也不泄露目标 Location。
			if errors.Is(reqErr, errUnsafeRegistryRedirect) {
				return requestErr
			}
			lastErr = requestErr
			if attempt+1 < attempts {
				if err := t.sleep(ctx, retryDelay(attempt, "")); err != nil {
					return err
				}
				continue
			}
			return lastErr
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			_ = resp.Body.Close()
			return ctxErr
		}
		status := resp.StatusCode
		if status >= 200 && status < 300 {
			handleErr := handle(resp)
			_ = resp.Body.Close()
			if handleErr == nil {
				if ctxErr := ctx.Err(); ctxErr != nil {
					return ctxErr
				}
				return nil
			}
			if errors.Is(handleErr, ErrLimitExceeded) || ctx.Err() != nil {
				return handleErr
			}
			// 读取响应体时的传输中断可以重试一次；本地磁盘/解析错误不重试。
			if isRetryableReadError(handleErr) && attempt+1 < attempts {
				lastErr = redactError(fmt.Errorf("plugin pkgmgr: source %q read response %s: %w", source.Name, RedactedURL(rawURL), handleErr), redactSecrets)
				if err := t.sleep(ctx, retryDelay(attempt, "")); err != nil {
					return err
				}
				continue
			}
			return redactError(fmt.Errorf("plugin pkgmgr: source %q read response %s: %w", source.Name, RedactedURL(rawURL), handleErr), redactSecrets)
		}
		retryAfter := resp.Header.Get("Retry-After")
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxErrorDrain))
		_ = resp.Body.Close()
		retryable := status == http.StatusTooManyRequests || status == http.StatusInternalServerError ||
			status == http.StatusBadGateway || status == http.StatusServiceUnavailable || status == http.StatusGatewayTimeout
		statusErr := redactError(httpStatusError(source.Name, rawURL, status), redactSecrets)
		if retryable && attempt+1 < attempts {
			lastErr = statusErr
			if err := t.sleep(ctx, retryDelay(attempt, retryAfter)); err != nil {
				return err
			}
			continue
		}
		return statusErr
	}
	return lastErr
}

// redactSourceError 在已知 secret 之外同时脱敏当前源的 token_env 值，
// 避免配置后变化的 token 出现在错误文本中。
func (t *transport) redactSourceError(err error, source SourceConfig) error {
	if err == nil {
		return nil
	}
	secrets := append([]string(nil), t.secrets...)
	if envName := strings.TrimSpace(source.TokenEnv); envName != "" && t.env != nil {
		if value, ok := t.env(envName); ok && strings.TrimSpace(value) != "" {
			secrets = append(secrets, strings.TrimSpace(value))
		}
	}
	return redactError(err, secrets)
}

func httpStatusError(sourceName, rawURL string, status int) error {
	hint := ""
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden:
		hint = " (check token_env credentials)"
	case http.StatusNotFound:
		hint = " (missing registry index/artifact)"
	}
	return fmt.Errorf("plugin pkgmgr: source %q: GET %s: HTTP %d%s", sourceName, RedactedURL(rawURL), status, hint)
}

func retryDelay(attempt int, retryAfter string) time.Duration {
	if value := strings.TrimSpace(retryAfter); value != "" {
		if seconds, err := strconv.Atoi(value); err == nil && seconds > 0 {
			d := time.Duration(seconds) * time.Second
			if d > maxRetryAfter {
				return maxRetryAfter
			}
			return d
		}
	}
	delay := baseRetryDelay << attempt
	if delay > 5*time.Second {
		return 5 * time.Second
	}
	return delay
}

func unwrapURLError(err error) error {
	if urlErr, ok := errors.AsType[*url.Error](err); ok {
		return urlErr.Err
	}
	return err
}

func isRetryableReadError(err error) bool {
	if err == nil {
		return false
	}
	if _, ok := errors.AsType[net.Error](err); ok {
		return true
	}
	return errors.Is(err, io.ErrUnexpectedEOF)
}

func redactError(err error, secrets []string) error {
	if err == nil {
		return nil
	}
	msg := RedactString(err.Error(), secrets...)
	if msg == err.Error() {
		return err
	}
	return &redactedError{msg: msg, cause: err}
}

// redactTransportError 同时替换底层错误文本中的请求 URL（含查询串）并应用通用脱敏。
func redactTransportError(err error, rawURL string, secrets []string) error {
	if err == nil {
		return nil
	}
	text := err.Error()
	if rawURL != "" {
		text = strings.ReplaceAll(text, rawURL, RedactedURL(rawURL))
	}
	msg := RedactString(text, secrets...)
	if msg == err.Error() {
		return err
	}
	return &redactedError{msg: msg, cause: err}
}
