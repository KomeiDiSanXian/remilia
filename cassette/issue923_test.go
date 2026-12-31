package cassette

// 回归 #923：磁带加载错误缓存、查询指纹分隔符碰撞以及 ModeOff/ModeReject 对请求体的处理。

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

type trackingRequestBody struct {
	data      []byte
	pos       int
	reads     atomic.Int32
	bytesRead atomic.Int64
}

func (b *trackingRequestBody) Read(p []byte) (int, error) {
	b.reads.Add(1)
	if b.pos >= len(b.data) {
		return 0, io.EOF
	}
	n := copy(p, b.data[b.pos:])
	b.pos += n
	b.bytesRead.Add(int64(n))
	return n, nil
}

func (b *trackingRequestBody) Close() error { return nil }

type forbiddenReadBody struct {
	reads atomic.Int32
}

func (b *forbiddenReadBody) Read([]byte) (int, error) {
	b.reads.Add(1)
	return 0, errors.New("request body must not be read")
}

func (b *forbiddenReadBody) Close() error { return nil }

func newRequestWithBody923(t *testing.T, method, rawURL string, body io.ReadCloser, contentLength int64) *http.Request {
	t.Helper()
	req, err := http.NewRequest(method, rawURL, nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Body = body
	req.ContentLength = contentLength
	return req
}

func recordValidCassette923(t *testing.T, dir, service, reqURL, body string) []byte {
	t.Helper()
	base := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode:    http.StatusOK,
			Header:        make(http.Header),
			Body:          io.NopCloser(strings.NewReader(body)),
			ContentLength: int64(len(body)),
			Request:       req,
		}, nil
	})
	rec, err := New(Options{Dir: dir, Mode: ModeRecord, Base: base})
	if err != nil {
		t.Fatalf("New record: %v", err)
	}
	t.Cleanup(func() { _ = rec.Close() })
	resp, err := rec.Client(service).Do(mustRequest(t, http.MethodGet, reqURL, "", nil))
	if err != nil {
		t.Fatalf("record Do: %v", err)
	}
	if got := readBody(t, resp); got != body {
		t.Fatalf("record body = %q, want %q", got, body)
	}
	if err := rec.Close(); err != nil {
		t.Fatalf("Close record: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, service+".json"))
	if err != nil {
		t.Fatalf("ReadFile cassette: %v", err)
	}
	return raw
}

func TestCorruptCassetteErrorPersistsUntilFixed923(t *testing.T) {
	dir := t.TempDir()
	const (
		service = "svc"
		reqURL  = "https://api.example.test/v1/items?x=1"
		body    = `{"ok":true}`
	)
	valid := recordValidCassette923(t, dir, service, reqURL, body)
	cassettePath := filepath.Join(dir, service+".json")
	corrupt := []byte(`{"schema":"remilia.cassette/v1","entries":[`)
	if err := os.WriteFile(cassettePath, corrupt, 0o600); err != nil {
		t.Fatalf("WriteFile corrupt: %v", err)
	}

	reject := &rejectingTransport{}
	replay, err := New(Options{Dir: dir, Mode: ModeReplay, Base: reject})
	if err != nil {
		t.Fatalf("New replay: %v", err)
	}
	t.Cleanup(func() { _ = replay.Close() })
	client := replay.Client(service)

	assertCorrupt := func(t *testing.T, err error, label string) {
		t.Helper()
		if !errors.Is(err, ErrCorrupt) {
			t.Fatalf("%s err = %v, want ErrCorrupt", label, err)
		}
		if errors.Is(err, ErrCacheMiss) {
			t.Fatalf("%s err = %v, must not be ErrCacheMiss", label, err)
		}
		var corruptErr *CorruptError
		if !errors.As(err, &corruptErr) {
			t.Fatalf("%s err = %T, want *CorruptError", label, err)
		}
		if corruptErr.Path != cassettePath {
			t.Fatalf("%s corrupt path = %q, want %q", label, corruptErr.Path, cassettePath)
		}
	}

	first := func() error {
		_, err := client.Do(mustRequest(t, http.MethodGet, reqURL, "", nil))
		return err
	}()
	assertCorrupt(t, first, "first")
	second := func() error {
		_, err := client.Do(mustRequest(t, http.MethodGet, reqURL, "", nil))
		return err
	}()
	assertCorrupt(t, second, "second")
	if first.Error() != second.Error() {
		t.Fatalf("corrupt errors not deterministic:\nfirst:  %v\nsecond: %v", first, second)
	}
	if reject.calls.Load() != 0 {
		t.Fatalf("corrupt replay contacted network: %d", reject.calls.Load())
	}
	if stats := replay.Stats(); stats.Misses != 0 || stats.Replayed != 0 {
		t.Fatalf("corrupt replay stats = %+v, want no miss/replay", stats)
	}

	const workers = 8
	requests := make([]*http.Request, workers)
	for i := range requests {
		requests[i] = mustRequest(t, http.MethodGet, reqURL, "", nil)
	}
	start := make(chan struct{})
	errCh := make(chan error, workers)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Go(func() {
			<-start
			_, err := client.Do(requests[i])
			if err == nil {
				err = errors.New("unexpected nil error")
			}
			errCh <- err
		})
	}
	close(start)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		assertCorrupt(t, err, "concurrent")
	}
	if reject.calls.Load() != 0 {
		t.Fatalf("concurrent corrupt replay contacted network: %d", reject.calls.Load())
	}

	// 修复文件后无需重启 Manager 即可恢复加载与回放。
	if err := os.WriteFile(cassettePath, valid, 0o600); err != nil {
		t.Fatalf("WriteFile valid: %v", err)
	}
	resp, err := client.Do(mustRequest(t, http.MethodGet, reqURL, "", nil))
	if err != nil {
		t.Fatalf("replay after fix: %v", err)
	}
	if got := readBody(t, resp); got != body {
		t.Fatalf("replay after fix body = %q, want %q", got, body)
	}
	if reject.calls.Load() != 0 {
		t.Fatalf("recovered replay contacted network: %d", reject.calls.Load())
	}
	if stats := replay.Stats(); stats.Replayed != 1 || stats.Misses != 0 {
		t.Fatalf("recovered replay stats = %+v, want replayed=1 misses=0", stats)
	}
}

func TestUnreadableCassettePathReturnsCorruptErrorUntilFixed923(t *testing.T) {
	dir := t.TempDir()
	const (
		service = "svc"
		reqURL  = "https://api.example.test/v1/items?x=1"
		body    = "recovered"
	)
	validDir := t.TempDir()
	valid := recordValidCassette923(t, validDir, service, reqURL, body)
	cassettePath := filepath.Join(dir, service+".json")
	if err := os.Mkdir(cassettePath, 0o700); err != nil {
		t.Fatalf("Mkdir cassette path: %v", err)
	}
	replay, err := New(Options{Dir: dir, Mode: ModeReplay, Base: &rejectingTransport{}})
	if err != nil {
		t.Fatalf("New replay: %v", err)
	}
	t.Cleanup(func() { _ = replay.Close() })
	client := replay.Client(service)
	for attempt := 1; attempt <= 2; attempt++ {
		_, err := client.Do(mustRequest(t, http.MethodGet, reqURL, "", nil))
		if !errors.Is(err, ErrCorrupt) {
			t.Fatalf("attempt %d err = %v, want ErrCorrupt", attempt, err)
		}
	}
	if err := os.Remove(cassettePath); err != nil {
		t.Fatalf("Remove unreadable path: %v", err)
	}
	if err := os.WriteFile(cassettePath, valid, 0o600); err != nil {
		t.Fatalf("WriteFile valid: %v", err)
	}
	resp, err := client.Do(mustRequest(t, http.MethodGet, reqURL, "", nil))
	if err != nil {
		t.Fatalf("replay after replacing unreadable path: %v", err)
	}
	if got := readBody(t, resp); got != body {
		t.Fatalf("replay after fix body = %q, want %q", got, body)
	}
}

func TestMissingCassetteFileRemainsCacheMiss923(t *testing.T) {
	dir := t.TempDir()
	replay, err := New(Options{Dir: dir, Mode: ModeReplay, Base: &rejectingTransport{}})
	if err != nil {
		t.Fatalf("New replay: %v", err)
	}
	t.Cleanup(func() { _ = replay.Close() })
	client := replay.Client("missing")
	for attempt := 1; attempt <= 2; attempt++ {
		_, err := client.Do(mustRequest(t, http.MethodGet, "https://api.example.test/v1/items", "", nil))
		if !errors.Is(err, ErrCacheMiss) {
			t.Fatalf("attempt %d err = %v, want ErrCacheMiss", attempt, err)
		}
		if errors.Is(err, ErrCorrupt) {
			t.Fatalf("attempt %d err = %v, missing cassette must not be corrupt", attempt, err)
		}
	}
}

func TestQueryFingerprintAvoidsSeparatorCollisions923(t *testing.T) {
	const baseURL = "https://api.example.test/v1/search"
	fingerprint := func(query string) string {
		req := mustRequest(t, http.MethodGet, baseURL+"?"+query, "", nil)
		return requestFingerprint(req, nil)
	}

	same := []struct {
		name string
		a    string
		b    string
	}{
		{name: "key order", a: "a=1&b=2", b: "b=2&a=1"},
		{name: "repeated value order", a: "a=1&a=2", b: "a=2&a=1"},
		{name: "encoded equals in value is semantic equals", a: "a=b%3Dc", b: "a=b=c"},
		{name: "plus and percent-encoded space", a: "a=hello+world", b: "a=hello%20world"},
		{name: "sensitive query value rotation", a: "token=one&keep=a", b: "token=two&keep=a"},
		{name: "empty values", a: "a&b", b: "b=&a="},
	}
	for _, tc := range same {
		t.Run("same/"+tc.name, func(t *testing.T) {
			if gotA, gotB := fingerprint(tc.a), fingerprint(tc.b); gotA != gotB {
				t.Fatalf("fingerprints differ for semantically equal queries:\n%q -> %s\n%q -> %s", tc.a, gotA, tc.b, gotB)
			}
		})
	}

	different := []struct {
		name string
		a    string
		b    string
	}{
		{name: "encoded ampersand versus separator", a: "a=b%26c=d", b: "a=b&c=d"},
		{name: "key containing equals versus value containing equals", a: "a%3Db=c", b: "a=b%3Dc"},
		{name: "repeated empty value count", a: "a=&a=", b: "a="},
		{name: "different non-sensitive value", a: "a=1", b: "a=2"},
		{name: "different empty key", a: "=v", b: "%3D=v"},
		{name: "newline inside value", a: "a=x%0Ab", b: "a=x%0Bb"},
	}
	for _, tc := range different {
		t.Run("different/"+tc.name, func(t *testing.T) {
			if gotA, gotB := fingerprint(tc.a), fingerprint(tc.b); gotA == gotB {
				t.Fatalf("fingerprint collision for semantically different queries %q and %q: %s", tc.a, tc.b, gotA)
			}
		})
	}
}

func TestEncodedSeparatorQueryReplayMatchesExactSemantics923(t *testing.T) {
	const (
		service  = "http"
		endpoint = "https://api.example.test/v1/search"
	)
	cases := []struct {
		name            string
		recordQuery     string
		replayHitQuery  string
		replayMissQuery string
	}{
		{
			name:            "encoded ampersand does not replay raw separator",
			recordQuery:     "a=b%26c=d",
			replayHitQuery:  "a=b%26c=d",
			replayMissQuery: "a=b&c=d",
		},
		{
			name:            "raw separator does not replay encoded ampersand",
			recordQuery:     "a=b&c=d",
			replayHitQuery:  "a=b&c=d",
			replayMissQuery: "a=b%26c=d",
		},
		{
			name:            "equivalent query order matches",
			recordQuery:     "b=2&a=1",
			replayHitQuery:  "a=1&b=2",
			replayMissQuery: "a=1&b=3",
		},
		{
			name:            "equivalent repeated values match",
			recordQuery:     "a=1&a=2",
			replayHitQuery:  "a=2&a=1",
			replayMissQuery: "a=1",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			recordedBody := "recorded:" + tc.recordQuery
			base := roundTripFunc(func(req *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode:    http.StatusOK,
					Header:        make(http.Header),
					Body:          io.NopCloser(strings.NewReader(recordedBody)),
					ContentLength: int64(len(recordedBody)),
					Request:       req,
				}, nil
			})
			rec, err := New(Options{Dir: dir, Mode: ModeRecord, Base: base})
			if err != nil {
				t.Fatalf("New record: %v", err)
			}
			t.Cleanup(func() { _ = rec.Close() })
			resp, err := rec.Client(service).Do(mustRequest(t, http.MethodGet, endpoint+"?"+tc.recordQuery, "", nil))
			if err != nil {
				t.Fatalf("record Do: %v", err)
			}
			if got := readBody(t, resp); got != recordedBody {
				t.Fatalf("record body = %q, want %q", got, recordedBody)
			}
			if err := rec.Close(); err != nil {
				t.Fatalf("Close record: %v", err)
			}

			reject := &rejectingTransport{}
			hit, err := New(Options{Dir: dir, Mode: ModeReplay, Base: reject})
			if err != nil {
				t.Fatalf("New replay hit: %v", err)
			}
			t.Cleanup(func() { _ = hit.Close() })
			resp, err = hit.Client(service).Do(mustRequest(t, http.MethodGet, endpoint+"?"+tc.replayHitQuery, "", nil))
			if err != nil {
				t.Fatalf("replay hit Do: %v", err)
			}
			if got := readBody(t, resp); got != recordedBody {
				t.Fatalf("replay hit body = %q, want %q", got, recordedBody)
			}
			if reject.calls.Load() != 0 {
				t.Fatalf("replay hit contacted network: %d", reject.calls.Load())
			}
			if stats := hit.Stats(); stats.Replayed != 1 || stats.Misses != 0 {
				t.Fatalf("replay hit stats = %+v, want replayed=1 misses=0", stats)
			}

			miss, err := New(Options{Dir: dir, Mode: ModeReplay, Base: reject})
			if err != nil {
				t.Fatalf("New replay miss: %v", err)
			}
			t.Cleanup(func() { _ = miss.Close() })
			_, err = miss.Client(service).Do(mustRequest(t, http.MethodGet, endpoint+"?"+tc.replayMissQuery, "", nil))
			if !errors.Is(err, ErrCacheMiss) {
				t.Fatalf("replay miss err = %v, want ErrCacheMiss", err)
			}
			if reject.calls.Load() != 0 {
				t.Fatalf("replay miss contacted network: %d", reject.calls.Load())
			}
			if stats := miss.Stats(); stats.Misses != 1 || stats.Replayed != 0 {
				t.Fatalf("replay miss stats = %+v, want misses=1 replayed=0", stats)
			}
		})
	}
}

func TestModeOffPassesStreamingOversizedBodies923(t *testing.T) {
	for _, tc := range []struct {
		name string
		size int
	}{
		{name: "body exactly limit", size: 16},
		{name: "body exceeds limit", size: 2048},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload := bytes.Repeat([]byte("0123456789abcdef"), (tc.size+15)/16)[:tc.size]
			stream := &trackingRequestBody{data: payload}
			responsePayload := bytes.Repeat([]byte("R"), 512)
			var (
				baseCalls       atomic.Int32
				bodyReadAtEntry atomic.Int32
				received        []byte
			)
			base := roundTripFunc(func(req *http.Request) (*http.Response, error) {
				baseCalls.Add(1)
				bodyReadAtEntry.Store(stream.reads.Load())
				raw, err := io.ReadAll(req.Body)
				if err != nil {
					return nil, err
				}
				received = raw
				return &http.Response{
					StatusCode:    http.StatusOK,
					Header:        make(http.Header),
					Body:          io.NopCloser(bytes.NewReader(responsePayload)),
					ContentLength: int64(len(responsePayload)),
					Request:       req,
				}, nil
			})
			mgr, err := New(Options{Mode: ModeOff, MaxRequestBytes: 16, MaxResponseBytes: 8, Base: base})
			if err != nil {
				t.Fatalf("New mode off: %v", err)
			}
			t.Cleanup(func() { _ = mgr.Close() })
			req := newRequestWithBody923(t, http.MethodPost, "https://api.example.test/v1/upload?token=off", stream, int64(len(payload)))
			resp, err := mgr.Transport("svc").RoundTrip(req)
			if err != nil {
				t.Fatalf("RoundTrip: %v", err)
			}
			defer resp.Body.Close()
			gotResp, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatalf("ReadAll response: %v", err)
			}
			if baseCalls.Load() != 1 {
				t.Fatalf("base calls = %d, want 1", baseCalls.Load())
			}
			if got := bodyReadAtEntry.Load(); got != 0 {
				t.Fatalf("cassette read request body %d time(s) before base transport", got)
			}
			if !bytes.Equal(received, payload) {
				t.Fatalf("base received %d bytes, want %d unchanged", len(received), len(payload))
			}
			if !bytes.Equal(gotResp, responsePayload) {
				t.Fatalf("ModeOff response mutated: got %d bytes, want %d", len(gotResp), len(responsePayload))
			}
			if got := stream.bytesRead.Load(); got != int64(len(payload)) {
				t.Fatalf("stream bytes read = %d, want %d", got, len(payload))
			}
		})
	}
}

func TestModeOffPreservesBaseErrorsWithoutReadingBody923(t *testing.T) {
	baseErr := errors.New("base transport sentinel")
	body := &forbiddenReadBody{}
	var baseCalls atomic.Int32
	base := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		baseCalls.Add(1)
		return nil, &url.Error{Op: http.MethodPost, URL: req.URL.String(), Err: baseErr}
	})
	mgr, err := New(Options{Mode: ModeOff, MaxRequestBytes: 4, Base: base})
	if err != nil {
		t.Fatalf("New mode off: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	req := newRequestWithBody923(t, http.MethodPost, "https://api.example.test/v1/upload?token=off-secret", body, 1024)
	_, err = mgr.Transport("svc").RoundTrip(req)
	if !errors.Is(err, baseErr) {
		t.Fatalf("err = %v, want base error preserved", err)
	}
	if errors.Is(err, ErrRequestTooLarge) {
		t.Fatalf("err = %v, ModeOff must not enforce MaxRequestBytes", err)
	}
	if baseCalls.Load() != 1 {
		t.Fatalf("base calls = %d, want 1", baseCalls.Load())
	}
	if body.reads.Load() != 0 {
		t.Fatalf("ModeOff read request body %d time(s)", body.reads.Load())
	}
	if strings.Contains(err.Error(), "off-secret") {
		t.Fatalf("ModeOff base error leaked query secret: %v", err)
	}
}

func TestModeOffForwardsRequestContext923(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var gotCtx context.Context
	base := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		gotCtx = req.Context()
		return nil, req.Context().Err()
	})
	mgr, err := New(Options{Mode: ModeOff, Base: base})
	if err != nil {
		t.Fatalf("New mode off: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	req := mustRequest(t, http.MethodGet, "https://api.example.test/v1/ping", "", nil).WithContext(ctx)
	_, err = mgr.Transport("svc").RoundTrip(req)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled preserved", err)
	}
	if gotCtx != ctx {
		t.Fatalf("base context = %v, want original request context", gotCtx)
	}
}

func TestModeRejectRejectsWithoutReadingBody923(t *testing.T) {
	base := &rejectingTransport{}
	mgr, err := New(Options{Mode: ModeReject, MaxRequestBytes: 4, Base: base})
	if err != nil {
		t.Fatalf("New reject: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	for attempt := 1; attempt <= 2; attempt++ {
		body := &forbiddenReadBody{}
		req := newRequestWithBody923(t, http.MethodPost, "https://api.example.test/v1/upload?token=reject-secret", body, 4096)
		_, err := mgr.Transport("svc").RoundTrip(req)
		if !errors.Is(err, ErrUnrecorded) {
			t.Fatalf("attempt %d err = %v, want ErrUnrecorded", attempt, err)
		}
		if body.reads.Load() != 0 {
			t.Fatalf("attempt %d ModeReject read request body %d time(s)", attempt, body.reads.Load())
		}
		if !strings.Contains(err.Error(), "token=REDACTED") {
			t.Fatalf("attempt %d error URL not redacted: %v", attempt, err)
		}
		if strings.Contains(err.Error(), "reject-secret") {
			t.Fatalf("attempt %d error leaked query secret: %v", attempt, err)
		}
	}
	if base.calls.Load() != 0 {
		t.Fatalf("ModeReject contacted base transport %d time(s)", base.calls.Load())
	}
	stats := mgr.Stats()
	if stats.Unrecorded != 2 || len(stats.UnrecordedCalls) != 2 {
		t.Fatalf("stats = %+v, want 2 unrecorded calls", stats)
	}
	for _, call := range stats.UnrecordedCalls {
		if strings.Contains(call, "reject-secret") {
			t.Fatalf("unrecorded call leaked query secret: %q", call)
		}
	}
}
