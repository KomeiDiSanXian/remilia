package discord

// management.go 实现 Discord 的用户/群组/历史/主动推送能力。

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/bwmarrin/discordgo"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func (a *Adapter) sessionOrError() (*discordgo.Session, error) {
	a.mu.Lock()
	s := a.session
	a.mu.Unlock()
	if s == nil {
		return nil, errors.New("discord: not connected")
	}
	return s, nil
}

// KickMember 实现 transport.GroupManager。
func (a *Adapter) KickMember(_ context.Context, groupID, userID string, permanent bool) error {
	s, err := a.sessionOrError()
	if err != nil {
		return err
	}
	if permanent {
		return s.GuildBanCreate(groupID, userID, 0)
	}
	return s.GuildMemberDelete(groupID, userID)
}

// BanMember 实现 transport.GroupManager（Discord 语义为 timeout）。
func (a *Adapter) BanMember(_ context.Context, groupID, userID string, duration time.Duration) error {
	s, err := a.sessionOrError()
	if err != nil {
		return err
	}
	if duration <= 0 {
		return s.GuildMemberTimeout(groupID, userID, nil)
	}
	until := time.Now().Add(duration)
	return s.GuildMemberTimeout(groupID, userID, &until)
}

// SetAdmin 实现 transport.GroupManager（Discord 角色模型不直接映射）。
func (a *Adapter) SetAdmin(context.Context, string, string, bool) error {
	return transport.ErrNotSupported
}

// DeleteMemberMessage 实现 transport.AutoModerator。
func (a *Adapter) DeleteMemberMessage(_ context.Context, groupID, messageID string) error {
	s, err := a.sessionOrError()
	if err != nil {
		return err
	}
	return s.ChannelMessageDelete(groupID, messageID)
}

// MuteAll 实现 transport.AutoModerator。
func (a *Adapter) MuteAll(context.Context, string, bool) error {
	return transport.ErrNotSupported
}

// GetGroupInfo 实现 transport.GroupInfoProvider。
func (a *Adapter) GetGroupInfo(_ context.Context, groupID string) (transport.GroupInfo, error) {
	s, err := a.sessionOrError()
	if err != nil {
		return transport.GroupInfo{}, err
	}
	g, err := s.Guild(groupID)
	if err != nil {
		return transport.GroupInfo{}, err
	}
	return transport.GroupInfo{ID: g.ID, Name: g.Name, MemberCount: g.MemberCount, Description: g.Description}, nil
}

// GetGroupMemberList 实现 transport.GroupInfoProvider。
func (a *Adapter) GetGroupMemberList(_ context.Context, groupID string) ([]transport.GroupMemberInfo, error) {
	s, err := a.sessionOrError()
	if err != nil {
		return nil, err
	}
	members, err := s.GuildMembers(groupID, "", 1000)
	if err != nil {
		return nil, err
	}
	g, _ := s.Guild(groupID)
	owner := ""
	if g != nil {
		owner = g.OwnerID
	}
	out := make([]transport.GroupMemberInfo, 0, len(members))
	for _, m := range members {
		out = append(out, discordMember(m, owner))
	}
	return out, nil
}

// GetGroupMember 实现 transport.GroupInfoProvider。
func (a *Adapter) GetGroupMember(_ context.Context, groupID, userID string) (transport.GroupMemberInfo, error) {
	s, err := a.sessionOrError()
	if err != nil {
		return transport.GroupMemberInfo{}, err
	}
	m, err := s.GuildMember(groupID, userID)
	if err != nil {
		return transport.GroupMemberInfo{}, err
	}
	g, _ := s.Guild(groupID)
	owner := ""
	if g != nil {
		owner = g.OwnerID
	}
	return discordMember(m, owner), nil
}

// GetJoinedGroups 实现 transport.GroupInfoProvider。
func (a *Adapter) GetJoinedGroups(_ context.Context) ([]transport.GroupInfo, error) {
	s, err := a.sessionOrError()
	if err != nil {
		return nil, err
	}
	guilds, err := s.UserGuilds(200, "", "", false)
	if err != nil {
		return nil, err
	}
	out := make([]transport.GroupInfo, 0, len(guilds))
	for _, g := range guilds {
		out = append(out, transport.GroupInfo{ID: g.ID, Name: g.Name})
	}
	return out, nil
}

func discordMember(m *discordgo.Member, ownerID string) transport.GroupMemberInfo {
	info := transport.GroupMemberInfo{DisplayName: m.Nick, Role: event.GroupRoleMember}
	if m.User != nil {
		info.UserID = m.User.ID
		if info.DisplayName == "" {
			info.DisplayName = m.User.Username
		}
		if m.User.ID == ownerID {
			info.Role = event.GroupRoleOwner
		}
	}
	if !m.JoinedAt.IsZero() {
		info.JoinedAt = m.JoinedAt
	}
	return info
}

// GetUserInfo 实现 transport.UserInfoProvider。
func (a *Adapter) GetUserInfo(_ context.Context, userID string) (transport.UserProfile, error) {
	s, err := a.sessionOrError()
	if err != nil {
		return transport.UserProfile{}, err
	}
	u, err := s.User(userID)
	if err != nil {
		return transport.UserProfile{}, err
	}
	return transport.UserProfile{ID: u.ID, DisplayName: u.Username, AvatarURL: discordAvatar(u)}, nil
}

// GetUserAvatarURL 实现 transport.UserInfoProvider。
func (a *Adapter) GetUserAvatarURL(ctx context.Context, userID string) (string, error) {
	u, err := a.GetUserInfo(ctx, userID)
	if err != nil {
		return "", err
	}
	return u.AvatarURL, nil
}

func discordAvatar(u *discordgo.User) string {
	if u == nil {
		return ""
	}
	if u.Avatar != "" {
		ext := "png"
		if strings.HasPrefix(u.Avatar, "a_") {
			ext = "gif"
		}
		return "https://cdn.discordapp.com/avatars/" + u.ID + "/" + u.Avatar + "." + ext + "?size=1024"
	}
	return "https://cdn.discordapp.com/embed/avatars/0.png"
}

// NotifyUser 实现 transport.SessionNotifier。
func (a *Adapter) NotifyUser(ctx context.Context, userID string, msg effect.Message) error {
	s, err := a.sessionOrError()
	if err != nil {
		return err
	}
	ch, err := s.UserChannelCreate(userID)
	if err != nil {
		return err
	}
	return a.notifyChannel(ctx, s, ch.ID, msg)
}

// NotifyGroup 实现 transport.SessionNotifier。
func (a *Adapter) NotifyGroup(ctx context.Context, groupID string, msg effect.Message) error {
	s, err := a.sessionOrError()
	if err != nil {
		return err
	}
	return a.notifyChannel(ctx, s, groupID, msg)
}

func (a *Adapter) notifyChannel(_ context.Context, s *discordgo.Session, channelID string, msg effect.Message) error {
	_, err := s.ChannelMessageSendComplex(channelID, &discordgo.MessageSend{
		Content:    textOf(msg.Segments),
		Embeds:     discordEmbeds(msg.Embeds),
		Components: discordComponents(msg.Buttons),
	})
	return err
}

// SendTyping 实现 transport.TypingNotifier。
func (a *Adapter) SendTyping(ctx context.Context, chatID string) error {
	s, err := a.sessionOrError()
	if err != nil {
		return err
	}
	return s.ChannelTyping(chatID)
}

// GetMessage 实现 transport.MessageHistoryProvider。
func (a *Adapter) GetMessage(_ context.Context, chatID, messageID string) (event.Event, error) {
	s, err := a.sessionOrError()
	if err != nil {
		return event.Event{}, err
	}
	m, err := s.ChannelMessage(chatID, messageID)
	if err != nil {
		return event.Event{}, err
	}
	raw, err := jsonx.Marshal(wireEvent{Type: "message_create", Message: m, ChannelID: chatID, GuildID: m.GuildID})
	if err != nil {
		return event.Event{}, err
	}
	return a.Decode(transport.Delivery{Receipt: transport.Receipt("discord:history:" + m.ID), Raw: transport.RawEvent{Payload: raw}})
}

// GetHistory 实现 transport.MessageHistoryProvider。
func (a *Adapter) GetHistory(ctx context.Context, chatID, before string, limit int) ([]event.Event, error) {
	s, err := a.sessionOrError()
	if err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = 50
	}
	msgs, err := s.ChannelMessages(chatID, limit, before, "", "")
	if err != nil {
		return nil, err
	}
	out := make([]event.Event, 0, len(msgs))
	for _, m := range msgs {
		raw, err := jsonx.Marshal(wireEvent{Type: "message_create", Message: m, ChannelID: chatID, GuildID: m.GuildID})
		if err != nil {
			continue
		}
		ev, err := a.Decode(transport.Delivery{Receipt: transport.Receipt("discord:history:" + m.ID), Raw: transport.RawEvent{Payload: raw}})
		if err != nil {
			continue
		}
		out = append(out, ev)
	}
	return out, nil
}

var (
	_ transport.GroupManager           = (*Adapter)(nil)
	_ transport.AutoModerator          = (*Adapter)(nil)
	_ transport.GroupInfoProvider      = (*Adapter)(nil)
	_ transport.UserInfoProvider       = (*Adapter)(nil)
	_ transport.SessionNotifier        = (*Adapter)(nil)
	_ transport.MessageHistoryProvider = (*Adapter)(nil)
	_ transport.TypingNotifier         = (*Adapter)(nil)
)
