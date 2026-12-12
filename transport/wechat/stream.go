package wechat

// stream.go 实现企业微信智能机器人的出站流式回复（#184）。
//
// 协议：aibot_respond_msg + msgtype=stream，stream.id 标识同一条气泡，
// stream.content 是“全量内容”（不是增量），同一 id 的后续帧原位刷新气泡，
// finish=true 结束并不可再更新。首次发送后 10 分钟内必须 finish，否则消息
// 会自动过期。
//
// 适配器在此之上补三件事：
//   - 乱序缓冲：按 (会话, stream.id) 缓存超前分片，缺口补齐后按 seq 发送；
//     Final 不会无限等待缺口，会按序冲刷已缓存分片后结束。
//   - 去重：seq <= 已发送序号的重复分片直接忽略；Final 之后的重复分片在
//     streamDoneTTL 内也忽略，避免 outbox 重试把已结束的流再次 finish。
//   - 限长：快照超过单条消息上限时保留最新的一段（UTF-8 安全截断）。

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

const (
	// 流式帧的内部头；只有本适配器的 Encode/Send 读取。
	headerStreamID   = "stream_id"
	headerStreamSeq  = "stream_seq"
	headerStreamDrop = "stream_drop"

	// maxStreamBytes 与企业微信单条消息正文上限一致（Capabilities.MaxTextBytes）。
	maxStreamBytes = maxTextBytes
	// streamReorderTTL 是乱序分片的最长等待时间；超时后按序尽量冲刷。
	streamReorderTTL = 5 * time.Second
	// streamIdleTTL 是空闲流状态的回收时间，与平台 10 分钟窗口对齐。
	streamIdleTTL = 10 * time.Minute
	// streamDoneTTL 是已结束流的去重窗口，覆盖 outbox 的重试间隔。
	streamDoneTTL = 10 * time.Minute

	maxStreamPending  = 64
	maxStreamStates   = 128
	maxStreamFinished = 512
)

// encodeStream 编码一个流式分片。
func (a *Adapter) encodeStream(e effect.Effect, url, reqID string, active bool) (transport.RawCommand, error) {
	spec := e.Message.Stream
	if spec == nil {
		return transport.RawCommand{}, errors.New("wechat: missing stream spec")
	}
	if err := spec.Validate(); err != nil {
		return transport.RawCommand{}, fmt.Errorf("wechat: %w", err)
	}
	if a.mode != ModeWS {
		// webhook 模式没有主动刷新的通道：只保留 Final 分片，作为普通 markdown
		// 消息发送完整快照；非 Final 分片由 Send 按成功丢弃。
		if !spec.Final {
			return transport.RawCommand{
				Account: a.cfg.Account,
				ChatID:  e.Chat.ID,
				Headers: map[string]string{headerStreamDrop: "1"},
			}, nil
		}
		msg := e.Message
		msg.Stream = nil
		e.Message = msg
		return a.encodeMessage(e, url, reqID, active)
	}
	if active || reqID == "" {
		return transport.RawCommand{}, errors.New("wechat: streaming requires a reply ticket")
	}
	if _, hasMedia := mediaOf(e.Message.Segments); hasMedia {
		return transport.RawCommand{}, errors.New("wechat: streaming does not support media")
	}
	if len(e.Message.Buttons) > 0 {
		return transport.RawCommand{}, errors.New("wechat: streaming does not support buttons")
	}
	text := textOf(e.Message.Segments)
	if text == "" {
		return transport.RawCommand{}, errors.New("wechat: empty stream content")
	}
	streamID := a.platformStreamID(e.ReplyTo, e.Chat.ID, spec.ID)
	body := map[string]any{
		"msgtype": "stream",
		"stream": map[string]any{
			"id":      streamID,
			"finish":  spec.Final,
			"content": text,
		},
	}
	payload, err := jsonx.Marshal(body)
	if err != nil {
		return transport.RawCommand{}, err
	}
	return transport.RawCommand{
		Account: a.cfg.Account,
		ChatID:  e.Chat.ID,
		Payload: payload,
		Headers: map[string]string{
			"reply_req_id":  reqID,
			headerStreamID:  streamID,
			headerStreamSeq: strconv.Itoa(spec.Seq),
		},
	}, nil
}

// platformStreamID 把逻辑流标识映射为平台 stream.id。
//
// 加入账号、会话与 req_id，保证不同事件复用同一逻辑 ID 时不会串到同一条
// 气泡；同一事件的重试会得到相同结果，从而继续刷新同一条流。
func (a *Adapter) platformStreamID(replyTo, chatID, logicalID string) string {
	sum := sha256.Sum256([]byte(a.cfg.Account.Key() + "\x00" + chatID + "\x00" + replyTo + "\x00" + logicalID))
	return "stream-" + hex.EncodeToString(sum[:16])
}

// sendStream 发送一个流式分片，负责乱序缓冲与去重。
func (a *Adapter) sendStream(ctx context.Context, cmd transport.RawCommand) (transport.Receipt, error) {
	reqID := cmd.Headers["reply_req_id"]
	if reqID == "" {
		return "", errors.New("wechat: missing reply ticket")
	}
	client := a.currentWS()
	if client == nil {
		return "", errors.New("wechat: long connection is not ready")
	}
	var body struct {
		MsgType string `json:"msgtype"`
		Stream  struct {
			ID      string `json:"id"`
			Finish  bool   `json:"finish"`
			Content string `json:"content"`
		} `json:"stream"`
	}
	if err := jsonx.Unmarshal(cmd.Payload, &body); err != nil {
		return "", fmt.Errorf("wechat: decode stream: %w", err)
	}
	if body.MsgType != "stream" || body.Stream.ID == "" {
		return "", errors.New("wechat: invalid stream payload")
	}
	if body.Stream.Content == "" {
		return "", errors.New("wechat: empty stream content")
	}
	seq, err := strconv.Atoi(cmd.Headers[headerStreamSeq])
	if err != nil {
		return "", fmt.Errorf("wechat: invalid stream seq %q", cmd.Headers[headerStreamSeq])
	}
	return a.deliverStream(ctx, client, cmd.ChatID, reqID, body.Stream.ID, seq, body.Stream.Content, body.Stream.Finish)
}

// deliverStream 按 seq 顺序投递分片，必要时缓存超前分片。
func (a *Adapter) deliverStream(ctx context.Context, client *wsClient, chatID, reqID, streamID string, seq int, text string, final bool) (transport.Receipt, error) {
	ok := transport.Receipt("wechat:ok")
	key := chatID + "\x00" + streamID
	now := time.Now()
	if a.streams.finishedAt(key, now) {
		return ok, nil
	}
	st := a.streams.tracker(key, now)
	a.streams.touch(st, now)

	st.mu.Lock()
	defer st.mu.Unlock()
	if st.done {
		return ok, nil
	}
	if st.expirePending(now) && len(st.pending) > 0 {
		// 缺口等待超时：已缓存分片按序尽量送达（快照累计，后续分片包含
		// 缺口内容），避免一条流永远停在中途。
		if err := a.flushPendingLocked(ctx, client, key, st, reqID, streamID); err != nil {
			return "", err
		}
		if st.done {
			return ok, nil
		}
	}

	switch {
	case st.started && seq <= st.lastSeq:
		// 重复/过期分片：忽略。outbox 重试或适配器乱序都会走到这里。
		return ok, nil
	case !st.started || seq == st.lastSeq+1:
		if err := a.writeStreamFrame(ctx, client, reqID, streamID, text, final); err != nil {
			return "", err
		}
		st.started = true
		st.lastSeq = seq
		if final {
			a.streams.complete(key, st, time.Now())
			return ok, nil
		}
		if err := a.drainPendingLocked(ctx, client, key, st, reqID, streamID); err != nil {
			return "", err
		}
		return ok, nil
	default:
		st.pending[seq] = streamChunk{seq: seq, final: final, text: text, at: now}
		if len(st.pending) >= maxStreamPending {
			if err := a.flushPendingLocked(ctx, client, key, st, reqID, streamID); err != nil {
				return "", err
			}
			if st.done {
				return ok, nil
			}
		}
		if final {
			// Final 不能无限等待缺口：按序冲刷已缓存分片后结束。Final 的
			// 快照包含缺口之前的内容，最终展示仍然是完整的。
			if err := a.flushPendingLocked(ctx, client, key, st, reqID, streamID); err != nil {
				return "", err
			}
		}
		return ok, nil
	}
}

// drainPendingLocked 连续投递 lastSeq+1 起的分片；调用方持有 st.mu。
func (a *Adapter) drainPendingLocked(ctx context.Context, client *wsClient, key string, st *streamTracker, reqID, streamID string) error {
	for {
		next, ok := st.pending[st.lastSeq+1]
		if !ok {
			return nil
		}
		if err := a.writeStreamFrame(ctx, client, reqID, streamID, next.text, next.final); err != nil {
			return err
		}
		delete(st.pending, next.seq)
		st.lastSeq = next.seq
		if next.final {
			a.streams.complete(key, st, time.Now())
			return nil
		}
	}
}

// flushPendingLocked 按 seq 升序投递所有缓存分片；调用方持有 st.mu。
func (a *Adapter) flushPendingLocked(ctx context.Context, client *wsClient, key string, st *streamTracker, reqID, streamID string) error {
	seqs := make([]int, 0, len(st.pending))
	for seq := range st.pending {
		seqs = append(seqs, seq)
	}
	sort.Ints(seqs)
	for _, seq := range seqs {
		chunk := st.pending[seq]
		if st.started && chunk.seq <= st.lastSeq {
			delete(st.pending, seq)
			continue
		}
		if err := a.writeStreamFrame(ctx, client, reqID, streamID, chunk.text, chunk.final); err != nil {
			// 保留未送达分片：本次 Send 会失败重试，Final 仍有机会送达。
			return err
		}
		delete(st.pending, seq)
		st.started = true
		st.lastSeq = chunk.seq
		if chunk.final {
			a.streams.complete(key, st, time.Now())
			return nil
		}
	}
	return nil
}

// writeStreamFrame 发送一帧流式消息。
//
// 每帧都等待平台回执，失败可由 outbox 重试；企业微信对同一 stream.id 的
// 刷新是幂等的（全量内容），重试不会产生重复气泡。
func (a *Adapter) writeStreamFrame(ctx context.Context, client *wsClient, reqID, streamID, text string, final bool) error {
	body := map[string]any{
		"msgtype": "stream",
		"stream": map[string]any{
			"id":      streamID,
			"finish":  final,
			"content": clampStreamContent(text, maxStreamBytes),
		},
	}
	return a.replyWS(ctx, client, reqID, body)
}

// clampStreamContent 把快照限制在平台单条消息上限内。
//
// 超长时保留最新的尾部（流式输出里最新内容最重要），并按 UTF-8 边界对齐，
// 避免把多字节字符截成乱码。
func clampStreamContent(text string, max int) string {
	if max <= 0 || len(text) <= max {
		return text
	}
	cut := len(text) - max
	for cut < len(text) && !utf8.RuneStart(text[cut]) {
		cut++
	}
	return text[cut:]
}

// streamChunk 是乱序缓冲中的一个分片。
type streamChunk struct {
	seq   int
	final bool
	text  string
	at    time.Time
}

// streamTracker 是一条流的适配器级状态。
//
// pending/started/lastSeq/done 由 mu 保护；lastSeen 由 streamRegistry.mu
// 保护（只在 registry 持锁时读写），避免跨锁数据竞争。
type streamTracker struct {
	mu       sync.Mutex
	done     bool
	started  bool
	lastSeq  int
	pending  map[int]streamChunk
	lastSeen time.Time
}

// expirePending 丢弃等待超时的乱序分片；返回是否发生了丢弃。
func (st *streamTracker) expirePending(now time.Time) bool {
	expired := false
	for seq, chunk := range st.pending {
		if now.Sub(chunk.at) > streamReorderTTL {
			delete(st.pending, seq)
			expired = true
		}
	}
	return expired
}

// streamRegistry 管理所有活跃/已结束的流。
type streamRegistry struct {
	mu       sync.Mutex
	active   map[string]*streamTracker
	finished map[string]time.Time
}

func (r *streamRegistry) tracker(key string, now time.Time) *streamTracker {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pruneLocked(now)
	if st := r.active[key]; st != nil {
		return st
	}
	if len(r.active) >= maxStreamStates {
		r.evictLocked()
	}
	if r.active == nil {
		r.active = make(map[string]*streamTracker)
	}
	st := &streamTracker{pending: make(map[int]streamChunk), lastSeen: now}
	r.active[key] = st
	return st
}

// touch 刷新流的活跃时间；调用方不能持有 st.mu（锁序 registry → tracker）。
func (r *streamRegistry) touch(st *streamTracker, now time.Time) {
	r.mu.Lock()
	st.lastSeen = now
	r.mu.Unlock()
}

func (r *streamRegistry) finishedAt(key string, now time.Time) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	until, ok := r.finished[key]
	if !ok {
		return false
	}
	if !now.Before(until) {
		delete(r.finished, key)
		return false
	}
	return true
}

// complete 把流标记为已结束并进入去重窗口；调用方持有 st.mu。
func (r *streamRegistry) complete(key string, st *streamTracker, now time.Time) {
	st.done = true
	r.mu.Lock()
	if r.active[key] == st {
		delete(r.active, key)
	}
	if r.finished == nil {
		r.finished = make(map[string]time.Time)
	}
	r.finished[key] = now.Add(streamDoneTTL)
	r.pruneFinishedLocked(now)
	r.mu.Unlock()
}

func (r *streamRegistry) pruneLocked(now time.Time) {
	r.pruneFinishedLocked(now)
	for key, st := range r.active {
		if now.Sub(st.lastSeen) <= streamIdleTTL {
			continue
		}
		if st.mu.TryLock() {
			st.done = true
			delete(r.active, key)
			st.mu.Unlock()
		}
	}
}

func (r *streamRegistry) pruneFinishedLocked(now time.Time) {
	for key, until := range r.finished {
		if !now.Before(until) {
			delete(r.finished, key)
		}
	}
	if len(r.finished) <= maxStreamFinished {
		return
	}
	var oldestKey string
	var oldest time.Time
	for key, until := range r.finished {
		if oldestKey == "" || until.Before(oldest) {
			oldestKey, oldest = key, until
		}
	}
	delete(r.finished, oldestKey)
}

// evictLocked 在容量上限时淘汰最久未活跃且当前未在发送的流。
func (r *streamRegistry) evictLocked() {
	var oldestKey string
	var oldest *streamTracker
	for key, st := range r.active {
		if oldest == nil || st.lastSeen.Before(oldest.lastSeen) {
			oldestKey, oldest = key, st
		}
	}
	if oldest == nil || !oldest.mu.TryLock() {
		return
	}
	oldest.done = true
	delete(r.active, oldestKey)
	oldest.mu.Unlock()
}
