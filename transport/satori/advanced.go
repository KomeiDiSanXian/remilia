package satori

// advanced.go 实现 Satori 的高级 API：角色管理、资源代理、元信息与原生调用。
//
// 对应 v1 的 GuildRole/ProxyFetch/MetaGet/InternalCall：
//   - guild.role.list / create / update / delete
//   - guild.member.role.set / unset
//   - GET  /{version}/proxy/{url}
//   - POST /{version}/meta
//   - POST /{version}/internal/{method}
//
// SDK 版本或后端适配器没有某个路由时，call 返回的 callError 会 Unwrap 成
// transport.ErrNotSupported，调用方用 errors.Is 做能力降级。

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

// maxProxyBytes 是代理下载的响应体上限，避免配置错误的 URL 拉爆内存。
const maxProxyBytes = 32 << 20

// satoriRole 是 Satori 协议的角色对象；协议只定义 id/name。
type satoriRole struct {
	ID   string  `json:"id"`
	Name *string `json:"name,omitempty"`
}

func (r satoriRole) role() transport.GuildRole {
	out := transport.GuildRole{ID: r.ID}
	if r.Name != nil {
		out.Name = *r.Name
	}
	return out
}

// rolePayload 把平台无关角色转换成 Satori 角色对象。
//
// Satori 只表达 ID/Name；Color/Position/Permissions/Hoist/Mentionable 无法表达，
// 由调用方按自身语义降级（新增字段时会破坏角色对象，故静默丢弃并在此说明）。
func rolePayload(role transport.GuildRole) map[string]any {
	payload := map[string]any{}
	if role.ID != "" {
		payload["id"] = role.ID
	}
	if role.Name != "" {
		payload["name"] = role.Name
	}
	return payload
}

// ListGuildRoles 实现 transport.RoleManager（单页；Satori 用 next 分页）。
func (a *Adapter) ListGuildRoles(ctx context.Context, guildID string) ([]transport.GuildRole, error) {
	if guildID == "" {
		return nil, errors.New("satori: guild id is required")
	}
	var out struct {
		Data []satoriRole `json:"data"`
	}
	if err := a.call(ctx, "guild.role.list", map[string]any{"guild_id": guildID}, &out); err != nil {
		return nil, err
	}
	roles := make([]transport.GuildRole, 0, len(out.Data))
	for _, r := range out.Data {
		roles = append(roles, r.role())
	}
	return roles, nil
}

// CreateGuildRole 实现 transport.RoleManager。
func (a *Adapter) CreateGuildRole(ctx context.Context, guildID string, role transport.GuildRole) (transport.GuildRole, error) {
	if guildID == "" {
		return transport.GuildRole{}, errors.New("satori: guild id is required")
	}
	var out satoriRole
	if err := a.call(ctx, "guild.role.create", map[string]any{
		"guild_id": guildID,
		"role":     rolePayload(role),
	}, &out); err != nil {
		return transport.GuildRole{}, err
	}
	created := out.role()
	// 部分 SDK 只回 {"id":"..."}；名称按请求补全，避免调用方拿到空名。
	if created.ID == "" {
		created.ID = role.ID
	}
	if created.Name == "" {
		created.Name = role.Name
	}
	return created, nil
}

// UpdateGuildRole 实现 transport.RoleManager。
//
// Satori 角色只有 id/name，因此除 Name 之外的 patch 字段无法表达：patch 里
// 完全没有 Name 时返回 transport.ErrNotSupported，而不是发一个空更新。
func (a *Adapter) UpdateGuildRole(ctx context.Context, guildID, roleID string, patch transport.RolePatch) error {
	if guildID == "" || roleID == "" {
		return errors.New("satori: guild id and role id are required")
	}
	if patch.Name == nil {
		return fmt.Errorf("%w: satori guild roles only expose id and name", transport.ErrNotSupported)
	}
	payload := rolePayload(transport.GuildRole{ID: roleID, Name: *patch.Name})
	return a.call(ctx, "guild.role.update", map[string]any{
		"guild_id": guildID,
		"role_id":  roleID,
		"role":     payload,
	}, nil)
}

// DeleteGuildRole 实现 transport.RoleManager。
func (a *Adapter) DeleteGuildRole(ctx context.Context, guildID, roleID string) error {
	if guildID == "" || roleID == "" {
		return errors.New("satori: guild id and role id are required")
	}
	return a.call(ctx, "guild.role.delete", map[string]any{"guild_id": guildID, "role_id": roleID}, nil)
}

// SetMemberRole 实现 transport.RoleManager。
func (a *Adapter) SetMemberRole(ctx context.Context, guildID, userID, roleID string) error {
	if guildID == "" || userID == "" || roleID == "" {
		return errors.New("satori: guild id, user id and role id are required")
	}
	return a.call(ctx, "guild.member.role.set", map[string]any{
		"guild_id": guildID, "user_id": userID, "role_id": roleID,
	}, nil)
}

// UnsetMemberRole 实现 transport.RoleManager。
func (a *Adapter) UnsetMemberRole(ctx context.Context, guildID, userID, roleID string) error {
	if guildID == "" || userID == "" || roleID == "" {
		return errors.New("satori: guild id, user id and role id are required")
	}
	return a.call(ctx, "guild.member.role.unset", map[string]any{
		"guild_id": guildID, "user_id": userID, "role_id": roleID,
	}, nil)
}

// ProxyFetch 实现 transport.ProxyFetcher。
//
// 路由是 GET /{version}/proxy/{url}：url 原样拼接（可含 "/"、查询串或
// internal: 内部链接），不做转义，与 Satori 协议一致。代理路由不需要
// Satori-Platform / Satori-User-ID 头，但仍带 Authorization。
func (a *Adapter) ProxyFetch(ctx context.Context, url string, headers map[string]string) (transport.ProxyResponse, error) {
	if strings.TrimSpace(url) == "" {
		return transport.ProxyResponse{}, errors.New("satori: proxy url is required")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.cfg.ServerURL+"/"+a.cfg.Version+"/proxy/"+url, nil)
	if err != nil {
		return transport.ProxyResponse{}, err
	}
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	if a.cfg.Token != "" {
		req.Header.Set("Authorization", "Bearer "+a.cfg.Token)
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return transport.ProxyResponse{}, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxProxyBytes))
	if err != nil {
		return transport.ProxyResponse{}, err
	}
	if resp.StatusCode >= 300 {
		return transport.ProxyResponse{}, &callError{method: "proxy", status: resp.StatusCode, body: shortBody(body)}
	}
	return transport.ProxyResponse{
		StatusCode:  resp.StatusCode,
		ContentType: resp.Header.Get("Content-Type"),
		Headers:     flattenHeader(resp.Header),
		Body:        body,
	}, nil
}

// flattenHeader 把 http.Header 压成单值映射：同名多值按 ", " 合并。
func flattenHeader(header http.Header) map[string]string {
	out := make(map[string]string, len(header))
	for name, values := range header {
		out[name] = strings.Join(values, ", ")
	}
	return out
}

// Meta 实现 transport.MetaProvider。
//
// 返回 SDK 元信息原始 JSON（logins、proxy_urls 等）；webhook 模式下应用启动
// 后可用它取得登录信息。
func (a *Adapter) Meta(ctx context.Context) (map[string]any, error) {
	out := map[string]any{}
	if err := a.call(ctx, "meta", map[string]any{}, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// InternalCall 实现 transport.InternalCaller。
//
// method 是 /{version}/internal/ 之后的原生路径（如 "channels/111222333"）；
// params 作为 JSON 请求体发送，nil 时发送 {}。Satori 的 internal 路由允许任意
// HTTP 方法，但平台无关接口只暴露 POST + JSON body：需要 DELETE 等原生动词的
// 调用属于平台专属场景，目前没有扩展入口。
//
// 响应是 JSON 时返回解码后的 any，否则返回原始字符串；非 2xx 返回的
// callError 在服务端没有 /internal 路由时 Unwrap 成 transport.ErrNotSupported。
func (a *Adapter) InternalCall(ctx context.Context, method string, params map[string]any) (any, error) {
	path := strings.TrimPrefix(strings.TrimSpace(method), "/")
	if path == "" {
		return nil, errors.New("satori: internal call requires a method path")
	}
	body := params
	if body == nil {
		body = map[string]any{}
	}
	payload, err := jsonx.Marshal(body)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.cfg.ServerURL+"/"+a.cfg.Version+"/internal/"+path, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if a.cfg.Token != "" {
		req.Header.Set("Authorization", "Bearer "+a.cfg.Token)
	}
	if a.cfg.Platform != "" {
		req.Header.Set("Satori-Platform", a.cfg.Platform)
	}
	if a.cfg.UserID != "" {
		req.Header.Set("Satori-User-ID", a.cfg.UserID)
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 {
		return nil, &callError{method: "internal/" + path, status: resp.StatusCode, body: shortBody(raw)}
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, nil
	}
	var decoded any
	if err := jsonx.Unmarshal(raw, &decoded); err != nil {
		// 原生接口可能返回纯文本/二进制标识；不做过度解析。
		return string(raw), nil
	}
	return decoded, nil
}

var (
	_ transport.RoleManager    = (*Adapter)(nil)
	_ transport.ProxyFetcher   = (*Adapter)(nil)
	_ transport.MetaProvider   = (*Adapter)(nil)
	_ transport.InternalCaller = (*Adapter)(nil)
)
