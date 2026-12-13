package wasm

import (
	"fmt"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
)

// request 是宿主写入 guest 内存的 JSON 请求。
type request struct {
	Schema uint32      `json:"schema"`
	Op     string      `json:"op"`
	Event  event.Event `json:"event"`
}

// response 是 guest 返回的 JSON 响应。
type response struct {
	Schema  uint32          `json:"schema"`
	Effects []effect.Effect `json:"effects,omitempty"`
	Error   string          `json:"error,omitempty"`
}

// normalizeEffects 把 guest 产出的效果补齐为可提交的 effect.Effect。
//
// guest 不需要生成 ULID/分片键这类宿主细节：
//   - chat 为空时使用触发事件的 chat；
//   - reply_to 默认为事件 DedupKey；
//   - shard_key 按账号 + chat 生成；
//   - dedup_key 按 event.DedupKey + "wasm:<plugin>" + ordinal 生成；
//   - id 为空时复用 dedup_key（ID 仅用于追踪）。
//
// 补齐后仍会执行 effect.Effect.Validate；任何非法效果都会让整次调用失败，
// 而不是返回部分效果。
func normalizeEffects(name string, ev event.Event, in []effect.Effect) ([]effect.Effect, error) {
	if len(in) == 0 {
		return nil, nil
	}
	out := make([]effect.Effect, 0, len(in))
	for i, e := range in {
		if e.Chat.ID == "" {
			e.Chat = ev.Chat
		}
		if e.ReplyTo == "" {
			e.ReplyTo = ev.DedupKey
		}
		if e.Ordinal == 0 {
			e.Ordinal = i
		}
		if e.ShardKey == "" {
			e.ShardKey = effect.MakeShardKey(ev.AccountRef(), e.Chat.ID)
		}
		if e.DedupKey == "" {
			e.DedupKey = effect.MakeDedupKey(ev.DedupKey, "wasm:"+name, e.Ordinal)
		}
		if e.ID == "" {
			e.ID = e.DedupKey
		}
		if err := e.Validate(); err != nil {
			return nil, fmt.Errorf("%w: plugin %s: effect[%d]: %w", ErrProtocol, name, i, err)
		}
		out = append(out, e)
	}
	return out, nil
}
