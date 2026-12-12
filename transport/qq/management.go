package qq

// management.go 实现 QQ 官方群/用户管理可选接口。

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

// KickMember 实现 transport.GroupManager。
func (a *Adapter) KickMember(ctx context.Context, groupID, userID string, permanent bool) error {
	token, err := a.accessToken(ctx)
	if err != nil {
		return err
	}
	_, err = a.doJSON(ctx, token, http.MethodPost, "/v2/groups/"+groupID+"/batch_remove_members", map[string]any{
		"member_openids":          []string{userID},
		"add_to_member_blacklist": permanent,
	})
	return err
}

// BanMember 实现 transport.GroupManager。
func (a *Adapter) BanMember(ctx context.Context, groupID, userID string, duration time.Duration) error {
	token, err := a.accessToken(ctx)
	if err != nil {
		return err
	}
	state := map[string]any{"member_openid": userID}
	if duration <= 0 {
		state["op"] = "del"
	} else {
		state["op"] = "add"
		state["mute_expire_at"] = time.Now().Add(duration).Format(time.RFC3339)
	}
	_, err = a.doJSON(ctx, token, http.MethodPost, "/v2/groups/"+groupID+"/restrict_chat_setting", map[string]any{
		"members": []any{state},
	})
	return err
}

// SetAdmin 实现 transport.GroupManager（QQ 官方无此接口）。
func (a *Adapter) SetAdmin(context.Context, string, string, bool) error {
	return transport.ErrNotSupported
}

// DeleteMemberMessage 实现 transport.AutoModerator。
func (a *Adapter) DeleteMemberMessage(ctx context.Context, groupID, messageID string) error {
	token, err := a.accessToken(ctx)
	if err != nil {
		return err
	}
	_, err = a.doJSON(ctx, token, http.MethodDelete, "/v2/groups/"+groupID+"/messages/"+messageID, map[string]any{})
	return err
}

// MuteAll 实现 transport.AutoModerator。
func (a *Adapter) MuteAll(context.Context, string, bool) error {
	return transport.ErrNotSupported
}

type qqGroupInfo struct {
	GroupOpenID  string `json:"group_openid"`
	GroupName    string `json:"group_name"`
	MemberNum    int    `json:"group_member_num"`
	FingerMemo   string `json:"group_finger_memo"`
	UnionGroupID string `json:"union_group_openid"`
}

// GetGroupInfo 实现 transport.GroupInfoProvider。
func (a *Adapter) GetGroupInfo(ctx context.Context, groupID string) (transport.GroupInfo, error) {
	token, err := a.accessToken(ctx)
	if err != nil {
		return transport.GroupInfo{}, err
	}
	raw, err := a.doJSON(ctx, token, http.MethodGet, "/v2/groups/"+groupID+"/info", map[string]any{})
	if err != nil {
		return transport.GroupInfo{}, err
	}
	var out qqGroupInfo
	if err := jsonx.Unmarshal(raw, &out); err != nil {
		return transport.GroupInfo{}, err
	}
	return transport.GroupInfo{ID: out.GroupOpenID, Name: out.GroupName, MemberCount: out.MemberNum, Description: out.FingerMemo, UnionID: out.UnionGroupID}, nil
}

type qqMember struct {
	MemberOpenID string `json:"member_openid"`
	Username     string `json:"username"`
	MemberRole   string `json:"member_role"`
	Avatar       string `json:"avatar"`
	UnionOpenID  string `json:"union_openid"`
	JoinedAt     string `json:"joined_at"`
}

func (m qqMember) info() transport.GroupMemberInfo {
	info := transport.GroupMemberInfo{
		UserID:      m.MemberOpenID,
		DisplayName: m.Username,
		Role:        qqRole(m.MemberRole),
		AvatarURL:   m.Avatar,
		UnionID:     m.UnionOpenID,
	}
	if m.JoinedAt != "" {
		if t, err := time.Parse(time.RFC3339, m.JoinedAt); err == nil {
			info.JoinedAt = t
		}
	}
	return info
}

func qqRole(raw string) event.GroupRole {
	switch raw {
	case "owner":
		return event.GroupRoleOwner
	case "admin":
		return event.GroupRoleAdmin
	case "member":
		return event.GroupRoleMember
	default:
		return event.GroupRoleUnknown
	}
}

// GetGroupMemberList 实现 transport.GroupInfoProvider（cursor 分页）。
func (a *Adapter) GetGroupMemberList(ctx context.Context, groupID string) ([]transport.GroupMemberInfo, error) {
	token, err := a.accessToken(ctx)
	if err != nil {
		return nil, err
	}
	var list []transport.GroupMemberInfo
	cursor := ""
	for {
		path := "/v2/groups/" + groupID + "/members"
		if cursor != "" {
			path += "?cursor=" + cursor
		}
		raw, err := a.doJSON(ctx, token, http.MethodGet, path, map[string]any{})
		if err != nil {
			return nil, err
		}
		var out struct {
			Members    []qqMember `json:"members"`
			NextCursor string     `json:"next_cursor"`
		}
		if err := jsonx.Unmarshal(raw, &out); err != nil {
			return nil, err
		}
		for _, m := range out.Members {
			list = append(list, m.info())
		}
		if out.NextCursor == "" || out.NextCursor == cursor {
			break
		}
		cursor = out.NextCursor
	}
	return list, nil
}

// GetGroupMember 实现 transport.GroupInfoProvider。
func (a *Adapter) GetGroupMember(ctx context.Context, groupID, userID string) (transport.GroupMemberInfo, error) {
	token, err := a.accessToken(ctx)
	if err != nil {
		return transport.GroupMemberInfo{}, err
	}
	raw, err := a.doJSON(ctx, token, http.MethodGet, "/v2/groups/"+groupID+"/members/"+userID, map[string]any{})
	if err != nil {
		return transport.GroupMemberInfo{}, err
	}
	var out qqMember
	if err := jsonx.Unmarshal(raw, &out); err != nil {
		return transport.GroupMemberInfo{}, err
	}
	return out.info(), nil
}

// GetJoinedGroups 实现 transport.GroupInfoProvider（QQ 无此接口）。
func (a *Adapter) GetJoinedGroups(context.Context) ([]transport.GroupInfo, error) {
	return nil, transport.ErrNotSupported
}

// GetUserInfo 实现 transport.UserInfoProvider。
func (a *Adapter) GetUserInfo(ctx context.Context, userID string) (transport.UserProfile, error) {
	token, err := a.accessToken(ctx)
	if err != nil {
		return transport.UserProfile{}, err
	}
	raw, err := a.doJSON(ctx, token, http.MethodGet, "/v2/users/"+userID+"/info", map[string]any{})
	if err != nil {
		return transport.UserProfile{}, err
	}
	var out struct {
		Username          string `json:"username"`
		Avatar            string `json:"avatar"`
		UnionOpenID       string `json:"union_openid"`
		AllowProactiveMsg bool   `json:"allow_proactive_msg"`
	}
	if err := jsonx.Unmarshal(raw, &out); err != nil {
		return transport.UserProfile{}, err
	}
	return transport.UserProfile{ID: userID, DisplayName: out.Username, AvatarURL: out.Avatar, UnionID: out.UnionOpenID, AllowProactiveMsg: out.AllowProactiveMsg}, nil
}

// GetUserAvatarURL 实现 transport.UserInfoProvider。
func (a *Adapter) GetUserAvatarURL(ctx context.Context, userID string) (string, error) {
	p, err := a.GetUserInfo(ctx, userID)
	if err != nil {
		return "", err
	}
	if p.AvatarURL == "" {
		return "", errors.New("qq: user has no avatar")
	}
	return p.AvatarURL, nil
}

var (
	_ transport.GroupManager      = (*Adapter)(nil)
	_ transport.AutoModerator     = (*Adapter)(nil)
	_ transport.GroupInfoProvider = (*Adapter)(nil)
	_ transport.UserInfoProvider  = (*Adapter)(nil)
)
