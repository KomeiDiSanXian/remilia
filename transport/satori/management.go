package satori

// management.go 实现 Satori 的群组/用户/历史/主动推送可选接口。

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

// KickMember 实现 transport.GroupManager。
func (a *Adapter) KickMember(ctx context.Context, groupID, userID string, permanent bool) error {
	return a.call(ctx, "guild.member.kick", map[string]any{
		"guild_id": groupID, "user_id": userID, "permanent": permanent,
	}, nil)
}

// BanMember 实现 transport.GroupManager。
func (a *Adapter) BanMember(ctx context.Context, groupID, userID string, duration time.Duration) error {
	return a.call(ctx, "guild.member.mute", map[string]any{
		"guild_id": groupID, "user_id": userID, "duration": duration.Milliseconds(),
	}, nil)
}

// SetAdmin 实现 transport.GroupManager（Satori 需要 role_id）。
func (a *Adapter) SetAdmin(context.Context, string, string, bool) error {
	return transport.ErrNotSupported
}

// DeleteMemberMessage 实现 transport.AutoModerator。
func (a *Adapter) DeleteMemberMessage(ctx context.Context, _, messageID string) error {
	return a.call(ctx, "message.delete", map[string]any{"message_id": messageID}, nil)
}

// MuteAll 实现 transport.AutoModerator。
func (a *Adapter) MuteAll(context.Context, string, bool) error {
	return transport.ErrNotSupported
}

// GetGroupInfo 实现 transport.GroupInfoProvider。
func (a *Adapter) GetGroupInfo(ctx context.Context, groupID string) (transport.GroupInfo, error) {
	var g satoriGuild
	if err := a.call(ctx, "guild.get", map[string]any{"guild_id": groupID}, &g); err != nil {
		return transport.GroupInfo{}, err
	}
	return transport.GroupInfo{ID: g.ID, Name: g.Name}, nil
}

// GetGroupMemberList 实现 transport.GroupInfoProvider（单页）。
func (a *Adapter) GetGroupMemberList(ctx context.Context, groupID string) ([]transport.GroupMemberInfo, error) {
	var out struct {
		Data []*satoriMember `json:"data"`
	}
	if err := a.call(ctx, "guild.member.list", map[string]any{"guild_id": groupID, "limit": 200}, &out); err != nil {
		return nil, err
	}
	list := make([]transport.GroupMemberInfo, 0, len(out.Data))
	for _, m := range out.Data {
		if m == nil || m.User == nil {
			continue
		}
		list = append(list, transport.GroupMemberInfo{UserID: m.User.ID, DisplayName: firstNonEmpty(m.Nick, m.User.display())})
	}
	return list, nil
}

// GetGroupMember 实现 transport.GroupInfoProvider。
func (a *Adapter) GetGroupMember(ctx context.Context, groupID, userID string) (transport.GroupMemberInfo, error) {
	var m satoriMember
	if err := a.call(ctx, "guild.member.get", map[string]any{"guild_id": groupID, "user_id": userID}, &m); err != nil {
		return transport.GroupMemberInfo{}, err
	}
	info := transport.GroupMemberInfo{UserID: userID}
	if m.User != nil {
		info.UserID = m.User.ID
		info.DisplayName = firstNonEmpty(m.Nick, m.User.display())
	}
	return info, nil
}

// GetJoinedGroups 实现 transport.GroupInfoProvider。
func (a *Adapter) GetJoinedGroups(ctx context.Context) ([]transport.GroupInfo, error) {
	var out struct {
		Data []*satoriGuild `json:"data"`
	}
	if err := a.call(ctx, "guild.list", map[string]any{"limit": 200}, &out); err != nil {
		return nil, err
	}
	list := make([]transport.GroupInfo, 0, len(out.Data))
	for _, g := range out.Data {
		if g != nil {
			list = append(list, transport.GroupInfo{ID: g.ID, Name: g.Name})
		}
	}
	return list, nil
}

// GetUserInfo 实现 transport.UserInfoProvider。
func (a *Adapter) GetUserInfo(ctx context.Context, userID string) (transport.UserProfile, error) {
	var u satoriUser
	if err := a.call(ctx, "user.get", map[string]any{"user_id": userID}, &u); err != nil {
		return transport.UserProfile{}, err
	}
	return transport.UserProfile{ID: u.ID, DisplayName: u.display()}, nil
}

// GetUserAvatarURL 实现 transport.UserInfoProvider（Satori 无头像字段）。
func (a *Adapter) GetUserAvatarURL(context.Context, string) (string, error) { return "", nil }

// NotifyUser 实现 transport.SessionNotifier。
func (a *Adapter) NotifyUser(ctx context.Context, userID string, msg effect.Message) error {
	var ch satoriChannel
	if err := a.call(ctx, "user.channel.create", map[string]any{"user_id": userID}, &ch); err != nil {
		return err
	}
	return a.notifyChannel(ctx, ch.ID, msg)
}

// NotifyGroup 实现 transport.SessionNotifier（参数按频道 ID 处理）。
func (a *Adapter) NotifyGroup(ctx context.Context, groupID string, msg effect.Message) error {
	return a.notifyChannel(ctx, groupID, msg)
}

func (a *Adapter) notifyChannel(ctx context.Context, channelID string, msg effect.Message) error {
	return a.call(ctx, "message.create", map[string]any{
		"channel_id": channelID,
		"content":    encodeContent(msg.Segments) + encodeButtons(msg.Buttons) + encodeEmbeds(msg.Embeds),
	}, nil)
}

func (a *Adapter) historyEvent(msg *satoriMessage) (event.Event, error) {
	if msg == nil {
		return event.Event{}, transport.ErrNotSupported
	}
	// #545：历史事件必须使用平台消息时间与消息 ID 派生的稳定唯一 ID；
	// 不能伪造 SN=0 / time.Now，否则所有历史消息都变成 satori:0 且时间相近。
	msgTime, hasTime := satoriMessageTime(msg)
	var eventTime int64
	if hasTime {
		eventTime = msgTime.Unix()
	}
	raw, err := jsonx.Marshal(satoriEvent{
		SN:        0,
		Type:      "message-created",
		Timestamp: eventTime,
		Message:   msg,
	})
	if err != nil {
		return event.Event{}, err
	}
	suffix := strings.TrimSpace(msg.ID)
	if suffix == "" {
		msgRaw, marshalErr := jsonx.Marshal(msg)
		if marshalErr != nil {
			return event.Event{}, marshalErr
		}
		sum := sha256.Sum256(msgRaw)
		suffix = "fallback:" + hex.EncodeToString(sum[:])
	}
	receipt := "satori:history:" + suffix
	ev, err := a.Decode(transport.Delivery{
		Receipt: transport.Receipt(receipt),
		Raw:     transport.RawEvent{Payload: raw},
	})
	if err != nil {
		return event.Event{}, err
	}
	ev.ID = receipt
	if hasTime {
		ev.OccurredAt = msgTime
	}
	return ev, nil
}

// GetMessage 实现 transport.MessageHistoryProvider。
func (a *Adapter) GetMessage(ctx context.Context, chatID, messageID string) (event.Event, error) {
	var msg satoriMessage
	if err := a.call(ctx, "message.get", map[string]any{"channel_id": chatID, "message_id": messageID}, &msg); err != nil {
		return event.Event{}, err
	}
	return a.historyEvent(&msg)
}

// GetHistory 实现 transport.MessageHistoryProvider。
func (a *Adapter) GetHistory(ctx context.Context, chatID, before string, limit int) ([]event.Event, error) {
	if limit <= 0 {
		limit = 50
	}
	params := map[string]any{"channel_id": chatID, "limit": limit}
	if before != "" {
		params["next"] = before
	}
	var out struct {
		Data []*satoriMessage `json:"data"`
	}
	if err := a.call(ctx, "message.list", params, &out); err != nil {
		return nil, err
	}
	list := make([]event.Event, 0, len(out.Data))
	for _, msg := range out.Data {
		ev, err := a.historyEvent(msg)
		if err == nil {
			list = append(list, ev)
		}
	}
	return list, nil
}

var (
	_ transport.GroupManager           = (*Adapter)(nil)
	_ transport.AutoModerator          = (*Adapter)(nil)
	_ transport.GroupInfoProvider      = (*Adapter)(nil)
	_ transport.UserInfoProvider       = (*Adapter)(nil)
	_ transport.SessionNotifier        = (*Adapter)(nil)
	_ transport.MessageHistoryProvider = (*Adapter)(nil)
)
