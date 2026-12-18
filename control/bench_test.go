package control

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/runtime"
)

func benchServer(b *testing.B) *Server {
	b.Helper()
	statuses := testStatus(3)
	s, err := New(Config{
		Node:                "node-a",
		Version:             "2.0.0-test",
		DistributionVersion: "2.0.0-test",
		FrameworkVersion:    "v2.0.0",
		Addr:                "127.0.0.1:0",
		Accounts:            func() []runtime.AccountStatus { return statuses },
	})
	if err != nil {
		b.Fatal(err)
	}
	return s
}

func benchRequest(b *testing.B, handler http.Handler, method, path string) {
	b.Helper()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest(method, path, nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			b.Fatalf("%s %s status = %d body=%s", method, path, rec.Code, rec.Body.String())
		}
	}
}

// BenchmarkAdminAccounts 测量 admin API 账号列表请求：单个 goroutine，
// 1 个 owned 账号，经过 auth 中间件与 JSON 序列化，测量 handler 延迟与分配。
func BenchmarkAdminAccounts(b *testing.B) {
	s := benchServer(b)
	benchRequest(b, s.http.Handler, http.MethodGet, "/api/v1/accounts")
}

// BenchmarkAdminMetrics 测量 Prometheus /metrics 抓取：单个 goroutine，
// 1 个 owned 账号 + Go/process collectors，测量 registry gather 与文本编码成本。
func BenchmarkAdminMetrics(b *testing.B) {
	s := benchServer(b)
	benchRequest(b, s.http.Handler, http.MethodGet, "/metrics")
}

// BenchmarkAdminHealth 测量 /healthz 健康检查：单个 goroutine，无认证，
// 测量基础 JSON 响应构造成本。
func BenchmarkAdminHealth(b *testing.B) {
	s := benchServer(b)
	benchRequest(b, s.http.Handler, http.MethodGet, "/healthz")
}
