// Package spool 定义 v2 的入口持久化队列。
package spool

import (
	"context"
	"errors"
	"time"

	deliverywire "github.com/KomeiDiSanXian/remilia/v2/delivery"
)

// ErrQuotaExceeded 是后端中立的 spool 配额耗尽哨兵（#626/#627）。
//
// 新后端可直接包装该错误，或让错误实现 QuotaExceeded() bool；runtime 与
// 入口通过 IsQuotaExceeded 分类而不依赖任何具体 spool 实现。
var ErrQuotaExceeded = errors.New("spool: quota exceeded")

// QuotaExceededError 是可选的配额错误标记接口。
type QuotaExceededError interface {
	error
	QuotaExceeded() bool
}

// IsQuotaExceeded 判断 err 是否表示 spool 配额/背压耗尽。
func IsQuotaExceeded(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrQuotaExceeded) {
		return true
	}
	var marker QuotaExceededError
	return errors.As(err, &marker) && marker.QuotaExceeded()
}

// Stats 是 spool 的运行计数。
type Stats struct {
	Appended  uint64 `json:"appended"`
	Deduped   uint64 `json:"deduped"`
	Committed uint64 `json:"committed"`
	Pending   uint64 `json:"pending"`
}

// Stored 是 Append 后 spool 分配的位置信息。
type Stored struct {
	Receipt deliverywire.Receipt `json:"receipt"`
	Seq     uint64               `json:"seq"`
	Pos     deliverywire.Pos     `json:"pos"`
}

// Spool 持久化入口 delivery。
//
// Append 必须在返回前 durable，并返回 spool 分配的 Seq/Pos；
// Commit 表示“效果已进入 outbox”，不表示已发送。
type Spool interface {
	Append(ctx context.Context, d deliverywire.Delivery) (Stored, error)
	Read(ctx context.Context, from deliverywire.Pos) ([]deliverywire.Delivery, error)
	Commit(ctx context.Context, receipt deliverywire.Receipt) error
	Replay(ctx context.Context) (<-chan deliverywire.Delivery, error)
	Stats() Stats
}

// PendingCounter 是可选能力：跨实例/重启后从共享存储返回权威的未提交条目数（#636）。
// 认可该接口的 Spool 必须让 PendingCount 反映全部实例的未提交 backlog，而不是
// 仅本实例的内存计数器；Runtime Drain/Status 会优先使用它。
type PendingCounter interface {
	PendingCount(ctx context.Context) (uint64, error)
}

// Historian 是可选的历史读取接口（#231）。
//
// 它供离线回放/迁移校验读取“已记录过”的入口事件；与 Replay 不同，
// History 不会因为记录已提交而隐藏它们，也绝不能推进 commit 水位、
// trim 日志或修改任何持久状态。
//
// 时间窗口按 deliverywire.Delivery.ReceivedAt 过滤：from 为零表示不设下界，
// to 为零表示不设上界。旧版本写入、ReceivedAt 为零的记录无法参与时间窗口，
// 只在 from/to 都为零（读取全部）时返回。实现可以额外返回窗口外的记录，
// 调用方应自行按时间过滤；契约要求至少返回窗口内的记录。
type Historian interface {
	History(ctx context.Context, from, to time.Time) ([]deliverywire.Delivery, error)
}
