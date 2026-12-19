package runtime

import (
	"context"
	"errors"
	"fmt"

	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/qos"
)

// admissionEntry 是已经完成 decode/dedup claim、等待进入对应 chat 队列的事件。
//
// #638：dispatchLoop 不再同步阻塞在某个 chat 的满队列上；每个 chat 至多有一个
// admission waiter，按 FIFO 等待空位，其他 chat 的 dispatch 继续前进。
// span 由异步路径在成功/失败时结束，立即路径仍由 dispatchOne 结束。
type admissionEntry struct {
	ctx      context.Context
	class    qos.Class
	ev       event.Event
	dedupKey string
	span     trace.Span
}

type chatAdmission struct {
	chatID string
	items  []admissionEntry
}

// initAdmissionLocked 在 Start 持有 r.mu 时重置 #638 的 per-chat admission 状态。
func (r *Runtime) initAdmissionLocked() {
	ctx, cancel := context.WithCancel(context.Background())
	r.admissionCtx = ctx
	r.admissionCancel = cancel
	r.admissionMu.Lock()
	r.admissions = make(map[string]*chatAdmission)
	r.admissionPending = 0
	r.admissionWaiting = 0
	r.admissionSpace = make(chan struct{})
	r.admissionMu.Unlock()
}

// admissionLimit 限制总待准入事件数，为 dispatch 提供有界内存/背压。
// 达到上限时 dispatchLoop 在该处暂停读取后续事件，直到已有事件被接纳或
// Stop 取消 admission；事件本身仍在 spool 中保持未提交，不会丢失（#638）。
func (r *Runtime) admissionLimit() int {
	return max(1024, r.cfg.DispatchQueueSize*4)
}

func (r *Runtime) notifyAdmissionSpaceLocked() {
	close(r.admissionSpace)
	r.admissionSpace = make(chan struct{})
}

func (r *Runtime) waitAdmissionCapacity(admissionCtx context.Context, space <-chan struct{}) bool {
	select {
	case <-space:
		return true
	case <-admissionCtx.Done():
		return false
	}
}

// admitEvent 把事件交给 ChatRunnerSet：无积压时立即 SubmitClass；目标 chat
// 队列满时转入 per-chat admission FIFO 并返回 async=true，由独立 waiter
// 保持该 chat 的顺序且不阻塞共享 dispatchLoop。
func (r *Runtime) admitEvent(entry admissionEntry) (async bool, err error) {
	chatID := entry.ev.Chat.ID
	for {
		r.admissionMu.Lock()
		if r.admissionCtx != nil {
			if err := r.admissionCtx.Err(); err != nil {
				r.admissionMu.Unlock()
				return false, err
			}
		}
		adm := r.admissions[chatID]
		if adm != nil {
			if r.admissionPending >= r.admissionLimit() {
				space := r.admissionSpace
				ctx := r.admissionCtx
				r.admissionMu.Unlock()
				if !r.waitAdmissionCapacity(ctx, space) {
					return false, ctx.Err()
				}
				continue
			}
			adm.items = append(adm.items, entry)
			r.admissionPending++
			r.admissionMu.Unlock()
			return true, nil
		}
		if r.admissionPending >= r.admissionLimit() {
			space := r.admissionSpace
			ctx := r.admissionCtx
			r.admissionMu.Unlock()
			if !r.waitAdmissionCapacity(ctx, space) {
				return false, ctx.Err()
			}
			continue
		}
		r.admissionMu.Unlock()

		err := r.chats.SubmitClass(entry.ctx, entry.class, entry.ev)
		if err == nil {
			r.afterAdmitted(entry.ctx, entry.class, entry.ev)
			return false, nil
		}
		if !errors.Is(err, ErrQueueFull) {
			return false, err
		}

		r.admissionMu.Lock()
		if existing := r.admissions[chatID]; existing != nil {
			if r.admissionPending >= r.admissionLimit() {
				space := r.admissionSpace
				ctx := r.admissionCtx
				r.admissionMu.Unlock()
				if !r.waitAdmissionCapacity(ctx, space) {
					return false, ctx.Err()
				}
				continue
			}
			existing.items = append(existing.items, entry)
			r.admissionPending++
			r.admissionMu.Unlock()
			return true, nil
		}
		if r.admissionPending >= r.admissionLimit() {
			space := r.admissionSpace
			ctx := r.admissionCtx
			r.admissionMu.Unlock()
			if !r.waitAdmissionCapacity(ctx, space) {
				return false, ctx.Err()
			}
			continue
		}
		adm = &chatAdmission{chatID: chatID, items: []admissionEntry{entry}}
		r.admissions[chatID] = adm
		r.admissionPending++
		r.admissionWaiting++
		r.admissionWG.Add(1)
		ctx := r.admissionCtx
		r.admissionMu.Unlock()
		go r.admissionWaiter(ctx, adm)
		return true, nil
	}
}

func (r *Runtime) admissionWaiter(admissionCtx context.Context, adm *chatAdmission) {
	defer r.admissionWG.Done()
	for {
		r.admissionMu.Lock()
		if r.admissions[adm.chatID] != adm {
			r.admissionMu.Unlock()
			return
		}
		if len(adm.items) == 0 {
			delete(r.admissions, adm.chatID)
			r.admissionWaiting--
			r.notifyAdmissionSpaceLocked()
			r.admissionMu.Unlock()
			return
		}
		item := adm.items[0]
		r.admissionMu.Unlock()

		err := r.chats.submitWaitClass(admissionCtx, item.ctx, item.class, item.ev)

		r.admissionMu.Lock()
		adm.items[0] = admissionEntry{}
		adm.items = adm.items[1:]
		r.admissionPending--
		fatal := err != nil && (errors.Is(err, context.Canceled) ||
			errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrClosed))
		var failed []admissionEntry
		if fatal && len(adm.items) > 0 {
			failed = append(failed, adm.items...)
			r.admissionPending -= len(adm.items)
			adm.items = nil
		}
		if len(adm.items) == 0 {
			delete(r.admissions, adm.chatID)
			r.admissionWaiting--
		}
		r.notifyAdmissionSpaceLocked()
		r.admissionMu.Unlock()

		if err != nil {
			r.failAdmission(item, err)
			for _, rest := range failed {
				r.failAdmission(rest, err)
			}
		} else {
			r.succeedAdmission(item)
		}
		if fatal {
			return
		}
	}
}

func (r *Runtime) afterAdmitted(ctx context.Context, class qos.Class, e event.Event) {
	r.dispatched.Add(1)
	if r.cfg.PublishEvent != nil {
		// #237：事件已成功交给 chat actor 后发布，回调实现须非阻塞。
		r.cfg.PublishEvent(ctx, e)
	}
	if class == qos.ClassInteractive {
		r.interactive.Add(1)
	} else {
		r.bulk.Add(1)
	}
}

func (r *Runtime) succeedAdmission(item admissionEntry) {
	r.afterAdmitted(item.ctx, item.class, item.ev)
	if item.span != nil {
		item.span.End()
	}
}

func (r *Runtime) failAdmission(item admissionEntry, err error) {
	if item.dedupKey != "" {
		r.releaseDedupClaim(item.ctx, item.dedupKey)
	}
	if item.span != nil {
		item.span.RecordError(err)
		item.span.SetStatus(codes.Error, "submit")
		item.span.End()
	}
	if errors.Is(err, ErrClosed) || errors.Is(err, context.Canceled) {
		return
	}
	r.report(fmt.Errorf("runtime: submit: %w", err))
}

// releaseDedupClaim 在事件尚未交给 handler 就被中止时释放 claim，保证 spool
// 未提交记录在重启后仍可重放（#638）。
func (r *Runtime) releaseDedupClaim(ctx context.Context, key string) {
	if r.cfg.Dedup == nil || key == "" {
		return
	}
	if err := r.cfg.Dedup.Release(context.WithoutCancel(ctx), key); err != nil {
		r.report(fmt.Errorf("runtime: dedup release: %w", err))
	}
}

// AdmissionPending 返回已解码但仍在等待 chat 队列空位的事件数（#638）。
func (r *Runtime) AdmissionPending() int {
	r.admissionMu.Lock()
	defer r.admissionMu.Unlock()
	return r.admissionPending
}

// AdmissionWaitingChats 返回当前存在 admission waiter 的 chat 数（#638）。
func (r *Runtime) AdmissionWaitingChats() int {
	r.admissionMu.Lock()
	defer r.admissionMu.Unlock()
	return r.admissionWaiting
}
