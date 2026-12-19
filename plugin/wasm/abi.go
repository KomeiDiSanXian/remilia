package wasm

import (
	"fmt"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/media"
)

// 请求操作（#424）。event 保持 #186 兼容；command/timer/proactive 为新增操作。
const (
	// OpEvent 是事件处理操作。
	OpEvent = "event"
	// OpCommand 是命令处理操作（请求附带解析后的 command 元数据）。
	OpCommand = "command"
	// OpTimer 是定时器触发操作（请求附带 timer 元数据）。
	OpTimer = "timer"
	// OpProactive 是主动/跨会话效果生成操作。
	OpProactive = "proactive"
)

// request 是宿主写入 guest 内存的 JSON 请求。
type request struct {
	Schema  uint32          `json:"schema"`
	Op      string          `json:"op"`
	Event   event.Event     `json:"event"`
	Command *CommandRequest `json:"command,omitempty"`
	Timer   *TimerRequest   `json:"timer,omitempty"`
}

// CommandRequest 是 op=command 时随请求下发的命令解析结果。
type CommandRequest struct {
	Name      string            `json:"name"`
	Args      []string          `json:"args,omitempty"`
	Flags     map[string]string `json:"flags,omitempty"`
	BoolFlags map[string]bool   `json:"bool_flags,omitempty"`
	Prefix    string            `json:"prefix,omitempty"`
}

// TimerRequest 是 op=timer 时随请求下发的定时器信息。
type TimerRequest struct {
	ID      string    `json:"id"`
	Kind    string    `json:"kind"` // every | after
	FiredAt time.Time `json:"fired_at"`
}

// response 是 guest 返回的 JSON 响应。
type response struct {
	Schema    uint32          `json:"schema"`
	Effects   []effect.Effect `json:"effects,omitempty"`
	Error     string          `json:"error,omitempty"`
	ErrorCode string          `json:"error_code,omitempty"`
}

// responseFlags 提取每个 effect 上的扩展字段（当前只有 proactive），
// 保持 response.Effects 的既有 effect.Effect 形状与 #186 响应兼容。
type responseFlags struct {
	Effects []struct {
		Proactive bool `json:"proactive"`
	} `json:"effects"`
}

// normalizeOptions 决定效果补齐与安全校验的上下文。
type normalizeOptions struct {
	name      string
	base      event.Event
	op        string
	proactive []bool
	timerID   string
}

// normalizeEffects 把 guest 产出的效果补齐为可提交的 effect.Effect。
//
// guest 不需要生成 ULID/分片键这类宿主细节：
//   - event/command 操作下 chat 强制为触发事件会话（#186 兼容）；
//   - timer/proactive 操作或 effect.proactive=true 时必须显式提供目标 chat；
//   - reply_to 默认为事件 DedupKey；
//   - shard_key 按账号 + 目标 chat 生成；
//   - dedup_key 按 event.DedupKey + "wasm:<plugin>" + ordinal 生成；
//   - id 为空时复用 dedup_key（ID 仅用于追踪）。
//
// 冲突的 dedup_key/shard_key/ordinal/id 或非法效果会让整次调用失败，不会返回部分效果。
func normalizeEffects(name string, ev event.Event, in []effect.Effect) ([]effect.Effect, error) {
	return normalizeEffectsWithOptions(normalizeOptions{name: name, base: ev, op: OpEvent}, in)
}

func normalizeEffectsWithOptions(opt normalizeOptions, in []effect.Effect) ([]effect.Effect, error) {
	if len(in) == 0 {
		return nil, nil
	}
	name := opt.name
	out := make([]effect.Effect, 0, len(in))
	seenOrdinal := make(map[int]int, len(in))
	seenDedup := make(map[string]int, len(in))
	seenID := make(map[string]int, len(in))
	for i, original := range in {
		e := original
		proactive := i < len(opt.proactive) && opt.proactive[i]

		// 目标会话：兼容 #186（event/command 忽略 guest 填写的 chat）；
		// 主动/跨会话效果必须显式指定目标会话，避免空 chat 或静默回落。
		switch {
		case proactive:
			if e.Chat.ID == "" {
				return nil, fmt.Errorf("%w: plugin %s: effect[%d]: proactive effect requires chat.id", ErrProtocol, name, i)
			}
		case opt.op == OpTimer || opt.op == OpProactive:
			if e.Chat.ID == "" {
				return nil, fmt.Errorf("%w: plugin %s: effect[%d]: %s effect requires chat.id", ErrProtocol, name, i, opt.op)
			}
		default:
			e.Chat = opt.base.Chat
		}
		if e.Chat.ID == "" {
			return nil, fmt.Errorf("%w: plugin %s: effect[%d]: chat.id is empty", ErrProtocol, name, i)
		}

		if e.Ordinal < 0 {
			return nil, fmt.Errorf("%w: plugin %s: effect[%d]: ordinal %d is negative", ErrProtocol, name, i, e.Ordinal)
		}
		ordinal := e.Ordinal
		if ordinal == 0 {
			ordinal = i
		}
		if prev, dup := seenOrdinal[ordinal]; dup {
			return nil, fmt.Errorf("%w: plugin %s: effect[%d]: ordinal %d conflicts with effect[%d]", ErrProtocol, name, i, ordinal, prev)
		}
		seenOrdinal[ordinal] = i
		e.Ordinal = ordinal

		dedup := effect.MakeDedupKey(opt.base.DedupKey, "wasm:"+name, ordinal)
		if e.DedupKey != "" && e.DedupKey != dedup {
			return nil, fmt.Errorf("%w: plugin %s: effect[%d]: conflicting dedup_key", ErrProtocol, name, i)
		}
		if prev, dup := seenDedup[dedup]; dup {
			return nil, fmt.Errorf("%w: plugin %s: effect[%d]: dedup_key conflicts with effect[%d]", ErrProtocol, name, i, prev)
		}
		seenDedup[dedup] = i
		e.DedupKey = dedup

		shard := effect.MakeShardKey(opt.base.AccountRef(), e.Chat.ID)
		if e.ShardKey != "" && e.ShardKey != shard {
			return nil, fmt.Errorf("%w: plugin %s: effect[%d]: conflicting shard_key", ErrProtocol, name, i)
		}
		e.ShardKey = shard

		if e.ReplyTo == "" {
			e.ReplyTo = opt.base.DedupKey
		}
		if e.ID == "" {
			e.ID = e.DedupKey
		}
		if prev, dup := seenID[e.ID]; dup {
			return nil, fmt.Errorf("%w: plugin %s: effect[%d]: id conflicts with effect[%d]", ErrProtocol, name, i, prev)
		}
		seenID[e.ID] = i

		if err := validateEffectMediaRefs(e); err != nil {
			return nil, fmt.Errorf("%w: plugin %s: effect[%d]: %w", ErrProtocol, name, i, err)
		}
		if err := e.Validate(); err != nil {
			return nil, fmt.Errorf("%w: plugin %s: effect[%d]: %w", ErrProtocol, name, i, err)
		}
		out = append(out, e)
	}
	return out, nil
}

// validateEffectMediaRefs 校验效果中携带的媒体 hash 引用格式，避免非法引用
// 进入 outbox/适配器。只做格式规范化校验，不读取媒体字节。
func validateEffectMediaRefs(e effect.Effect) error {
	validateHash := func(field, hash string) error {
		if hash == "" {
			return nil
		}
		if _, err := media.NormalizeHash(hash); err != nil {
			return fmt.Errorf("%s: %w", field, err)
		}
		return nil
	}
	if err := validateHash("message.media_hash", e.Message.MediaHash); err != nil {
		return err
	}
	for i, seg := range e.Message.Segments {
		if err := validateHash(fmt.Sprintf("message.segments[%d].media_hash", i), seg.MediaHash); err != nil {
			return err
		}
	}
	for i, node := range e.Message.Forward {
		for j, seg := range node.Segments {
			if err := validateHash(fmt.Sprintf("message.forward[%d].segments[%d].media_hash", i, j), seg.MediaHash); err != nil {
				return err
			}
		}
	}
	return nil
}
