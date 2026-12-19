package milky

// management.go 实现 Milky 的群/用户/历史/主动推送可选接口。

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func parseID(raw, field string) (int64, error) {
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0, errors.New("milky: invalid " + field)
	}
	return id, nil
}

// KickMember 实现 transport.GroupManager。
func (a *Adapter) KickMember(ctx context.Context, groupID, userID string, permanent bool) error {
	gid, err := parseID(groupID, "group id")
	if err != nil {
		return err
	}
	uid, err := parseID(userID, "user id")
	if err != nil {
		return err
	}
	return a.call(ctx, "kick_group_member", map[string]any{"group_id": gid, "user_id": uid, "reject_add_request": permanent}, nil)
}

// BanMember 实现 transport.GroupManager。
func (a *Adapter) BanMember(ctx context.Context, groupID, userID string, duration time.Duration) error {
	gid, err := parseID(groupID, "group id")
	if err != nil {
		return err
	}
	uid, err := parseID(userID, "user id")
	if err != nil {
		return err
	}
	secs := max(int64(duration.Seconds()), 0)
	return a.call(ctx, "set_group_member_mute", map[string]any{"group_id": gid, "user_id": uid, "duration": secs}, nil)
}

// SetAdmin 实现 transport.GroupManager。
func (a *Adapter) SetAdmin(ctx context.Context, groupID, userID string, isAdmin bool) error {
	gid, err := parseID(groupID, "group id")
	if err != nil {
		return err
	}
	uid, err := parseID(userID, "user id")
	if err != nil {
		return err
	}
	return a.call(ctx, "set_group_member_admin", map[string]any{"group_id": gid, "user_id": uid, "is_set": isAdmin}, nil)
}

// DeleteMemberMessage 实现 transport.AutoModerator。
func (a *Adapter) DeleteMemberMessage(ctx context.Context, groupID, messageID string) error {
	seq, err := strconv.ParseInt(messageID, 10, 64)
	if err != nil {
		return errors.New("milky: invalid message id")
	}
	return a.call(ctx, "recall_group_message", map[string]any{"group_id": groupID, "message_seq": seq}, nil)
}

// MuteAll 实现 transport.AutoModerator。
func (a *Adapter) MuteAll(ctx context.Context, groupID string, mute bool) error {
	gid, err := parseID(groupID, "group id")
	if err != nil {
		return err
	}
	return a.call(ctx, "set_group_whole_mute", map[string]any{"group_id": gid, "is_mute": mute}, nil)
}

type apiGroup struct {
	GroupID      int64  `json:"group_id"`
	GroupName    string `json:"group_name"`
	MemberCount  int    `json:"member_count"`
	Description  string `json:"description"`
	Announcement string `json:"announcement"`
}

// GetGroupInfo 实现 transport.GroupInfoProvider。
func (a *Adapter) GetGroupInfo(ctx context.Context, groupID string) (transport.GroupInfo, error) {
	gid, err := parseID(groupID, "group id")
	if err != nil {
		return transport.GroupInfo{}, err
	}
	var out apiGroup
	if err := a.call(ctx, "get_group_info", map[string]any{"group_id": gid, "no_cache": true}, &out); err != nil {
		return transport.GroupInfo{}, err
	}
	return transport.GroupInfo{ID: strconv.FormatInt(out.GroupID, 10), Name: out.GroupName, MemberCount: out.MemberCount, Description: firstNonEmpty(out.Description, out.Announcement)}, nil
}

type apiMember struct {
	UserID   int64  `json:"user_id"`
	Nickname string `json:"nickname"`
	Card     string `json:"card"`
	Role     string `json:"role"`
	JoinTime int64  `json:"join_time"`
}

func (m apiMember) info() transport.GroupMemberInfo {
	return transport.GroupMemberInfo{
		UserID:      strconv.FormatInt(m.UserID, 10),
		DisplayName: firstNonEmpty(m.Card, m.Nickname),
		Role:        role(m.Role),
		JoinedAt:    time.Unix(m.JoinTime, 0),
	}
}

// GetGroupMemberList 实现 transport.GroupInfoProvider。
func (a *Adapter) GetGroupMemberList(ctx context.Context, groupID string) ([]transport.GroupMemberInfo, error) {
	gid, err := parseID(groupID, "group id")
	if err != nil {
		return nil, err
	}
	var out []apiMember
	if err := a.call(ctx, "get_group_member_list", map[string]any{"group_id": gid, "no_cache": true}, &out); err != nil {
		return nil, err
	}
	list := make([]transport.GroupMemberInfo, 0, len(out))
	for _, m := range out {
		list = append(list, m.info())
	}
	return list, nil
}

// GetGroupMember 实现 transport.GroupInfoProvider。
func (a *Adapter) GetGroupMember(ctx context.Context, groupID, userID string) (transport.GroupMemberInfo, error) {
	gid, err := parseID(groupID, "group id")
	if err != nil {
		return transport.GroupMemberInfo{}, err
	}
	uid, err := parseID(userID, "user id")
	if err != nil {
		return transport.GroupMemberInfo{}, err
	}
	var out apiMember
	if err := a.call(ctx, "get_group_member_info", map[string]any{"group_id": gid, "user_id": uid, "no_cache": true}, &out); err != nil {
		return transport.GroupMemberInfo{}, err
	}
	return out.info(), nil
}

// GetJoinedGroups 实现 transport.GroupInfoProvider。
func (a *Adapter) GetJoinedGroups(ctx context.Context) ([]transport.GroupInfo, error) {
	var out []apiGroup
	if err := a.call(ctx, "get_group_list", map[string]any{"no_cache": true}, &out); err != nil {
		return nil, err
	}
	list := make([]transport.GroupInfo, 0, len(out))
	for _, g := range out {
		list = append(list, transport.GroupInfo{ID: strconv.FormatInt(g.GroupID, 10), Name: g.GroupName, MemberCount: g.MemberCount})
	}
	return list, nil
}

type apiProfile struct {
	Nickname string `json:"nickname"`
}

// GetUserInfo 实现 transport.UserInfoProvider。
func (a *Adapter) GetUserInfo(ctx context.Context, userID string) (transport.UserProfile, error) {
	uid, err := parseID(userID, "user id")
	if err != nil {
		return transport.UserProfile{}, err
	}
	var out apiProfile
	if err := a.call(ctx, "get_user_profile", map[string]any{"user_id": uid}, &out); err != nil {
		return transport.UserProfile{}, err
	}
	return transport.UserProfile{ID: userID, DisplayName: out.Nickname}, nil
}

// GetUserAvatarURL 实现 transport.UserInfoProvider（Milky 无头像接口）。
func (a *Adapter) GetUserAvatarURL(context.Context, string) (string, error) {
	return "", nil
}

// NotifyUser 实现 transport.SessionNotifier。
func (a *Adapter) NotifyUser(ctx context.Context, userID string, msg effect.Message) error {
	cmd, err := a.Encode(effect.Effect{Action: effect.ActionSend, Chat: event.Chat{ID: userID, IsDM: true}, Message: msg})
	if err != nil {
		return err
	}
	_, err = a.Send(ctx, cmd)
	return err
}

// NotifyGroup 实现 transport.SessionNotifier。
func (a *Adapter) NotifyGroup(ctx context.Context, groupID string, msg effect.Message) error {
	cmd, err := a.Encode(effect.Effect{Action: effect.ActionSend, Chat: event.Chat{ID: groupID, IsGroup: true}, Message: msg})
	if err != nil {
		return err
	}
	_, err = a.Send(ctx, cmd)
	return err
}

func (a *Adapter) historyEvent(msg incomingMessage) event.Event {
	chatID := strconv.FormatInt(msg.PeerID, 10)
	scene := msg.MessageScene
	if scene == "" {
		if msg.Group != nil {
			scene = "group"
		} else {
			scene = "friend"
		}
	}
	group := scene == "group"
	a.rememberChatScene(chatID, group, scene)
	ev := event.Event{
		Schema:     event.SchemaVersion,
		ID:         "milky:history:" + strconv.FormatInt(msg.MessageSeq, 10),
		DedupKey:   event.MakeDedupKey(a.cfg.Account.Tenant, "milky", a.cfg.Account.Account, chatID, strconv.FormatInt(msg.MessageSeq, 10)),
		NativeID:   strconv.FormatInt(msg.MessageSeq, 10),
		Tenant:     a.cfg.Account.Tenant,
		Platform:   "milky",
		Account:    a.cfg.Account.Account,
		OccurredAt: time.Unix(msg.Time, 0),
		ReceivedAt: time.Now(),
		Chat:       event.Chat{ID: chatID, IsGroup: group, IsDM: !group},
		Sender:     event.User{ID: strconv.FormatInt(msg.SenderID, 10)},
	}
	if msg.Group != nil {
		ev.Chat.Name = msg.Group.GroupName
	}
	if msg.GroupMember != nil {
		ev.Sender.DisplayName = firstNonEmpty(msg.GroupMember.Card, msg.GroupMember.Nickname)
		ev.Sender.GroupRole = role(msg.GroupMember.Role)
	}
	for _, seg := range msg.Segments {
		switch seg.Type {
		case "text":
			ev.Segments = append(ev.Segments, event.Segment{Type: event.SegmentText, Text: seg.Data.Text})
		case "mention":
			ev.Segments = append(ev.Segments, event.Segment{Type: event.SegmentMention, UserID: strconv.FormatInt(seg.Data.UserID, 10)})
		case "reply":
			ev.Segments = append(ev.Segments, event.Segment{Type: event.SegmentReply, ReplyToID: strconv.FormatInt(seg.Data.MessageSeq, 10)})
		case "image":
			ev.Segments = append(ev.Segments, event.Segment{Type: event.SegmentImage, URL: firstNonEmpty(seg.Data.TempURL, seg.Data.ResourceID)})
		case "record":
			ev.Segments = append(ev.Segments, event.Segment{Type: event.SegmentAudio, URL: firstNonEmpty(seg.Data.TempURL, seg.Data.ResourceID)})
		case "video":
			ev.Segments = append(ev.Segments, event.Segment{Type: event.SegmentVideo, URL: firstNonEmpty(seg.Data.TempURL, seg.Data.ResourceID)})
		case "file":
			ev.Segments = append(ev.Segments, event.Segment{Type: event.SegmentFile, Name: firstNonEmpty(seg.Data.FileName, seg.Data.Name), URL: firstNonEmpty(seg.Data.TempURL, seg.Data.ResourceID)})
		}
	}
	return ev
}

// GetMessage 实现 transport.MessageHistoryProvider。
func (a *Adapter) GetMessage(ctx context.Context, chatID, messageID string) (event.Event, error) {
	scene, peerID, err := a.resolveMilkyScene(chatID)
	if err != nil {
		return event.Event{}, err
	}
	seq, err := strconv.ParseInt(messageID, 10, 64)
	if err != nil {
		return event.Event{}, errors.New("milky: invalid message id")
	}
	var out incomingMessage
	if err := a.call(ctx, "get_message", map[string]any{"message_scene": scene, "peer_id": peerID, "message_seq": seq}, &out); err != nil {
		return event.Event{}, err
	}
	return a.historyEvent(out), nil
}

// GetHistory 实现 transport.MessageHistoryProvider。
func (a *Adapter) GetHistory(ctx context.Context, chatID, before string, limit int) ([]event.Event, error) {
	scene, peerID, err := a.resolveMilkyScene(chatID)
	if err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = 20
	}
	params := map[string]any{"message_scene": scene, "peer_id": peerID, "limit": limit}
	if before != "" {
		params["start_seq"] = before
	}
	var out struct {
		Messages []incomingMessage `json:"messages"`
	}
	if err := a.call(ctx, "get_history_messages", params, &out); err != nil {
		return nil, err
	}
	list := make([]event.Event, 0, len(out.Messages))
	for _, m := range out.Messages {
		list = append(list, a.historyEvent(m))
	}
	return list, nil
}

// rememberChatScene 记录会话场景（#545）：解密事件得到的裸 peer_id 在后续
// GetMessage/GetHistory 中继续保持私聊/群聊路由，而不是默认撞到 group。
func (a *Adapter) rememberChatScene(chatID string, group bool, rawScene string) {
	if chatID == "" {
		return
	}
	scene := rawScene
	switch scene {
	case "group", "friend", "temp":
	default:
		if group {
			scene = "group"
		} else {
			scene = "friend"
		}
	}
	a.mu.Lock()
	if a.chatScenes == nil {
		a.chatScenes = make(map[string]string)
	}
	a.chatScenes[chatID] = scene
	a.mu.Unlock()
}

func (a *Adapter) knownChatScene(chatID string) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.chatScenes == nil {
		return ""
	}
	return a.chatScenes[chatID]
}

// resolveMilkyScene 解析历史查询的会话：显式 private:/group: 前缀优先；
// 裸 ID 使用 Decode/历史响应学到的场景，未知时默认 group 保持兼容。
func (a *Adapter) resolveMilkyScene(chatID string) (string, int64, error) {
	raw := strings.TrimSpace(chatID)
	scene := ""
	switch {
	case strings.HasPrefix(raw, "private:"):
		scene = "friend"
		raw = strings.TrimPrefix(raw, "private:")
	case strings.HasPrefix(raw, "group:"):
		scene = "group"
		raw = strings.TrimPrefix(raw, "group:")
	default:
		scene = a.knownChatScene(raw)
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", 0, errors.New("milky: invalid chat id")
	}
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id <= 0 {
		return "", 0, errors.New("milky: invalid chat id")
	}
	if scene == "" {
		scene = "group"
	}
	return scene, id, nil
}

var (
	_ transport.GroupManager           = (*Adapter)(nil)
	_ transport.AutoModerator          = (*Adapter)(nil)
	_ transport.GroupInfoProvider      = (*Adapter)(nil)
	_ transport.UserInfoProvider       = (*Adapter)(nil)
	_ transport.SessionNotifier        = (*Adapter)(nil)
	_ transport.MessageHistoryProvider = (*Adapter)(nil)
)
