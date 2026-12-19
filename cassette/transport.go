package cassette

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
)

type transport struct {
	manager *Manager
	service string
}

func (t *transport) RoundTrip(req *http.Request) (resp *http.Response, err error) {
	if req == nil || req.URL == nil {
		return nil, errors.New("cassette: request and URL are required")
	}
	m := t.manager
	if m == nil {
		return nil, errors.New("cassette: manager is nil")
	}
	defer func() {
		if err != nil {
			// net/http.Client 会把 req.URL 原样拼进 *url.Error；失败前把 URL 的
			// userinfo/敏感查询参数替换为 REDACTED，避免秘密进入日志/报告。
			m.redactRequestURL(req)
		}
	}()
	m.mu.Lock()
	closed := m.closed
	m.mu.Unlock()
	if closed {
		return nil, ErrClosed
	}
	body, readErr := readRequestBody(req, m.opts.MaxRequestBytes)
	if readErr != nil {
		return nil, readErr
	}
	method := strings.ToUpper(req.Method)
	redactedURL := m.redactedURL(req.URL)
	if m.opts.Mode == ModeOff {
		resp, err = m.opts.Base.RoundTrip(cloneRequestWithBody(req, body))
		if err != nil {
			return nil, sanitizeRoundTripError(err)
		}
		return resp, nil
	}
	if m.opts.Mode == ModeReject {
		m.recordCall("unrecorded", t.service, method, redactedURL)
		return nil, &UnrecordedError{Service: t.service, Method: method, URL: redactedURL}
	}
	fp := m.requestFingerprint(req, body)
	if _, loadErr := m.ensureLoaded(t.service); loadErr != nil {
		return nil, loadErr
	}
	switch m.opts.Mode {
	case ModeRecord:
		return t.recordLive(req, body, fp, method, redactedURL, m.opts.Base)
	case ModeReplay:
		return t.replay(req, body, fp, method, redactedURL)
	default:
		return nil, fmt.Errorf("cassette: unsupported mode %q", m.opts.Mode)
	}
}

// redactRequestURL 把请求 URL 重写为脱敏形式（仅用于失败路径，防止
// http.Client 生成的 url.Error 携带查询 token 或 userinfo）。
func (m *Manager) redactRequestURL(req *http.Request) {
	if req == nil || req.URL == nil {
		return
	}
	u := *req.URL
	u.User = nil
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
		u.RawQuery = q.Encode()
	}
	req.URL = &u
}

func (t *transport) replay(req *http.Request, body []byte, fp, method, redactedURL string) (*http.Response, error) {
	m := t.manager
	entry, found, similar, err := m.lookupEntry(t.service, fp, method, redactedURL)
	if err != nil {
		return nil, err
	}
	if !found {
		if legacy := legacyRequestFingerprint(req, body); legacy != fp {
			legacyEntry, legacyFound, legacySimilar, legacyErr := m.lookupEntry(t.service, legacy, method, redactedURL)
			if legacyErr != nil {
				return nil, legacyErr
			}
			if legacyFound {
				entry, found, similar = legacyEntry, true, legacySimilar
			}
		}
	}
	if found {
		resp, err := m.responseFromEntry(req, t.service, entry)
		if err != nil {
			return nil, err
		}
		m.recordCall("replayed", t.service, method, redactedURL)
		return resp, nil
	}
	m.recordCall("miss", t.service, method, redactedURL)
	switch m.opts.MissPolicy {
	case MissFail:
		return nil, &MissError{
			Service:      t.service,
			Method:       method,
			URL:          redactedURL,
			Fingerprint:  fp,
			CassettePath: m.pathFor(t.service),
			Similar:      similar,
		}
	case MissRecord:
		return t.recordLive(req, body, fp, method, redactedURL, m.opts.Base)
	case MissPassthrough:
		resp, err := m.opts.Base.RoundTrip(cloneRequestWithBody(req, body))
		if err != nil {
			return nil, sanitizeRoundTripError(err)
		}
		m.recordCall("passthrough", t.service, method, redactedURL)
		return resp, nil
	case MissFallback:
		fallback := m.opts.Fallback
		if fallback == nil {
			fallback = m.opts.Base
		}
		resp, err := fallback.RoundTrip(cloneRequestWithBody(req, body))
		if err != nil {
			return nil, sanitizeRoundTripError(err)
		}
		m.recordCall("fallback", t.service, method, redactedURL)
		return resp, nil
	default:
		return nil, fmt.Errorf("cassette: unsupported miss policy %q", m.opts.MissPolicy)
	}
}

func (t *transport) recordLive(req *http.Request, body []byte, fp, method, redactedURL string, base http.RoundTripper) (*http.Response, error) {
	m := t.manager
	if _, err := m.ensureLoaded(t.service); err != nil {
		return nil, err
	}
	if base == nil {
		base = m.opts.Base
	}
	resp, err := base.RoundTrip(cloneRequestWithBody(req, body))
	if err != nil {
		return nil, sanitizeRoundTripError(err)
	}
	raw, err := readResponseBody(resp.Body, m.opts.MaxResponseBytes)
	if resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		if _, ok := errors.AsType[*SizeError](err); ok {
			return nil, &SizeError{Kind: "response", Limit: m.opts.MaxResponseBytes, Got: int64(len(raw)), Path: m.pathFor(t.service)}
		}
		return nil, fmt.Errorf("cassette: read response body: %w", err)
	}
	// 调用方拿到原始响应；磁带保存脱敏副本。
	resp.Body = io.NopCloser(bytes.NewReader(raw))
	resp.ContentLength = int64(len(raw))

	storedBody := m.storedBody(resp.Header.Get("Content-Type"), raw)
	encoded, encoding := encodeStoredBody(storedBody)
	entry := Entry{
		Request: RecordedRequest{
			Method:      method,
			URL:         redactedURL,
			Headers:     m.storedHeaders(req.Header),
			BodySHA256:  bodyHash(body),
			Fingerprint: fp,
		},
		Response: RecordedResponse{
			Status:       resp.StatusCode,
			Headers:      m.storedHeaders(resp.Header),
			Body:         encoded,
			BodyEncoding: encoding,
			BodySHA256:   bodyHash(storedBody),
			BodyBytes:    len(storedBody),
		},
	}
	if err := m.appendEntry(t.service, entry); err != nil {
		return nil, err
	}
	return resp, nil
}

func readResponseBody(body io.ReadCloser, limit int64) ([]byte, error) {
	if body == nil {
		return nil, nil
	}
	raw, err := io.ReadAll(io.LimitReader(body, limit+1))
	if err != nil {
		return raw, err
	}
	if int64(len(raw)) > limit {
		return raw, &SizeError{Kind: "response", Limit: limit, Got: int64(len(raw))}
	}
	return raw, nil
}

func readRequestBody(req *http.Request, limit int64) ([]byte, error) {
	if req.Body == nil {
		return nil, nil
	}
	raw, err := io.ReadAll(io.LimitReader(req.Body, limit+1))
	if err != nil {
		return nil, fmt.Errorf("cassette: read request body: %w", err)
	}
	if int64(len(raw)) > limit {
		return nil, &SizeError{Kind: "request", Limit: limit, Got: int64(len(raw))}
	}
	return raw, nil
}

func cloneRequestWithBody(req *http.Request, body []byte) *http.Request {
	out := req.Clone(req.Context())
	if req.Body == nil {
		out.Body = nil
		out.ContentLength = 0
		return out
	}
	out.Body = io.NopCloser(bytes.NewReader(body))
	out.ContentLength = int64(len(body))
	out.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(body)), nil
	}
	return out
}

func sanitizeRoundTripError(err error) error {
	if err == nil {
		return nil
	}
	// url.Error 会包含完整 URL（可能带查询 token）；只保留底层错误。
	if urlErr, ok := errors.AsType[*url.Error](err); ok {
		err = urlErr.Err
	}
	return fmt.Errorf("cassette: live request failed: %w", err)
}

func (m *Manager) lookupEntry(service, fp, method, redactedURL string) (Entry, bool, int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return Entry{}, false, 0, ErrClosed
	}
	sc, err := m.serviceLocked(service)
	if err != nil {
		return Entry{}, false, 0, err
	}
	if sc.index == nil {
		sc.index = make(map[string][]int)
		for i, entry := range sc.entries {
			sc.index[entry.Request.Fingerprint] = append(sc.index[entry.Request.Fingerprint], i)
		}
	}
	if sc.cursors == nil {
		sc.cursors = make(map[string]int)
	}
	similar := 0
	for _, entry := range sc.entries {
		if entry.Request.Method == method && entry.Request.URL == redactedURL {
			similar++
		}
	}
	list := sc.index[fp]
	next := sc.cursors[fp]
	if next < len(list) {
		sc.cursors[fp] = next + 1
		return sc.entries[list[next]], true, similar, nil
	}
	return Entry{}, false, similar, nil
}

func (m *Manager) appendEntry(service string, entry Entry) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return ErrClosed
	}
	sc, err := m.serviceLocked(service)
	if err != nil {
		return err
	}
	if len(sc.entries) >= m.opts.MaxEntries {
		return &SizeError{Kind: "cassette entries", Limit: int64(m.opts.MaxEntries), Got: int64(len(sc.entries) + 1), Path: m.pathFor(service)}
	}
	sc.entries = append(sc.entries, entry)
	if sc.index == nil {
		sc.index = make(map[string][]int)
	}
	sc.index[entry.Request.Fingerprint] = append(sc.index[entry.Request.Fingerprint], len(sc.entries)-1)
	sc.dirty = true
	m.stats.Recorded++
	m.addServiceLocked(service)
	return nil
}

func (m *Manager) responseFromEntry(req *http.Request, service string, entry Entry) (*http.Response, error) {
	body, err := decodeStoredBody(entry.Response)
	if err != nil {
		return nil, &CorruptError{Path: m.pathFor(service), Reason: err.Error()}
	}
	if int64(len(body)) > m.opts.MaxResponseBytes {
		return nil, &SizeError{Kind: "response", Limit: m.opts.MaxResponseBytes, Got: int64(len(body)), Path: m.pathFor(service)}
	}
	if bodyHash(body) != entry.Response.BodySHA256 {
		return nil, &CorruptError{Path: m.pathFor(service), Reason: "response body_sha256 mismatch"}
	}
	header := cloneHeaderMap(entry.Response.Headers)
	// 脱敏后的 body 长度可能变化；删除旧的 Content-Length，由 ContentLength 字段表达。
	header.Del("Content-Length")
	resp := &http.Response{
		Status:        parseStatus(entry.Response.Status),
		StatusCode:    entry.Response.Status,
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		Header:        header,
		Body:          io.NopCloser(bytes.NewReader(body)),
		ContentLength: int64(len(body)),
		Request:       req,
	}
	return resp, nil
}
