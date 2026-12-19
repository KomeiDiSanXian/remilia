package onebot

// management.go 实现 v1 OneBot 的可选管理接口。

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func (a *Adapter) callAPI(ctx context.Context, action string, params map[string]any, out any) error {
	payload, err := jsonx.Marshal(map[string]any{"action": action, "params": params})
	if err != nil {
		return err
	}
	if a.cfg.Mode == "http_post" {
		if a.cfg.APIURL == "" {
			return fmt.Errorf("%w: onebot http api_url is not configured", transport.ErrNotSupported)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.cfg.APIURL, strings.NewReader(string(payload)))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		if a.cfg.AccessToken != "" {
			req.Header.Set("Authorization", "Bearer "+a.cfg.AccessToken)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
		if err != nil {
			return err
		}
		if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusNotImplemented {
			return fmt.Errorf("%w: onebot %s http status %d", transport.ErrNotSupported, action, resp.StatusCode)
		}
		var api apiResponse
		if err := jsonx.Unmarshal(raw, &api); err != nil {
			return err
		}
		if api.Retcode != 0 {
			return newAPIError(action, api)
		}
		if out != nil && len(api.Data) > 0 {
			return jsonx.Unmarshal(api.Data, out)
		}
		return nil
	}

	a.mu.Lock()
	var c *wsConn
	if a.forward != nil {
		c = a.forward
	}
	if c == nil {
		for conn := range a.conns {
			c = conn
			break
		}
	}
	a.mu.Unlock()
	if c == nil {
		return fmt.Errorf("%w: onebot has no active connection", transport.ErrNotSupported)
	}
	echo := strconv.FormatUint(a.echo.Add(1), 10)
	data, err := injectEcho(payload, echo)
	if err != nil {
		return err
	}
	ch := make(chan apiResponse, 1)
	a.mu.Lock()
	a.pending[echo] = ch
	a.mu.Unlock()
	c.mu.Lock()
	err = c.conn.WriteMessage(1, data)
	c.mu.Unlock()
	if err != nil {
		a.mu.Lock()
		delete(a.pending, echo)
		a.mu.Unlock()
		return err
	}
	timer := time.NewTimer(a.cfg.APITimeout)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		a.mu.Lock()
		delete(a.pending, echo)
		a.mu.Unlock()
		return ctx.Err()
	case <-timer.C:
		a.mu.Lock()
		delete(a.pending, echo)
		a.mu.Unlock()
		return errors.New("onebot: api timeout")
	case resp := <-ch:
		if resp.Retcode != 0 {
			return newAPIError(action, resp)
		}
		if out != nil && len(resp.Data) > 0 {
			return jsonx.Unmarshal(resp.Data, out)
		}
		return nil
	}
}

// apiCallError 是带 action/retcode 的 API 错误。
//
// 当错误表示“实现方不认识这个 action”（retcode 1404/404 或明确的
// unsupported/not found 文案）时，Unwrap 返回 transport.ErrNotSupported，
// 让调用方用 errors.Is 做能力降级。
type apiCallError struct {
	action  string
	retcode int
	message string
}

func newAPIError(action string, resp apiResponse) error {
	msg := firstNonEmpty(resp.Message, resp.Wording)
	return &apiCallError{action: action, retcode: resp.Retcode, message: msg}
}

// Error 实现 error。
func (e *apiCallError) Error() string {
	if e.message != "" {
		return fmt.Sprintf("onebot: %s retcode %d: %s", e.action, e.retcode, e.message)
	}
	return fmt.Sprintf("onebot: %s retcode %d", e.action, e.retcode)
}

// Unwrap 对“不支持该 action”的错误返回 transport.ErrNotSupported。
func (e *apiCallError) Unwrap() error {
	if isUnsupportedAction(e.retcode, e.message) {
		return transport.ErrNotSupported
	}
	return nil
}

func isUnsupportedAction(retcode int, message string) bool {
	if retcode == 1404 || retcode == 404 {
		return true
	}
	lower := strings.ToLower(message)
	for _, needle := range []string{"unsupported", "not found", "not implemented", "no such action", "action not found"} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	for _, needle := range []string{"不支持", "未实现", "未知动作"} {
		if strings.Contains(message, needle) {
			return true
		}
	}
	return false
}

// KickMember 实现 transport.GroupManager。
func (a *Adapter) KickMember(ctx context.Context, groupID, userID string, permanent bool) error {
	return a.callAPI(ctx, "set_group_kick", map[string]any{
		"group_id": groupID, "user_id": userID, "reject_add_request": permanent,
	}, nil)
}

// BanMember 实现 transport.GroupManager。
func (a *Adapter) BanMember(ctx context.Context, groupID, userID string, duration time.Duration) error {
	seconds := max(int(duration.Seconds()), 0)
	return a.callAPI(ctx, "set_group_ban", map[string]any{
		"group_id": groupID, "user_id": userID, "duration": seconds,
	}, nil)
}

// SetAdmin 实现 transport.GroupManager。
func (a *Adapter) SetAdmin(ctx context.Context, groupID, userID string, isAdmin bool) error {
	return a.callAPI(ctx, "set_group_admin", map[string]any{
		"group_id": groupID, "user_id": userID, "enable": isAdmin,
	}, nil)
}

// DeleteMemberMessage 实现 transport.AutoModerator。
func (a *Adapter) DeleteMemberMessage(ctx context.Context, _, messageID string) error {
	return a.callAPI(ctx, "delete_msg", map[string]any{"message_id": messageID}, nil)
}

// MuteAll 实现 transport.AutoModerator。
func (a *Adapter) MuteAll(ctx context.Context, groupID string, mute bool) error {
	return a.callAPI(ctx, "set_group_whole_ban", map[string]any{"group_id": groupID, "enable": mute}, nil)
}

type groupInfo struct {
	GroupID     int64  `json:"group_id"`
	GroupName   string `json:"group_name"`
	MemberCount int    `json:"member_count"`
	Description string `json:"group_memo"`
}

// GetGroupInfo 实现 transport.GroupInfoProvider。
func (a *Adapter) GetGroupInfo(ctx context.Context, groupID string) (transport.GroupInfo, error) {
	var out groupInfo
	if err := a.callAPI(ctx, "get_group_info", map[string]any{"group_id": groupID, "no_cache": true}, &out); err != nil {
		return transport.GroupInfo{}, err
	}
	return transport.GroupInfo{ID: strconv.FormatInt(out.GroupID, 10), Name: out.GroupName, MemberCount: out.MemberCount, Description: out.Description}, nil
}

type groupMember struct {
	UserID   int64  `json:"user_id"`
	Nickname string `json:"nickname"`
	Card     string `json:"card"`
	Role     string `json:"role"`
	JoinTime int64  `json:"join_time"`
}

func (m groupMember) info() transport.GroupMemberInfo {
	return transport.GroupMemberInfo{
		UserID:      strconv.FormatInt(m.UserID, 10),
		DisplayName: firstNonEmpty(m.Card, m.Nickname),
		Role:        role(m.Role),
		JoinedAt:    time.Unix(m.JoinTime, 0),
	}
}

// GetGroupMemberList 实现 transport.GroupInfoProvider。
func (a *Adapter) GetGroupMemberList(ctx context.Context, groupID string) ([]transport.GroupMemberInfo, error) {
	var out []groupMember
	if err := a.callAPI(ctx, "get_group_member_list", map[string]any{"group_id": groupID}, &out); err != nil {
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
	var out groupMember
	if err := a.callAPI(ctx, "get_group_member_info", map[string]any{"group_id": groupID, "user_id": userID, "no_cache": true}, &out); err != nil {
		return transport.GroupMemberInfo{}, err
	}
	return out.info(), nil
}

// GetJoinedGroups 实现 transport.GroupInfoProvider。
func (a *Adapter) GetJoinedGroups(ctx context.Context) ([]transport.GroupInfo, error) {
	var out []groupInfo
	if err := a.callAPI(ctx, "get_group_list", nil, &out); err != nil {
		return nil, err
	}
	list := make([]transport.GroupInfo, 0, len(out))
	for _, g := range out {
		list = append(list, transport.GroupInfo{ID: strconv.FormatInt(g.GroupID, 10), Name: g.GroupName, MemberCount: g.MemberCount})
	}
	return list, nil
}

type strangerInfo struct {
	UserID   int64  `json:"user_id"`
	Nickname string `json:"nickname"`
}

// GetUserInfo 实现 transport.UserInfoProvider。
func (a *Adapter) GetUserInfo(ctx context.Context, userID string) (transport.UserProfile, error) {
	var out strangerInfo
	if err := a.callAPI(ctx, "get_stranger_info", map[string]any{"user_id": userID, "no_cache": true}, &out); err != nil {
		return transport.UserProfile{}, err
	}
	return transport.UserProfile{
		ID:          strconv.FormatInt(out.UserID, 10),
		DisplayName: out.Nickname,
		AvatarURL:   a.avatarURL(userID),
	}, nil
}

// GetUserAvatarURL 实现 transport.UserInfoProvider。
func (a *Adapter) GetUserAvatarURL(_ context.Context, userID string) (string, error) {
	if userID == "" {
		return "", errors.New("onebot: user id is required")
	}
	return a.avatarURL(userID), nil
}

func (a *Adapter) avatarURL(userID string) string {
	return "https://q1.qlogo.cn/g?b=qq&nk=" + userID + "&s=640"
}

// NotifyUser 实现 transport.SessionNotifier。
func (a *Adapter) NotifyUser(ctx context.Context, userID string, msg effect.Message) error {
	return a.notify(ctx, event.Chat{ID: userID}, msg)
}

// NotifyGroup 实现 transport.SessionNotifier。
func (a *Adapter) NotifyGroup(ctx context.Context, groupID string, msg effect.Message) error {
	return a.notify(ctx, event.Chat{ID: groupID, IsGroup: true}, msg)
}

func (a *Adapter) notify(ctx context.Context, chat event.Chat, msg effect.Message) error {
	cmd, err := a.Encode(effect.Effect{Action: effect.ActionSend, Chat: chat, Message: msg})
	if err != nil {
		return err
	}
	_, err = a.Send(ctx, cmd)
	return err
}

type historyMessage struct {
	MessageID   int64            `json:"message_id"`
	Time        int64            `json:"time"`
	MessageType string           `json:"message_type"`
	GroupID     int64            `json:"group_id"`
	UserID      int64            `json:"user_id"`
	Message     jsonx.RawMessage `json:"message"`
	RawMessage  string           `json:"raw_message"`
	Sender      struct {
		UserID   int64  `json:"user_id"`
		Nickname string `json:"nickname"`
		Card     string `json:"card"`
		Role     string `json:"role"`
	} `json:"sender"`
}

func (a *Adapter) historyEvent(m historyMessage) event.Event {
	chatID := strconv.FormatInt(m.GroupID, 10)
	group := m.GroupID != 0
	if !group {
		chatID = strconv.FormatInt(m.UserID, 10)
	}
	if chatID == "0" && m.Sender.UserID != 0 {
		chatID = strconv.FormatInt(m.Sender.UserID, 10)
	}
	a.rememberChatScope(chatID, group)
	segments, mentions, directed := parseSegments(m.Message, m.RawMessage, 0)
	kind := event.KindPrivateMessage
	if group {
		kind = event.KindGroupMessage
	}
	return event.Event{
		Schema:     event.SchemaVersion,
		ID:         "onebot:history:" + strconv.FormatInt(m.MessageID, 10),
		DedupKey:   event.MakeDedupKey(a.cfg.Account.Tenant, "onebot", a.cfg.Account.Account, chatID, strconv.FormatInt(m.MessageID, 10)),
		NativeID:   strconv.FormatInt(m.MessageID, 10),
		Tenant:     a.cfg.Account.Tenant,
		Platform:   "onebot",
		Account:    a.cfg.Account.Account,
		Kind:       kind,
		OccurredAt: time.Unix(m.Time, 0),
		ReceivedAt: time.Now(),
		Chat:       event.Chat{ID: chatID, IsGroup: group, IsDM: !group},
		Sender:     event.User{ID: strconv.FormatInt(m.Sender.UserID, 10), DisplayName: firstNonEmpty(m.Sender.Card, m.Sender.Nickname), GroupRole: role(m.Sender.Role)},
		Segments:   segments,
		Caps:       event.Caps{MentionAware: true, DirectedAtBot: directed, Mentions: mentions},
	}
}

// GetMessage 实现 transport.MessageHistoryProvider。
func (a *Adapter) GetMessage(ctx context.Context, _, messageID string) (event.Event, error) {
	var out historyMessage
	if err := a.callAPI(ctx, "get_msg", map[string]any{"message_id": messageID}, &out); err != nil {
		return event.Event{}, err
	}
	return a.historyEvent(out), nil
}

// GetHistory 实现 transport.MessageHistoryProvider。
//
// chatID 支持 Decode 得到的 event.Chat.ID（私聊裸用户 ID 会按学到的会话
// 类型路由），并兼容显式 private:<id> / group:<id> 前缀（#545）。
func (a *Adapter) GetHistory(ctx context.Context, chatID, before string, limit int) ([]event.Event, error) {
	group, id, err := a.resolveHistoryChat(chatID)
	if err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = 20
	}
	params := map[string]any{"count": limit}
	action := "get_group_msg_history"
	if group {
		params["group_id"] = id
	} else {
		action = "get_friend_msg_history"
		params["user_id"] = id
	}
	if before != "" {
		params["message_seq"] = before
	}
	var out struct {
		Messages []historyMessage `json:"messages"`
	}
	if err := a.callAPI(ctx, action, params, &out); err != nil {
		return nil, err
	}
	list := make([]event.Event, 0, len(out.Messages))
	for _, m := range out.Messages {
		list = append(list, a.historyEvent(m))
	}
	return list, nil
}

// rememberChatScope 记录从事件/历史响应学到的会话类型（#545）。
func (a *Adapter) rememberChatScope(chatID string, group bool) {
	if chatID == "" {
		return
	}
	scope := "private"
	if group {
		scope = "group"
	}
	a.mu.Lock()
	if a.chatScopes == nil {
		a.chatScopes = make(map[string]string)
	}
	a.chatScopes[chatID] = scope
	a.mu.Unlock()
}

func (a *Adapter) knownChatScope(chatID string) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.chatScopes == nil {
		return ""
	}
	return a.chatScopes[chatID]
}

func (a *Adapter) resolveHistoryChat(chatID string) (group bool, id string, err error) {
	raw := strings.TrimSpace(chatID)
	switch {
	case strings.HasPrefix(raw, "private:"):
		group = false
		raw = strings.TrimPrefix(raw, "private:")
	case strings.HasPrefix(raw, "group:"):
		group = true
		raw = strings.TrimPrefix(raw, "group:")
	default:
		raw = strings.TrimSpace(raw)
		group = a.knownChatScope(raw) != "private"
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return false, "", errors.New("onebot: invalid chat id")
	}
	if _, parseErr := strconv.ParseInt(raw, 10, 64); parseErr != nil {
		return false, "", errors.New("onebot: invalid chat id")
	}
	return group, raw, nil
}
