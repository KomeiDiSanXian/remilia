package messagelog

import (
	"context"
	"sort"
	"time"
)

const (
	// defaultRetentionDays 与旧版 JSONL 行为一致。
	defaultRetentionDays = 7
	// defaultQueryLimit / maxQueryLimit 限制单次查询结果条数，避免长回复与高内存。
	defaultQueryLimit = 20
	maxQueryLimit     = 100
	// statsTop 是 /msglog stats 每个维度展示的条数。
	statsTop = 10
)

// historyStore 是消息历史的存储后端；由 config.backend 选择 JSONL 或 SQLite。
type historyStore interface {
	// Append 追加一条记录。同 event_id 的重复写入应保持幂等（SQLite）。
	Append(ctx context.Context, rec record) error
	// Tail 返回今日最新 n 条记录（按时间升序）。
	Tail(ctx context.Context, n int) ([]record, error)
	// Query 按过滤器返回记录（按时间升序，最多 f.Limit 条）。
	Query(ctx context.Context, f queryFilter) ([]record, error)
	// Stats 统计 since 之后的记录数（按会话/用户）。
	Stats(ctx context.Context, since time.Time) (historyStats, error)
	// Cleanup 删除 cutoff 之前的记录与附件元数据，返回删除的记录数。
	Cleanup(ctx context.Context, cutoff time.Time) (int, error)
	Close() error
}

// queryFilter 是查询条件；零值表示不限制。
type queryFilter struct {
	ChatID  string
	UserID  string
	EventID string
	Keyword string
	Since   time.Time
	Until   time.Time
	Limit   int
}

// historyStats 是统计结果。
type historyStats struct {
	Total int
	Chats []countRow
	Users []countRow
}

// countRow 是单个会话/用户的计数。
type countRow struct {
	ID    string
	Count int
}

// startOfDay 返回 UTC 当日零点。
func startOfDay(t time.Time) time.Time {
	t = t.UTC()
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}

// retentionCutoff 返回保留窗口的起点：当日零点往前 days 天。
//
// 与清理逻辑保持同一口径（按整天裁剪），避免查询默认窗口比保留窗口更短。
func retentionCutoff(now time.Time, days int) time.Time {
	if days <= 0 {
		days = defaultRetentionDays
	}
	return startOfDay(now).AddDate(0, 0, -days)
}

// normalize 填充默认窗口与上限。
func (f queryFilter) normalize(now time.Time, retention int) queryFilter {
	if f.Since.IsZero() {
		f.Since = retentionCutoff(now, retention)
	}
	if f.Limit <= 0 {
		f.Limit = defaultQueryLimit
	}
	if f.Limit > maxQueryLimit {
		f.Limit = maxQueryLimit
	}
	return f
}

// topCounts 把计数 map 排序为 TOP N：数量降序，同数量时 ID 升序（结果确定）。
func topCounts(counts map[string]int) []countRow {
	out := make([]countRow, 0, len(counts))
	for id, n := range counts {
		out = append(out, countRow{ID: id, Count: n})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].ID < out[j].ID
	})
	if len(out) > statsTop {
		out = out[:statsTop]
	}
	return out
}

// matchTime 判断记录是否落在 [since, until) 内。
func matchTime(t, since, until time.Time) bool {
	if !since.IsZero() && t.Before(since) {
		return false
	}
	if !until.IsZero() && !t.Before(until) {
		return false
	}
	return true
}
