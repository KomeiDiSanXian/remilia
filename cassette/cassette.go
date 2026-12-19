// Package cassette 提供外部 HTTP 边界（HTTP/MCP/AI Provider）的录制/回放磁带。
//
// 磁带文件按服务分文件保存为带版本号的 JSON（remilia.cassette/v1），请求以
// method + 规范化 URL + 非敏感请求头 + 请求体哈希匹配；响应保存状态码、脱敏后的
// 响应头和正文（受大小上限约束）。录制/回放不保留请求体正文，敏感请求头、
// 响应头、URL userinfo/查询参数以及显式配置的秘密值会被替换为 REDACTED。
//
// 回放模式下网络请求不会到达真实传输层；缺失条目按显式 MissPolicy 处理，
// 默认返回可读的 MissError（errors.Is(err, ErrCacheMiss)）。
package cassette

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

// Schema 是磁带文件格式版本；只增不改。
const Schema = "remilia.cassette/v1"

// Redacted 是脱敏替换文本。
const Redacted = "REDACTED"

const (
	defaultMaxResponseBytes = 4 << 20
	defaultMaxRequestBytes  = 4 << 20
	defaultMaxEntries       = 10000
)

// Mode 是 cassette 工作模式。
type Mode string

const (
	// ModeOff 关闭录制/回放（基础传输直通）。
	ModeOff Mode = "off"
	// ModeRecord 调用真实传输并录制响应，Close 时原子写出磁带。
	ModeRecord Mode = "record"
	// ModeReplay 只从磁带回放；默认不访问网络。
	ModeReplay Mode = "replay"
	// ModeReject 不访问网络、不读取磁带，只记录未录制调用并返回错误。
	// 用于确定性模式下没有配置 cassette 时的外部调用保护。
	ModeReject Mode = "reject"
)

// Valid 报告模式是否受支持。
func (m Mode) Valid() bool {
	switch m {
	case ModeOff, ModeRecord, ModeReplay, ModeReject:
		return true
	default:
		return false
	}
}

// MissPolicy 是回放模式下缓存缺失时的显式策略。
type MissPolicy string

const (
	// MissFail 返回 MissError，不访问网络（默认）。
	MissFail MissPolicy = "fail"
	// MissRecord 访问真实传输并把结果写入磁带（显式 opt-in）。
	MissRecord MissPolicy = "record"
	// MissPassthrough 访问真实传输但不录制，并在报告中标记非录制交互。
	MissPassthrough MissPolicy = "passthrough"
	// MissFallback 访问 Fallback 传输（未配置时回退 Base），并标记非确定性交互。
	MissFallback MissPolicy = "fallback"
)

// Valid 报告 miss 策略是否受支持。
func (p MissPolicy) Valid() bool {
	switch p {
	case MissFail, MissRecord, MissPassthrough, MissFallback:
		return true
	default:
		return false
	}
}

var (
	// ErrCacheMiss 表示回放磁带中没有匹配请求。
	ErrCacheMiss = errors.New("cassette: cache miss")
	// ErrUnrecorded 表示确定性保护模式遇到未录制的外部调用。
	ErrUnrecorded = errors.New("cassette: unrecorded external call")
	// ErrCorrupt 表示磁带格式损坏、版本不支持或内容校验失败。
	ErrCorrupt = errors.New("cassette: corrupt cassette")
	// ErrResponseTooLarge 表示响应正文超过配置/校验大小限制。
	ErrResponseTooLarge = errors.New("cassette: response exceeds size limit")
	// ErrRequestTooLarge 表示请求正文超过配置大小限制。
	ErrRequestTooLarge = errors.New("cassette: request exceeds size limit")
	// ErrTooManyEntries 表示单个服务磁带条目超过上限。
	ErrTooManyEntries = errors.New("cassette: cassette entry limit exceeded")
	// ErrClosed 表示 Manager 已经关闭。
	ErrClosed = errors.New("cassette: manager is closed")
)

// MissError 是可操作的缓存缺失错误；URL 已脱敏，不包含请求正文或密钥。
type MissError struct {
	Service      string
	Method       string
	URL          string
	Fingerprint  string
	CassettePath string
	Similar      int
}

func (e *MissError) Error() string {
	return fmt.Sprintf("cassette: miss in service %s: %s %s (similar entries=%d, cassette=%s)",
		e.Service, e.Method, e.URL, e.Similar, e.CassettePath)
}

func (e *MissError) Unwrap() error { return ErrCacheMiss }

// CorruptError 携带损坏磁带路径与原因（不含秘密）。
type CorruptError struct {
	Path   string
	Reason string
}

func (e *CorruptError) Error() string {
	return fmt.Sprintf("cassette: corrupt cassette %s: %s", e.Path, e.Reason)
}

func (e *CorruptError) Unwrap() error { return ErrCorrupt }

// SizeError 携带超过限制的字节数与上限。
type SizeError struct {
	Kind  string
	Limit int64
	Got   int64
	Path  string
}

func (e *SizeError) Error() string {
	msg := fmt.Sprintf("cassette: %s size %d exceeds limit %d bytes", e.Kind, e.Got, e.Limit)
	if e.Path != "" {
		msg += " (" + e.Path + ")"
	}
	return msg
}

func (e *SizeError) Unwrap() error {
	switch e.Kind {
	case "request":
		return ErrRequestTooLarge
	case "cassette entries":
		return ErrTooManyEntries
	default:
		return ErrResponseTooLarge
	}
}

// UnrecordedError 表示 guard 模式下被阻止的外部调用。
type UnrecordedError struct {
	Service string
	Method  string
	URL     string
}

func (e *UnrecordedError) Error() string {
	return fmt.Sprintf("cassette: unrecorded external call in service %s: %s %s", e.Service, e.Method, e.URL)
}

func (e *UnrecordedError) Unwrap() error { return ErrUnrecorded }

// Options 配置 Manager。
type Options struct {
	Dir              string
	Mode             Mode
	MissPolicy       MissPolicy
	MaxResponseBytes int64
	MaxRequestBytes  int64
	MaxEntries       int
	// Base 是真实网络传输层；nil 时使用 http.DefaultTransport。
	Base http.RoundTripper
	// Fallback 是 MissFallback 策略使用的传输层；nil 时使用 Base。
	Fallback http.RoundTripper
	// RedactHeaders/RedactQuery 是额外的敏感头/查询参数名。
	RedactHeaders []string
	RedactQuery   []string
	// RedactValues 是需要在磁带存储内容中脱敏的显式秘密值。
	RedactValues []string
}

// Entry 是一条录制交互。
type Entry struct {
	Request  RecordedRequest  `json:"request"`
	Response RecordedResponse `json:"response"`
}

// RecordedRequest 是脱敏后的请求描述；请求正文只保存哈希。
type RecordedRequest struct {
	Method      string              `json:"method"`
	URL         string              `json:"url"`
	Headers     map[string][]string `json:"headers,omitempty"`
	BodySHA256  string              `json:"body_sha256"`
	Fingerprint string              `json:"fingerprint"`
}

// RecordedResponse 是脱敏后的响应；Body 可能因脱敏与原响应不同。
type RecordedResponse struct {
	Status       int                 `json:"status"`
	Headers      map[string][]string `json:"headers,omitempty"`
	Body         string              `json:"body,omitempty"`
	BodyEncoding string              `json:"body_encoding,omitempty"`
	BodySHA256   string              `json:"body_sha256"`
	BodyBytes    int                 `json:"body_bytes"`
}

type cassetteFile struct {
	Schema  string  `json:"schema"`
	Service string  `json:"service,omitempty"`
	Entries []Entry `json:"entries"`
}

// Stats 是 Manager 的调用统计（确定性报告使用）。
type Stats struct {
	Recorded         int      `json:"recorded"`
	Replayed         int      `json:"replayed"`
	Misses           int      `json:"misses"`
	Unrecorded       int      `json:"unrecorded"`
	Passthrough      int      `json:"passthrough"`
	Fallback         int      `json:"fallback"`
	Services         []string `json:"services,omitempty"`
	UnrecordedCalls  []string `json:"unrecorded_calls,omitempty"`
	PassthroughCalls []string `json:"passthrough_calls,omitempty"`
	FallbackCalls    []string `json:"fallback_calls,omitempty"`
}

// New 校验选项并创建 Manager。record 模式会创建目录；replay 模式要求目录存在。
func New(opts Options) (*Manager, error) {
	if opts.Mode == "" {
		opts.Mode = ModeOff
	}
	if !opts.Mode.Valid() {
		return nil, fmt.Errorf("cassette: unsupported mode %q (want off|record|replay|reject)", opts.Mode)
	}
	if opts.MissPolicy == "" {
		opts.MissPolicy = MissFail
	}
	if !opts.MissPolicy.Valid() {
		return nil, fmt.Errorf("cassette: unsupported miss_policy %q (want fail|record|passthrough|fallback)", opts.MissPolicy)
	}
	if opts.MaxResponseBytes == 0 {
		opts.MaxResponseBytes = defaultMaxResponseBytes
	}
	if opts.MaxRequestBytes == 0 {
		opts.MaxRequestBytes = defaultMaxRequestBytes
	}
	if opts.MaxResponseBytes < 0 {
		return nil, errors.New("cassette: max_response_bytes must be >= 0")
	}
	if opts.MaxRequestBytes < 0 {
		return nil, errors.New("cassette: max_request_bytes must be >= 0")
	}
	if opts.MaxEntries == 0 {
		opts.MaxEntries = defaultMaxEntries
	}
	if opts.MaxEntries < 0 {
		return nil, errors.New("cassette: max_entries must be >= 0")
	}
	opts.Dir = strings.TrimSpace(opts.Dir)
	if opts.Mode == ModeRecord || opts.Mode == ModeReplay {
		if opts.Dir == "" {
			return nil, fmt.Errorf("cassette: dir is required for mode %s", opts.Mode)
		}
	}
	if opts.Mode == ModeRecord {
		if err := os.MkdirAll(opts.Dir, 0o700); err != nil {
			return nil, fmt.Errorf("cassette: create dir: %w", err)
		}
	}
	if opts.Mode == ModeReplay {
		info, err := os.Stat(opts.Dir)
		if err != nil {
			return nil, fmt.Errorf("cassette: replay dir %s: %w", opts.Dir, err)
		}
		if !info.IsDir() {
			return nil, fmt.Errorf("cassette: replay path %s is not a directory", opts.Dir)
		}
	}
	if opts.Base == nil {
		opts.Base = http.DefaultTransport
	}
	if opts.Fallback == nil {
		opts.Fallback = opts.Base
	}
	opts.RedactHeaders = append([]string(nil), opts.RedactHeaders...)
	opts.RedactQuery = append([]string(nil), opts.RedactQuery...)
	opts.RedactValues = append([]string(nil), opts.RedactValues...)
	sort.Slice(opts.RedactValues, func(i, j int) bool {
		return len(opts.RedactValues[i]) > len(opts.RedactValues[j])
	})
	return &Manager{
		opts:     opts,
		services: make(map[string]*serviceCassette),
	}, nil
}

type serviceCassette struct {
	loaded      bool
	entries     []Entry
	index       map[string][]int
	cursors     map[string]int
	dirty       bool
	fileMissing bool
}

// Manager 持有多个服务边界的 cassette 状态；可并发用于多个 HTTP 客户端。
type Manager struct {
	opts Options

	mu       sync.Mutex
	services map[string]*serviceCassette
	closed   bool
	stats    Stats
}

// Client 返回注入 cassette RoundTripper 的 HTTP 客户端。
func (m *Manager) Client(service string) *http.Client {
	return &http.Client{Transport: m.Transport(service)}
}

// Transport 返回指定服务边界的 RoundTripper。
func (m *Manager) Transport(service string) http.RoundTripper {
	return &transport{manager: m, service: normalizeService(service)}
}

// BaseTransport 返回底层真实传输层（用于构造组合传输）。
func (m *Manager) BaseTransport() http.RoundTripper {
	if m == nil || m.opts.Base == nil {
		return http.DefaultTransport
	}
	return m.opts.Base
}

// Stats 返回当前统计副本。
func (m *Manager) Stats() Stats {
	if m == nil {
		return Stats{}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	out := m.stats
	out.Services = append([]string(nil), m.stats.Services...)
	out.UnrecordedCalls = append([]string(nil), m.stats.UnrecordedCalls...)
	out.PassthroughCalls = append([]string(nil), m.stats.PassthroughCalls...)
	out.FallbackCalls = append([]string(nil), m.stats.FallbackCalls...)
	sort.Strings(out.Services)
	return out
}

func normalizeService(service string) string {
	service = strings.TrimSpace(service)
	if service == "" {
		return "default"
	}
	var b strings.Builder
	for _, r := range service {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '-', r == '.':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	out := strings.Trim(b.String(), ".")
	if out == "" || out == "." || out == ".." {
		return "default"
	}
	return out
}

func (m *Manager) pathFor(service string) string {
	return filepath.Join(m.opts.Dir, normalizeService(service)+".json")
}

func (m *Manager) recordCall(kind, service, method, redactedURL string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	switch kind {
	case "miss":
		m.stats.Misses++
	case "unrecorded":
		m.stats.Unrecorded++
		m.stats.UnrecordedCalls = append(m.stats.UnrecordedCalls, service+" "+method+" "+redactedURL)
	case "passthrough":
		m.stats.Passthrough++
		m.stats.PassthroughCalls = append(m.stats.PassthroughCalls, service+" "+method+" "+redactedURL)
	case "fallback":
		m.stats.Fallback++
		m.stats.FallbackCalls = append(m.stats.FallbackCalls, service+" "+method+" "+redactedURL)
	case "recorded":
		m.stats.Recorded++
	case "replayed":
		m.stats.Replayed++
	}
	m.addServiceLocked(service)
}

func (m *Manager) addServiceLocked(service string) {
	if slices.Contains(m.stats.Services, service) {
		return
	}
	m.stats.Services = append(m.stats.Services, service)
}

// ensureLoaded 加载服务磁带；调用方不得持有 m.mu。
func (m *Manager) ensureLoaded(service string) (*serviceCassette, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil, ErrClosed
	}
	return m.serviceLocked(service)
}

func (m *Manager) serviceLocked(service string) (*serviceCassette, error) {
	service = normalizeService(service)
	if sc, ok := m.services[service]; ok {
		if !sc.loaded {
			if err := m.loadLocked(service, sc); err != nil {
				return nil, err
			}
		}
		return sc, nil
	}
	sc := &serviceCassette{}
	m.services[service] = sc
	if err := m.loadLocked(service, sc); err != nil {
		return nil, err
	}
	return sc, nil
}

func (m *Manager) loadLocked(service string, sc *serviceCassette) error {
	sc.loaded = true
	if m.opts.Mode != ModeReplay {
		return nil
	}
	path := m.pathFor(service)
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			sc.fileMissing = true
			return nil
		}
		return fmt.Errorf("cassette: read %s: %w", path, err)
	}
	var file cassetteFile
	if err := jsonx.Unmarshal(data, &file); err != nil {
		return &CorruptError{Path: path, Reason: "invalid JSON: " + err.Error()}
	}
	if file.Schema != Schema {
		return &CorruptError{Path: path, Reason: fmt.Sprintf("unsupported schema %q (want %q)", file.Schema, Schema)}
	}
	if len(file.Entries) > m.opts.MaxEntries {
		return &SizeError{Kind: "cassette entries", Limit: int64(m.opts.MaxEntries), Got: int64(len(file.Entries)), Path: path}
	}
	for i, entry := range file.Entries {
		if err := m.validateEntry(path, i, entry); err != nil {
			return err
		}
	}
	sc.entries = file.Entries
	return nil
}

func (m *Manager) validateEntry(path string, index int, entry Entry) error {
	if strings.TrimSpace(entry.Request.Method) == "" || strings.TrimSpace(entry.Request.Fingerprint) == "" {
		return &CorruptError{Path: path, Reason: fmt.Sprintf("entry %d: missing request method/fingerprint", index)}
	}
	if entry.Request.BodySHA256 == "" {
		return &CorruptError{Path: path, Reason: fmt.Sprintf("entry %d: missing request body_sha256", index)}
	}
	if entry.Response.Status < 100 || entry.Response.Status > 599 {
		return &CorruptError{Path: path, Reason: fmt.Sprintf("entry %d: invalid response status %d", index, entry.Response.Status)}
	}
	body, err := decodeStoredBody(entry.Response)
	if err != nil {
		return &CorruptError{Path: path, Reason: fmt.Sprintf("entry %d: %v", index, err)}
	}
	if int64(len(body)) > m.opts.MaxResponseBytes {
		return &SizeError{Kind: "response", Limit: m.opts.MaxResponseBytes, Got: int64(len(body)), Path: path}
	}
	sum := sha256.Sum256(body)
	if got := "sha256:" + hex.EncodeToString(sum[:]); entry.Response.BodySHA256 != got {
		return &CorruptError{Path: path, Reason: fmt.Sprintf("entry %d: response body_sha256 mismatch", index)}
	}
	if entry.Response.BodyBytes != len(body) {
		return &CorruptError{Path: path, Reason: fmt.Sprintf("entry %d: response body_bytes=%d want %d", index, entry.Response.BodyBytes, len(body))}
	}
	return nil
}

// Close 原子写出 record（或显式 MissRecord）产生的磁带，并释放临时资源。
// 幂等；replay 模式不会写文件。
func (m *Manager) Close() error {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil
	}
	m.closed = true
	if m.opts.Mode != ModeRecord && m.opts.Mode != ModeReplay {
		m.mu.Unlock()
		return nil
	}
	type pending struct {
		service string
		path    string
		data    []byte
	}
	var files []pending
	var writeErr error
	for service, sc := range m.services {
		if !sc.dirty {
			continue
		}
		file := cassetteFile{Schema: Schema, Service: service, Entries: sc.entries}
		data, err := jsonx.Marshal(file)
		if err != nil {
			if writeErr == nil {
				writeErr = fmt.Errorf("cassette: encode %s: %w", service, err)
			}
			continue
		}
		data = append(data, '\n')
		files = append(files, pending{service: service, path: m.pathFor(service), data: data})
	}
	dir := m.opts.Dir
	m.mu.Unlock()
	if writeErr != nil {
		return writeErr
	}
	sort.Slice(files, func(i, j int) bool { return files[i].service < files[j].service })
	for _, file := range files {
		if err := writeAtomic(file.path, dir, file.data); err != nil {
			return err
		}
	}
	return nil
}

func writeAtomic(path, dir string, data []byte) (err error) {
	tmp, err := os.CreateTemp(dir, ".cassette-*.tmp")
	if err != nil {
		return fmt.Errorf("cassette: create temp in %s: %w", dir, err)
	}
	tmpName := tmp.Name()
	defer func() {
		if err != nil {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("cassette: chmod temp: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("cassette: write temp: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("cassette: sync temp: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("cassette: close temp: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("cassette: rename temp to %s: %w", path, err)
	}
	return nil
}

func encodeStoredBody(body []byte) (encoded, encoding string) {
	if utf8.Valid(body) {
		return string(body), "utf8"
	}
	return base64.StdEncoding.EncodeToString(body), "base64"
}

func decodeStoredBody(resp RecordedResponse) ([]byte, error) {
	switch resp.BodyEncoding {
	case "", "utf8":
		return []byte(resp.Body), nil
	case "base64":
		raw, err := base64.StdEncoding.DecodeString(resp.Body)
		if err != nil {
			return nil, fmt.Errorf("invalid base64 body: %w", err)
		}
		return raw, nil
	default:
		return nil, fmt.Errorf("unsupported body_encoding %q", resp.BodyEncoding)
	}
}

func bodyHash(body []byte) string {
	sum := sha256.Sum256(body)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// fingerprint 规范化请求：方法、scheme/host/path、排序并按 Options 脱敏的 query、
// 非敏感 headers、body hash。配置的红名单 header/query 与默认敏感项一致地从
// 指纹中归一化，旋转被脱敏的值不会导致回放失配。
func requestFingerprint(req *http.Request, body []byte) string {
	return requestFingerprintWithOptions(req, body, Options{})
}

func (m *Manager) requestFingerprint(req *http.Request, body []byte) string {
	return requestFingerprintWithOptions(req, body, m.opts)
}

func requestFingerprintWithOptions(req *http.Request, body []byte, opts Options) string {
	var b strings.Builder
	b.WriteString(strings.ToUpper(req.Method))
	b.WriteByte('\n')
	if req.URL != nil {
		b.WriteString(strings.ToLower(req.URL.Scheme))
		b.WriteByte('\n')
		b.WriteString(strings.ToLower(req.URL.Host))
		b.WriteByte('\n')
		b.WriteString(req.URL.EscapedPath())
		b.WriteByte('\n')
		if q := req.URL.Query(); len(q) > 0 {
			keys := make([]string, 0, len(q))
			for k := range q {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				if isSensitiveQuery(k, opts.RedactQuery) {
					b.WriteString(k)
					b.WriteByte('=')
					b.WriteString(Redacted)
					b.WriteByte('&')
					continue
				}
				vals := append([]string(nil), q[k]...)
				for i := range vals {
					vals[i] = redactValue(vals[i], opts.RedactValues)
				}
				sort.Strings(vals)
				for _, v := range vals {
					b.WriteString(k)
					b.WriteByte('=')
					b.WriteString(v)
					b.WriteByte('&')
				}
			}
		}
	}
	b.WriteByte('\n')
	names := make([]string, 0, len(req.Header))
	for name := range req.Header {
		lower := strings.ToLower(name)
		if isSkippedHeader(lower) || isSensitiveHeader(lower, opts.RedactHeaders) {
			continue
		}
		names = append(names, lower)
	}
	sort.Strings(names)
	for _, lower := range names {
		var vals []string
		for name, v := range req.Header {
			if strings.ToLower(name) == lower {
				for _, value := range v {
					vals = append(vals, redactValue(value, opts.RedactValues))
				}
			}
		}
		sort.Strings(vals)
		b.WriteString(lower)
		b.WriteByte(':')
		b.WriteString(strings.Join(vals, "\x00"))
		b.WriteByte('\n')
	}
	b.WriteString(bodyHash(body))
	sum := sha256.Sum256([]byte(b.String()))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// legacyRequestFingerprint 保留旧版指纹算法，用于兼容读取不含自定义 redaction
// 配置的既有磁带文件；新录制始终写入新指纹。
func legacyRequestFingerprint(req *http.Request, body []byte) string {
	var b strings.Builder
	b.WriteString(strings.ToUpper(req.Method))
	b.WriteByte('\n')
	if req.URL != nil {
		b.WriteString(strings.ToLower(req.URL.Scheme))
		b.WriteByte('\n')
		b.WriteString(strings.ToLower(req.URL.Host))
		b.WriteByte('\n')
		b.WriteString(req.URL.EscapedPath())
		b.WriteByte('\n')
		if q := req.URL.Query(); len(q) > 0 {
			keys := make([]string, 0, len(q))
			for k := range q {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				vals := append([]string(nil), q[k]...)
				sort.Strings(vals)
				for _, v := range vals {
					b.WriteString(k)
					b.WriteByte('=')
					b.WriteString(v)
					b.WriteByte('&')
				}
			}
		}
	}
	b.WriteByte('\n')
	names := make([]string, 0, len(req.Header))
	for name := range req.Header {
		lower := strings.ToLower(name)
		if isSkippedHeader(lower) || isSensitiveHeader(lower, nil) {
			continue
		}
		names = append(names, lower)
	}
	sort.Strings(names)
	for _, lower := range names {
		var vals []string
		for name, v := range req.Header {
			if strings.ToLower(name) == lower {
				vals = append(vals, v...)
			}
		}
		sort.Strings(vals)
		b.WriteString(lower)
		b.WriteByte(':')
		b.WriteString(strings.Join(vals, "\x00"))
		b.WriteByte('\n')
	}
	b.WriteString(bodyHash(body))
	sum := sha256.Sum256([]byte(b.String()))
	return "sha256:" + hex.EncodeToString(sum[:])
}

func isSkippedHeader(lower string) bool {
	switch lower {
	case "content-length", "connection", "transfer-encoding", "keep-alive", "proxy-connection", "te", "upgrade", "host", "date":
		return true
	default:
		return false
	}
}

func isSensitiveHeader(lower string, extra []string) bool {
	for _, name := range extra {
		if strings.EqualFold(strings.TrimSpace(name), lower) {
			return true
		}
	}
	for _, needle := range []string{
		"authorization", "proxy-authorization", "cookie", "set-cookie",
		"token", "api-key", "apikey", "secret", "password", "passwd",
		"credential", "session-id", "x-csrf", "x-xsrf", "signature",
	} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

func isSensitiveQuery(key string, extra []string) bool {
	lower := strings.ToLower(key)
	for _, name := range extra {
		if strings.EqualFold(strings.TrimSpace(name), lower) {
			return true
		}
	}
	for _, needle := range []string{
		"token", "secret", "password", "passwd", "api_key", "apikey", "key",
		"auth", "signature", "sig", "credential", "session", "code", "cookie",
	} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

func redactValue(value string, secrets []string) string {
	out := value
	for _, secret := range secrets {
		if secret == "" {
			continue
		}
		if strings.Contains(out, secret) {
			out = strings.ReplaceAll(out, secret, Redacted)
		}
	}
	return out
}

// redactedURL 返回去除 userinfo、敏感查询参数值与显式秘密的 URL 字符串。
func (m *Manager) redactedURL(u *url.URL) string {
	if u == nil {
		return ""
	}
	copyURL := *u
	copyURL.User = nil
	copyURL.Fragment = ""
	if u.RawQuery != "" {
		q := u.Query()
		keys := make([]string, 0, len(q))
		for k := range q {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if isSensitiveQuery(k, m.opts.RedactQuery) {
				q[k] = []string{Redacted}
				continue
			}
			vals := q[k]
			for i := range vals {
				vals[i] = redactValue(vals[i], m.opts.RedactValues)
			}
			q[k] = vals
		}
		copyURL.RawQuery = q.Encode()
	}
	return redactValue(copyURL.String(), m.opts.RedactValues)
}

func (m *Manager) redactHeaderValues(values []string) []string {
	out := make([]string, len(values))
	for i, v := range values {
		out[i] = redactValue(v, m.opts.RedactValues)
	}
	return out
}

func (m *Manager) storedHeaders(h http.Header) map[string][]string {
	out := make(map[string][]string, len(h))
	for name, vals := range h {
		lower := strings.ToLower(name)
		if isSkippedHeader(lower) {
			continue
		}
		canonical := http.CanonicalHeaderKey(name)
		if isSensitiveHeader(lower, m.opts.RedactHeaders) {
			redacted := make([]string, len(vals))
			for i := range redacted {
				redacted[i] = Redacted
			}
			out[canonical] = redacted
			continue
		}
		out[canonical] = m.redactHeaderValues(vals)
	}
	return out
}

func (m *Manager) storedBody(contentType string, body []byte) []byte {
	looksJSON := strings.Contains(strings.ToLower(contentType), "json") || looksLikeJSON(body)
	if looksJSON {
		var value any
		if err := jsonx.Unmarshal(body, &value); err == nil {
			if newValue, changed := redactJSONNode(value, m.opts.RedactValues); changed {
				if raw, err := jsonx.Marshal(newValue); err == nil {
					return raw
				}
			}
			// 解析成功但显式秘密以转义/数字等非字符串形态出现时，尝试原始字节替换，
			// 仅在仍保持合法 JSON 时采用。
			replaced := redactRawBody(body, m.opts.RedactValues)
			if !bytes.Equal(replaced, body) {
				var check any
				if jsonx.Unmarshal(replaced, &check) == nil {
					return replaced
				}
			}
			return body
		}
	}
	// 非 JSON 或畸形 JSON：按原始字节与 JSON 转义形态替换显式秘密。
	return redactRawBody(body, m.opts.RedactValues)
}

func looksLikeJSON(body []byte) bool {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return false
	}
	return trimmed[0] == '{' || trimmed[0] == '['
}

func rawSecretVariants(secrets []string) []string {
	seen := make(map[string]struct{}, len(secrets)*2)
	add := func(value string) {
		if value == "" {
			return
		}
		if _, ok := seen[value]; ok {
			return
		}
		seen[value] = struct{}{}
	}
	for _, secret := range secrets {
		add(secret)
		encoded, err := jsonx.Marshal(secret)
		if err != nil || len(encoded) < 2 || encoded[0] != '"' || encoded[len(encoded)-1] != '"' {
			continue
		}
		escaped := string(encoded[1 : len(encoded)-1])
		add(escaped)
		if strings.Contains(escaped, "/") {
			add(strings.ReplaceAll(escaped, "/", `\/`))
		}
	}
	out := make([]string, 0, len(seen))
	for value := range seen {
		out = append(out, value)
	}
	sort.Slice(out, func(i, j int) bool {
		if len(out[i]) != len(out[j]) {
			return len(out[i]) > len(out[j])
		}
		return out[i] < out[j]
	})
	return out
}

func redactRawBody(body []byte, secrets []string) []byte {
	variants := rawSecretVariants(secrets)
	if len(variants) == 0 || len(body) == 0 {
		return body
	}
	out := body
	for _, variant := range variants {
		if !bytes.Contains(out, []byte(variant)) {
			continue
		}
		out = bytes.ReplaceAll(out, []byte(variant), []byte(Redacted))
	}
	return out
}

func redactJSONSecrets(body []byte, secrets []string) ([]byte, bool) {
	var value any
	if err := jsonx.Unmarshal(body, &value); err != nil {
		return nil, false
	}
	redacted, changed := redactJSONNode(value, secrets)
	if !changed {
		return nil, false
	}
	raw, err := jsonx.Marshal(redacted)
	if err != nil {
		return nil, false
	}
	return raw, true
}

func redactJSONNode(value any, secrets []string) (any, bool) {
	switch v := value.(type) {
	case map[string]any:
		changed := false
		for key, item := range v {
			if isSensitiveJSONKey(key) {
				switch item.(type) {
				case map[string]any, []any:
					newItem, childChanged := redactJSONNode(item, secrets)
					if childChanged {
						v[key] = newItem
						changed = true
					}
				default:
					v[key] = Redacted
					changed = true
				}
				continue
			}
			newItem, childChanged := redactJSONNode(item, secrets)
			if childChanged {
				v[key] = newItem
				changed = true
			}
		}
		return v, changed
	case []any:
		changed := false
		for i, item := range v {
			newItem, childChanged := redactJSONNode(item, secrets)
			if childChanged {
				v[i] = newItem
				changed = true
			}
		}
		return v, changed
	case string:
		redacted := redactValue(v, secrets)
		if redacted != v {
			return redacted, true
		}
		return v, false
	default:
		return value, false
	}
}

func redactJSONValue(value any, secrets []string) bool {
	_, changed := redactJSONNode(value, secrets)
	return changed
}

func isSensitiveJSONKey(key string) bool {
	lower := strings.ToLower(strings.TrimSpace(key))
	if lower == "token" || strings.HasSuffix(lower, "_token") || strings.HasSuffix(lower, "-token") || strings.HasPrefix(lower, "token_") {
		return true
	}
	for _, needle := range []string{
		"password", "passwd", "secret", "api_key", "apikey",
		"authorization", "cookie", "credential", "private_key", "access_key",
	} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

func parseStatus(status int) string {
	text := http.StatusText(status)
	if text == "" {
		return strconv.Itoa(status)
	}
	return strconv.Itoa(status) + " " + text
}

func cloneHeaderMap(in map[string][]string) http.Header {
	out := make(http.Header, len(in))
	for k, vals := range in {
		out[k] = append([]string(nil), vals...)
	}
	return out
}
