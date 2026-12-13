package satori

// advanced_test.go 覆盖 #185 的 Satori 角色管理、proxy、meta 与 internal 调用。

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

// satoriRequest 记录假 SDK 收到的请求。
type satoriRequest struct {
	method string
	header http.Header
	body   []byte
}

type satoriRecorder struct {
	requests map[string][]satoriRequest
}

func (r *satoriRecorder) all(path string) []satoriRequest { return r.requests[path] }

func (r *satoriRecorder) last(t *testing.T, path string) satoriRequest {
	t.Helper()
	rows := r.requests[path]
	if len(rows) == 0 {
		t.Fatalf("no request for %s", path)
	}
	return rows[len(rows)-1]
}

// newSatoriFixture 起一个按路径返回固定响应的假 Satori SDK；
// responses 里没有的路径返回 404，用于验证 ErrNotSupported。
func newSatoriFixture(t *testing.T, responses map[string]string) (*Adapter, *satoriRecorder) {
	t.Helper()
	rec := &satoriRecorder{requests: map[string][]satoriRequest{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read body: %v", err)
		}
		rec.requests[r.URL.Path] = append(rec.requests[r.URL.Path], satoriRequest{
			method: r.Method,
			header: r.Header.Clone(),
			body:   body,
		})
		resp, ok := responses[r.URL.Path]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(resp))
	}))
	t.Cleanup(srv.Close)
	a, err := New(Config{
		Account:   identity.AccountRef{Tenant: "t", Platform: "satori", Account: "1"},
		ServerURL: srv.URL,
		Token:     "tok",
		Platform:  "discord",
		UserID:    "u1",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return a, rec
}

//go:fix inline
func patchPtr[T any](v T) *T { return new(v) }

// TestSatoriRoleManagement 覆盖 guild.role.* 与 guild.member.role.*，
// 并锁定“Satori 只能表达 id/name”的降级语义。
func TestSatoriRoleManagement(t *testing.T) {
	a, rec := newSatoriFixture(t, map[string]string{
		"/v1/guild.role.list":         `{"data":[{"id":"r1","name":"admin"},{"id":"r2"}]}`,
		"/v1/guild.role.create":       `{"id":"r3","name":"new"}`,
		"/v1/guild.role.update":       `{}`,
		"/v1/guild.role.delete":       `{}`,
		"/v1/guild.member.role.set":   `{}`,
		"/v1/guild.member.role.unset": `{}`,
	})
	ctx := context.Background()

	roles, err := a.ListGuildRoles(ctx, "g1")
	if err != nil {
		t.Fatalf("ListGuildRoles: %v", err)
	}
	if len(roles) != 2 || roles[0].ID != "r1" || roles[0].Name != "admin" || roles[1].ID != "r2" {
		t.Fatalf("roles = %+v", roles)
	}
	var listParams struct {
		GuildID string `json:"guild_id"`
	}
	if err := jsonx.Unmarshal(rec.last(t, "/v1/guild.role.list").body, &listParams); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if listParams.GuildID != "g1" {
		t.Fatalf("list params = %+v", listParams)
	}

	created, err := a.CreateGuildRole(ctx, "g1", transport.GuildRole{Name: "new"})
	if err != nil || created.ID != "r3" || created.Name != "new" {
		t.Fatalf("CreateGuildRole = %+v %v", created, err)
	}
	var createParams struct {
		GuildID string `json:"guild_id"`
		Role    struct {
			Name string `json:"name"`
		} `json:"role"`
	}
	if err := jsonx.Unmarshal(rec.last(t, "/v1/guild.role.create").body, &createParams); err != nil {
		t.Fatalf("decode create: %v", err)
	}
	if createParams.GuildID != "g1" || createParams.Role.Name != "new" {
		t.Fatalf("create params = %+v", createParams)
	}

	if err := a.UpdateGuildRole(ctx, "g1", "r1", transport.RolePatch{Name: new("renamed")}); err != nil {
		t.Fatalf("UpdateGuildRole: %v", err)
	}
	var updateParams struct {
		GuildID string `json:"guild_id"`
		RoleID  string `json:"role_id"`
		Role    struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"role"`
	}
	if err := jsonx.Unmarshal(rec.last(t, "/v1/guild.role.update").body, &updateParams); err != nil {
		t.Fatalf("decode update: %v", err)
	}
	if updateParams.GuildID != "g1" || updateParams.RoleID != "r1" ||
		updateParams.Role.ID != "r1" || updateParams.Role.Name != "renamed" {
		t.Fatalf("update params = %+v", updateParams)
	}

	// 颜色/位置/权限位在 Satori 中不可表达：必须返回 ErrNotSupported，且不发请求。
	err = a.UpdateGuildRole(ctx, "g1", "r1", transport.RolePatch{Color: new(255), Permissions: []string{"manage_messages"}})
	if !errors.Is(err, transport.ErrNotSupported) {
		t.Fatalf("UpdateGuildRole(color) err = %v, want ErrNotSupported", err)
	}
	if got := len(rec.all("/v1/guild.role.update")); got != 1 {
		t.Fatalf("update calls = %d, want 1", got)
	}
	if err := a.UpdateGuildRole(ctx, "g1", "r1", transport.RolePatch{}); !errors.Is(err, transport.ErrNotSupported) {
		t.Fatalf("UpdateGuildRole(empty) err = %v, want ErrNotSupported", err)
	}

	if err := a.DeleteGuildRole(ctx, "g1", "r1"); err != nil {
		t.Fatalf("DeleteGuildRole: %v", err)
	}
	if err := a.SetMemberRole(ctx, "g1", "u1", "r1"); err != nil {
		t.Fatalf("SetMemberRole: %v", err)
	}
	if err := a.UnsetMemberRole(ctx, "g1", "u1", "r1"); err != nil {
		t.Fatalf("UnsetMemberRole: %v", err)
	}
	var memberParams struct {
		GuildID string `json:"guild_id"`
		UserID  string `json:"user_id"`
		RoleID  string `json:"role_id"`
	}
	if err := jsonx.Unmarshal(rec.last(t, "/v1/guild.member.role.unset").body, &memberParams); err != nil {
		t.Fatalf("decode unset: %v", err)
	}
	if memberParams.GuildID != "g1" || memberParams.UserID != "u1" || memberParams.RoleID != "r1" {
		t.Fatalf("member params = %+v", memberParams)
	}

	if _, err := a.ListGuildRoles(ctx, ""); err == nil {
		t.Fatal("empty guild id must fail")
	}
	if _, err := a.CreateGuildRole(ctx, "", transport.GuildRole{Name: "x"}); err == nil {
		t.Fatal("empty guild id must fail")
	}
	if err := a.DeleteGuildRole(ctx, "g1", ""); err == nil {
		t.Fatal("empty role id must fail")
	}
	if err := a.SetMemberRole(ctx, "g1", "", "r1"); err == nil {
		t.Fatal("empty user id must fail")
	}
}

// TestSatoriProxyFetch 覆盖 proxy 路由：GET、附加请求头、响应头映射与 404 降级。
func TestSatoriProxyFetch(t *testing.T) {
	const target = "https://cdn.example.com/x.png"
	var gotHeader http.Header
	var gotMethod string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeader = r.Header.Clone()
		gotMethod = r.Method
		if r.URL.Path != "/v1/proxy/"+target {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "image/png")
		w.Header().Set("X-Trace", "abc")
		_, _ = w.Write([]byte("img-bytes"))
	}))
	defer srv.Close()

	a, err := New(Config{
		Account:   identity.AccountRef{Tenant: "t", Platform: "satori", Account: "1"},
		ServerURL: srv.URL,
		Token:     "tok",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	got, err := a.ProxyFetch(context.Background(), target, map[string]string{"X-Extra": "1"})
	if err != nil {
		t.Fatalf("ProxyFetch: %v", err)
	}
	if string(got.Body) != "img-bytes" || got.ContentType != "image/png" || got.StatusCode != http.StatusOK {
		t.Fatalf("response = %+v", got)
	}
	if got.Headers["X-Trace"] != "abc" {
		t.Fatalf("headers = %+v", got.Headers)
	}
	if gotMethod != http.MethodGet {
		t.Fatalf("method = %q", gotMethod)
	}
	if gotHeader.Get("X-Extra") != "1" || gotHeader.Get("Authorization") != "Bearer tok" {
		t.Fatalf("request headers = %+v", gotHeader)
	}
	if _, err := a.ProxyFetch(context.Background(), " ", nil); err == nil {
		t.Fatal("empty url must fail")
	}
	if _, err := a.ProxyFetch(context.Background(), "https://cdn.example.com/missing.png", nil); !errors.Is(err, transport.ErrNotSupported) {
		t.Fatalf("404 err = %v, want ErrNotSupported", err)
	}
}

// TestSatoriMetaAndInternalCall 覆盖 meta 查询与 internal 透传（含原生头）。
func TestSatoriMetaAndInternalCall(t *testing.T) {
	a, rec := newSatoriFixture(t, map[string]string{
		"/v1/meta":                    `{"logins":[{"platform":"discord","user":{"id":"u1"}}],"proxy_urls":["https://cdn.example.com/"]}`,
		"/v1/internal/channels/12345": `{"id":"12345","name":"general"}`,
		"/v1/internal/plain":          `ok`,
		"/v1/internal/empty":          ``,
	})
	ctx := context.Background()

	meta, err := a.Meta(ctx)
	if err != nil {
		t.Fatalf("Meta: %v", err)
	}
	urls, ok := meta["proxy_urls"].([]any)
	if !ok || len(urls) != 1 || urls[0] != "https://cdn.example.com/" {
		t.Fatalf("meta = %+v", meta)
	}

	result, err := a.InternalCall(ctx, "/channels/12345", map[string]any{"content": "hi"})
	if err != nil {
		t.Fatalf("InternalCall: %v", err)
	}
	decoded, ok := result.(map[string]any)
	if !ok || decoded["id"] != "12345" {
		t.Fatalf("result = %+v", result)
	}
	req := rec.last(t, "/v1/internal/channels/12345")
	if req.method != http.MethodPost {
		t.Fatalf("method = %q", req.method)
	}
	if req.header.Get("Satori-Platform") != "discord" || req.header.Get("Satori-User-ID") != "u1" {
		t.Fatalf("native headers = %+v", req.header)
	}
	if req.header.Get("Authorization") != "Bearer tok" {
		t.Fatalf("authorization = %q", req.header.Get("Authorization"))
	}
	var params map[string]any
	if err := jsonx.Unmarshal(req.body, &params); err != nil {
		t.Fatalf("decode params: %v", err)
	}
	if params["content"] != "hi" {
		t.Fatalf("params = %+v", params)
	}

	text, err := a.InternalCall(ctx, "plain", nil)
	if err != nil || text != "ok" {
		t.Fatalf("InternalCall(plain) = %#v %v", text, err)
	}
	empty, err := a.InternalCall(ctx, "empty", nil)
	if err != nil || empty != nil {
		t.Fatalf("InternalCall(empty) = %#v %v", empty, err)
	}
	if _, err := a.InternalCall(ctx, " ", nil); err == nil {
		t.Fatal("empty method must fail")
	}
}

// TestSatoriAdvancedUnsupported 覆盖缺失路由的 typed unsupported：SDK 版本或
// 后端适配器没有这些高级 API 时，调用方用 errors.Is 降级。
func TestSatoriAdvancedUnsupported(t *testing.T) {
	a, _ := newSatoriFixture(t, map[string]string{})
	ctx := context.Background()
	if _, err := a.ListGuildRoles(ctx, "g1"); !errors.Is(err, transport.ErrNotSupported) {
		t.Fatalf("ListGuildRoles err = %v, want ErrNotSupported", err)
	}
	if err := a.DeleteGuildRole(ctx, "g1", "r1"); !errors.Is(err, transport.ErrNotSupported) {
		t.Fatalf("DeleteGuildRole err = %v, want ErrNotSupported", err)
	}
	if _, err := a.Meta(ctx); !errors.Is(err, transport.ErrNotSupported) {
		t.Fatalf("Meta err = %v, want ErrNotSupported", err)
	}
	if err := a.SetMemberRole(ctx, "g1", "u1", "r1"); !errors.Is(err, transport.ErrNotSupported) {
		t.Fatalf("SetMemberRole err = %v, want ErrNotSupported", err)
	}
	if _, err := a.InternalCall(ctx, "channels/1", nil); !errors.Is(err, transport.ErrNotSupported) {
		t.Fatalf("InternalCall err = %v, want ErrNotSupported", err)
	}

	// HTTP 501 同样降级（有些 SDK 用 501 表示未实现的可选 API）。
	legacy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotImplemented)
	}))
	defer legacy.Close()
	adapter, err := New(Config{
		Account:   identity.AccountRef{Tenant: "t", Platform: "satori", Account: "1"},
		ServerURL: legacy.URL,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := adapter.Meta(ctx); !errors.Is(err, transport.ErrNotSupported) {
		t.Fatalf("501 Meta err = %v, want ErrNotSupported", err)
	}
}

// TestSatoriAdvancedCapabilities 锁定 #185 的能力声明与可选接口断言。
func TestSatoriAdvancedCapabilities(t *testing.T) {
	a, _ := newSatoriFixture(t, map[string]string{})
	caps := a.Capabilities()
	if !caps.GuildRoles || !caps.ProxyFetch || !caps.MetaAPI || !caps.InternalAPI {
		t.Fatalf("capabilities = %+v", caps)
	}
	if caps.GroupFiles || caps.Forward {
		t.Fatalf("satori must not declare group files/forward: %+v", caps)
	}
	var platform any = a
	if _, ok := transport.As[transport.RoleManager](platform); !ok {
		t.Fatal("satori must implement RoleManager")
	}
	if _, ok := transport.As[transport.ProxyFetcher](platform); !ok {
		t.Fatal("satori must implement ProxyFetcher")
	}
	if _, ok := transport.As[transport.MetaProvider](platform); !ok {
		t.Fatal("satori must implement MetaProvider")
	}
	if _, ok := transport.As[transport.InternalCaller](platform); !ok {
		t.Fatal("satori must implement InternalCaller")
	}
}
