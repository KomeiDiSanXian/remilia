// Package fileoutbox 提供 fsync-before-return 的本地 outbox。
//
// 效果在 Enqueue 返回前落盘；发送成功后追加 commit 帧。启动时重放未 commit
// 的效果，并按去重保留窗口压缩日志。它只保证 at-least-once；跨重启的重复发送
// 需要 gateway/DedupKey 兜底。
package fileoutbox

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel/trace"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

const (
	magic      uint32 = 0x45324F42 // "E2OB"
	version    uint16 = 1
	headerSize        = 16
	maxRecord         = 8 << 20

	frameEffect uint16 = 1
	frameCommit uint16 = 2

	// 旧版 commit 帧只有 seq；新帧额外带提交时间（毫秒），用于按保留窗口压缩日志（#228）。
	legacyCommitPayload = 8
	commitPayload       = 16

	// defaultDoneRetention 与 gateway 的 24h 发送去重窗口一致（#228）。
	defaultDoneRetention = 24 * time.Hour
	// defaultCompactMinBytes 是触发运行期日志压缩的最小日志体积（#228）。
	defaultCompactMinBytes = 4 << 20
)

var (
	// ErrClosed 表示 outbox 已关闭。
	ErrClosed = errors.New("fileoutbox: closed")
	// ErrBackpressure 表示某个 shard 的队列已满。
	ErrBackpressure = errors.New("fileoutbox: backpressure")
	// ErrNotStarted 表示 outbox worker 尚未启动。
	ErrNotStarted = errors.New("fileoutbox: not started")
	// ErrAlreadyStarted 表示 Start 被重复调用。
	ErrAlreadyStarted = errors.New("fileoutbox: already started")
	// ErrPoisoned 表示日志写入/提交失败且无法回滚，outbox 已停止接收新效果（#214）。
	ErrPoisoned = errors.New("fileoutbox: log is poisoned")
)

var castagnoli = crc32.MakeTable(crc32.Castagnoli)

// logFile 抽象 *os.File，便于测试注入短写/提交失败（#214）。
type logFile interface {
	io.Reader
	io.ReaderAt
	io.Writer
	io.Seeker
	Sync() error
	Truncate(size int64) error
	Stat() (os.FileInfo, error)
	Close() error
}

// Config 是 file outbox 的配置。
type Config struct {
	Dir          string
	Workers      int
	QueueSize    int
	MaxAttempts  int
	RetryDelay   time.Duration
	ReplyPolicy  effect.ReplyPolicy
	Send         effect.SendFunc
	OnError      func(effect.Effect, error)
	OnDeadLetter func(effect.Effect, error)
	// DoneRetention 是已提交效果的去重保留窗口（#228）。
	// 超过窗口后同一 DedupKey 可以再次入队，日志压缩时也会删除对应帧；<=0 时使用 24h。
	DoneRetention time.Duration
	// CompactMinBytes 是触发日志压缩的最小日志体积（#228）；<=0 时使用 4 MiB。
	CompactMinBytes int64
	// CompactInterval 是两次运行期压缩之间的最小间隔（#228），避免保留窗口填满后
	// 每次 commit 都重写整个日志；<=0 时取 DoneRetention/4（最小 1ms）。
	CompactInterval time.Duration
}

type outItem struct {
	// ctx 只保存进程内 trace 关联；重放条目没有 ctx，send 会退回 background。
	ctx      context.Context
	effect   effect.Effect
	seq      uint64
	attempts int
	fallback bool
}

type outQueue struct {
	shardKey string
	items    []outItem
	running  bool
	queued   bool
}

// doneEntry 记录 done 标记的过期时间，供 FIFO 惰性淘汰使用（#228）。
type doneEntry struct {
	key     string
	expires time.Time
}

// logFrame 是解析出的一个日志帧；payload 保留原始字节以便压缩时原样写回。
type logFrame struct {
	typ      uint16
	seq      uint64
	payload  []byte
	effect   effect.Effect
	commitAt time.Time
}

// Outbox 是本地持久化 outbox。
type Outbox struct {
	cfg  Config
	file logFile

	mu        sync.Mutex
	cond      *sync.Cond
	queues    map[string]*outQueue
	ready     []*outQueue
	pending   map[string]uint64
	done      map[string]time.Time
	doneOrder []doneEntry
	effects   map[uint64]effect.Effect
	nextSeq   uint64
	closed    bool
	started   bool
	wg        sync.WaitGroup

	// now 是时钟，测试可注入以确定性地推进保留窗口（#247）。
	now func() time.Time

	// 关闭是一次性终态：closing 后 worker 排空队列退出，closeDone 在日志
	// sync/close 完成后关闭，后续 Close 返回同一个终态结果（#271）。
	closing   bool
	closeDone chan struct{}
	closeErr  error
	// closeCh 在 Close 时关闭，唤醒处于重试退避等待中的 worker，避免 Close
	// 被 RetryDelay 拖住；未 commit 的效果保留在日志中等待下次打开重放。
	closeCh chan struct{}

	// failed 是 poison 状态：日志追加/提交失败后拒绝新效果，避免继续写坏日志（#214）。
	failed error
	// logBytes/oldestCommit/lastCompact 用于判断何时压缩日志（#228）。
	logBytes     int64
	oldestCommit time.Time
	lastCompact  time.Time

	// appendFault 仅用于测试注入追加失败（#214）。
	appendFault func(typ uint16) error
	// hook 是测试故障/崩溃注入点；生产为 nil。
	hook func(op string) error
	// onWaitIdle/onCloseWait 是包内测试观察点；生产为 nil。
	onWaitIdle  func()
	onCloseWait func()

	expired atomic.Uint64
}

type openHooks struct {
	now         func() time.Time
	appendFault func(typ uint16) error
	hook        func(op string) error
	onWaitIdle  func()
	onCloseWait func()
}

// Open 打开或创建 outbox，并重放未 commit 的效果。
func Open(ctx context.Context, cfg Config) (*Outbox, error) {
	return openWithHooks(ctx, cfg, openHooks{})
}

func openWithHooks(ctx context.Context, cfg Config, hooks openHooks) (*Outbox, error) {
	if cfg.Dir == "" {
		return nil, errors.New("fileoutbox: empty dir")
	}
	if cfg.Send == nil {
		return nil, errors.New("fileoutbox: send func is required")
	}
	if cfg.Workers <= 0 {
		cfg.Workers = 16
	}
	if cfg.QueueSize <= 0 {
		cfg.QueueSize = 256
	}
	if cfg.MaxAttempts <= 0 {
		cfg.MaxAttempts = 3
	}
	if cfg.DoneRetention <= 0 {
		cfg.DoneRetention = defaultDoneRetention
	}
	if cfg.CompactMinBytes <= 0 {
		cfg.CompactMinBytes = defaultCompactMinBytes
	}
	if cfg.CompactInterval <= 0 {
		cfg.CompactInterval = max(cfg.DoneRetention/4, time.Millisecond)
	}
	if cfg.ReplyPolicy == "" {
		cfg.ReplyPolicy = effect.ReplyPolicyFail
	}
	if !cfg.ReplyPolicy.Valid() {
		return nil, errors.New("fileoutbox: invalid reply policy")
	}
	if err := os.MkdirAll(cfg.Dir, 0o755); err != nil {
		return nil, fmt.Errorf("fileoutbox: mkdir: %w", err)
	}
	// 清理上次崩溃/压缩失败留下的 outbox.log.compact-*，避免临时日志副本累积（#228）。
	removeStaleCompactTemps(cfg.Dir)
	f, err := os.OpenFile(filepath.Join(cfg.Dir, "outbox.log"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("fileoutbox: open: %w", err)
	}
	now := hooks.now
	if now == nil {
		now = time.Now
	}
	o := &Outbox{
		cfg:         cfg,
		file:        f,
		queues:      make(map[string]*outQueue),
		pending:     make(map[string]uint64),
		done:        make(map[string]time.Time),
		effects:     make(map[uint64]effect.Effect),
		now:         now,
		closeDone:   make(chan struct{}),
		closeCh:     make(chan struct{}),
		appendFault: hooks.appendFault,
		hook:        hooks.hook,
		onWaitIdle:  hooks.onWaitIdle,
		onCloseWait: hooks.onCloseWait,
	}
	o.cond = sync.NewCond(&o.mu)
	if err := o.load(); err != nil {
		if o.file != nil {
			_ = o.file.Close()
		}
		return nil, err
	}
	return o, nil
}

// Start 启动发送 worker；Open 只加载/排队，不发送。
func (o *Outbox) Start(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closed {
		return ErrClosed
	}
	if o.started {
		return ErrAlreadyStarted
	}
	o.started = true
	for i := 0; i < o.cfg.Workers; i++ {
		o.wg.Add(1)
		go o.worker()
	}
	return nil
}

// OpenAndStart 等价于 Open + Start，供不需要两阶段生命周期的调用方使用。
func OpenAndStart(ctx context.Context, cfg Config) (*Outbox, error) {
	return openAndStartWithHooks(ctx, cfg, openHooks{})
}

func openAndStartWithHooks(ctx context.Context, cfg Config, hooks openHooks) (*Outbox, error) {
	o, err := openWithHooks(ctx, cfg, hooks)
	if err != nil {
		return nil, err
	}
	if err := o.Start(ctx); err != nil {
		_ = o.Close(context.Background())
		return nil, err
	}
	return o, nil
}

func (o *Outbox) load() error {
	info, err := o.file.Stat()
	if err != nil {
		return fmt.Errorf("fileoutbox: stat: %w", err)
	}
	frames, corrupted, err := parseFrames(o.file, info.Size())
	if err != nil {
		return fmt.Errorf("fileoutbox: load: %w", err)
	}

	now := o.now()
	effects := make(map[uint64]effect.Effect)
	payloads := make(map[uint64][]byte)
	commits := make(map[uint64]time.Time)
	var maxSeq uint64
	for _, fr := range frames {
		if fr.seq > maxSeq {
			maxSeq = fr.seq
		}
		switch fr.typ {
		case frameEffect:
			if _, ok := effects[fr.seq]; ok {
				continue
			}
			effects[fr.seq] = fr.effect
			payloads[fr.seq] = fr.payload
		case frameCommit:
			if prev, ok := commits[fr.seq]; !ok || fr.commitAt.After(prev) {
				commits[fr.seq] = fr.commitAt
			}
		}
	}
	o.nextSeq = maxSeq

	seqs := make([]uint64, 0, len(effects))
	for seq := range effects {
		seqs = append(seqs, seq)
	}
	slices.Sort(seqs)

	retained := make([]logFrame, 0, len(frames))
	for _, seq := range seqs {
		e := effects[seq]
		key := dedupKey(e)
		if at, ok := commits[seq]; ok {
			expires := at.Add(o.cfg.DoneRetention)
			// 旧版 commit 帧没有时间戳，无法判断保留窗口，压缩时直接丢弃（#228）。
			if at.IsZero() || !expires.After(now) || key == "" || payloads[seq] == nil {
				continue
			}
			o.done[key] = expires
			o.doneOrder = append(o.doneOrder, doneEntry{key: key, expires: expires})
			if o.oldestCommit.IsZero() || at.Before(o.oldestCommit) {
				o.oldestCommit = at
			}
			retained = append(retained,
				logFrame{typ: frameEffect, seq: seq, payload: payloads[seq], effect: e},
				logFrame{typ: frameCommit, seq: seq, payload: encodeCommit(seq, at)})
			continue
		}
		if key == "" {
			continue
		}
		if _, ok := o.done[key]; ok {
			continue
		}
		if _, ok := o.pending[key]; ok {
			continue
		}
		o.pending[key] = seq
		o.effects[seq] = e
		o.addLocked(e, seq, nil)
		retained = append(retained, logFrame{typ: frameEffect, seq: seq, payload: payloads[seq], effect: e})
	}

	// 有撕裂尾部、损坏帧、过期 commit 或重复帧时重写日志；压缩后只保留
	// 待发效果和保留窗口内的 commit 对，避免日志无限增长（#214/#228）。
	if corrupted || len(retained) != len(frames) {
		if err := o.rewriteLocked(retained); err != nil {
			return err
		}
		o.lastCompact = now
		return nil
	}
	o.logBytes = info.Size()
	if _, err := o.file.Seek(0, io.SeekEnd); err != nil {
		return fmt.Errorf("fileoutbox: seek end: %w", err)
	}
	return nil
}

// parseFrames 解析日志；遇到尾部撕裂或中间损坏帧时尽量跳到下一个有效帧（#214）。
// corrupted 表示日志里存在被跳过的损坏区域，需要重写。
func parseFrames(f logFile, size int64) (frames []logFrame, corrupted bool, err error) {
	var offset int64
	// recover 从 at+1 开始寻找下一个完整有效帧；找不到说明损坏延伸到了文件尾。
	recoverFrame := func(at int64) (bool, error) {
		next, ok, ferr := findNextFrame(f, at+1, size)
		if ferr != nil {
			return false, ferr
		}
		if !ok {
			corrupted = true
			return false, nil
		}
		offset = next
		corrupted = true
		return true, nil
	}
parse:
	for offset < size {
		var header [headerSize]byte
		n, rerr := f.ReadAt(header[:], offset)
		if rerr != nil && !errors.Is(rerr, io.EOF) {
			return nil, false, rerr
		}
		if n < headerSize {
			corrupted = true
			break
		}
		typ := binary.BigEndian.Uint16(header[6:8])
		length := binary.BigEndian.Uint32(header[8:12])
		end := offset + int64(headerSize) + int64(length)
		bad := binary.BigEndian.Uint32(header[0:4]) != magic ||
			binary.BigEndian.Uint16(header[4:6]) != version ||
			length == 0 || length > maxRecord ||
			(typ != frameEffect && typ != frameCommit) ||
			end > size
		if bad {
			ok, ferr := recoverFrame(offset)
			if ferr != nil {
				return nil, false, ferr
			}
			if !ok {
				break parse
			}
			continue
		}
		payload := make([]byte, length)
		n, rerr = f.ReadAt(payload, offset+headerSize)
		if rerr != nil && !errors.Is(rerr, io.EOF) {
			return nil, false, rerr
		}
		if n < int(length) {
			corrupted = true
			break
		}
		if got, want := crc32.Checksum(payload, castagnoli), binary.BigEndian.Uint32(header[12:16]); got != want {
			ok, ferr := recoverFrame(offset)
			if ferr != nil {
				return nil, false, ferr
			}
			if !ok {
				break parse
			}
			continue
		}
		fr, ok := decodeFrame(typ, payload)
		if !ok {
			ok, ferr := recoverFrame(offset)
			if ferr != nil {
				return nil, false, ferr
			}
			if !ok {
				break parse
			}
			continue
		}
		frames = append(frames, fr)
		offset = end
	}
	return frames, corrupted, nil
}

// decodeFrame 校验 payload 结构；CRC 已由调用方验证。
func decodeFrame(typ uint16, payload []byte) (logFrame, bool) {
	fr := logFrame{typ: typ, payload: payload}
	switch typ {
	case frameEffect:
		if len(payload) < 8 {
			return logFrame{}, false
		}
		fr.seq = binary.BigEndian.Uint64(payload[:8])
		if err := jsonx.Unmarshal(payload[8:], &fr.effect); err != nil {
			return logFrame{}, false
		}
	case frameCommit:
		if len(payload) != legacyCommitPayload && len(payload) != commitPayload {
			return logFrame{}, false
		}
		fr.seq = binary.BigEndian.Uint64(payload[:8])
		if len(payload) == commitPayload {
			fr.commitAt = time.UnixMilli(int64(binary.BigEndian.Uint64(payload[8:16])))
		}
	default:
		return logFrame{}, false
	}
	return fr, true
}

// findNextFrame 扫描 start 之后的下一个有效帧起始位置（magic/version/长度/CRC 均合法）。
func findNextFrame(f logFile, start, size int64) (int64, bool, error) {
	if start >= size {
		return 0, false, nil
	}
	buf := make([]byte, size-start)
	n, err := f.ReadAt(buf, start)
	if err != nil && !errors.Is(err, io.EOF) {
		return 0, false, err
	}
	buf = buf[:n]
	for i := 0; i+headerSize <= len(buf); i++ {
		if binary.BigEndian.Uint32(buf[i:i+4]) != magic {
			continue
		}
		if binary.BigEndian.Uint16(buf[i+4:i+6]) != version {
			continue
		}
		typ := binary.BigEndian.Uint16(buf[i+6 : i+8])
		if typ != frameEffect && typ != frameCommit {
			continue
		}
		length := binary.BigEndian.Uint32(buf[i+8 : i+12])
		if length == 0 || length > maxRecord || int64(i)+int64(headerSize)+int64(length) > int64(len(buf)) {
			continue
		}
		payload := buf[i+headerSize : i+headerSize+int(length)]
		if crc32.Checksum(payload, castagnoli) != binary.BigEndian.Uint32(buf[i+12:i+16]) {
			continue
		}
		return start + int64(i), true, nil
	}
	return 0, false, nil
}

func (o *Outbox) worker() {
	defer o.wg.Done()
	for {
		o.mu.Lock()
		for len(o.ready) == 0 && !o.closed && o.failed == nil {
			o.cond.Wait()
		}
		if o.failed != nil {
			o.mu.Unlock()
			return
		}
		if len(o.ready) == 0 && o.closed {
			o.mu.Unlock()
			return
		}
		q := o.ready[0]
		o.ready = o.ready[1:]
		q.queued = false
		o.mu.Unlock()
		o.drain(q)
	}
}

func (o *Outbox) drain(q *outQueue) {
	for {
		o.mu.Lock()
		if o.failed != nil {
			q.running = false
			if len(q.items) == 0 && o.queues[q.shardKey] == q {
				delete(o.queues, q.shardKey)
			}
			o.cond.Broadcast()
			o.mu.Unlock()
			return
		}
		if len(q.items) == 0 {
			q.running = false
			if o.queues[q.shardKey] == q {
				delete(o.queues, q.shardKey)
			}
			o.cond.Broadcast()
			o.mu.Unlock()
			return
		}
		item := q.items[0]
		q.items[0] = outItem{}
		q.items = q.items[1:]
		o.mu.Unlock()

		err := o.send(item.ctx, item.effect)
		if err != nil && errors.Is(err, effect.ErrReplyWindowExpired) && o.cfg.ReplyPolicy == effect.ReplyPolicyFallbackActive && !item.fallback {
			item.fallback = true
			item.effect = effect.AsActive(item.effect)
			err = o.send(item.ctx, item.effect)
		}
		key := dedupKey(item.effect)
		if err == nil {
			if ferr := o.finish(item.seq, key); ferr != nil {
				// commit 帧写失败时不能把效果标记为已持久化，否则重启后会重复发送（#214）。
				o.poison(item.effect, fmt.Errorf("fileoutbox: commit: %w", ferr))
				return
			}
			if cerr := o.compactIfNeeded(); cerr != nil {
				o.report(item.effect, fmt.Errorf("fileoutbox: compact: %w", cerr))
			}
			continue
		}
		item.attempts++
		if o.cfg.OnError != nil {
			o.cfg.OnError(item.effect, err)
		}
		if item.attempts >= o.cfg.MaxAttempts || !effect.Retryable(err) {
			if errors.Is(err, effect.ErrReplyWindowExpired) {
				o.expired.Add(1)
			}
			if ferr := o.finish(item.seq, key); ferr != nil {
				o.poison(item.effect, fmt.Errorf("fileoutbox: commit: %w", ferr))
				return
			}
			if o.cfg.OnDeadLetter != nil {
				o.cfg.OnDeadLetter(item.effect, err)
			}
			if cerr := o.compactIfNeeded(); cerr != nil {
				o.report(item.effect, fmt.Errorf("fileoutbox: compact: %w", cerr))
			}
			continue
		}
		o.mu.Lock()
		q.items = append([]outItem{item}, q.items...)
		o.mu.Unlock()
		if o.cfg.RetryDelay > 0 && !o.waitRetry(o.cfg.RetryDelay) {
			// Close 中断退避：效果仍未 commit，保留在日志中等待下次打开重放。
			return
		}
	}
}

// waitRetry 等待重试退避；返回 false 表示 Close 已发生，应中止本轮 drain。
func (o *Outbox) waitRetry(d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-o.closeCh:
		return false
	case <-timer.C:
		return true
	}
}

func (o *Outbox) send(ctx context.Context, e effect.Effect) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("fileoutbox: send panic: %v", r)
		}
	}()
	if ctx == nil {
		ctx = context.Background()
	}
	return o.cfg.Send(ctx, e)
}

// detachedTraceContext 保留入队时的 span context，但不继承取消/超时，
// 避免 handler ctx 结束导致 outbox 重试失败。
func detachedTraceContext(ctx context.Context) context.Context {
	if ctx == nil || !trace.SpanContextFromContext(ctx).IsValid() {
		return nil
	}
	return context.WithoutCancel(ctx)
}

// finish 追加 commit 帧；只有 appendFrame 成功后才标记 done（#214）。
func (o *Outbox) finish(seq uint64, key string) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.failed != nil {
		return o.failed
	}
	now := o.now()
	o.evictDoneLocked(now)
	if !o.doneValidLocked(key, now) {
		if err := o.appendFrame(frameCommit, encodeCommit(seq, now)); err != nil {
			return err
		}
		expires := now.Add(o.cfg.DoneRetention)
		o.done[key] = expires
		o.doneOrder = append(o.doneOrder, doneEntry{key: key, expires: expires})
		if o.oldestCommit.IsZero() {
			o.oldestCommit = now
		}
	}
	delete(o.pending, key)
	delete(o.effects, seq)
	// drain 等待者依赖 cond 观察到 pending 归零（#236）。
	o.cond.Broadcast()
	return nil
}

// poison 把 outbox 置为失败状态并唤醒 worker；后续 Enqueue 返回 ErrPoisoned（#214）。
func (o *Outbox) poison(e effect.Effect, err error) {
	o.mu.Lock()
	if o.failed == nil {
		o.failed = err
	}
	o.cond.Broadcast()
	o.mu.Unlock()
	if o.cfg.OnError != nil {
		o.cfg.OnError(e, err)
	}
}

func (o *Outbox) report(e effect.Effect, err error) {
	if o.cfg.OnError != nil && err != nil {
		o.cfg.OnError(e, err)
	}
}

// Enqueue 在返回前把效果 fsync 到本地日志。
func (o *Outbox) Enqueue(ctx context.Context, e effect.Effect) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	key := dedupKey(e)
	if key == "" {
		return errors.New("fileoutbox: missing dedup key/id")
	}
	if e.ShardKey == "" {
		return errors.New("fileoutbox: missing shard key")
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closed {
		return ErrClosed
	}
	if o.failed != nil {
		return fmt.Errorf("%w: %w", ErrPoisoned, o.failed)
	}
	if !o.started {
		return ErrNotStarted
	}
	now := o.now()
	o.evictDoneLocked(now)
	if o.doneValidLocked(key, now) || o.pending[key] != 0 {
		return nil
	}
	if q := o.queues[e.ShardKey]; q != nil && len(q.items) >= o.cfg.QueueSize {
		return ErrBackpressure
	}
	payload, err := jsonx.Marshal(e)
	if err != nil {
		return fmt.Errorf("fileoutbox: encode effect: %w", err)
	}
	seq := o.nextSeq + 1
	if err := o.appendFrame(frameEffect, append(encodeSeq(seq), payload...)); err != nil {
		return err
	}
	o.nextSeq = seq
	o.pending[key] = seq
	o.effects[seq] = e
	o.addLocked(e, seq, detachedTraceContext(ctx))
	return nil
}

func (o *Outbox) addLocked(e effect.Effect, seq uint64, ctx context.Context) {
	q := o.queues[e.ShardKey]
	if q == nil {
		q = &outQueue{shardKey: e.ShardKey}
		o.queues[e.ShardKey] = q
	}
	q.items = append(q.items, outItem{ctx: ctx, effect: e, seq: seq})
	if !q.running {
		q.running = true
		q.queued = true
		o.ready = append(o.ready, q)
		o.cond.Signal()
	}
}

// appendFrame 把 header 和 payload 拼成一个缓冲区一次写入；任何错误都回滚到
// 帧起始偏移（truncate+seek+sync），避免短写留下撕裂帧永久污染日志（#214）。
func (o *Outbox) appendFrame(typ uint16, payload []byte) error {
	if o.appendFault != nil {
		if err := o.appendFault(typ); err != nil {
			return err
		}
	}
	buf := encodeFrame(typ, payload)
	start, err := o.file.Seek(0, io.SeekCurrent)
	if err != nil {
		// 无法定位起始偏移时不能安全追加，直接进入 poison 状态（#214）。
		o.failed = fmt.Errorf("fileoutbox: seek: %w", err)
		return o.failed
	}
	n, err := o.file.Write(buf)
	if err == nil && n != len(buf) {
		err = io.ErrShortWrite
	}
	if err == nil {
		err = o.file.Sync()
	}
	if err != nil {
		if rbErr := o.rollbackAppend(start); rbErr != nil {
			// 回滚也失败时日志可能已撕裂，进入 poison 状态，拒绝继续追加（#214）。
			o.failed = errors.Join(fmt.Errorf("fileoutbox: append: %w", err), fmt.Errorf("rollback: %w", rbErr))
			return o.failed
		}
		return fmt.Errorf("fileoutbox: append: %w", err)
	}
	o.logBytes += int64(len(buf))
	return nil
}

// rollbackAppend 把文件截断回 start 并 fsync；调用方必须持有 o.mu。
func (o *Outbox) rollbackAppend(start int64) error {
	var errs []error
	if err := o.file.Truncate(start); err != nil {
		errs = append(errs, fmt.Errorf("truncate: %w", err))
	}
	if _, err := o.file.Seek(start, io.SeekStart); err != nil {
		errs = append(errs, fmt.Errorf("seek: %w", err))
	}
	if err := o.file.Sync(); err != nil {
		errs = append(errs, fmt.Errorf("sync: %w", err))
	}
	return errors.Join(errs...)
}

// compactIfNeeded 在日志超过阈值且存在过期 commit 时重写日志（#228）。
func (o *Outbox) compactIfNeeded() error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.failed != nil || o.closed {
		return nil
	}
	if o.logBytes < o.cfg.CompactMinBytes || o.oldestCommit.IsZero() {
		return nil
	}
	now := o.now()
	if now.Sub(o.oldestCommit) < o.cfg.DoneRetention {
		return nil
	}
	// 限制压缩频率：保留窗口填满后每分钟都重写整个日志会放大 I/O（#228）。
	if !o.lastCompact.IsZero() && now.Sub(o.lastCompact) < o.cfg.CompactInterval {
		return nil
	}
	return o.compactLocked(now)
}

// compactLocked 只保留待发效果和保留窗口内的 commit 对；调用方必须持有 o.mu（#228）。
func (o *Outbox) compactLocked(now time.Time) error {
	info, err := o.file.Stat()
	if err != nil {
		return fmt.Errorf("fileoutbox: compact stat: %w", err)
	}
	frames, corrupted, err := parseFrames(o.file, info.Size())
	if err != nil {
		return fmt.Errorf("fileoutbox: compact parse: %w", err)
	}
	if corrupted {
		// 运行期不猜测修复，避免把未判定清楚的损坏写回；重启时 load 会恢复。
		return errors.New("fileoutbox: compact: corrupted log")
	}
	effects := make(map[uint64]effect.Effect)
	payloads := make(map[uint64][]byte)
	commits := make(map[uint64]time.Time)
	seqSet := make(map[uint64]struct{})
	for _, fr := range frames {
		seqSet[fr.seq] = struct{}{}
		switch fr.typ {
		case frameEffect:
			if _, ok := effects[fr.seq]; !ok {
				effects[fr.seq] = fr.effect
				payloads[fr.seq] = fr.payload
			}
		case frameCommit:
			if prev, ok := commits[fr.seq]; !ok || fr.commitAt.After(prev) {
				commits[fr.seq] = fr.commitAt
			}
		}
	}
	seqs := make([]uint64, 0, len(seqSet))
	for seq := range seqSet {
		seqs = append(seqs, seq)
	}
	slices.Sort(seqs)

	retained := make([]logFrame, 0, len(frames))
	var oldest time.Time
	for _, seq := range seqs {
		if e, pending := o.effects[seq]; pending {
			payload := payloads[seq]
			if payload == nil {
				raw, merr := jsonx.Marshal(e)
				if merr != nil {
					return fmt.Errorf("fileoutbox: compact encode: %w", merr)
				}
				payload = append(encodeSeq(seq), raw...)
			}
			retained = append(retained, logFrame{typ: frameEffect, seq: seq, payload: payload})
			continue
		}
		at, ok := commits[seq]
		if !ok || at.IsZero() || !at.Add(o.cfg.DoneRetention).After(now) {
			continue
		}
		payload := payloads[seq]
		if payload == nil {
			continue
		}
		retained = append(retained,
			logFrame{typ: frameEffect, seq: seq, payload: payload, effect: effects[seq]},
			logFrame{typ: frameCommit, seq: seq, payload: encodeCommit(seq, at)})
		if oldest.IsZero() || at.Before(oldest) {
			oldest = at
		}
	}
	if err := o.rewriteLocked(retained); err != nil {
		return err
	}
	o.oldestCommit = oldest
	o.lastCompact = now
	return nil
}

func (o *Outbox) testFault(op string) error {
	if o.hook == nil {
		return nil
	}
	return o.hook(op)
}

// rewriteLocked 写临时文件后替换 outbox.log；调用方必须持有 o.mu（#214/#228）。
func (o *Outbox) rewriteLocked(frames []logFrame) error {
	path := filepath.Join(o.cfg.Dir, "outbox.log")
	tmp, err := os.CreateTemp(o.cfg.Dir, "outbox.log.compact-*")
	if err != nil {
		return fmt.Errorf("fileoutbox: compact temp: %w", err)
	}
	name := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(name)
	}
	var size int64
	if err := o.testFault("compact.write"); err != nil {
		cleanup()
		return fmt.Errorf("fileoutbox: compact write: %w", err)
	}
	for _, fr := range frames {
		buf := encodeFrame(fr.typ, fr.payload)
		n, err := tmp.Write(buf)
		if err == nil && n != len(buf) {
			err = io.ErrShortWrite
		}
		if err != nil {
			cleanup()
			return fmt.Errorf("fileoutbox: compact write: %w", err)
		}
		size += int64(len(buf))
	}
	if err := o.testFault("compact.sync"); err != nil {
		cleanup()
		return fmt.Errorf("fileoutbox: compact sync: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return fmt.Errorf("fileoutbox: compact sync: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(name)
		return fmt.Errorf("fileoutbox: compact close: %w", err)
	}
	if err := o.testFault("compact.replace"); err != nil {
		_ = os.Remove(name)
		return fmt.Errorf("fileoutbox: compact replace: %w", err)
	}
	// 先关闭旧句柄再替换：Windows 默认不允许 rename 覆盖已打开的文件。
	if o.file != nil {
		_ = o.file.Close()
		o.file = nil
	}
	if err := os.Rename(name, path); err != nil {
		_ = os.Remove(name)
		if f, reopenErr := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600); reopenErr == nil {
			o.file = f
			_, _ = f.Seek(0, io.SeekEnd)
		} else {
			o.failed = fmt.Errorf("fileoutbox: compact reopen: %w", reopenErr)
		}
		return fmt.Errorf("fileoutbox: compact rename: %w", err)
	}
	// rename 之后同步目录项，避免掉电丢失这次替换（#228）。
	syncDir(o.cfg.Dir)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		o.failed = fmt.Errorf("fileoutbox: compact reopen: %w", err)
		return o.failed
	}
	if _, err := f.Seek(0, io.SeekEnd); err != nil {
		_ = f.Close()
		o.failed = fmt.Errorf("fileoutbox: compact seek: %w", err)
		return o.failed
	}
	o.file = f
	o.logBytes = size
	return nil
}

// doneValidLocked 报告 key 是否仍在去重窗口内，并顺手删除过期项（#228）。
func (o *Outbox) doneValidLocked(key string, now time.Time) bool {
	expires, ok := o.done[key]
	if !ok {
		return false
	}
	if now.Before(expires) {
		return true
	}
	delete(o.done, key)
	return false
}

// evictDoneLocked 按插入顺序淘汰过期标记（#228）。
func (o *Outbox) evictDoneLocked(now time.Time) {
	drop := 0
	for drop < len(o.doneOrder) {
		ent := o.doneOrder[drop]
		if now.Before(ent.expires) {
			break
		}
		if expires, ok := o.done[ent.key]; ok && expires.Equal(ent.expires) {
			delete(o.done, ent.key)
		}
		drop++
	}
	if drop > 0 {
		o.doneOrder = append(o.doneOrder[:0], o.doneOrder[drop:]...)
	}
}

// ExpiredReplies 返回因被动回复窗口过期而终止的效果数。
func (o *Outbox) ExpiredReplies() uint64 { return o.expired.Load() }

// Pending 返回本进程尚未 commit 的效果数（#236）。
func (o *Outbox) Pending() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return len(o.pending)
}

// WaitIdle 等待本地日志中的待处理效果全部 commit 或进入死信（#236）。
// ctx 过期返回 ctx.Err()，不会丢弃已入队效果。
func (o *Outbox) WaitIdle(ctx context.Context) error {
	stop := context.AfterFunc(ctx, func() {
		o.mu.Lock()
		o.cond.Broadcast()
		o.mu.Unlock()
	})
	defer stop()
	o.mu.Lock()
	defer o.mu.Unlock()
	notified := false
	for {
		if len(o.pending) == 0 && len(o.queues) == 0 {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if !notified && o.onWaitIdle != nil {
			notified = true
			o.onWaitIdle()
		}
		o.cond.Wait()
	}
}

// Close 拒绝新效果、排空队列、sync 并关闭日志；重复调用返回同一个终态结果。
//
// #271：Close 是终止操作。worker 会先把已入队效果处理完（含在途 send），
// 因此 Close 返回后不会再有任何发送；日志的 sync/close 也一定会执行。
// ctx 只用于报告等待超时，不会放弃在途发送或跳过日志关闭。
func (o *Outbox) Close(ctx context.Context) error {
	o.mu.Lock()
	if o.closing {
		done := o.closeDone
		o.mu.Unlock()
		// 等待第一次 Close 完成：无论 ctx 是否过期，返回后都不再有发送（#271）。
		<-done
		o.mu.Lock()
		err := o.closeErr
		o.mu.Unlock()
		if err != nil {
			return err
		}
		return ctx.Err()
	}
	o.closing = true
	o.closed = true
	close(o.closeCh)
	o.cond.Broadcast()
	o.mu.Unlock()
	if o.onCloseWait != nil {
		o.onCloseWait()
	}

	// 排空队列并等待所有 worker（含在途发送）退出后再关闭日志。
	o.wg.Wait()

	o.mu.Lock()
	err := o.closeFileLocked()
	o.closeErr = err
	o.mu.Unlock()
	close(o.closeDone)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return errors.Join(ctxErr, err)
	}
	return err
}

// closeFileLocked 同步并关闭日志；调用方必须持有 o.mu（#271）。
func (o *Outbox) closeFileLocked() error {
	if o.file == nil {
		if o.failed != nil {
			return fmt.Errorf("%w: %w", ErrPoisoned, o.failed)
		}
		return nil
	}
	f := o.file
	o.file = nil
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("fileoutbox: close sync: %w", err)
	}
	return f.Close()
}

// removeStaleCompactTemps 删除崩溃或压缩失败遗留的 outbox.log.compact-*（#228）。
func removeStaleCompactTemps(dir string) {
	matches, err := filepath.Glob(filepath.Join(dir, "outbox.log.compact-*"))
	if err != nil {
		return
	}
	for _, path := range matches {
		_ = os.Remove(path)
	}
}

// syncDir 同步目录项，保证 rename 在掉电后仍然可见（#228）。
func syncDir(dir string) {
	d, err := os.Open(dir)
	if err != nil {
		return
	}
	_ = d.Sync()
	_ = d.Close()
}

func encodeFrame(typ uint16, payload []byte) []byte {
	buf := make([]byte, headerSize+len(payload))
	binary.BigEndian.PutUint32(buf[0:4], magic)
	binary.BigEndian.PutUint16(buf[4:6], version)
	binary.BigEndian.PutUint16(buf[6:8], typ)
	binary.BigEndian.PutUint32(buf[8:12], uint32(len(payload)))
	binary.BigEndian.PutUint32(buf[12:16], crc32.Checksum(payload, castagnoli))
	copy(buf[headerSize:], payload)
	return buf
}

func encodeSeq(seq uint64) []byte {
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], seq)
	return b[:]
}

// encodeCommit 写入 seq 和提交时间（毫秒），供保留窗口判断（#228）。
func encodeCommit(seq uint64, at time.Time) []byte {
	var b [commitPayload]byte
	binary.BigEndian.PutUint64(b[0:8], seq)
	binary.BigEndian.PutUint64(b[8:16], uint64(at.UnixMilli()))
	return b[:]
}

func dedupKey(e effect.Effect) string {
	if e.DedupKey != "" {
		return e.DedupKey
	}
	return e.ID
}
