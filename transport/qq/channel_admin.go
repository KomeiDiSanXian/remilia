package qq

// channel_admin.go 实现 QQ 频道权限、API 权限、禁言与精华消息接口（#863）。

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func validatePermissionMask(value, name string) error {
	if value == "" {
		return nil
	}
	if _, err := strconv.ParseUint(value, 10, 64); err != nil {
		return fmt.Errorf("qq: %s must be an unsigned integer bitmask string", name)
	}
	return nil
}

func validatePermissionUpdate(add, remove string) (map[string]any, error) {
	add = strings.TrimSpace(add)
	remove = strings.TrimSpace(remove)
	if add == "" && remove == "" {
		return nil, errors.New("qq: permission update requires add or remove")
	}
	if err := validatePermissionMask(add, "add"); err != nil {
		return nil, err
	}
	if err := validatePermissionMask(remove, "remove"); err != nil {
		return nil, err
	}
	body := map[string]any{}
	if add != "" {
		body["add"] = add
	}
	if remove != "" {
		body["remove"] = remove
	}
	return body, nil
}

type qqChannelPermission struct {
	ChannelID   string `json:"channel_id"`
	UserID      string `json:"user_id"`
	RoleID      string `json:"role_id"`
	Permissions string `json:"permissions"`
}

func (p qqChannelPermission) transport() transport.ChannelPermission {
	return transport.ChannelPermission{
		ChannelID:   p.ChannelID,
		UserID:      p.UserID,
		RoleID:      p.RoleID,
		Permissions: p.Permissions,
	}
}

func (a *Adapter) getChannelPermission(ctx context.Context, path string) (transport.ChannelPermission, error) {
	raw, err := a.doJSON(ctx, http.MethodGet, path, map[string]any{})
	if err != nil {
		return transport.ChannelPermission{}, err
	}
	var out qqChannelPermission
	if err := jsonx.Unmarshal(raw, &out); err != nil {
		return transport.ChannelPermission{}, err
	}
	return out.transport(), nil
}

// GetChannelUserPermissions 实现 transport.ChannelPermissionManager（#863）。
func (a *Adapter) GetChannelUserPermissions(ctx context.Context, channelID, userID string) (transport.ChannelPermission, error) {
	if strings.TrimSpace(channelID) == "" {
		return transport.ChannelPermission{}, errors.New("qq: channel id is required")
	}
	if strings.TrimSpace(userID) == "" {
		return transport.ChannelPermission{}, errors.New("qq: user id is required")
	}
	return a.getChannelPermission(ctx, "/channels/"+url.PathEscape(channelID)+"/members/"+url.PathEscape(userID)+"/permissions")
}

// UpdateChannelUserPermissions 实现 transport.ChannelPermissionManager（#863）。
func (a *Adapter) UpdateChannelUserPermissions(ctx context.Context, channelID, userID, add, remove string) error {
	if strings.TrimSpace(channelID) == "" {
		return errors.New("qq: channel id is required")
	}
	if strings.TrimSpace(userID) == "" {
		return errors.New("qq: user id is required")
	}
	body, err := validatePermissionUpdate(add, remove)
	if err != nil {
		return err
	}
	_, err = a.doJSON(ctx, http.MethodPut,
		"/channels/"+url.PathEscape(channelID)+"/members/"+url.PathEscape(userID)+"/permissions", body)
	return err
}

// GetChannelRolePermissions 实现 transport.ChannelPermissionManager（#863）。
func (a *Adapter) GetChannelRolePermissions(ctx context.Context, channelID, roleID string) (transport.ChannelPermission, error) {
	if strings.TrimSpace(channelID) == "" {
		return transport.ChannelPermission{}, errors.New("qq: channel id is required")
	}
	if strings.TrimSpace(roleID) == "" {
		return transport.ChannelPermission{}, errors.New("qq: role id is required")
	}
	return a.getChannelPermission(ctx, "/channels/"+url.PathEscape(channelID)+"/roles/"+url.PathEscape(roleID)+"/permissions")
}

// UpdateChannelRolePermissions 实现 transport.ChannelPermissionManager（#863）。
func (a *Adapter) UpdateChannelRolePermissions(ctx context.Context, channelID, roleID, add, remove string) error {
	if strings.TrimSpace(channelID) == "" {
		return errors.New("qq: channel id is required")
	}
	if strings.TrimSpace(roleID) == "" {
		return errors.New("qq: role id is required")
	}
	body, err := validatePermissionUpdate(add, remove)
	if err != nil {
		return err
	}
	_, err = a.doJSON(ctx, http.MethodPut,
		"/channels/"+url.PathEscape(channelID)+"/roles/"+url.PathEscape(roleID)+"/permissions", body)
	return err
}

type qqAPIPermission struct {
	Path        string `json:"path"`
	Method      string `json:"method"`
	Description string `json:"desc"`
	AuthStatus  int    `json:"auth_status"`
}

// ListGuildAPIPermissions 实现 transport.GuildAPIPermissionManager（#863）。
func (a *Adapter) ListGuildAPIPermissions(ctx context.Context, guildID string) ([]transport.GuildAPIPermission, error) {
	if strings.TrimSpace(guildID) == "" {
		return nil, errors.New("qq: guild id is required")
	}
	raw, err := a.doJSON(ctx, http.MethodGet, "/guilds/"+url.PathEscape(guildID)+"/api_permission", map[string]any{})
	if err != nil {
		return nil, err
	}
	trimmed := bytes.TrimSpace(raw)
	var apis []qqAPIPermission
	if len(trimmed) > 0 && trimmed[0] == '[' {
		if err := jsonx.Unmarshal(trimmed, &apis); err != nil {
			return nil, err
		}
	} else {
		var out struct {
			APIs []qqAPIPermission `json:"apis"`
		}
		if err := jsonx.Unmarshal(trimmed, &out); err != nil {
			return nil, err
		}
		apis = out.APIs
	}
	result := make([]transport.GuildAPIPermission, 0, len(apis))
	for _, api := range apis {
		result = append(result, transport.GuildAPIPermission{
			Path:        api.Path,
			Method:      api.Method,
			Description: api.Description,
			Authorized:  api.AuthStatus == 1,
		})
	}
	return result, nil
}

// DemandGuildAPIPermission 实现 transport.GuildAPIPermissionManager（#863）。
func (a *Adapter) DemandGuildAPIPermission(ctx context.Context, guildID, channelID, path, method, description string) (transport.GuildAPIPermissionDemand, error) {
	if strings.TrimSpace(guildID) == "" {
		return transport.GuildAPIPermissionDemand{}, errors.New("qq: guild id is required")
	}
	if strings.TrimSpace(channelID) == "" {
		return transport.GuildAPIPermissionDemand{}, errors.New("qq: channel id is required")
	}
	if strings.TrimSpace(path) == "" {
		return transport.GuildAPIPermissionDemand{}, errors.New("qq: api path is required")
	}
	if strings.TrimSpace(method) == "" {
		return transport.GuildAPIPermissionDemand{}, errors.New("qq: api method is required")
	}
	raw, err := a.doJSON(ctx, http.MethodPost, "/guilds/"+url.PathEscape(guildID)+"/api_permission/demand", map[string]any{
		"channel_id": channelID,
		"api_identify": map[string]any{
			"path":   path,
			"method": method,
		},
		"desc": description,
	})
	if err != nil {
		return transport.GuildAPIPermissionDemand{}, err
	}
	var out struct {
		GuildID     string `json:"guild_id"`
		ChannelID   string `json:"channel_id"`
		APIIdentify struct {
			Path   string `json:"path"`
			Method string `json:"method"`
		} `json:"api_identify"`
		Title string `json:"title"`
		Desc  string `json:"desc"`
	}
	if err := jsonx.Unmarshal(raw, &out); err != nil {
		return transport.GuildAPIPermissionDemand{}, err
	}
	return transport.GuildAPIPermissionDemand{
		GuildID:     out.GuildID,
		ChannelID:   out.ChannelID,
		Path:        out.APIIdentify.Path,
		Method:      out.APIIdentify.Method,
		Title:       out.Title,
		Description: out.Desc,
	}, nil
}

func buildGuildMuteBody(spec transport.GuildMuteSpec) (map[string]any, error) {
	body := map[string]any{}
	switch {
	case spec.Clear:
		if spec.EndAt != nil || spec.Duration != 0 {
			return nil, errors.New("qq: mute spec Clear cannot be combined with EndAt or Duration")
		}
		body["mute_seconds"] = "0"
	case spec.EndAt != nil && spec.Duration != 0:
		return nil, errors.New("qq: mute spec EndAt and Duration are mutually exclusive")
	case spec.EndAt != nil:
		if spec.EndAt.IsZero() {
			return nil, errors.New("qq: mute spec EndAt is zero")
		}
		body["mute_end_timestamp"] = strconv.FormatInt(spec.EndAt.Unix(), 10)
	case spec.Duration != 0:
		if spec.Duration < 0 {
			return nil, errors.New("qq: mute Duration must be positive")
		}
		seconds := int64(spec.Duration / time.Second)
		if seconds <= 0 {
			return nil, errors.New("qq: mute Duration must be at least 1 second")
		}
		body["mute_seconds"] = strconv.FormatInt(seconds, 10)
	default:
		return nil, errors.New("qq: mute spec requires Clear, EndAt or Duration")
	}
	return body, nil
}

// MuteGuildMember 实现 transport.GuildMuteManager（#863）。
func (a *Adapter) MuteGuildMember(ctx context.Context, guildID, userID string, spec transport.GuildMuteSpec) error {
	if strings.TrimSpace(guildID) == "" {
		return errors.New("qq: guild id is required")
	}
	if strings.TrimSpace(userID) == "" {
		return errors.New("qq: user id is required")
	}
	body, err := buildGuildMuteBody(spec)
	if err != nil {
		return err
	}
	_, err = a.doJSON(ctx, http.MethodPatch,
		"/guilds/"+url.PathEscape(guildID)+"/members/"+url.PathEscape(userID)+"/mute", body)
	return err
}

// MuteGuildMembers 实现 transport.GuildMuteManager（#863）。
func (a *Adapter) MuteGuildMembers(ctx context.Context, guildID string, userIDs []string, spec transport.GuildMuteSpec) ([]string, error) {
	if strings.TrimSpace(guildID) == "" {
		return nil, errors.New("qq: guild id is required")
	}
	body, err := buildGuildMuteBody(spec)
	if err != nil {
		return nil, err
	}
	if len(userIDs) == 0 {
		return nil, errors.New("qq: mute user_ids are required")
	}
	seen := make(map[string]struct{}, len(userIDs))
	unique := make([]string, 0, len(userIDs))
	for _, id := range userIDs {
		id = strings.TrimSpace(id)
		if id == "" {
			return nil, errors.New("qq: mute user_ids contains empty id")
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		unique = append(unique, id)
	}
	body["user_ids"] = unique
	raw, err := a.doJSON(ctx, http.MethodPatch, "/guilds/"+url.PathEscape(guildID)+"/mute", body)
	if err != nil {
		return nil, err
	}
	var out struct {
		UserIDs []string `json:"user_ids"`
	}
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := jsonx.Unmarshal(raw, &out); err != nil {
			return nil, err
		}
	}
	return append([]string(nil), out.UserIDs...), nil
}

// MuteGuild 实现 transport.GuildMuteManager（#863）。
func (a *Adapter) MuteGuild(ctx context.Context, guildID string, spec transport.GuildMuteSpec) error {
	if strings.TrimSpace(guildID) == "" {
		return errors.New("qq: guild id is required")
	}
	body, err := buildGuildMuteBody(spec)
	if err != nil {
		return err
	}
	_, err = a.doJSON(ctx, http.MethodPatch, "/guilds/"+url.PathEscape(guildID)+"/mute", body)
	return err
}

type qqPinnedMessage struct {
	GuildID    string   `json:"guild_id"`
	ChannelID  string   `json:"channel_id"`
	MessageIDs []string `json:"message_ids"`
}

func (p qqPinnedMessage) transport() transport.PinnedMessage {
	return transport.PinnedMessage{
		GuildID:    p.GuildID,
		ChannelID:  p.ChannelID,
		MessageIDs: append([]string(nil), p.MessageIDs...),
	}
}

// ListPinnedMessages 实现 transport.PinnedMessageManager（#863）。
func (a *Adapter) ListPinnedMessages(ctx context.Context, channelID string) (transport.PinnedMessage, error) {
	if strings.TrimSpace(channelID) == "" {
		return transport.PinnedMessage{}, errors.New("qq: channel id is required")
	}
	raw, err := a.doJSON(ctx, http.MethodGet, "/channels/"+url.PathEscape(channelID)+"/pins", map[string]any{})
	if err != nil {
		return transport.PinnedMessage{}, err
	}
	var out qqPinnedMessage
	if err := jsonx.Unmarshal(raw, &out); err != nil {
		return transport.PinnedMessage{}, err
	}
	return out.transport(), nil
}

// PinMessage 实现 transport.PinnedMessageManager（#863）。
func (a *Adapter) PinMessage(ctx context.Context, channelID, messageID string) (transport.PinnedMessage, error) {
	if strings.TrimSpace(channelID) == "" {
		return transport.PinnedMessage{}, errors.New("qq: channel id is required")
	}
	if strings.TrimSpace(messageID) == "" {
		return transport.PinnedMessage{}, errors.New("qq: message id is required")
	}
	raw, err := a.doJSON(ctx, http.MethodPut,
		"/channels/"+url.PathEscape(channelID)+"/pins/"+url.PathEscape(messageID), map[string]any{})
	if err != nil {
		return transport.PinnedMessage{}, err
	}
	var out qqPinnedMessage
	if err := jsonx.Unmarshal(raw, &out); err != nil {
		return transport.PinnedMessage{}, err
	}
	return out.transport(), nil
}

// UnpinMessage 实现 transport.PinnedMessageManager（#863）。
func (a *Adapter) UnpinMessage(ctx context.Context, channelID, messageID string) error {
	if strings.TrimSpace(channelID) == "" {
		return errors.New("qq: channel id is required")
	}
	if strings.TrimSpace(messageID) == "" {
		return errors.New("qq: message id is required")
	}
	_, err := a.doJSON(ctx, http.MethodDelete,
		"/channels/"+url.PathEscape(channelID)+"/pins/"+url.PathEscape(messageID), map[string]any{})
	return err
}

var (
	_ transport.ChannelPermissionManager  = (*Adapter)(nil)
	_ transport.GuildAPIPermissionManager = (*Adapter)(nil)
	_ transport.GuildMuteManager          = (*Adapter)(nil)
	_ transport.PinnedMessageManager      = (*Adapter)(nil)
)
