package workflow

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/event"
)

// NewTimerEvent 为定时器规则构造确定性合成事件。
//
// 同一规则与触发时刻产生相同 ID/DedupKey，允许 scheduler 重放与 dry-run
// 报告保持字节稳定；触发器的 chat_id 模板在事件上下文内渲染。
func (x *Executor) NewTimerEvent(ruleID string, at time.Time) (event.Event, error) {
	comp := x.doc.Load()
	if comp == nil {
		return event.Event{}, errors.New("workflow: no document loaded")
	}
	cr, ok := comp.byID[ruleID]
	if !ok || !cr.rule.Enabled || cr.trigger.kind != TriggerTimer {
		return event.Event{}, fmt.Errorf("workflow: timer rule %q is not active", ruleID)
	}
	if at.IsZero() {
		at = x.now()
	}
	at = at.UTC()
	account := x.cfg.Account
	digest := trimHash(deterministicDigest(ruleID, strconv.FormatInt(at.UnixNano(), 10)), 24)
	ev := event.Event{
		Schema:     event.SchemaVersion,
		ID:         "wf-timer:" + digest,
		DedupKey:   "wf-timer:" + digest,
		Tenant:     account.Tenant,
		Platform:   account.Platform,
		Account:    account.Account,
		Kind:       event.KindSynthetic,
		OccurredAt: at,
		ReceivedAt: at,
	}
	chatID := ""
	if cr.trigger.chatID != nil {
		data := x.templateData(ev, ruleID)
		data["now"] = at.Format(time.RFC3339Nano)
		data["now_unix"] = at.Unix()
		rendered, err := x.renderTemplate(context.Background(), comp, cr.trigger.chatID, data)
		if err != nil {
			return event.Event{}, fmt.Errorf("workflow: render timer chat_id: %w", err)
		}
		chatID = strings.TrimSpace(rendered)
	}
	ev.Chat = event.Chat{ID: chatID, IsGroup: cr.trigger.chatIsGroup}
	return ev, nil
}
