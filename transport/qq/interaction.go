package qq

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

const (
	// maxAckedInteractions 限制互动 ACK 去重缓存大小，避免长期运行无界增长。
	maxAckedInteractions = 4096
	// interactionAckTTL 是同一 interaction_id 的 ACK 去重窗口；远大于平台
	// 要求的 3 秒响应时限，覆盖事件重投/并发处理场景。
	interactionAckTTL = 10 * time.Minute
)

var _ transport.InteractionAcker = (*Adapter)(nil)

// AckInteraction 实现 transport.InteractionAcker（#828）。
//
// 文档要求收到 INTERACTION_CREATE 后在 3 秒内调用
// PUT /interactions/{interaction_id} { "code": 0 }，否则客户端持续 loading；
// interaction_id 取自事件体内层 d.id（Decode 写入 ev.NativeID）。同一 id 在
// 去重窗口内只回应一次；并发调用合并为一次请求，失败后允许重试。
func (a *Adapter) AckInteraction(ctx context.Context, ev event.Event) error {
	if ev.Kind != event.KindInteraction {
		return nil
	}
	// #855：官方仅 type=11（消息按钮）与 type=12（快捷菜单）需要 PUT 回应；
	// 已知 type 为 13–19 时直接 no-op，不发送无意义请求。旧合成事件无 type 时
	// 保持原有 ACK 行为以兼容调用方。
	if raw, ok := ev.Refs[RefInteractionType]; ok && len(raw) > 0 {
		var typ int
		if err := jsonx.Unmarshal(raw, &typ); err == nil && typ != 0 && typ != 11 && typ != 12 {
			return nil
		}
	}
	id := strings.TrimSpace(ev.NativeID)
	if id == "" {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	for {
		a.ackMu.Lock()
		now := a.timeNow()
		for key, expires := range a.ackedInteractions {
			if now.After(expires) {
				delete(a.ackedInteractions, key)
			}
		}
		if expires, ok := a.ackedInteractions[id]; ok && !now.After(expires) {
			a.ackMu.Unlock()
			return nil
		}
		if ch, ok := a.ackPending[id]; ok {
			a.ackMu.Unlock()
			select {
			case <-ch:
				continue
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		ch := make(chan struct{})
		if a.ackPending == nil {
			a.ackPending = make(map[string]chan struct{})
		}
		a.ackPending[id] = ch
		a.ackMu.Unlock()

		_, err := a.doJSON(ctx, http.MethodPut, "/interactions/"+url.PathEscape(id), map[string]any{"code": 0})

		a.ackMu.Lock()
		delete(a.ackPending, id)
		if err == nil {
			if a.ackedInteractions == nil {
				a.ackedInteractions = make(map[string]time.Time)
			}
			if len(a.ackedInteractions) >= maxAckedInteractions {
				a.evictOldestAckLocked(now)
			}
			a.ackedInteractions[id] = a.timeNow().Add(interactionAckTTL)
		}
		close(ch)
		a.ackMu.Unlock()
		return err
	}
}

// evictOldestAckLocked 在 ACK 去重缓存达到上限时淘汰最早过期条目。
// 调用方必须持有 a.ackMu。
func (a *Adapter) evictOldestAckLocked(now time.Time) {
	var oldestKey string
	var oldest time.Time
	for key, expires := range a.ackedInteractions {
		if now.After(expires) {
			delete(a.ackedInteractions, key)
			continue
		}
		if oldestKey == "" || expires.Before(oldest) {
			oldestKey, oldest = key, expires
		}
	}
	if oldestKey != "" && len(a.ackedInteractions) >= maxAckedInteractions {
		delete(a.ackedInteractions, oldestKey)
	}
}
