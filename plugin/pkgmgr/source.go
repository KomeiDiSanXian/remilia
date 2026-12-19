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

func httpsOnlyRedirect(req *http.Request, via []*http.Request) error {
	if req == nil || req.URL == nil || !strings.EqualFold(req.URL.Scheme, "https") {
		return errors.New("refuse redirect to non-HTTPS URL")
	}
	if len(via) >= maxRedirects {
		return fmt.Errorf("stopped after %d redirects", maxRedirects)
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
		_, view, err := parseIndex(data)
		if err != nil {
			return nil, "", fmt.Errorf("plugin pkgmgr: source %q index %s: %w", source.Name, RedactedURL(source.URL), err)
		}
		return view, finalURL, nil
	default:
		return nil, "", fmt.Errorf("plugin pkgmgr: source %q: unsupported source type %q", source.Name, source.Type)
	}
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
		return nil, err
	}
	if kind == "local" {
		data, err := readLocalFileLimited(resolved, max)
		if err != nil {
			return nil, redactError(fmt.Errorf("plugin pkgmgr: source %q read %s: %w", source.Name, ref, err), t.secrets)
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
		return "", 0, err
	}
	if kind == "local" {
		sum, n, err := copyLocalFileLimited(resolved, dest, max)
		if err != nil {
			return "", 0, redactError(fmt.Errorf("plugin pkgmgr: source %q read artifact %s: %w", source.Name, ref, err), t.secrets)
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
			return "", "", fmt.Errorf("%w: reference %q escapes local registry root", ErrInvalidIndex, ref)
		}
		return target, "local", nil
	case "https":
		baseURL, err := url.Parse(base)
		if err != nil {
			return "", "", fmt.Errorf("plugin pkgmgr: source %q invalid index URL: %w", source.Name, err)
		}
		var target *url.URL
		if hasScheme {
			if !strings.EqualFold(refURL.Scheme, "https") {
				return "", "", fmt.Errorf("%w: unsupported URL scheme %q", ErrInvalidIndex, refURL.Scheme)
			}
			target = refURL
		} else {
			if err := validateRef(ref); err != nil {
				return "", "", fmt.Errorf("%w: %v", ErrInvalidIndex, err)
			}
			relURL, err := url.Parse(ref)
			if err != nil {
				return "", "", fmt.Errorf("%w: invalid reference %q: %v", ErrInvalidIndex, ref, err)
			}
			target = baseURL.ResolveReference(relURL)
		}
		if !strings.EqualFold(target.Scheme, "https") || target.Host == "" {
			return "", "", fmt.Errorf("%w: reference %q must resolve to an https URL", ErrInvalidIndex, ref)
		}
		if target.User != nil {
			return "", "", fmt.Errorf("%w: reference %q must not embed credentials", ErrInvalidIndex, ref)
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
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, reqErr := client.Do(req)
		if reqErr != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			lastErr = redactTransportError(fmt.Errorf("plugin pkgmgr: source %q request %s: %w", source.Name, RedactedURL(rawURL), unwrapURLError(reqErr)), rawURL, redactSecrets)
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
