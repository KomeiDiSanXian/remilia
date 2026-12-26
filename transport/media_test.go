package transport

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

type mediaHTTPRoundTripFunc func(*http.Request) (*http.Response, error)

func (f mediaHTTPRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

type waitMediaBody struct {
	ctx     context.Context
	started chan struct{}
	once    atomic.Bool
}

func (b *waitMediaBody) Read(p []byte) (int, error) {
	if b.started != nil && b.once.CompareAndSwap(false, true) {
		close(b.started)
	}
	<-b.ctx.Done()
	return 0, b.ctx.Err()
}

func (b *waitMediaBody) Close() error { return nil }

type failingMediaBody struct {
	err error
}

func (b failingMediaBody) Read([]byte) (int, error) { return 0, b.err }
func (b failingMediaBody) Close() error             { return nil }

// TestNewMediaDownloadResultAndReader 验证结果构造的 sha256/size/MIME 默认值、
// 字节拷贝隔离与 Reader/Open 语义。
func TestNewMediaDownloadResultAndReader(t *testing.T) {
	png := []byte("\x89PNG\r\n\x1a\nresult-body")
	original := bytes.Clone(png)
	result := NewMediaDownloadResult(png, "", "photo.png")
	png[0] ^= 0xff
	if !bytes.Equal(result.Data, original) {
		t.Fatal("NewMediaDownloadResult did not clone input bytes")
	}
	if result.Hash != mediaFixtureHashForTest(original) || result.Size != int64(len(original)) {
		t.Fatalf("hash/size = %q/%d, want %q/%d", result.Hash, result.Size, mediaFixtureHashForTest(original), len(original))
	}
	if result.MIME != "image/png" || result.Filename != "photo.png" {
		t.Fatalf("metadata = %q/%q", result.MIME, result.Filename)
	}
	rc, err := result.Reader(context.Background())
	if err != nil {
		t.Fatalf("Reader: %v", err)
	}
	got, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil || !bytes.Equal(got, original) {
		t.Fatalf("Reader content = %q, %v", got, err)
	}

	override := MediaDownloadResult{Open: func(context.Context) (io.ReadCloser, error) {
		return io.NopCloser(strings.NewReader("streamed")), nil
	}}
	rc, err = override.Reader(context.Background())
	if err != nil {
		t.Fatalf("override Reader: %v", err)
	}
	got, _ = io.ReadAll(rc)
	_ = rc.Close()
	if string(got) != "streamed" {
		t.Fatalf("override Reader = %q", got)
	}

	empty := NewMediaDownloadResult(nil, "", "")
	if empty.Hash != "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855" || empty.Size != 0 {
		t.Fatalf("empty result = %+v", empty)
	}
	if _, err := (MediaDownloadResult{}).Reader(context.Background()); err == nil {
		t.Fatal("zero MediaDownloadResult.Reader must fail")
	}
}

func mediaFixtureHashForTest(data []byte) string {
	res := NewMediaDownloadResult(data, "", "")
	return res.Hash
}

// TestHTTPMediaDownloadMetadataAndDefaults 验证响应元数据、Content-Disposition
// 文件名清洗、自定义请求头与零字节响应。
func TestHTTPMediaDownloadMetadataAndDefaults(t *testing.T) {
	var gotHeader atomic.Value
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeader.Store(r.Header.Get("X-Adapter"))
		if strings.HasSuffix(r.URL.Path, "/empty") {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.Header().Set("Content-Type", "image/png; charset=binary")
		w.Header().Set("Content-Disposition", `attachment; filename="../../evil.png"`)
		_, _ = w.Write([]byte("\x89PNGdata"))
	}))
	t.Cleanup(server.Close)

	payload, err := HTTPMediaDownload(context.Background(), HTTPMediaDownloadOptions{
		URL:     server.URL + "/dir/photo.png?sig=1",
		Headers: map[string]string{"X-Adapter": "remilia"},
	})
	if err != nil {
		t.Fatalf("HTTPMediaDownload: %v", err)
	}
	if got, _ := gotHeader.Load().(string); got != "remilia" {
		t.Fatalf("X-Adapter = %q", got)
	}
	if !bytes.Equal(payload.Data, []byte("\x89PNGdata")) || payload.MIME != "image/png" || payload.Filename != "evil.png" {
		t.Fatalf("payload = %+v", payload)
	}

	noName, err := HTTPMediaDownload(context.Background(), HTTPMediaDownloadOptions{URL: server.URL + "/dir/empty"})
	if err != nil {
		t.Fatalf("empty download: %v", err)
	}
	if len(noName.Data) != 0 || noName.Filename != "empty" {
		t.Fatalf("empty payload = %+v", noName)
	}
}

// TestHTTPMediaDownloadRejectsInvalidURLsAndSchemes 验证非法 URL 与非 http(s)
// scheme 在发起请求前失败并返回 typed ErrMediaInvalid。
func TestHTTPMediaDownloadRejectsInvalidURLsAndSchemes(t *testing.T) {
	client := &http.Client{Transport: mediaHTTPRoundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("transport must not be called for invalid media URLs")
		return nil, nil
	})}
	for _, rawURL := range []string{
		"",
		"http://[::1",
		"http://%zz",
		"ftp://example.test/a",
		"file:///tmp/a",
		"data:text/plain,hi",
	} {
		_, err := HTTPMediaDownload(context.Background(), HTTPMediaDownloadOptions{Client: client, URL: rawURL})
		if !errors.Is(err, ErrMediaInvalid) {
			t.Fatalf("HTTPMediaDownload(%q) err = %v, want ErrMediaInvalid", rawURL, err)
		}
	}
}

// TestHTTPMediaDownloadStatusClassificationAndRedaction 验证 4xx/5xx 分类与
// 错误文本不包含 URL/响应正文/声明密钥。
func TestHTTPMediaDownloadStatusClassificationAndRedaction(t *testing.T) {
	const responseSecret = "top-secret-response-body"
	const urlSecret = "url-secret-token"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/missing" {
			w.WriteHeader(http.StatusNotFound)
		} else {
			w.WriteHeader(http.StatusInternalServerError)
		}
		_, _ = io.WriteString(w, responseSecret)
	}))
	t.Cleanup(server.Close)

	_, err := HTTPMediaDownload(context.Background(), HTTPMediaDownloadOptions{
		URL:    server.URL + "/missing?token=" + urlSecret,
		Redact: []string{urlSecret},
	})
	if !errors.Is(err, ErrMediaInvalid) {
		t.Fatalf("404 err = %v, want ErrMediaInvalid", err)
	}
	if strings.Contains(err.Error(), urlSecret) || strings.Contains(err.Error(), responseSecret) {
		t.Fatalf("404 error leaked secret: %v", err)
	}

	_, err = HTTPMediaDownload(context.Background(), HTTPMediaDownloadOptions{
		URL:    server.URL + "/boom?token=" + urlSecret,
		Redact: []string{urlSecret},
	})
	if !errors.Is(err, ErrMediaDownload) || errors.Is(err, ErrMediaInvalid) {
		t.Fatalf("500 err = %v, want ErrMediaDownload", err)
	}
	if strings.Contains(err.Error(), urlSecret) || strings.Contains(err.Error(), responseSecret) {
		t.Fatalf("500 error leaked secret: %v", err)
	}

	rawURL := "http://example.test/botSECRETTOKEN/getFile?x=" + urlSecret
	_, transportErr := HTTPMediaDownload(context.Background(), HTTPMediaDownloadOptions{
		URL: rawURL,
		Client: &http.Client{Transport: mediaHTTPRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			return nil, &url.Error{Op: "Get", URL: req.URL.String(), Err: errors.New("boom " + urlSecret)}
		})},
		Redact: []string{"SECRETTOKEN", urlSecret},
	})
	if !errors.Is(transportErr, ErrMediaDownload) {
		t.Fatalf("transport err = %v, want ErrMediaDownload", transportErr)
	}
	msg := transportErr.Error()
	if strings.Contains(msg, "SECRETTOKEN") || strings.Contains(msg, urlSecret) || strings.Contains(msg, rawURL) {
		t.Fatalf("transport error leaked secret/url: %s", msg)
	}
}

// TestHTTPMediaDownloadSizeAndTruncation 验证 Content-Length 提前拒绝、流式超限、
// 截断响应与读取错误分类，且都返回 ErrMediaTooLarge/ErrMediaDownload。
func TestHTTPMediaDownloadSizeAndTruncation(t *testing.T) {
	t.Run("content-length-too-large", func(t *testing.T) {
		client := &http.Client{Transport: mediaHTTPRoundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode:    http.StatusOK,
				Header:        http.Header{},
				ContentLength: 100,
				Body:          io.NopCloser(bytes.NewReader(make([]byte, 5))),
			}, nil
		})}
		_, err := HTTPMediaDownload(context.Background(), HTTPMediaDownloadOptions{
			Client: client, URL: "http://example.test/a", MaxBytes: 10,
		})
		if !errors.Is(err, ErrMediaTooLarge) {
			t.Fatalf("content-length limit err = %v, want ErrMediaTooLarge", err)
		}
	})

	t.Run("stream-too-large", func(t *testing.T) {
		client := &http.Client{Transport: mediaHTTPRoundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode:    http.StatusOK,
				Header:        http.Header{},
				ContentLength: -1,
				Body:          io.NopCloser(bytes.NewReader(make([]byte, 20))),
			}, nil
		})}
		_, err := HTTPMediaDownload(context.Background(), HTTPMediaDownloadOptions{
			Client: client, URL: "http://example.test/a", MaxBytes: 10,
		})
		if !errors.Is(err, ErrMediaTooLarge) {
			t.Fatalf("stream limit err = %v, want ErrMediaTooLarge", err)
		}
	})

	t.Run("unexpected-eof", func(t *testing.T) {
		client := &http.Client{Transport: mediaHTTPRoundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode:    http.StatusOK,
				Header:        http.Header{},
				ContentLength: 20,
				Body:          failingMediaBody{err: io.ErrUnexpectedEOF},
			}, nil
		})}
		_, err := HTTPMediaDownload(context.Background(), HTTPMediaDownloadOptions{
			Client: client, URL: "http://example.test/a",
		})
		if !errors.Is(err, ErrMediaDownload) || !strings.Contains(err.Error(), "truncated") {
			t.Fatalf("unexpected eof err = %v, want truncated ErrMediaDownload", err)
		}
	})

	t.Run("early-eof", func(t *testing.T) {
		client := &http.Client{Transport: mediaHTTPRoundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode:    http.StatusOK,
				Header:        http.Header{},
				ContentLength: 20,
				Body:          io.NopCloser(bytes.NewReader([]byte("short"))),
			}, nil
		})}
		_, err := HTTPMediaDownload(context.Background(), HTTPMediaDownloadOptions{
			Client: client, URL: "http://example.test/a",
		})
		if !errors.Is(err, ErrMediaDownload) || !strings.Contains(err.Error(), "truncated") {
			t.Fatalf("early eof err = %v, want truncated ErrMediaDownload", err)
		}
	})
}

// TestHTTPMediaDownloadRedirectPolicy 验证跨主机剥离敏感头、同主机保留头、
// HTTPS→HTTP 降级拒绝与过多重定向限制。
func TestHTTPMediaDownloadRedirectPolicy(t *testing.T) {
	t.Run("cross-host-strips-sensitive", func(t *testing.T) {
		var gotAuth atomic.Value
		var gotCustom atomic.Value
		final := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotAuth.Store(r.Header.Get("Authorization"))
			gotCustom.Store(r.Header.Get("X-Custom"))
			_, _ = w.Write([]byte("ok"))
		}))
		t.Cleanup(final.Close)
		initial := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "http://other.test/final", http.StatusFound)
		}))
		t.Cleanup(initial.Close)
		client := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, _, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			target := ""
			switch host {
			case "initial.test":
				target = initial.Listener.Addr().String()
			case "other.test":
				target = final.Listener.Addr().String()
			default:
				return nil, fmt.Errorf("unexpected host %q", host)
			}
			var d net.Dialer
			return d.DialContext(ctx, network, target)
		}}}
		payload, err := HTTPMediaDownload(context.Background(), HTTPMediaDownloadOptions{
			Client: client,
			URL:    "http://initial.test/start",
			Headers: map[string]string{
				"Authorization": "Bearer secret",
				"X-Custom":      "secret-header",
			},
		})
		if err != nil {
			t.Fatalf("cross-host redirect: %v", err)
		}
		if string(payload.Data) != "ok" {
			t.Fatalf("data = %q", payload.Data)
		}
		if got, _ := gotAuth.Load().(string); got != "" {
			t.Fatalf("cross-host redirect leaked Authorization: %q", got)
		}
		if got, _ := gotCustom.Load().(string); got != "" {
			t.Fatalf("cross-host redirect leaked custom header: %q", got)
		}
	})

	t.Run("same-host-preserves-headers", func(t *testing.T) {
		var gotAuth atomic.Value
		var gotCustom atomic.Value
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/start" {
				http.Redirect(w, r, "/final", http.StatusFound)
				return
			}
			gotAuth.Store(r.Header.Get("Authorization"))
			gotCustom.Store(r.Header.Get("X-Custom"))
			_, _ = w.Write([]byte("ok"))
		}))
		t.Cleanup(server.Close)
		_, err := HTTPMediaDownload(context.Background(), HTTPMediaDownloadOptions{
			URL: server.URL + "/start",
			Headers: map[string]string{
				"Authorization": "Bearer same-host",
				"X-Custom":      "same-header",
			},
		})
		if err != nil {
			t.Fatalf("same-host redirect: %v", err)
		}
		if got, _ := gotAuth.Load().(string); got != "Bearer same-host" {
			t.Fatalf("same-host Authorization = %q", got)
		}
		if got, _ := gotCustom.Load().(string); got != "same-header" {
			t.Fatalf("same-host X-Custom = %q", got)
		}
	})

	t.Run("https-downgrade-rejected", func(t *testing.T) {
		var targetHits atomic.Int32
		target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			targetHits.Add(1)
			_, _ = w.Write([]byte("should not happen"))
		}))
		t.Cleanup(target.Close)
		tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.URL+"/next", http.StatusFound)
		}))
		t.Cleanup(tlsSrv.Close)

		_, err := HTTPMediaDownload(context.Background(), HTTPMediaDownloadOptions{
			Client: tlsSrv.Client(),
			URL:    tlsSrv.URL + "/start?token=redirect-secret",
			Redact: []string{"redirect-secret"},
		})
		if !errors.Is(err, ErrMediaDownload) || !strings.Contains(err.Error(), "downgrades https to http") {
			t.Fatalf("downgrade err = %v, want ErrMediaDownload downgrade", err)
		}
		if strings.Contains(err.Error(), tlsSrv.URL) || strings.Contains(err.Error(), "redirect-secret") {
			t.Fatalf("downgrade error leaked URL/secret: %v", err)
		}
		if hits := targetHits.Load(); hits != 0 {
			t.Fatalf("http target hit %d times after downgrade redirect", hits)
		}
	})

	t.Run("too-many-redirects", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/loop", http.StatusFound)
		}))
		t.Cleanup(server.Close)
		_, err := HTTPMediaDownload(context.Background(), HTTPMediaDownloadOptions{URL: server.URL + "/loop"})
		if !errors.Is(err, ErrMediaDownload) || !strings.Contains(err.Error(), "too many redirects") {
			t.Fatalf("loop err = %v, want too many redirects", err)
		}
	})
}

// TestHTTPMediaDownloadTLSDefaults 验证默认客户端校验自签名证书、最低 TLS 1.2，
// 且克隆自定义 Transport 不修改原配置。
func TestHTTPMediaDownloadTLSDefaults(t *testing.T) {
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("tls media"))
	}))
	t.Cleanup(tlsSrv.Close)

	_, err := HTTPMediaDownload(context.Background(), HTTPMediaDownloadOptions{URL: tlsSrv.URL + "/a.png"})
	if !errors.Is(err, ErrMediaDownload) {
		t.Fatalf("untrusted TLS err = %v, want ErrMediaDownload", err)
	}
	if strings.Contains(err.Error(), tlsSrv.URL) {
		t.Fatalf("TLS error leaked full URL: %v", err)
	}

	payload, err := HTTPMediaDownload(context.Background(), HTTPMediaDownloadOptions{
		Client: tlsSrv.Client(),
		URL:    tlsSrv.URL + "/a.png",
	})
	if err != nil || string(payload.Data) != "tls media" {
		t.Fatalf("trusted TLS download = %q, %v", payload.Data, err)
	}

	defaultTransport := hardenedMediaTransport(nil).(*http.Transport)
	if defaultTransport.TLSClientConfig == nil || defaultTransport.TLSClientConfig.MinVersion < tls.VersionTLS12 {
		t.Fatalf("default hardened transport TLS min = %+v", defaultTransport.TLSClientConfig)
	}
	original := &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS10}}
	cloned := hardenedMediaTransport(original).(*http.Transport)
	if cloned == original {
		t.Fatal("hardenedMediaTransport must clone custom transport")
	}
	if original.TLSClientConfig.MinVersion != tls.VersionTLS10 {
		t.Fatal("hardenedMediaTransport mutated caller transport")
	}
	if cloned.TLSClientConfig.MinVersion < tls.VersionTLS12 {
		t.Fatalf("cloned TLS min = %d, want >= TLS1.2", cloned.TLSClientConfig.MinVersion)
	}
}

// TestHTTPMediaDownloadCancellationAndTimeout 验证预取消、读取中取消与慢响应超时
// 都及时返回 typed error，且不依赖 sleep 猜测完成时机。
// #729：叶子子测试各自在 synctest bubble 中用虚拟时钟验证 20ms 超时与取消同步。
func TestHTTPMediaDownloadCancellationAndTimeout(t *testing.T) {
	t.Run("pre-canceled", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			_, err := HTTPMediaDownload(ctx, HTTPMediaDownloadOptions{
				URL: "http://example.test/a",
				Client: &http.Client{Transport: mediaHTTPRoundTripFunc(func(*http.Request) (*http.Response, error) {
					t.Fatal("transport must not be called for canceled ctx")
					return nil, nil
				})},
			})
			if !errors.Is(err, ErrMediaDownload) || !errors.Is(err, context.Canceled) {
				t.Fatalf("pre-canceled err = %v", err)
			}
		})
	})

	t.Run("cancel-mid-stream", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			started := make(chan struct{})
			client := &http.Client{Transport: mediaHTTPRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode:    http.StatusOK,
					Header:        http.Header{},
					ContentLength: -1,
					Body:          &waitMediaBody{ctx: req.Context(), started: started},
				}, nil
			})}
			ctx, cancel := context.WithCancel(context.Background())
			errCh := make(chan error, 1)
			go func() {
				_, err := HTTPMediaDownload(ctx, HTTPMediaDownloadOptions{Client: client, URL: "http://example.test/a"})
				errCh <- err
			}()
			<-started
			cancel()
			err := <-errCh
			if !errors.Is(err, ErrMediaDownload) || !errors.Is(err, context.Canceled) {
				t.Fatalf("mid-stream cancel err = %v", err)
			}
		})
	})

	t.Run("slow-reader-timeout", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			deadlineSeen := make(chan bool, 1)
			client := &http.Client{Transport: mediaHTTPRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				_, hasDeadline := req.Context().Deadline()
				deadlineSeen <- hasDeadline
				return &http.Response{
					StatusCode:    http.StatusOK,
					Header:        http.Header{},
					ContentLength: -1,
					Body:          &waitMediaBody{ctx: req.Context()},
				}, nil
			})}
			_, err := HTTPMediaDownload(context.Background(), HTTPMediaDownloadOptions{
				Client:   client,
				URL:      "http://example.test/a",
				Timeout:  20 * time.Millisecond,
				MaxBytes: 1024,
			})
			if !errors.Is(err, ErrMediaDownload) || !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("timeout err = %v, want ErrMediaDownload + DeadlineExceeded", err)
			}
			if !<-deadlineSeen {
				t.Fatal("request context missing timeout deadline")
			}
		})
	})
}
