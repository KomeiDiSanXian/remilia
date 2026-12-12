package telegram

// management.go 实现 v1 Telegram 的用户资料/头像/输入中能力。

import (
	"context"
	"errors"
	"strings"

	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

type chatProfile struct {
	ID        int64  `json:"id"`
	Type      string `json:"type"`
	Title     string `json:"title"`
	FirstName string `json:"first_name"`
	LastName  string `json:"last_name"`
	Username  string `json:"username"`
	Photo     *struct {
		SmallFileID string `json:"small_file_id"`
		BigFileID   string `json:"big_file_id"`
	} `json:"photo"`
}

func (c chatProfile) display() string {
	switch {
	case c.Title != "":
		return c.Title
	case c.Username != "":
		return c.Username
	default:
		return strings.TrimSpace(c.FirstName + " " + c.LastName)
	}
}

// GetUserInfo 实现 transport.UserInfoProvider。
func (a *Adapter) GetUserInfo(ctx context.Context, userID string) (transport.UserProfile, error) {
	if userID == "" {
		return transport.UserProfile{}, errors.New("telegram: user id is required")
	}
	var out chatProfile
	if err := a.call(ctx, "getChat", map[string]any{"chat_id": userID}, &out); err != nil {
		return transport.UserProfile{}, err
	}
	return transport.UserProfile{ID: userID, DisplayName: out.display()}, nil
}

// GetUserAvatarURL 实现 transport.UserInfoProvider。
func (a *Adapter) GetUserAvatarURL(ctx context.Context, userID string) (string, error) {
	if userID == "" {
		return "", errors.New("telegram: user id is required")
	}
	var out chatProfile
	if err := a.call(ctx, "getChat", map[string]any{"chat_id": userID}, &out); err != nil {
		return "", err
	}
	if out.Photo == nil || out.Photo.BigFileID == "" {
		return "", nil
	}
	return a.ResolveMedia(ctx, out.Photo.BigFileID)
}

// SendTyping 实现 transport.TypingNotifier。
func (a *Adapter) SendTyping(ctx context.Context, chatID string) error {
	return a.call(ctx, "sendChatAction", map[string]any{"chat_id": chatID, "action": "typing"}, nil)
}

var (
	_ transport.UserInfoProvider = (*Adapter)(nil)
	_ transport.TypingNotifier   = (*Adapter)(nil)
)
