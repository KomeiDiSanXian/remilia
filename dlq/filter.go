package dlq

import (
	"context"
	"slices"
	"strings"
	"time"
)

// Filter 是 handler DLQ 记录的查询条件；零值表示不过滤。
type Filter struct {
	// Account 是 tenant/platform/account。
	Account string
	Since   time.Time
	Until   time.Time
	Kind    string
	// ErrorContains 对错误文本进行大小写不敏感子串匹配。
	ErrorContains string
	// IDs 非空时只匹配这些记录 ID。
	IDs []string
}

// Matches 报告记录是否满足过滤条件。
func (f Filter) Matches(rec Record) bool {
	if len(f.IDs) > 0 {
		found := slices.Contains(f.IDs, rec.ID)
		if !found {
			return false
		}
	}
	if f.Account != "" {
		account := rec.Event.Tenant + "/" + rec.Event.Platform + "/" + rec.Event.Account
		if account != f.Account {
			return false
		}
	}
	if !f.Since.IsZero() && rec.Time.Before(f.Since) {
		return false
	}
	if !f.Until.IsZero() && rec.Time.After(f.Until) {
		return false
	}
	if f.Kind != "" && !strings.EqualFold(string(rec.Event.Kind), f.Kind) {
		return false
	}
	if f.ErrorContains != "" && !strings.Contains(strings.ToLower(rec.Error), strings.ToLower(f.ErrorContains)) {
		return false
	}
	return true
}

// ListFile 流式扫描 handler DLQ 文件并返回匹配的脱敏记录（最多 limit 条；<=0 不限制）。
//
// 返回的 records 不包含原始 payload 秘密：调用方传入的 secrets 以及常见凭据
// 形态（Bearer/URL userinfo/敏感查询参数）都会脱敏，Refs 与 Segment.Extra 被剥离。
func ListFile(ctx context.Context, path string, filter Filter, limit int, secrets ...string) ([]Record, ScanStats, error) {
	out := make([]Record, 0)
	stats, err := ScanFile(ctx, path, ScanOptions{
		OnRecord: func(rec Record) error {
			if !filter.Matches(rec) {
				return nil
			}
			out = append(out, RedactRecord(rec, secrets...))
			if limit > 0 && len(out) >= limit {
				// 达到限制后停止回调；ScanReader 不会保留更多记录。
				return errStopListing
			}
			return nil
		},
	})
	if err == errStopListing {
		err = nil
	}
	return out, stats, err
}

var errStopListing = &stopListingError{}

type stopListingError struct{}

func (*stopListingError) Error() string { return "dlq: list limit reached" }
