package replay

import (
	"context"
	"sync"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
)

type eventKey struct{}

// WithEvent 把当前回放事件键放进 context，Recorder 据此归属效果。
func WithEvent(ctx context.Context, key string) context.Context {
	if key == "" {
		return ctx
	}
	return context.WithValue(ctx, eventKey{}, key)
}

func eventFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	key, _ := ctx.Value(eventKey{}).(string)
	return key
}

// Recorder 是 dry-run emitter：只把效果摘要记录在内存里。
//
// 它不持有 Sink/Outbox，也没有任何发送路径；实现 effect.Emitter 只是为了让
// 插件/engine 在回放时得到与生产相同的接口。Emit 绝不执行网络或磁盘写入。
type Recorder struct {
	mu      sync.Mutex
	byEvent map[string][]EffectRecord
	orphan  []EffectRecord
	emitted int
}

// NewRecorder 创建 dry-run emitter。
func NewRecorder() *Recorder {
	return &Recorder{byEvent: make(map[string][]EffectRecord)}
}

// Emit 记录效果摘要；消息体只保留稳定 digest。
func (r *Recorder) Emit(ctx context.Context, e effect.Effect) error {
	digest, err := MessageDigest(e.Message)
	if err != nil {
		return err
	}
	record := EffectRecord{
		Action:        e.Action,
		ChatID:        e.Chat.ID,
		Target:        e.Target,
		MessageDigest: digest,
		DedupKey:      e.DedupKey,
	}
	key := eventFromContext(ctx)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.emitted++
	if key == "" {
		r.orphan = append(r.orphan, record)
		return nil
	}
	r.byEvent[key] = append(r.byEvent[key], record)
	return nil
}

// Take 返回并删除某个事件记录到的效果序列。
func (r *Recorder) Take(key string) []EffectRecord {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := r.byEvent[key]
	delete(r.byEvent, key)
	return out
}

// Orphans 返回没有事件上下文的异步效果（正常回放应为空）。
func (r *Recorder) Orphans() []EffectRecord {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]EffectRecord(nil), r.orphan...)
}

// DrainOrphans 返回并清空没有事件上下文的效果（确定性回放用于归属定时任务）。
func (r *Recorder) DrainOrphans() []EffectRecord {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.orphan) == 0 {
		return nil
	}
	out := append([]EffectRecord(nil), r.orphan...)
	r.orphan = nil
	return out
}

// Emitted 返回已记录的效果总数。
func (r *Recorder) Emitted() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.emitted
}
