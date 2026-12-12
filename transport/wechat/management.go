package wechat

import (
	"context"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

// NotifyUser 实现 transport.SessionNotifier。
func (a *Adapter) NotifyUser(ctx context.Context, userID string, msg effect.Message) error {
	return a.notify(ctx, event.Chat{ID: userID, IsDM: true}, msg)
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

var _ transport.SessionNotifier = (*Adapter)(nil)
