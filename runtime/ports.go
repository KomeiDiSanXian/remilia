package runtime

import (
	"context"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
)

// DependencyStatus 是 Runtime 自有的插件依赖代次快照（#626/#627）。
//
// runtime 不反向依赖 plugin 包；internal/app 在装配边界把
// plugin.DependencyStatus 投影为该类型，JSON 字段保持兼容。
type DependencyStatus struct {
	Plugin   string `json:"plugin"`
	Name     string `json:"name"`
	Scope    string `json:"scope"`
	Injected uint64 `json:"injected_generation"`
	Current  uint64 `json:"current_generation"`
	Present  bool   `json:"present"`
	Stale    bool   `json:"stale"`
	Known    bool   `json:"generation_known"`
}

// MediaPreparer 是 Emit 媒体预处理的窄端口（#626）。
//
// internal/app 注入 media.PrepareEffect 的适配器；未注入时 Runtime 保留
// 旧 Config.Media 回退路径以兼容既有调用方。
type MediaPreparer interface {
	PrepareEffect(ctx context.Context, e effect.Effect) (effect.Effect, error)
}

// MediaPreparerFunc 把函数适配为 MediaPreparer。
type MediaPreparerFunc func(context.Context, effect.Effect) (effect.Effect, error)

// PrepareEffect 实现 MediaPreparer。
func (f MediaPreparerFunc) PrepareEffect(ctx context.Context, e effect.Effect) (effect.Effect, error) {
	if f == nil {
		return e, nil
	}
	return f(ctx, e)
}

// DefaultSpoolQuotaClassifier 是后端中立的 spool 配额错误分类器。
//
// 任何实现了 QuotaExceeded() bool 或包装 spool.ErrQuotaExceeded 的后端都会
// 被识别；新增 spool 后端无需修改 runtime。
func DefaultSpoolQuotaClassifier(err error) bool {
	return spool.IsQuotaExceeded(err)
}
