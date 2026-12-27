package qq

// channel_extras.go 实现在线人数、频道消息设置与论坛帖子接口（#865）。

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

// GetChannelOnlineCount 实现 transport.ChannelOnlineProvider（#865）。
func (a *Adapter) GetChannelOnlineCount(ctx context.Context, channelID string) (int, error) {
	if strings.TrimSpace(channelID) == "" {
		return 0, errors.New("qq: channel id is required")
	}
	raw, err := a.doJSON(ctx, http.MethodGet,
		"/channels/"+url.PathEscape(channelID)+"/online_nums", map[string]any{})
	if err != nil {
		return 0, err
	}
	var out struct {
		OnlineNums int `json:"online_nums"`
	}
	if err := jsonx.Unmarshal(raw, &out); err != nil {
		return 0, err
	}
	return out.OnlineNums, nil
}

func parseQQBoolish(raw jsonx.RawMessage) (bool, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return false, nil
	}
	var b bool
	if err := jsonx.Unmarshal(trimmed, &b); err == nil {
		return b, nil
	}
	var s string
	if err := jsonx.Unmarshal(trimmed, &s); err == nil {
		switch strings.ToLower(strings.TrimSpace(s)) {
		case "", "false", "0", "no", "off":
			return false, nil
		case "true", "1", "yes", "on":
			return true, nil
		default:
			return false, fmt.Errorf("qq: invalid boolean string %q", s)
		}
	}
	var n int
	if err := jsonx.Unmarshal(trimmed, &n); err == nil {
		return n != 0, nil
	}
	return false, fmt.Errorf("qq: invalid boolean value %s", trimmed)
}

// GetGuildMessageSetting 实现 transport.GuildMessageSettingProvider（#865）。
func (a *Adapter) GetGuildMessageSetting(ctx context.Context, guildID string) (transport.GuildMessageSetting, error) {
	if strings.TrimSpace(guildID) == "" {
		return transport.GuildMessageSetting{}, errors.New("qq: guild id is required")
	}
	raw, err := a.doJSON(ctx, http.MethodGet,
		"/guilds/"+url.PathEscape(guildID)+"/message/setting", map[string]any{})
	if err != nil {
		return transport.GuildMessageSetting{}, err
	}
	var out struct {
		DisableCreateDM   jsonx.RawMessage `json:"disable_create_dm"`
		DisablePushMsg    jsonx.RawMessage `json:"disable_push_msg"`
		ChannelIDs        []string         `json:"channel_ids"`
		ChannelPushMaxNum int              `json:"channel_push_max_num"`
	}
	if err := jsonx.Unmarshal(raw, &out); err != nil {
		return transport.GuildMessageSetting{}, err
	}
	disableDM, err := parseQQBoolish(out.DisableCreateDM)
	if err != nil {
		return transport.GuildMessageSetting{}, err
	}
	disablePush, err := parseQQBoolish(out.DisablePushMsg)
	if err != nil {
		return transport.GuildMessageSetting{}, err
	}
	return transport.GuildMessageSetting{
		DisableCreateDM:   disableDM,
		DisablePushMsg:    disablePush,
		ChannelIDs:        append([]string(nil), out.ChannelIDs...),
		ChannelPushMaxNum: out.ChannelPushMaxNum,
	}, nil
}

type qqForumThread struct {
	GuildID    string `json:"guild_id"`
	ChannelID  string `json:"channel_id"`
	AuthorID   string `json:"author_id"`
	ThreadInfo struct {
		ThreadID string `json:"thread_id"`
		Title    string `json:"title"`
		Content  string `json:"content"`
		DateTime string `json:"date_time"`
	} `json:"thread_info"`
}

func (t qqForumThread) transport() transport.ForumThread {
	return transport.ForumThread{
		GuildID:   t.GuildID,
		ChannelID: t.ChannelID,
		AuthorID:  t.AuthorID,
		ThreadID:  t.ThreadInfo.ThreadID,
		Title:     t.ThreadInfo.Title,
		Content:   t.ThreadInfo.Content,
		DateTime:  qqParseOptionalTime(t.ThreadInfo.DateTime),
	}
}

// ListForumThreads 实现 transport.ForumManager（#865）。
func (a *Adapter) ListForumThreads(ctx context.Context, channelID string) ([]transport.ForumThread, bool, error) {
	if strings.TrimSpace(channelID) == "" {
		return nil, false, errors.New("qq: channel id is required")
	}
	raw, err := a.doJSON(ctx, http.MethodGet,
		"/channels/"+url.PathEscape(channelID)+"/threads", map[string]any{})
	if err != nil {
		return nil, false, err
	}
	var out struct {
		Threads  []qqForumThread  `json:"threads"`
		IsFinish jsonx.RawMessage `json:"is_finish"`
	}
	if err := jsonx.Unmarshal(raw, &out); err != nil {
		return nil, false, err
	}
	finish := false
	if len(bytes.TrimSpace(out.IsFinish)) > 0 {
		if parsed, err := parseQQBoolish(out.IsFinish); err == nil {
			finish = parsed
		} else if n := parseSeconds(out.IsFinish); n != 0 {
			finish = true
		}
	}
	threads := make([]transport.ForumThread, 0, len(out.Threads))
	for _, thread := range out.Threads {
		threads = append(threads, thread.transport())
	}
	return threads, finish, nil
}

// GetForumThread 实现 transport.ForumManager（#865）。
func (a *Adapter) GetForumThread(ctx context.Context, channelID, threadID string) (transport.ForumThread, error) {
	if strings.TrimSpace(channelID) == "" {
		return transport.ForumThread{}, errors.New("qq: channel id is required")
	}
	if strings.TrimSpace(threadID) == "" {
		return transport.ForumThread{}, errors.New("qq: thread id is required")
	}
	raw, err := a.doJSON(ctx, http.MethodGet,
		"/channels/"+url.PathEscape(channelID)+"/threads/"+url.PathEscape(threadID), map[string]any{})
	if err != nil {
		return transport.ForumThread{}, err
	}
	var out struct {
		Thread qqForumThread `json:"thread"`
	}
	if err := jsonx.Unmarshal(raw, &out); err != nil {
		return transport.ForumThread{}, err
	}
	return out.Thread.transport(), nil
}

// CreateForumThread 实现 transport.ForumManager（#865）。
func (a *Adapter) CreateForumThread(ctx context.Context, channelID string, input transport.ForumThreadCreate) (transport.ForumThreadCreateResult, error) {
	if strings.TrimSpace(channelID) == "" {
		return transport.ForumThreadCreateResult{}, errors.New("qq: channel id is required")
	}
	title := strings.TrimSpace(input.Title)
	content := strings.TrimSpace(input.Content)
	if title == "" {
		return transport.ForumThreadCreateResult{}, errors.New("qq: forum thread title is required")
	}
	if content == "" {
		return transport.ForumThreadCreateResult{}, errors.New("qq: forum thread content is required")
	}
	switch input.Format {
	case transport.ForumFormatText, transport.ForumFormatHTML, transport.ForumFormatMarkdown, transport.ForumFormatJSON:
	default:
		return transport.ForumThreadCreateResult{}, fmt.Errorf("qq: unsupported forum thread format %d", input.Format)
	}
	raw, err := a.doJSON(ctx, http.MethodPut,
		"/channels/"+url.PathEscape(channelID)+"/threads", map[string]any{
			"title":   title,
			"content": content,
			"format":  input.Format,
		})
	if err != nil {
		return transport.ForumThreadCreateResult{}, err
	}
	var out struct {
		TaskID     string           `json:"task_id"`
		CreateTime jsonx.RawMessage `json:"create_time"`
	}
	if err := jsonx.Unmarshal(raw, &out); err != nil {
		return transport.ForumThreadCreateResult{}, err
	}
	result := transport.ForumThreadCreateResult{TaskID: out.TaskID}
	trimmed := strings.TrimSpace(string(out.CreateTime))
	if trimmed != "" && trimmed != "null" && trimmed != `""` {
		n := parseSeconds(out.CreateTime)
		if n <= 0 {
			return transport.ForumThreadCreateResult{}, fmt.Errorf("qq: invalid forum create_time %s", trimmed)
		}
		result.CreateTime = unixQQTimestampValue(n)
	}
	return result, nil
}

// DeleteForumThread 实现 transport.ForumManager（#865）。
func (a *Adapter) DeleteForumThread(ctx context.Context, channelID, threadID string) error {
	if strings.TrimSpace(channelID) == "" {
		return errors.New("qq: channel id is required")
	}
	if strings.TrimSpace(threadID) == "" {
		return errors.New("qq: thread id is required")
	}
	_, err := a.doJSON(ctx, http.MethodDelete,
		"/channels/"+url.PathEscape(channelID)+"/threads/"+url.PathEscape(threadID), map[string]any{})
	return err
}

func unixQQTimestampValue(n int64) time.Time {
	if n >= 1_000_000_000_000 {
		return time.UnixMilli(n).UTC()
	}
	return time.Unix(n, 0).UTC()
}

var (
	_ transport.ChannelOnlineProvider       = (*Adapter)(nil)
	_ transport.GuildMessageSettingProvider = (*Adapter)(nil)
	_ transport.ForumManager                = (*Adapter)(nil)
)
