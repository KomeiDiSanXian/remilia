package qq

// typing.go 实现 QQ 单聊输入中状态（#845）。
//
// 文档：POST /v2/users/{user_openid}/messages
// msg_type=6 + input_notify:{input_type:1,input_second:60}，
// 必须复用该 C2C 会话最新有效被动 ticket 的 msg_id 与递增 msg_seq。

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

const (
	qqTypingInputType   = 1
	qqTypingInputSecond = 60
)

// SendTyping 实现 transport.TypingNotifier。
//
// 仅支持 C2C 会话：查找该 chatID 最新有效的 C2C 被动 ticket，
// 使用其 msg_id 并分配下一个 msg_seq 发送 msg_type=6 输入状态。
func (a *Adapter) SendTyping(ctx context.Context, chatID string) error {
	chatID = strings.TrimSpace(chatID)
	if chatID == "" {
		return errors.New("qq: typing chat id is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	now := a.timeNow()

	a.mu.Lock()
	var (
		latest *ticket
		hasC2C bool
		nonC2C bool
	)
	for _, t := range a.tickets {
		if t.chatID != chatID {
			continue
		}
		if !t.direct {
			nonC2C = true
			continue
		}
		hasC2C = true
		if now.After(t.expires) || t.msgID == "" {
			continue
		}
		if latest == nil || t.order > latest.order {
			latest = t
		}
	}
	if latest == nil {
		a.mu.Unlock()
		if nonC2C && !hasC2C {
			return fmt.Errorf("%w: qq typing is only supported in C2C chats", transport.ErrNotSupported)
		}
		return effect.ErrReplyWindowExpired
	}
	entry := a.seqEntryLocked(latest.msgID, now)
	entry.seq++
	entry.expires = latest.expires
	if entry.expires.Before(now) {
		entry.expires = now.Add(a.seqTTLOrDefault())
	}
	seq := entry.seq
	msgID := latest.msgID
	a.mu.Unlock()

	params := map[string]any{
		"msg_type": 6,
		"input_notify": map[string]any{
			"input_type":   qqTypingInputType,
			"input_second": qqTypingInputSecond,
		},
		"msg_id":  msgID,
		"msg_seq": seq,
	}
	_, err := a.doJSON(ctx, http.MethodPost, "/v2/users/"+url.PathEscape(chatID)+"/messages", params)
	if err != nil && qqDuplicatePassiveReply(err, params) {
		return nil
	}
	return err
}

var _ transport.TypingNotifier = (*Adapter)(nil)
