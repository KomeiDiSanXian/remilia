package secret_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/secret"
	"github.com/KomeiDiSanXian/remilia/v2/secret/contract"
)

func TestParseRefGrammar(t *testing.T) {
	valid := []struct {
		raw      string
		provider string
		name     string
		version  string
	}{
		{"secret:env/OPENAI_API_KEY", "env", "OPENAI_API_KEY", ""},
		{"secret:file/egress/key@v2", "file", "egress/key", "v2"},
		{"secret:vault/app/prod/egress@2026-12", "vault", "app/prod/egress", "2026-12"},
	}
	for _, tc := range valid {
		ref, err := secret.ParseRef(tc.raw)
		if err != nil {
			t.Fatalf("ParseRef(%q): %v", tc.raw, err)
		}
		if ref.Provider != tc.provider || ref.Name != tc.name || ref.Version != tc.version {
			t.Fatalf("ParseRef(%q) = %+v", tc.raw, ref)
		}
		if ref.String() != tc.raw {
			t.Fatalf("Ref.String() = %q, want %q", ref.String(), tc.raw)
		}
	}
	invalid := []string{
		"secret:",
		"secret:env",
		"secret:env/",
		"secret:/name",
		"secret:ENV/name",
		"secret:env/../x",
		"secret:env/a//b",
		"secret:env/a b",
		"secret:env/a@",
		"secret:env/a@bad/version",
		"secret:env/" + strings.Repeat("a", 257),
		"secret:env/a\nb",
	}
	for _, raw := range invalid {
		_, err := secret.ParseRef(raw)
		if !errors.Is(err, secret.ErrMalformedRef) {
			t.Fatalf("ParseRef(%q) error = %v, want ErrMalformedRef", raw, err)
		}
		if strings.Contains(err.Error(), "a\nb") || strings.Contains(err.Error(), strings.Repeat("a", 257)) {
			t.Fatalf("malformed error leaked raw reference: %v", err)
		}
	}
}

func TestProviderContractSuite(t *testing.T) {
	t.Run("env", func(t *testing.T) {
		contract.Run(t, func(t *testing.T) contract.Fixture {
			return contract.Fixture{
				Provider: secret.EnvProvider{},
				Set: func(t *testing.T, name, version, value string, expires *time.Time) {
					t.Helper()
					varName := name
					if version != "" {
						var b strings.Builder
						b.WriteString(name)
						b.WriteByte('_')
						for i := 0; i < len(version); i++ {
							c := version[i]
							if c >= 'a' && c <= 'z' {
								c -= 'a' - 'A'
							}
							if (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') {
								b.WriteByte(c)
							} else {
								b.WriteByte('_')
							}
						}
						varName = strings.TrimRight(b.String(), "_")
					}
					t.Setenv(varName, value)
					if expires != nil {
						t.Setenv(varName+"_EXPIRES_AT", expires.UTC().Format(time.RFC3339))
					} else {
						t.Setenv(varName+"_EXPIRES_AT", "")
					}
				},
			}
		})
	})

	t.Run("file", func(t *testing.T) {
		contract.Run(t, func(t *testing.T) contract.Fixture {
			dir := t.TempDir()
			provider, err := secret.NewFileProvider(secret.FileConfig{Dir: dir, MaxBytes: 1 << 20})
			if err != nil {
				t.Fatalf("NewFileProvider: %v", err)
			}
			return contract.Fixture{
				Provider: provider,
				Set: func(t *testing.T, name, version, value string, expires *time.Time) {
					t.Helper()
					rel := name
					if version != "" {
						rel += "@" + version
					}
					path := filepath.Join(dir, filepath.FromSlash(rel))
					if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
						t.Fatalf("MkdirAll: %v", err)
					}
					if err := os.WriteFile(path, []byte(value), 0o600); err != nil {
						t.Fatalf("WriteFile: %v", err)
					}
					if expires != nil {
						if err := os.WriteFile(path+".expires", []byte(expires.UTC().Format(time.RFC3339)), 0o600); err != nil {
							t.Fatalf("WriteFile expires: %v", err)
						}
					}
				},
			}
		})
	})

	t.Run("vault-http", func(t *testing.T) {
		contract.Run(t, func(t *testing.T) contract.Fixture {
			type entry struct {
				value   string
				expires *time.Time
			}
			var mu sync.Mutex
			values := make(map[string]entry)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/health" {
					w.WriteHeader(http.StatusOK)
					return
				}
				if r.Header.Get("X-Vault-Token") != "vault-token-sentinel" {
					w.WriteHeader(http.StatusForbidden)
					return
				}
				name := strings.TrimPrefix(r.URL.Path, "/")
				key := name
				if v := r.URL.Query().Get("version"); v != "" {
					key += "@" + v
				}
				mu.Lock()
				item, ok := values[key]
				mu.Unlock()
				if !ok {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				resp := map[string]any{"value": item.value}
				if v := r.URL.Query().Get("version"); v != "" {
					resp["version"] = v
				}
				if item.expires != nil {
					resp["expires_at"] = item.expires.UTC().Format(time.RFC3339)
				}
				if raw, err := jsonx.Marshal(resp); err == nil {
					_, _ = w.Write(append(raw, '\n'))
				}
			}))
			t.Cleanup(srv.Close)
			provider, err := secret.NewVaultProvider(secret.VaultConfig{
				URL:        srv.URL,
				Token:      "vault-token-sentinel",
				HealthPath: "/health",
			}, srv.Client())
			if err != nil {
				t.Fatalf("NewVaultProvider: %v", err)
			}
			return contract.Fixture{
				Provider: provider,
				Set: func(t *testing.T, name, version, value string, expires *time.Time) {
					t.Helper()
					key := name
					if version != "" {
						key += "@" + version
					}
					mu.Lock()
					values[key] = entry{value: value, expires: expires}
					mu.Unlock()
				},
			}
		})
	})

	t.Run("fake-external-provider", func(t *testing.T) {
		contract.Run(t, func(t *testing.T) contract.Fixture {
			fp := &memoryProvider{name: "fake", values: make(map[string]secret.Value)}
			return contract.Fixture{
				Provider: fp,
				Set: func(t *testing.T, name, version, value string, expires *time.Time) {
					t.Helper()
					key := name
					if version != "" {
						key += "@" + version
					}
					var exp time.Time
					if expires != nil {
						exp = *expires
					}
					fp.values[key] = secret.Value{Value: value, Version: version, ExpiresAt: exp}
				},
			}
		})
	})
}

type memoryProvider struct {
	name   string
	values map[string]secret.Value
}

func (p *memoryProvider) Name() string                { return p.name }
func (p *memoryProvider) Check(context.Context) error { return nil }
func (p *memoryProvider) Resolve(ctx context.Context, req secret.Request) (secret.Value, error) {
	if err := ctx.Err(); err != nil {
		return secret.Value{}, err
	}
	key := req.Name
	if req.Version != "" {
		key += "@" + req.Version
	}
	v, ok := p.values[key]
	if !ok {
		return secret.Value{}, fmt.Errorf("%w: fake-provider missing-secret-value", secret.ErrNotFound)
	}
	return v, nil
}

// TestResolverBoundedTimeoutAndRedaction 验证 provider 调用受统一超时约束且
// 错误不泄漏密钥值。#729：在 synctest bubble 中用虚拟时钟验证 30ms 超时，
// 不依赖真实墙钟或耗时断言。
func TestResolverBoundedTimeoutAndRedaction(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		deadlineSeen := make(chan time.Duration, 1)
		blocking := &deadlineProbeProvider{deadlineSeen: deadlineSeen}
		r, err := secret.NewResolver(secret.Config{Timeout: "30ms"}, secret.ResolverOptions{
			Providers: []secret.Provider{blocking},
		})
		if err != nil {
			t.Fatalf("NewResolver: %v", err)
		}
		_, err = r.Resolve(context.Background(), "secret:probe/blocking@v1")
		if !errors.Is(err, secret.ErrTimeout) || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("resolve error = %v, want ErrTimeout + DeadlineExceeded", err)
		}
		select {
		case remaining := <-deadlineSeen:
			if remaining <= 0 || remaining > 30*time.Millisecond {
				t.Fatalf("provider deadline remaining = %s, want <= 30ms", remaining)
			}
		default:
			t.Fatal("provider was not called with a bounded context deadline")
		}
		if strings.Contains(err.Error(), "blocking-secret-value") {
			t.Fatalf("error leaked value: %v", err)
		}
	})
}

type deadlineProbeProvider struct {
	deadlineSeen chan time.Duration
}

func (p *deadlineProbeProvider) Name() string { return "probe" }
func (p *deadlineProbeProvider) Check(ctx context.Context) error {
	if _, ok := ctx.Deadline(); !ok {
		return errors.New("no deadline")
	}
	return nil
}
func (p *deadlineProbeProvider) Resolve(ctx context.Context, _ secret.Request) (secret.Value, error) {
	deadline, ok := ctx.Deadline()
	if !ok {
		return secret.Value{}, errors.New("blocking-secret-value: no deadline")
	}
	select {
	case p.deadlineSeen <- time.Until(deadline):
	default:
	}
	<-ctx.Done()
	return secret.Value{}, ctx.Err()
}

func TestHTTPProviderTimeoutCancelAndErrorRedaction(t *testing.T) {
	const sentinel = "LEAK_SENTINEL_VALUE_429"
	var requests atomic.Int32
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		switch r.URL.Path {
		case "/slow":
			<-r.Context().Done()
		case "/denied":
			w.WriteHeader(http.StatusForbidden)
		case "/missing":
			w.WriteHeader(http.StatusNotFound)
		case "/leak":
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, "server echoed "+sentinel)
		case "/badjson":
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "{not-json "+sentinel)
		case "/value":
			if r.Header.Get("X-Vault-Token") != "token-"+sentinel {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			_, _ = io.WriteString(w, `{"value":"`+sentinel+`"}`)
		}
	}))
	t.Cleanup(srv.Close)
	provider, err := secret.NewVaultProvider(secret.VaultConfig{
		URL: srv.URL, Token: "token-" + sentinel,
	}, srv.Client())
	if err != nil {
		t.Fatalf("NewVaultProvider: %v", err)
	}
	r, err := secret.NewResolver(secret.Config{Timeout: "50ms"}, secret.ResolverOptions{
		Providers: []secret.Provider{provider},
	})
	if err != nil {
		t.Fatalf("NewResolver: %v", err)
	}
	// 取消的上下文不应触达网络。
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = r.Resolve(ctx, "secret:vault/value")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled resolve = %v, want context.Canceled", err)
	}
	if requests.Load() != 0 {
		t.Fatalf("canceled request reached provider: %d", requests.Load())
	}
	// 服务端挂起时按配置超时返回。
	_, err = r.Resolve(context.Background(), "secret:vault/slow")
	if !errors.Is(err, secret.ErrTimeout) {
		t.Fatalf("slow resolve = %v, want ErrTimeout", err)
	}
	// 拒绝/缺失/错误响应/畸形响应均为类型化错误且不泄漏 token 或正文。
	cases := []struct {
		name string
		path string
		want error
	}{
		{"denied", "denied", secret.ErrDenied},
		{"missing", "missing", secret.ErrNotFound},
		{"leak", "leak", secret.ErrUnavailable},
		{"badjson", "badjson", secret.ErrUnavailable},
	}
	for _, tc := range cases {
		_, err := r.Resolve(context.Background(), "secret:vault/"+tc.path)
		if !errors.Is(err, tc.want) {
			t.Fatalf("%s error = %v, want %v", tc.name, err, tc.want)
		}
		if strings.Contains(err.Error(), sentinel) {
			t.Fatalf("%s error leaked sentinel/token: %v", tc.name, err)
		}
	}
	// 正常解析且 token 只在请求头中。
	got, err := r.Resolve(context.Background(), "secret:vault/value")
	if err != nil || got.Value != sentinel {
		t.Fatalf("value resolve = (%+v, %v)", got, err)
	}
}

func TestFileProviderRejectsEscapeAndOversize(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "big"), []byte(strings.Repeat("x", 64)), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	p, err := secret.NewFileProvider(secret.FileConfig{Dir: dir, MaxBytes: 16})
	if err != nil {
		t.Fatalf("NewFileProvider: %v", err)
	}
	_, err = p.Resolve(context.Background(), secret.Request{Name: "big"})
	if !errors.Is(err, secret.ErrTooLarge) {
		t.Fatalf("oversize error = %v, want ErrTooLarge", err)
	}
	// 语法层已拒绝 ..，构造器层再防御路径逃逸。
	if _, err := p.Resolve(context.Background(), secret.Request{Name: "../outside"}); !errors.Is(err, secret.ErrInvalidProviderConfig) {
		t.Fatalf("escape error = %v, want ErrInvalidProviderConfig", err)
	}
	empty, err := secret.NewFileProvider(secret.FileConfig{})
	if err != nil {
		t.Fatalf("NewFileProvider empty: %v", err)
	}
	if err := empty.Check(context.Background()); !errors.Is(err, secret.ErrInvalidProviderConfig) {
		t.Fatalf("empty dir Check = %v, want ErrInvalidProviderConfig", err)
	}
}

func TestRedactAndRegistry(t *testing.T) {
	reg := secret.NewRegistry("long-secret-value", "short", "unicode-密钥\nline")
	text := "a long-secret-value b short c unicode-密钥\nline"
	got := reg.Redact(text)
	for _, secret := range []string{"long-secret-value", "short", "unicode-密钥"} {
		if strings.Contains(got, secret) {
			t.Fatalf("redacted text leaked %q: %q", secret, got)
		}
	}
	reg.Add("rotated-secret")
	if strings.Contains(reg.Redact("rotated-secret"), "rotated-secret") {
		t.Fatal("added value not redacted")
	}
}
