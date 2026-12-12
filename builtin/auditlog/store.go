package auditlog

import (
	"context"
	"sort"
	"strings"
	"time"
)

const (
	// defaultRetentionDays 与 v1 审计日志的默认保留窗口一致。
	defaultRetentionDays = 30
	// defaultRetentionInterval 是后台保留清理的默认周期。
	defaultRetentionInterval = time.Hour
	// defaultQueryLimit / maxQueryLimit 限制单次查询结果条数。
	defaultQueryLimit = 20
	maxQueryLimit     = 100
	// maxExportLimit 限制单次导出条数，避免一次导出打满内存。
	maxExportLimit = 5000
	// statsTop 是 /logs stats 每个维度展示的条数。
	statsTop = 10
)

// Filter 是审计查询条件；零值表示不限制。
//
// Since/Until 是半开区间 [Since, Until)；Since 为零时由插件按保留窗口
// （retention_days）补齐。Keyword 对 Content 做 Unicode 大小写不敏感匹配。
type Filter struct {
	ChatID  string
	UserID  string
	Action  string
	Keyword string
	Since   time.Time
	Until   time.Time
	Limit   int
}

// Count 是统计结果中的单项计数。
type Count struct {
	ID    string `json:"id"`
	Count int    `json:"count"`
}

// Stats 是审计统计结果。
type Stats struct {
	Total   int     `json:"total"`
	Users   []Count `json:"users,omitempty"`
	Actions []Count `json:"actions,omitempty"`
	Chats   []Count `json:"chats,omitempty"`
}

// auditStore 是审计存储后端；由 config.backend 选择 SQLite 或 JSONL。
type auditStore interface {
	// Append 追加一条记录。
	Append(ctx context.Context, rec Record) error
	// Search 按过滤器返回记录（按时间升序，最多 f.Limit 条）。
	Search(ctx context.Context, f Filter) ([]Record, error)
	// Recent 返回最新 n 条记录（按时间升序）。
	Recent(ctx context.Context, n int) ([]Record, error)
	// Stats 统计 since 之后的记录数（按用户/动作/会话）。
	Stats(ctx context.Context, since time.Time) (Stats, error)
	// Cleanup 删除 cutoff 之前的记录，返回删除条数。
	Cleanup(ctx context.Context, cutoff time.Time) (int, error)
	Close() error
}

// normalize 填充默认保留窗口与条数上限。
func (f Filter) normalize(now time.Time, retention, max int) Filter {
	if f.Since.IsZero() {
		f.Since = retentionCutoff(now, retention)
	}
	if f.Limit <= 0 {
		f.Limit = defaultQueryLimit
	}
	if max > 0 && f.Limit > max {
		f.Limit = max
	}
	return f
}

// retentionCutoff 返回保留窗口起点：UTC 当日零点往前 days 天。
//
// 与清理逻辑保持同一口径（按整天裁剪），避免查询窗口比保留窗口更短。
func retentionCutoff(now time.Time, days int) time.Time {
	if days <= 0 {
		days = defaultRetentionDays
	}
	return startOfDay(now).AddDate(0, 0, -days)
}

// startOfDay 返回 UTC 当日零点。
func startOfDay(t time.Time) time.Time {
	t = t.UTC()
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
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

// matchRecord 应用 Filter 的全部条件（用于 JSONL 后端）。
func matchRecord(rec Record, f Filter) bool {
	if f.ChatID != "" && rec.ChatID != f.ChatID {
		return false
	}
	if f.UserID != "" && rec.UserID != f.UserID {
		return false
	}
	if f.Action != "" && rec.Action != f.Action {
		return false
	}
	if f.Keyword != "" && !strings.Contains(strings.ToLower(rec.Content), strings.ToLower(f.Keyword)) {
		return false
	}
	return matchTime(rec.Time, f.Since, f.Until)
}

// topCounts 把计数 map 排序为 TOP N：数量降序，同数量时 ID 升序（结果确定）。
func topCounts(counts map[string]int) []Count {
	out := make([]Count, 0, len(counts))
	for id, n := range counts {
		if id == "" {
			continue
		}
		out = append(out, Count{ID: id, Count: n})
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
