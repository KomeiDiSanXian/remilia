package qq

// reaction_users.go 实现 QQ 频道消息表情表态用户列表查询（#857）。

import (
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

const qqReactionUserPageLimit = 50

// ListReactionUsers 实现 transport.ReactionUserProvider（#857）。
func (a *Adapter) ListReactionUsers(ctx context.Context, channelID, messageID string, emojiType int, emojiID string) ([]transport.ReactionUser, error) {
	if strings.TrimSpace(channelID) == "" {
		return nil, errors.New("qq: channel id is required")
	}
	if strings.TrimSpace(messageID) == "" {
		return nil, errors.New("qq: message id is required")
	}
	if emojiType != 1 && emojiType != 2 {
		return nil, fmt.Errorf("qq: unsupported reaction emoji type %d", emojiType)
	}
	if strings.TrimSpace(emojiID) == "" {
		return nil, errors.New("qq: reaction emoji id is required")
	}
	basePath := "/channels/" + url.PathEscape(channelID) +
		"/messages/" + url.PathEscape(messageID) +
		"/reactions/" + strconv.Itoa(emojiType) + "/" + url.PathEscape(emojiID)

	var out []transport.ReactionUser
	cookie := ""
	seen := make(map[string]struct{})
	for page := 1; page <= maxGroupMemberPages; page++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if cookie != "" {
			seen[cookie] = struct{}{}
		}
		path := basePath + "?limit=" + strconv.Itoa(qqReactionUserPageLimit)
		if cookie != "" {
			path += "&cookie=" + url.QueryEscape(cookie)
		}
		raw, err := a.doJSON(ctx, http.MethodGet, path, map[string]any{})
		if err != nil {
			return nil, err
		}
		var result struct {
			Users []struct {
				ID       string `json:"id"`
				Username string `json:"username"`
				Avatar   string `json:"avatar"`
			} `json:"users"`
			Cookie string `json:"cookie"`
			IsEnd  bool   `json:"is_end"`
		}
		if err := jsonx.Unmarshal(raw, &result); err != nil {
			return nil, err
		}
		if len(out)+len(result.Users) > maxGroupMemberListMembers {
			return nil, fmt.Errorf("%w: exceeds %d reaction users", ErrGroupListLimit, maxGroupMemberListMembers)
		}
		for _, user := range result.Users {
			out = append(out, transport.ReactionUser{
				ID:          user.ID,
				DisplayName: user.Username,
				AvatarURL:   user.Avatar,
			})
		}
		if result.IsEnd {
			return out, nil
		}
		next := strings.TrimSpace(result.Cookie)
		if next == "" {
			return out, nil
		}
		if next == cookie {
			return nil, fmt.Errorf("%w: cookie %q repeats immediately", ErrGroupListCycle, next)
		}
		if _, ok := seen[next]; ok {
			return nil, fmt.Errorf("%w: cookie %q revisited", ErrGroupListCycle, next)
		}
		cookie = next
	}
	return nil, fmt.Errorf("%w: exceeds %d pages", ErrGroupListPageLimit, maxGroupMemberPages)
}

var _ transport.ReactionUserProvider = (*Adapter)(nil)
