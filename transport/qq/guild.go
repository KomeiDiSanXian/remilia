package qq

// guild.go 实现 QQ 官方频道/子频道基础管理、机器人信息、频道私信会话与分享链接（#851）。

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
	"unicode/utf8"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

const maxGuildListLimit = 100

type qqBotProfile struct {
	ID       string `json:"id"`
	Username string `json:"username"`
	Avatar   string `json:"avatar"`
	// #880：真实 /users/@me 响应可能不包含 bot 字段；用指针区分“缺省”
	// 与显式 false，缺省时按机器人自身资料返回 IsBot=true。
	Bot              *bool  `json:"bot"`
	UnionOpenID      string `json:"union_openid"`
	UnionUserAccount string `json:"union_user_account"`
	ShareURL         string `json:"share_url"`
	WelcomeMsg       string `json:"welcome_msg"`
}

// GetBotInfo 实现 transport.BotInfoProvider（#851）。
func (a *Adapter) GetBotInfo(ctx context.Context) (transport.BotProfile, error) {
	raw, err := a.doJSON(ctx, http.MethodGet, "/users/@me", map[string]any{})
	if err != nil {
		return transport.BotProfile{}, err
	}
	var out qqBotProfile
	if err := jsonx.Unmarshal(raw, &out); err != nil {
		return transport.BotProfile{}, err
	}
	// /users/@me 是机器人自身资料：平台缺省 bot 字段时仍应视为机器人；
	// 若平台显式返回 bot=true/false 则保留显式值（#880）。
	isBot := true
	if out.Bot != nil {
		isBot = *out.Bot
	}
	return transport.BotProfile{
		ID:             out.ID,
		DisplayName:    out.Username,
		AvatarURL:      out.Avatar,
		IsBot:          isBot,
		UnionID:        out.UnionOpenID,
		UnionAccount:   out.UnionUserAccount,
		ShareURL:       out.ShareURL,
		WelcomeMessage: out.WelcomeMsg,
	}, nil
}

type qqGuildInfo struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Icon        string `json:"icon"`
	OwnerID     string `json:"owner_id"`
	Owner       bool   `json:"owner"`
	JoinedAt    string `json:"joined_at"`
	MemberCount int    `json:"member_count"`
	MaxMembers  int    `json:"max_members"`
	Description string `json:"description"`
}

func (g qqGuildInfo) transport() transport.GuildInfo {
	return transport.GuildInfo{
		ID:          g.ID,
		Name:        g.Name,
		IconURL:     g.Icon,
		OwnerID:     g.OwnerID,
		Owner:       g.Owner,
		MemberCount: g.MemberCount,
		MaxMembers:  g.MaxMembers,
		Description: g.Description,
		JoinedAt:    qqParseOptionalTime(g.JoinedAt),
	}
}

func decodeQQGuildList(raw []byte) ([]qqGuildInfo, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, nil
	}
	if trimmed[0] == '[' {
		var list []qqGuildInfo
		if err := jsonx.Unmarshal(trimmed, &list); err != nil {
			return nil, err
		}
		return list, nil
	}
	var obj struct {
		Guilds []qqGuildInfo `json:"guilds"`
	}
	if err := jsonx.Unmarshal(trimmed, &obj); err != nil {
		return nil, err
	}
	return obj.Guilds, nil
}

// ListGuilds 实现 transport.GuildManager（#851）。
// 官方文档表格写 {"guilds":[...]} 而示例为数组，两种 shape 均兼容。
func (a *Adapter) ListGuilds(ctx context.Context) ([]transport.GuildInfo, error) {
	var out []transport.GuildInfo
	cursor := ""
	seen := make(map[string]struct{})
	total := 0
	for page := 1; page <= maxGroupMemberPages; page++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		path := "/users/@me/guilds?limit=" + strconv.Itoa(maxGuildListLimit)
		if cursor != "" {
			path += "&after=" + url.QueryEscape(cursor)
		}
		raw, err := a.doJSON(ctx, http.MethodGet, path, map[string]any{})
		if err != nil {
			return nil, err
		}
		items, err := decodeQQGuildList(raw)
		if err != nil {
			return nil, err
		}
		if total+len(items) > maxGroupMemberListMembers {
			return nil, fmt.Errorf("%w: exceeds %d guilds", ErrGroupListLimit, maxGroupMemberListMembers)
		}
		total += len(items)
		for _, item := range items {
			out = append(out, item.transport())
		}
		if len(items) < maxGuildListLimit {
			return out, nil
		}
		next := items[len(items)-1].ID
		if next == "" {
			return nil, errors.New("qq: guild list page missing last guild id")
		}
		if next == cursor {
			return nil, fmt.Errorf("%w: cursor %q repeats immediately", ErrGroupListCycle, next)
		}
		if _, ok := seen[next]; ok {
			return nil, fmt.Errorf("%w: cursor %q revisited", ErrGroupListCycle, next)
		}
		seen[cursor] = struct{}{}
		cursor = next
	}
	return nil, fmt.Errorf("%w: exceeds %d pages", ErrGroupListPageLimit, maxGroupMemberPages)
}

// GetGuild 实现 transport.GuildManager（#851）。
func (a *Adapter) GetGuild(ctx context.Context, guildID string) (transport.GuildInfo, error) {
	if strings.TrimSpace(guildID) == "" {
		return transport.GuildInfo{}, errors.New("qq: guild id is required")
	}
	raw, err := a.doJSON(ctx, http.MethodGet, "/guilds/"+url.PathEscape(guildID), map[string]any{})
	if err != nil {
		return transport.GuildInfo{}, err
	}
	var out qqGuildInfo
	if err := jsonx.Unmarshal(raw, &out); err != nil {
		return transport.GuildInfo{}, err
	}
	return out.transport(), nil
}

type qqGuildChannel struct {
	ID              string `json:"id"`
	GuildID         string `json:"guild_id"`
	Name            string `json:"name"`
	Type            int    `json:"type"`
	SubType         int    `json:"sub_type"`
	Position        int    `json:"position"`
	ParentID        string `json:"parent_id"`
	OwnerID         string `json:"owner_id"`
	PrivateType     int    `json:"private_type"`
	SpeakPermission int    `json:"speak_permission"`
	ApplicationID   string `json:"application_id"`
	Permissions     string `json:"permissions"`
}

func (c qqGuildChannel) transport() transport.GuildChannel {
	return transport.GuildChannel{
		ID:              c.ID,
		GuildID:         c.GuildID,
		Name:            c.Name,
		Type:            c.Type,
		SubType:         c.SubType,
		Position:        c.Position,
		ParentID:        c.ParentID,
		OwnerID:         c.OwnerID,
		PrivateType:     c.PrivateType,
		SpeakPermission: c.SpeakPermission,
		ApplicationID:   c.ApplicationID,
		Permissions:     c.Permissions,
	}
}

func decodeQQChannelList(raw []byte) ([]qqGuildChannel, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, nil
	}
	if trimmed[0] == '[' {
		var list []qqGuildChannel
		if err := jsonx.Unmarshal(trimmed, &list); err != nil {
			return nil, err
		}
		return list, nil
	}
	var obj struct {
		Channels []qqGuildChannel `json:"channels"`
	}
	if err := jsonx.Unmarshal(trimmed, &obj); err != nil {
		return nil, err
	}
	return obj.Channels, nil
}

func validQQChannelType(t int) bool {
	switch t {
	case 0, 2, 4, 10005, 10006, 10007:
		return true
	default:
		return false
	}
}

func validQQChannelSubType(t int) bool  { return t >= 0 && t <= 3 }
func validQQPrivateType(t int) bool     { return t >= 0 && t <= 2 }
func validQQSpeakPermission(t int) bool { return t >= 0 && t <= 2 }

// ListGuildChannels 实现 transport.GuildManager（#851）。
func (a *Adapter) ListGuildChannels(ctx context.Context, guildID string) ([]transport.GuildChannel, error) {
	if strings.TrimSpace(guildID) == "" {
		return nil, errors.New("qq: guild id is required")
	}
	raw, err := a.doJSON(ctx, http.MethodGet, "/guilds/"+url.PathEscape(guildID)+"/channels", map[string]any{})
	if err != nil {
		return nil, err
	}
	list, err := decodeQQChannelList(raw)
	if err != nil {
		return nil, err
	}
	if len(list) > maxGroupMemberListMembers {
		return nil, fmt.Errorf("%w: exceeds %d channels", ErrGroupListLimit, maxGroupMemberListMembers)
	}
	out := make([]transport.GuildChannel, 0, len(list))
	for _, item := range list {
		out = append(out, item.transport())
	}
	return out, nil
}

// CreateGuildChannel 实现 transport.GuildManager（#851）。
func (a *Adapter) CreateGuildChannel(ctx context.Context, guildID string, input transport.GuildChannelCreate) (transport.GuildChannel, error) {
	if strings.TrimSpace(guildID) == "" {
		return transport.GuildChannel{}, errors.New("qq: guild id is required")
	}
	name := strings.TrimSpace(input.Name)
	if name == "" {
		return transport.GuildChannel{}, errors.New("qq: channel name is required")
	}
	if !validQQChannelType(input.Type) {
		return transport.GuildChannel{}, fmt.Errorf("qq: unsupported channel type %d", input.Type)
	}
	if !validQQChannelSubType(input.SubType) {
		return transport.GuildChannel{}, fmt.Errorf("qq: unsupported channel sub_type %d", input.SubType)
	}
	if input.Position < 0 {
		return transport.GuildChannel{}, errors.New("qq: channel position must be non-negative")
	}
	if !validQQPrivateType(input.PrivateType) {
		return transport.GuildChannel{}, fmt.Errorf("qq: unsupported private_type %d", input.PrivateType)
	}
	if !validQQSpeakPermission(input.SpeakPermission) {
		return transport.GuildChannel{}, fmt.Errorf("qq: unsupported speak_permission %d", input.SpeakPermission)
	}
	body := map[string]any{
		"name":             name,
		"type":             input.Type,
		"sub_type":         input.SubType,
		"position":         input.Position,
		"private_type":     input.PrivateType,
		"speak_permission": input.SpeakPermission,
	}
	if input.ParentID != "" {
		body["parent_id"] = input.ParentID
	}
	if len(input.PrivateUserIDs) > 0 {
		body["private_user_ids"] = append([]string(nil), input.PrivateUserIDs...)
	}
	if input.ApplicationID != "" {
		body["application_id"] = input.ApplicationID
	}
	raw, err := a.doJSON(ctx, http.MethodPost, "/guilds/"+url.PathEscape(guildID)+"/channels", body)
	if err != nil {
		return transport.GuildChannel{}, err
	}
	var out qqGuildChannel
	if err := jsonx.Unmarshal(raw, &out); err != nil {
		return transport.GuildChannel{}, err
	}
	return out.transport(), nil
}

// GetGuildChannel 实现 transport.GuildManager（#851）。
func (a *Adapter) GetGuildChannel(ctx context.Context, channelID string) (transport.GuildChannel, error) {
	if strings.TrimSpace(channelID) == "" {
		return transport.GuildChannel{}, errors.New("qq: channel id is required")
	}
	raw, err := a.doJSON(ctx, http.MethodGet, "/channels/"+url.PathEscape(channelID), map[string]any{})
	if err != nil {
		return transport.GuildChannel{}, err
	}
	var out qqGuildChannel
	if err := jsonx.Unmarshal(raw, &out); err != nil {
		return transport.GuildChannel{}, err
	}
	return out.transport(), nil
}

// UpdateGuildChannel 实现 transport.GuildManager（#851）。
func (a *Adapter) UpdateGuildChannel(ctx context.Context, channelID string, patch transport.GuildChannelPatch) (transport.GuildChannel, error) {
	if strings.TrimSpace(channelID) == "" {
		return transport.GuildChannel{}, errors.New("qq: channel id is required")
	}
	if patch.Name == nil && patch.Position == nil && patch.ParentID == nil &&
		patch.PrivateType == nil && patch.SpeakPermission == nil {
		return transport.GuildChannel{}, errors.New("qq: channel patch is empty")
	}
	body := map[string]any{}
	if patch.Name != nil {
		name := strings.TrimSpace(*patch.Name)
		if name == "" {
			return transport.GuildChannel{}, errors.New("qq: channel name is required")
		}
		body["name"] = name
	}
	if patch.Position != nil {
		if *patch.Position < 0 {
			return transport.GuildChannel{}, errors.New("qq: channel position must be non-negative")
		}
		body["position"] = *patch.Position
	}
	if patch.ParentID != nil {
		body["parent_id"] = *patch.ParentID
	}
	if patch.PrivateType != nil {
		if !validQQPrivateType(*patch.PrivateType) {
			return transport.GuildChannel{}, fmt.Errorf("qq: unsupported private_type %d", *patch.PrivateType)
		}
		body["private_type"] = *patch.PrivateType
	}
	if patch.SpeakPermission != nil {
		if !validQQSpeakPermission(*patch.SpeakPermission) {
			return transport.GuildChannel{}, fmt.Errorf("qq: unsupported speak_permission %d", *patch.SpeakPermission)
		}
		body["speak_permission"] = *patch.SpeakPermission
	}
	raw, err := a.doJSON(ctx, http.MethodPatch, "/channels/"+url.PathEscape(channelID), body)
	if err != nil {
		return transport.GuildChannel{}, err
	}
	var out qqGuildChannel
	if err := jsonx.Unmarshal(raw, &out); err != nil {
		return transport.GuildChannel{}, err
	}
	return out.transport(), nil
}

// DeleteGuildChannel 实现 transport.GuildManager（#851）。
func (a *Adapter) DeleteGuildChannel(ctx context.Context, channelID string) error {
	if strings.TrimSpace(channelID) == "" {
		return errors.New("qq: channel id is required")
	}
	_, err := a.doJSON(ctx, http.MethodDelete, "/channels/"+url.PathEscape(channelID), map[string]any{})
	return err
}

// CreateDirectMessageChannel 实现 transport.GuildManager（#851）。
func (a *Adapter) CreateDirectMessageChannel(ctx context.Context, recipientID, sourceGuildID string) (transport.DirectMessageChannel, error) {
	if strings.TrimSpace(recipientID) == "" {
		return transport.DirectMessageChannel{}, errors.New("qq: recipient id is required")
	}
	if strings.TrimSpace(sourceGuildID) == "" {
		return transport.DirectMessageChannel{}, errors.New("qq: source guild id is required")
	}
	raw, err := a.doJSON(ctx, http.MethodPost, "/users/@me/dms", map[string]any{
		"recipient_id":    recipientID,
		"source_guild_id": sourceGuildID,
	})
	if err != nil {
		return transport.DirectMessageChannel{}, err
	}
	var out struct {
		GuildID    string           `json:"guild_id"`
		ChannelID  string           `json:"channel_id"`
		CreateTime jsonx.RawMessage `json:"create_time"`
	}
	if err := jsonx.Unmarshal(raw, &out); err != nil {
		return transport.DirectMessageChannel{}, err
	}
	var createdAt time.Time
	trimmed := strings.TrimSpace(string(out.CreateTime))
	if trimmed != "" && trimmed != "null" && trimmed != `""` {
		n := parseSeconds(out.CreateTime)
		if n <= 0 {
			return transport.DirectMessageChannel{}, fmt.Errorf("qq: invalid dm create_time %s", trimmed)
		}
		createdAt = time.Unix(n, 0).UTC()
	}
	return transport.DirectMessageChannel{
		GuildID:   out.GuildID,
		ChannelID: out.ChannelID,
		CreatedAt: createdAt,
	}, nil
}

// GenerateShareLink 实现 transport.ShareLinkGenerator（#851）。
func (a *Adapter) GenerateShareLink(ctx context.Context, callbackData string) (string, error) {
	if utf8.RuneCountInString(callbackData) > 32 {
		return "", errors.New("qq: callback_data exceeds 32 characters")
	}
	body := map[string]any{}
	if callbackData != "" {
		body["callback_data"] = callbackData
	}
	raw, err := a.doJSON(ctx, http.MethodPost, "/v2/generate_url_link", body)
	if err != nil {
		return "", err
	}
	var out struct {
		Data struct {
			URL string `json:"url"`
		} `json:"data"`
	}
	if err := jsonx.Unmarshal(raw, &out); err != nil {
		return "", err
	}
	if out.Data.URL == "" {
		return "", errors.New("qq: generate_url_link response missing data.url")
	}
	return out.Data.URL, nil
}

var (
	_ transport.BotInfoProvider    = (*Adapter)(nil)
	_ transport.GuildManager       = (*Adapter)(nil)
	_ transport.ShareLinkGenerator = (*Adapter)(nil)
)
