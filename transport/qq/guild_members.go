package qq

// guild_members.go 实现 QQ 官方频道成员与身份组管理（#859）。

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

const maxGuildMemberPageLimit = 400

type qqGuildMember struct {
	User struct {
		ID          string `json:"id"`
		Username    string `json:"username"`
		Avatar      string `json:"avatar"`
		Bot         bool   `json:"bot"`
		UnionOpenID string `json:"union_openid"`
	} `json:"user"`
	Nick     string   `json:"nick"`
	Roles    []string `json:"roles"`
	JoinedAt string   `json:"joined_at"`
	Deaf     bool     `json:"deaf"`
	Mute     bool     `json:"mute"`
	Pending  bool     `json:"pending"`
}

func (m qqGuildMember) transport() transport.GuildMember {
	return transport.GuildMember{
		UserID:      m.User.ID,
		DisplayName: m.User.Username,
		Nick:        m.Nick,
		AvatarURL:   m.User.Avatar,
		UnionID:     m.User.UnionOpenID,
		IsBot:       m.User.Bot,
		Roles:       append([]string(nil), m.Roles...),
		JoinedAt:    qqParseOptionalTime(m.JoinedAt),
		Deaf:        m.Deaf,
		Mute:        m.Mute,
		Pending:     m.Pending,
	}
}

// ListGuildMembers 实现 transport.GuildMemberManager（#859）。
func (a *Adapter) ListGuildMembers(ctx context.Context, guildID string) ([]transport.GuildMember, error) {
	if strings.TrimSpace(guildID) == "" {
		return nil, errors.New("qq: guild id is required")
	}
	basePath := "/guilds/" + url.PathEscape(guildID) + "/members"
	var out []transport.GuildMember
	seenUsers := make(map[string]struct{})
	seenCursors := make(map[string]struct{})
	cursor := ""
	rawCount := 0
	for page := 1; page <= maxGroupMemberPages; page++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		path := basePath + "?limit=" + strconv.Itoa(maxGuildMemberPageLimit)
		if cursor != "" {
			path += "&after=" + url.QueryEscape(cursor)
		}
		raw, err := a.doJSON(ctx, http.MethodGet, path, map[string]any{})
		if err != nil {
			return nil, err
		}
		var items []qqGuildMember
		if err := jsonx.Unmarshal(raw, &items); err != nil {
			return nil, err
		}
		if len(items) == 0 {
			return out, nil
		}
		if rawCount+len(items) > maxGroupMemberListMembers {
			return nil, fmt.Errorf("%w: exceeds %d guild members", ErrGroupListLimit, maxGroupMemberListMembers)
		}
		rawCount += len(items)
		for _, item := range items {
			member := item.transport()
			if member.UserID != "" {
				if _, ok := seenUsers[member.UserID]; ok {
					continue
				}
				seenUsers[member.UserID] = struct{}{}
			}
			out = append(out, member)
		}
		lastID := items[len(items)-1].User.ID
		if lastID == "" {
			return nil, errors.New("qq: guild member page missing last user id")
		}
		if lastID == cursor {
			return nil, fmt.Errorf("%w: after %q repeats immediately", ErrGroupListCycle, lastID)
		}
		if _, ok := seenCursors[lastID]; ok {
			return nil, fmt.Errorf("%w: after %q revisited", ErrGroupListCycle, lastID)
		}
		seenCursors[cursor] = struct{}{}
		cursor = lastID
	}
	return nil, fmt.Errorf("%w: exceeds %d pages", ErrGroupListPageLimit, maxGroupMemberPages)
}

// GetGuildMember 实现 transport.GuildMemberManager（#859）。
func (a *Adapter) GetGuildMember(ctx context.Context, guildID, userID string) (transport.GuildMember, error) {
	if strings.TrimSpace(guildID) == "" {
		return transport.GuildMember{}, errors.New("qq: guild id is required")
	}
	if strings.TrimSpace(userID) == "" {
		return transport.GuildMember{}, errors.New("qq: user id is required")
	}
	raw, err := a.doJSON(ctx, http.MethodGet,
		"/guilds/"+url.PathEscape(guildID)+"/members/"+url.PathEscape(userID), map[string]any{})
	if err != nil {
		return transport.GuildMember{}, err
	}
	var out qqGuildMember
	if err := jsonx.Unmarshal(raw, &out); err != nil {
		return transport.GuildMember{}, err
	}
	return out.transport(), nil
}

func validGuildHistoryDays(days int) bool {
	switch days {
	case -1, 0, 3, 7, 15, 30:
		return true
	default:
		return false
	}
}

// RemoveGuildMember 实现 transport.GuildMemberManager（#859）。
func (a *Adapter) RemoveGuildMember(ctx context.Context, guildID, userID string, options transport.GuildMemberRemoveOptions) error {
	if strings.TrimSpace(guildID) == "" {
		return errors.New("qq: guild id is required")
	}
	if strings.TrimSpace(userID) == "" {
		return errors.New("qq: user id is required")
	}
	if !validGuildHistoryDays(options.DeleteHistoryMsgDays) {
		return fmt.Errorf("qq: invalid delete_history_msg_days %d", options.DeleteHistoryMsgDays)
	}
	body := map[string]any{}
	if options.AddToBlacklist {
		body["add_blacklist"] = true
	}
	if options.DeleteHistoryMsgDays != 0 {
		body["delete_history_msg_days"] = options.DeleteHistoryMsgDays
	}
	_, err := a.doJSON(ctx, http.MethodDelete,
		"/guilds/"+url.PathEscape(guildID)+"/members/"+url.PathEscape(userID), body)
	return err
}

func decodeQQRoleMembers(raw []byte) (members []qqGuildMember, next string, err error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, "", nil
	}
	if trimmed[0] == '[' {
		if err := jsonx.Unmarshal(trimmed, &members); err != nil {
			return nil, "", err
		}
		return members, "", nil
	}
	var obj struct {
		Data []qqGuildMember `json:"data"`
		Next string          `json:"next"`
	}
	if err := jsonx.Unmarshal(trimmed, &obj); err != nil {
		return nil, "", err
	}
	return obj.Data, obj.Next, nil
}

// ListRoleMembers 实现 transport.GuildMemberManager（#859）。
func (a *Adapter) ListRoleMembers(ctx context.Context, guildID, roleID string) ([]transport.GuildMember, error) {
	if strings.TrimSpace(guildID) == "" {
		return nil, errors.New("qq: guild id is required")
	}
	if strings.TrimSpace(roleID) == "" {
		return nil, errors.New("qq: role id is required")
	}
	basePath := "/guilds/" + url.PathEscape(guildID) + "/roles/" + url.PathEscape(roleID) + "/members"
	var out []transport.GuildMember
	cursor := ""
	seen := make(map[string]struct{})
	total := 0
	for page := 1; page <= maxGroupMemberPages; page++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		path := basePath + "?limit=" + strconv.Itoa(maxGuildMemberPageLimit)
		if cursor != "" {
			path += "&start_index=" + url.QueryEscape(cursor)
		}
		raw, err := a.doJSON(ctx, http.MethodGet, path, map[string]any{})
		if err != nil {
			return nil, err
		}
		items, next, err := decodeQQRoleMembers(raw)
		if err != nil {
			return nil, err
		}
		if total+len(items) > maxGroupMemberListMembers {
			return nil, fmt.Errorf("%w: exceeds %d role members", ErrGroupListLimit, maxGroupMemberListMembers)
		}
		total += len(items)
		for _, item := range items {
			out = append(out, item.transport())
		}
		next = strings.TrimSpace(next)
		if next == "" || next == "0" {
			return out, nil
		}
		if next == cursor {
			return nil, fmt.Errorf("%w: start_index %q repeats immediately", ErrGroupListCycle, next)
		}
		if _, ok := seen[next]; ok {
			return nil, fmt.Errorf("%w: start_index %q revisited", ErrGroupListCycle, next)
		}
		seen[cursor] = struct{}{}
		cursor = next
	}
	return nil, fmt.Errorf("%w: exceeds %d pages", ErrGroupListPageLimit, maxGroupMemberPages)
}

// ---- transport.RoleManager（#859）----

type qqGuildRole struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Color       uint32 `json:"color"`
	Hoist       int    `json:"hoist"`
	Number      int    `json:"number"`
	MemberLimit int    `json:"member_limit"`
}

func (r qqGuildRole) transport() transport.GuildRole {
	return transport.GuildRole{
		ID:       r.ID,
		Name:     r.Name,
		Color:    int(r.Color),
		Position: r.Number,
		Hoist:    r.Hoist != 0,
	}
}

func decodeQQRoles(raw []byte) ([]qqGuildRole, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, nil
	}
	if trimmed[0] == '[' {
		var roles []qqGuildRole
		if err := jsonx.Unmarshal(trimmed, &roles); err != nil {
			return nil, err
		}
		return roles, nil
	}
	var obj struct {
		Roles []qqGuildRole `json:"roles"`
	}
	if err := jsonx.Unmarshal(trimmed, &obj); err != nil {
		return nil, err
	}
	return obj.Roles, nil
}

// ListGuildRoles 实现 transport.RoleManager（#859）。
func (a *Adapter) ListGuildRoles(ctx context.Context, guildID string) ([]transport.GuildRole, error) {
	if strings.TrimSpace(guildID) == "" {
		return nil, errors.New("qq: guild id is required")
	}
	raw, err := a.doJSON(ctx, http.MethodGet, "/guilds/"+url.PathEscape(guildID)+"/roles", map[string]any{})
	if err != nil {
		return nil, err
	}
	roles, err := decodeQQRoles(raw)
	if err != nil {
		return nil, err
	}
	out := make([]transport.GuildRole, 0, len(roles))
	for _, role := range roles {
		out = append(out, role.transport())
	}
	return out, nil
}

func validQQRoleColor(color int) bool {
	return color >= 0 && uint64(color) <= 0xffffffff
}

// CreateGuildRole 实现 transport.RoleManager（#859）。
func (a *Adapter) CreateGuildRole(ctx context.Context, guildID string, role transport.GuildRole) (transport.GuildRole, error) {
	if strings.TrimSpace(guildID) == "" {
		return transport.GuildRole{}, errors.New("qq: guild id is required")
	}
	if role.Position != 0 || len(role.Permissions) > 0 || role.Mentionable {
		return transport.GuildRole{}, fmt.Errorf("%w: qq role create only supports name/color/hoist", transport.ErrNotSupported)
	}
	if !validQQRoleColor(role.Color) {
		return transport.GuildRole{}, errors.New("qq: role color must be a valid uint32 ARGB value")
	}
	hoist := 0
	if role.Hoist {
		hoist = 1
	}
	raw, err := a.doJSON(ctx, http.MethodPost, "/guilds/"+url.PathEscape(guildID)+"/roles", map[string]any{
		"name":  role.Name,
		"color": role.Color,
		"hoist": hoist,
	})
	if err != nil {
		return transport.GuildRole{}, err
	}
	var out struct {
		RoleID string       `json:"role_id"`
		Role   *qqGuildRole `json:"role"`
	}
	if err := jsonx.Unmarshal(raw, &out); err != nil {
		return transport.GuildRole{}, err
	}
	if out.Role != nil {
		created := out.Role.transport()
		if created.ID == "" {
			created.ID = out.RoleID
		}
		if created.ID == "" {
			return transport.GuildRole{}, errors.New("qq: create role response missing role id")
		}
		if created.Name == "" && out.Role.Name == "" {
			created.Name = role.Name
		}
		return created, nil
	}
	if out.RoleID == "" {
		return transport.GuildRole{}, errors.New("qq: create role response missing role id")
	}
	return transport.GuildRole{
		ID:    out.RoleID,
		Name:  role.Name,
		Color: role.Color,
		Hoist: role.Hoist,
	}, nil
}

// UpdateGuildRole 实现 transport.RoleManager（#859）。
func (a *Adapter) UpdateGuildRole(ctx context.Context, guildID, roleID string, patch transport.RolePatch) error {
	if strings.TrimSpace(guildID) == "" {
		return errors.New("qq: guild id is required")
	}
	if strings.TrimSpace(roleID) == "" {
		return errors.New("qq: role id is required")
	}
	if patch.Name == nil && patch.Color == nil && patch.Hoist == nil {
		if patch.Position != nil || len(patch.Permissions) > 0 || patch.Mentionable != nil {
			return fmt.Errorf("%w: qq role update only supports name/color/hoist", transport.ErrNotSupported)
		}
		return fmt.Errorf("%w: empty role patch", transport.ErrNotSupported)
	}
	if patch.Position != nil || len(patch.Permissions) > 0 || patch.Mentionable != nil {
		return fmt.Errorf("%w: qq role update only supports name/color/hoist", transport.ErrNotSupported)
	}
	body := map[string]any{}
	if patch.Name != nil {
		body["name"] = *patch.Name
	}
	if patch.Color != nil {
		if !validQQRoleColor(*patch.Color) {
			return errors.New("qq: role color must be a valid uint32 ARGB value")
		}
		body["color"] = *patch.Color
	}
	if patch.Hoist != nil {
		hoist := 0
		if *patch.Hoist {
			hoist = 1
		}
		body["hoist"] = hoist
	}
	_, err := a.doJSON(ctx, http.MethodPatch,
		"/guilds/"+url.PathEscape(guildID)+"/roles/"+url.PathEscape(roleID), body)
	return err
}

// DeleteGuildRole 实现 transport.RoleManager（#859）。
func (a *Adapter) DeleteGuildRole(ctx context.Context, guildID, roleID string) error {
	if strings.TrimSpace(guildID) == "" {
		return errors.New("qq: guild id is required")
	}
	if strings.TrimSpace(roleID) == "" {
		return errors.New("qq: role id is required")
	}
	_, err := a.doJSON(ctx, http.MethodDelete,
		"/guilds/"+url.PathEscape(guildID)+"/roles/"+url.PathEscape(roleID), map[string]any{})
	return err
}

// SetMemberRole 实现 transport.RoleManager（#859）。
func (a *Adapter) SetMemberRole(ctx context.Context, guildID, userID, roleID string) error {
	if strings.TrimSpace(guildID) == "" {
		return errors.New("qq: guild id is required")
	}
	if strings.TrimSpace(userID) == "" {
		return errors.New("qq: user id is required")
	}
	if strings.TrimSpace(roleID) == "" {
		return errors.New("qq: role id is required")
	}
	_, err := a.doJSON(ctx, http.MethodPut,
		"/guilds/"+url.PathEscape(guildID)+"/members/"+url.PathEscape(userID)+"/roles/"+url.PathEscape(roleID),
		map[string]any{})
	return err
}

// UnsetMemberRole 实现 transport.RoleManager（#859）。
func (a *Adapter) UnsetMemberRole(ctx context.Context, guildID, userID, roleID string) error {
	if strings.TrimSpace(guildID) == "" {
		return errors.New("qq: guild id is required")
	}
	if strings.TrimSpace(userID) == "" {
		return errors.New("qq: user id is required")
	}
	if strings.TrimSpace(roleID) == "" {
		return errors.New("qq: role id is required")
	}
	_, err := a.doJSON(ctx, http.MethodDelete,
		"/guilds/"+url.PathEscape(guildID)+"/members/"+url.PathEscape(userID)+"/roles/"+url.PathEscape(roleID),
		map[string]any{})
	return err
}

var (
	_ transport.GuildMemberManager = (*Adapter)(nil)
	_ transport.RoleManager        = (*Adapter)(nil)
)
