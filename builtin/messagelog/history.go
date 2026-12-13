package messagelog

import (
	"context"
	"errors"
	"strings"
	"time"
)

// HistoryEntry 是供其他插件读取的只读历史行（#188）。
//
// 它只暴露对话上下文需要的最小字段，不包含附件元数据或存储细节；调用方
// 通过 Services["messagelog"] 拿到 *Plugin 后使用 RecentHistory 查询。
type HistoryEntry struct {
	Time    time.Time `json:"time"`
	EventID string    `json:"event_id"`
	ChatID  string    `json:"chat_id"`
	UserID  string    `json:"user_id"`
	Kind    string    `json:"kind"`
	Text    string    `json:"text,omitempty"`
}

// RecentHistory 返回指定会话最近 limit 条记录（时间升序）。
//
// 这是消息历史的稳定查询服务：#188 的 AI 上下文通过它构建；limit <= 0
// 返回空，超过 maxQueryLimit 时按上限截断。读取失败原样返回错误，由调用方
// 决定是否降级为无历史（AI 插件会记录日志并继续）。
func (p *Plugin) RecentHistory(ctx context.Context, chatID string, limit int) ([]HistoryEntry, error) {
	if p == nil || p.store == nil {
		return nil, errors.New("messagelog: store is not initialized")
	}
	chatID = strings.TrimSpace(chatID)
	if chatID == "" || limit <= 0 {
		return nil, nil
	}
	if limit > maxQueryLimit {
		limit = maxQueryLimit
	}
	recs, err := p.store.Query(ctx, queryFilter{ChatID: chatID, Limit: limit})
	if err != nil {
		return nil, err
	}
	out := make([]HistoryEntry, 0, len(recs))
	for _, rec := range recs {
		out = append(out, HistoryEntry{
			Time:    rec.Time,
			EventID: rec.EventID,
			ChatID:  rec.ChatID,
			UserID:  rec.UserID,
			Kind:    rec.Kind,
			Text:    rec.Text,
		})
	}
	return out, nil
}
