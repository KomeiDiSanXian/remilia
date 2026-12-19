// Package wal 提供单机 append-only 的入口 spool。
//
// 记录格式：
//
//	magic(4) version(2) flags(2) length(4) crc32c(4) payload(length)
//
// payload 是 deliverywire.Delivery 的 JSON。Append 在返回前完成 fsync；
// Commit 通过一个小型 commit.json + rename 持久化已处理水位。
//
// #213：已提交记录（Seq 不大于 commit.json 水位）不再永久保留。达到回收阈值后，
// 未提交记录会被重写到 wal.log.tmp，再通过 wal.log → wal.log.bak 与
// wal.log.tmp → wal.log 的两次 rename 原子换入；commit.json 同时记录 next 序号，
// 保证日志被清空后 Seq 仍单调递增。Open 会清理/恢复中断压缩留下的临时文件。
//
// #261：乱序提交的 Seq 也会持久化到 commit.json，因此回收不再受连续水位限制：
// 一个永远不提交的早期记录不会钉住后续已提交记录的尾部。Stats.Committed 是
// 持久化的累计计数，压缩和重开都不会回退。
//
// #231：压缩前会把即将回收的已提交记录追加到 history/<YYYY-MM-DD>.jsonl
// （UTC 日期，deliverywire.Delivery 每行一条）。History 只读合并归档与内存记录，
// 不推进 commit 水位、不 trim；HistoryRetention 控制归档保留窗口。归档写入失败
// 会中止压缩，宁可暂缓回收也不丢历史。没有启用归档时，历史只覆盖仍在
// wal.log 中的记录。
package wal

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	deliverywire "github.com/KomeiDiSanXian/remilia/v2/delivery"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
)

const (
	magic      uint32 = 0x52324C47 // "R2LG"
	version    uint16 = 1
	headerSize        = 16
	maxRecord         = 32 << 20

	// 组提交：一批最多 1MiB，写完后一次 fsync。
	batchBytes     = 1 << 20
	appendQueueCap = 4096

	// compactMinBytes 是触发回收的最小可回收字节数（#213）。
	// 只有“已提交字节数 >= 该阈值且已提交字节数 >= 存活字节数”才重写日志，
	// 这样回收成本摊还，避免每次提交都重写整个文件。
	compactMinBytes int64 = 1 << 20
	// maxLogBytes 是单账号 WAL 的默认磁盘配额（#213），对应
	// docs/notes/35-v2-interface-decisions.md 的“每账号默认 1GiB”。
	// 超配额时先回收已提交记录；仍超出则 Append 返回 ErrQuotaExceeded，
	// 由上游以 503 形成背压，禁止静默丢弃未提交记录。
	maxLogBytes int64 = 1 << 30
)

var (
	// ErrClosed 表示 spool 已关闭。
	ErrClosed = errors.New("wal: closed")
	// ErrEmptyReceipt 表示 delivery 没有幂等键。
	ErrEmptyReceipt = errors.New("wal: empty receipt")
	// ErrCorrupt 表示记录损坏。
	ErrCorrupt = errors.New("wal: corrupt record")
	// ErrUnsupportedVersion 表示记录头版本高于当前二进制支持的 WAL 版本（#652）。
	ErrUnsupportedVersion = errors.New("wal: unsupported version")
	// ErrRecordTooLarge 表示单条记录超过上限。
	ErrRecordTooLarge = errors.New("wal: record too large")
	// ErrNotFound 表示 receipt 不存在。
	ErrNotFound = errors.New("wal: receipt not found")
	// ErrQuotaExceeded 表示未提交记录已占满配额，无法继续追加（#213）。
	ErrQuotaExceeded = walQuotaError{}
)

type walQuotaError struct{}

func (walQuotaError) Error() string        { return "wal: quota exceeded" }
func (walQuotaError) QuotaExceeded() bool  { return true }
func (walQuotaError) Is(target error) bool { return target == spool.ErrQuotaExceeded }

var castagnoli = crc32.MakeTable(crc32.Castagnoli)

type entry struct {
	delivery  deliverywire.Delivery
	committed bool
	// size 是该记录在 wal.log 中的帧字节数（headerSize + payload），
	// 用于估算可回收空间（#213）。
	size int64
}

type appendResult struct {
	stored spool.Stored
	err    error
}

type appendRequest struct {
	delivery    deliverywire.Delivery
	sync        bool
	result      chan appendResult
	reservation *appendReservation
}

// appendReservation 预占同一 receipt 的并发 Append：在首个请求落盘/失败前，
// 其它相同 receipt 的调用等待同一个结果，避免同一 receipt 被分配多个 Seq。
type appendReservation struct {
	done    chan struct{}
	stored  spool.Stored
	err     error
	waiters int
}

// WAL 是单账号的本地 spool。
type WAL struct {
	mu sync.Mutex

	dir        string
	file       *os.File
	logPath    string
	commitPath string
	// historyDir/historyRetention 是已提交记录的归档（#231）。historyDir
	// 为空时禁用归档；归档只增不改，History 不触碰 commit 水位。
	historyDir       string
	historyRetention time.Duration
	now              func() time.Time
	// logBytes 是 wal.log 当前字节数；maxBytes/compactBytes 是配额与回收阈值，
	// 默认取 maxLogBytes/compactMinBytes，测试可覆盖（#213）。
	logBytes     int64
	maxBytes     int64
	compactBytes int64

	entries      []*entry
	byReceipt    map[deliverywire.Receipt]*entry
	pending      map[deliverywire.Receipt]*appendReservation
	nextSeq      uint64
	committedSeq uint64
	done         map[uint64]bool
	stats        spool.Stats
	closed       bool
	failed       error

	// afterReceiveHook/reserveHook 是测试钩子：分别用于在 flushLoop 收集批次前
	// 以及 receipt 预占/等待时提供确定性同步屏障。
	afterReceiveHook atomic.Pointer[func()]
	reserveHook      atomic.Pointer[func(deliverywire.Receipt, bool)]
	// hook 是测试故障/崩溃注入点；生产为 nil。
	hook func(op string, off int64) error

	// life 保证 Close 等待所有 Append/Sync 完成后再停 flusher。
	life        sync.RWMutex
	appendCh    chan *appendRequest
	stopCh      chan struct{}
	flusherDone chan struct{}
}

// commitState 是 commit.json 的内容。
//
// Seq 是连续提交水位（不大于该值的记录都已处理）；Next 是最后一次写入水位时的
// nextSeq。压缩会删除水位以内的记录，因此空日志重开后必须靠 Next 恢复序号，
// 否则新记录会复用已被提交的 Seq（#213）。
//
// Done 是水位之上乱序提交的 Seq 列表（#261）。它只包含仍可能留在日志里的记录；
// 对应记录被压缩回收后即从列表移除。Committed 是进程生命周期内的累计提交数，
// 保证 Stats.Committed 在压缩/重开后不回退（#261）。
type commitState struct {
	Seq       uint64   `json:"seq"`
	Next      uint64   `json:"next,omitempty"`
	Done      []uint64 `json:"done,omitempty"`
	Committed uint64   `json:"committed,omitempty"`
}

// recoverFiles 处理压缩中断留下的 wal.log.bak / wal.log.tmp（#213）。
//
// 压缩顺序保证 wal.log 或 wal.log.bak 至少有一个是完整日志：
//   - wal.log 存在：它是权威文件，tmp/bak 都是残留，直接清理；
//   - wal.log 缺失且 bak 存在：崩溃发生在两次 rename 之间，恢复 bak；
//   - 只剩 tmp：采用 tmp（仅未提交尾部），避免丢失未提交记录。
func recoverFiles(dir string) error {
	logPath := filepath.Join(dir, "wal.log")
	tmpPath := logPath + ".tmp"
	bakPath := logPath + ".bak"
	_, err := os.Stat(logPath)
	switch {
	case err == nil:
		_ = os.Remove(tmpPath)
		_ = os.Remove(bakPath)
		return nil
	case !errors.Is(err, os.ErrNotExist):
		return fmt.Errorf("wal: stat log: %w", err)
	}
	if _, err := os.Stat(bakPath); err == nil {
		if err := os.Rename(bakPath, logPath); err != nil {
			return fmt.Errorf("wal: recover backup: %w", err)
		}
		_ = os.Remove(tmpPath)
		syncDir(dir)
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("wal: stat backup: %w", err)
	}
	if _, err := os.Stat(tmpPath); err == nil {
		if err := os.Rename(tmpPath, logPath); err != nil {
			return fmt.Errorf("wal: recover temp: %w", err)
		}
		syncDir(dir)
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("wal: stat temp: %w", err)
	}
	return nil
}

// Config 是 WAL spool 的打开配置（#231）。
type Config struct {
	// Dir 是 spool 目录（wal.log / commit.json）。
	Dir string
	// HistoryDir 是已提交记录的 JSONL 归档目录。
	//
	// 零值表示使用 <Dir>/history（默认启用归档）；显式设为 "-" 表示禁用：
	// 压缩后已提交记录会永久消失，History 只能看到仍在 wal.log 中的记录。
	HistoryDir string
	// HistoryRetention 是归档文件保留窗口：0 表示默认 14 天，
	// 负值表示永久保留。只有按天归档的 *.jsonl 会过期删除。
	HistoryRetention time.Duration
	// Now 是可注入时钟（测试/确定性回放）；zero 时使用 time.Now。
	Now func() time.Time
}

func (w *WAL) setTestCompactBytes(n int64) {
	w.mu.Lock()
	w.compactBytes = n
	w.mu.Unlock()
}

func (w *WAL) setTestMaxBytes(n int64) {
	w.mu.Lock()
	w.maxBytes = n
	w.mu.Unlock()
}

// Open 打开或创建目录下的 spool，并在 <dir>/history 启用归档。
//
// 需要自定义归档目录/保留窗口时使用 OpenConfig。
func Open(dir string) (*WAL, error) {
	return OpenConfig(Config{Dir: dir})
}

// OpenConfig 打开或创建 spool，并按配置启用历史归档。
func OpenConfig(cfg Config) (*WAL, error) {
	dir := cfg.Dir
	if dir == "" {
		return nil, errors.New("wal: empty dir")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("wal: mkdir: %w", err)
	}
	historyDir := cfg.HistoryDir
	if historyDir == "" {
		// Open/OpenConfig 默认把归档放在 spool 目录下；显式禁用需置为 "-"。
		historyDir = filepath.Join(dir, "history")
	}
	if historyDir != "-" {
		if err := os.MkdirAll(historyDir, 0o755); err != nil {
			return nil, fmt.Errorf("wal: mkdir history: %w", err)
		}
	} else {
		historyDir = ""
	}
	retention := cfg.HistoryRetention
	if retention == 0 {
		retention = defaultHistoryRetention
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}

	// #213：先恢复/清理上次压缩中断留下的 wal.log.bak / wal.log.tmp。
	if err := recoverFiles(dir); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, "wal.log")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("wal: open: %w", err)
	}
	w := &WAL{
		dir:              dir,
		file:             f,
		logPath:          path,
		commitPath:       filepath.Join(dir, "commit.json"),
		historyDir:       historyDir,
		historyRetention: retention,
		now:              now,
		maxBytes:         maxLogBytes,
		compactBytes:     compactMinBytes,
		byReceipt:        make(map[deliverywire.Receipt]*entry),
		pending:          make(map[deliverywire.Receipt]*appendReservation),
		done:             make(map[uint64]bool),
		stats:            spool.Stats{},
		appendCh:         make(chan *appendRequest, appendQueueCap),
		stopCh:           make(chan struct{}),
		flusherDone:      make(chan struct{}),
	}
	if err := w.load(); err != nil {
		_ = f.Close()
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("wal: stat: %w", err)
	}
	w.logBytes = info.Size()
	if err := w.loadCommit(); err != nil {
		_ = f.Close()
		return nil, err
	}
	// #231：启动时清理超出保留窗口的归档；这是尽力而为，失败不影响 spool。
	// #213：启动时也回收一次，避免旧版本遗留的大日志在内存中长期驻留。
	// 压缩是尽力而为：失败时保留原日志，后续 Commit 会重试。
	w.mu.Lock()
	_ = w.pruneHistoryLocked()
	_ = w.compactIfNeededLocked()
	fatal := w.failed
	current := w.file
	w.mu.Unlock()
	if fatal != nil {
		if current != nil {
			_ = current.Close()
		}
		return nil, fatal
	}
	go w.flushLoop()
	return w, nil
}

func (w *WAL) load() error {
	if _, err := w.file.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("wal: seek: %w", err)
	}
	var offset int64
	for {
		var header [headerSize]byte
		n, err := io.ReadFull(w.file, header[:])
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			if n > 0 {
				if truncErr := w.file.Truncate(offset); truncErr != nil {
					return fmt.Errorf("wal: truncate partial header: %w", truncErr)
				}
			}
			break
		}
		if err != nil {
			return fmt.Errorf("wal: read header: %w", err)
		}
		if got := binary.BigEndian.Uint32(header[0:4]); got != magic {
			return fmt.Errorf("%w: bad magic 0x%x at offset %d", ErrCorrupt, got, offset)
		}
		if got := binary.BigEndian.Uint16(header[4:6]); got != version {
			return fmt.Errorf("%w: %w %d", ErrCorrupt, ErrUnsupportedVersion, got)
		}
		length := binary.BigEndian.Uint32(header[8:12])
		if length == 0 || length > maxRecord {
			return fmt.Errorf("%w: length %d", ErrCorrupt, length)
		}
		payload := make([]byte, length)
		if _, err := io.ReadFull(w.file, payload); err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				if truncErr := w.file.Truncate(offset); truncErr != nil {
					return fmt.Errorf("wal: truncate partial payload: %w", truncErr)
				}
				break
			}
			return fmt.Errorf("wal: read payload: %w", err)
		}
		if got, want := crc32.Checksum(payload, castagnoli), binary.BigEndian.Uint32(header[12:16]); got != want {
			return fmt.Errorf("%w: crc mismatch at offset %d", ErrCorrupt, offset)
		}
		var d deliverywire.Delivery
		if err := jsonx.Unmarshal(payload, &d); err != nil {
			return fmt.Errorf("wal: decode delivery at offset %d: %w", offset, err)
		}
		if d.Receipt == "" {
			return fmt.Errorf("%w: empty receipt at offset %d", ErrCorrupt, offset)
		}
		offset += int64(headerSize) + int64(length)
		if d.Seq > w.nextSeq {
			w.nextSeq = d.Seq
		}
		if d.Pos == "" {
			d.Pos = deliverywire.Pos(strconv.FormatUint(d.Seq, 10))
		}
		if _, exists := w.byReceipt[d.Receipt]; exists {
			// 崩溃重试可能留下重复记录；按 receipt 取第一条。
			continue
		}
		e := &entry{delivery: cloneDelivery(d), size: int64(headerSize) + int64(length)}
		w.entries = append(w.entries, e)
		w.byReceipt[d.Receipt] = e
	}
	if _, err := w.file.Seek(0, io.SeekEnd); err != nil {
		return fmt.Errorf("wal: seek end: %w", err)
	}
	return nil
}

func (w *WAL) loadCommit() error {
	data, err := os.ReadFile(w.commitPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("wal: read commit: %w", err)
	}
	var st commitState
	if err := jsonx.Unmarshal(data, &st); err != nil {
		return fmt.Errorf("wal: decode commit: %w", err)
	}
	if st.Next != 0 && st.Next < st.Seq {
		return fmt.Errorf("%w: commit next %d < seq %d", ErrCorrupt, st.Next, st.Seq)
	}
	// 旧格式（无 Next）从未压缩过日志，commit 水位不可能超过日志最大 Seq；
	// 新格式可能已回收水位以内的记录，因此只对旧格式保留这项校验。
	if st.Next == 0 && st.Seq > w.nextSeq {
		return fmt.Errorf("%w: commit seq %d > next seq %d", ErrCorrupt, st.Seq, w.nextSeq)
	}
	// #213：压缩后 wal.log 可能已不包含水位以内的记录（甚至为空），
	// 此时最大记录 Seq 会小于 commit.json 的 Seq/Next。以已 fsync 的
	// commit.json 为权威恢复序号，保证新记录不复用旧 Seq。
	if st.Seq > w.nextSeq {
		w.nextSeq = st.Seq
	}
	if st.Next > w.nextSeq {
		w.nextSeq = st.Next
	}
	w.committedSeq = st.Seq
	// #261：恢复乱序提交集合；stale Seq（记录已被回收）可以安全地推进连续水位，
	// 因为它们确实已提交且不会再被重放。
	w.done = make(map[uint64]bool, len(st.Done))
	for _, seq := range st.Done {
		if seq > w.committedSeq {
			w.done[seq] = true
		}
	}
	for w.done[w.committedSeq+1] {
		w.committedSeq++
	}
	retained := 0
	exists := make(map[uint64]bool, len(w.entries))
	for _, e := range w.entries {
		exists[e.delivery.Seq] = true
		if e.delivery.Seq <= w.committedSeq {
			e.committed = true
			retained++
			delete(w.done, e.delivery.Seq)
		}
	}
	// 已无对应记录的乱序提交标记无需保留：记录被回收后不可能再被重放。
	for seq := range w.done {
		if !exists[seq] {
			delete(w.done, seq)
		}
	}
	w.stats.Committed = st.Committed
	if derived := uint64(retained + len(w.done)); w.stats.Committed < derived {
		// 旧格式没有累计计数；用仍保留的记录数作为下界，至少保证不回退。
		w.stats.Committed = derived
	}
	return nil
}

// Append 把 delivery 加入组提交；返回前该记录已 fsync。按 receipt 去重。
//
// #213：去重索引只保留未提交记录和尚未回收的已提交记录；更早的 receipt
// 在压缩后不再命中入口去重，跨 epoch 的重复投递由 DedupStore 负责
// （见 docs/notes/35-v2-interface-decisions.md 的两层去重设计）。
func (w *WAL) Append(ctx context.Context, d deliverywire.Delivery) (spool.Stored, error) {
	if err := ctx.Err(); err != nil {
		return spool.Stored{}, err
	}
	if d.Receipt == "" {
		return spool.Stored{}, ErrEmptyReceipt
	}
	w.life.RLock()
	defer w.life.RUnlock()
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return spool.Stored{}, ErrClosed
	}
	if w.failed != nil {
		err := w.failed
		w.mu.Unlock()
		return spool.Stored{}, err
	}
	if e, ok := w.byReceipt[d.Receipt]; ok {
		w.stats.Deduped++
		stored := spool.Stored{Receipt: e.delivery.Receipt, Seq: e.delivery.Seq, Pos: e.delivery.Pos}
		w.mu.Unlock()
		return stored, nil
	}
	// #350：同一 receipt 的并发请求在预占表里等待首个请求的结果，不能各自
	// 进入 appendCh 后分配到不同 Seq/帧。
	if res, ok := w.pending[d.Receipt]; ok {
		res.waiters++
		w.mu.Unlock()
		if hook := w.reserveHook.Load(); hook != nil {
			(*hook)(d.Receipt, true)
		}
		var stored spool.Stored
		var err error
		select {
		case <-res.done:
			stored, err = res.stored, res.err
		case <-ctx.Done():
			// 第一个请求仍可能落盘；按 receipt 去重可容忍重复投递。
			err = ctx.Err()
		}
		w.mu.Lock()
		res.waiters--
		if err == nil {
			w.stats.Deduped++
		}
		w.mu.Unlock()
		return stored, err
	}
	if w.pending == nil {
		// 兼容测试中直接构造的最小 WAL 字面量。
		w.pending = make(map[deliverywire.Receipt]*appendReservation)
	}
	res := &appendReservation{done: make(chan struct{})}
	w.pending[d.Receipt] = res
	w.mu.Unlock()
	if hook := w.reserveHook.Load(); hook != nil {
		(*hook)(d.Receipt, false)
	}

	req := &appendRequest{delivery: cloneDelivery(d), reservation: res}
	select {
	case w.appendCh <- req:
	case <-ctx.Done():
		// #200：队列满时也必须响应取消，否则调用方的超时会卡在 fsync 后面。
		w.abortReservation(d.Receipt, res, ctx.Err())
		return spool.Stored{}, ctx.Err()
	case <-w.stopCh:
		w.abortReservation(d.Receipt, res, ErrClosed)
		return spool.Stored{}, ErrClosed
	}
	select {
	case <-res.done:
		return res.stored, res.err
	case <-ctx.Done():
		// 记录可能已经落盘；按 receipt 去重可容忍重复投递。
		return spool.Stored{}, ctx.Err()
	}
}

// abortReservation 在请求尚未进入队列时回滚预占，并唤醒可能已等待的调用方。
func (w *WAL) abortReservation(receipt deliverywire.Receipt, res *appendReservation, err error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if cur, ok := w.pending[receipt]; ok && cur == res {
		delete(w.pending, receipt)
	}
	res.stored = spool.Stored{}
	res.err = err
	close(res.done)
}

// completeRequestLocked 完成单个请求的结果与 receipt 预占清理；调用方必须持有 w.mu。
func (w *WAL) completeRequestLocked(req *appendRequest, stored spool.Stored, err error) {
	if res := req.reservation; res != nil {
		if cur, ok := w.pending[req.delivery.Receipt]; ok && cur == res {
			delete(w.pending, req.delivery.Receipt)
		}
		res.stored = stored
		res.err = err
		close(res.done)
	}
	if req.result != nil {
		req.result <- appendResult{stored: stored, err: err}
	}
}

func (w *WAL) flushLoop() {
	defer close(w.flusherDone)
	for {
		select {
		case <-w.stopCh:
			w.flush(w.drainAll())
			return
		case first := <-w.appendCh:
			if hook := w.afterReceiveHook.Load(); hook != nil {
				(*hook)()
			}
			w.flush(w.collect(first))
		}
	}
}

func (w *WAL) collect(first *appendRequest) []*appendRequest {
	batch := []*appendRequest{first}
	size := frameSize(first)
	for size < batchBytes {
		select {
		case req := <-w.appendCh:
			batch = append(batch, req)
			size += frameSize(req)
		default:
			return batch
		}
	}
	return batch
}

func (w *WAL) drainAll() []*appendRequest {
	var out []*appendRequest
	for {
		select {
		case req := <-w.appendCh:
			out = append(out, req)
		default:
			return out
		}
	}
}

func frameSize(req *appendRequest) int {
	if req.sync {
		return 0
	}
	return len(req.delivery.Raw.Payload) + 64
}

// appendFrame 按记录格式追加一帧：magic(4) version(2) flags(2) length(4) crc32c(4) payload。
func appendFrame(buf *bytes.Buffer, payload []byte) {
	var header [headerSize]byte
	binary.BigEndian.PutUint32(header[0:4], magic)
	binary.BigEndian.PutUint16(header[4:6], version)
	binary.BigEndian.PutUint32(header[8:12], uint32(len(payload)))
	binary.BigEndian.PutUint32(header[12:16], crc32.Checksum(payload, castagnoli))
	buf.Write(header[:])
	buf.Write(payload)
}

func (w *WAL) flush(batch []*appendRequest) {
	var chunk []*appendRequest
	for _, req := range batch {
		if !req.sync {
			chunk = append(chunk, req)
			continue
		}
		w.flushChunk(chunk)
		chunk = nil
		req.result <- appendResult{}
	}
	w.flushChunk(chunk)
}

func (w *WAL) testFault(op string, off int64) error {
	if w.hook == nil {
		return nil
	}
	return w.hook(op, off)
}

func (w *WAL) flushChunk(reqs []*appendRequest) {
	if len(reqs) == 0 {
		return
	}
	w.mu.Lock()
	if w.failed != nil {
		err := w.failed
		for _, req := range reqs {
			w.completeRequestLocked(req, spool.Stored{}, err)
		}
		w.mu.Unlock()
		return
	}
	if w.closed {
		for _, req := range reqs {
			w.completeRequestLocked(req, spool.Stored{}, ErrClosed)
		}
		w.mu.Unlock()
		return
	}

	type pendingFrame struct {
		req    *appendRequest
		stored spool.Stored
		size   int64
	}
	type duplicateFrame struct {
		req    *appendRequest
		target *pendingFrame
	}
	var buf bytes.Buffer
	out := make([]*pendingFrame, 0, len(reqs))
	byReceipt := make(map[deliverywire.Receipt]*pendingFrame, len(reqs))
	var duplicates []duplicateFrame
	// #213：先在局部变量上分配 Seq，只有落盘成功后才提交 nextSeq；
	// 配额拒绝等可恢复错误不能留下 Seq 空洞，否则连续 commit 水位会永远卡住。
	next := w.nextSeq
	for _, req := range reqs {
		d := req.delivery
		if e, ok := w.byReceipt[d.Receipt]; ok {
			w.stats.Deduped++
			w.completeRequestLocked(req, spool.Stored{
				Receipt: e.delivery.Receipt,
				Seq:     e.delivery.Seq,
				Pos:     e.delivery.Pos,
			}, nil)
			continue
		}
		// #350：同一批次内相同 receipt 复用同一帧/Seq，避免后一个重复帧覆盖
		// byReceipt 让前一个 Seq 永远无法 Commit。
		if target, ok := byReceipt[d.Receipt]; ok {
			w.stats.Deduped++
			duplicates = append(duplicates, duplicateFrame{req: req, target: target})
			continue
		}
		// #231：入口时间用于历史回放窗口；旧调用方不设置时由 spool 填充。
		if d.ReceivedAt.IsZero() {
			d.ReceivedAt = w.now().UTC()
			req.delivery.ReceivedAt = d.ReceivedAt
		}
		seq := next + 1
		d.Seq = seq
		d.Pos = deliverywire.Pos(strconv.FormatUint(d.Seq, 10))
		payload, err := jsonx.Marshal(d)
		if err != nil {
			w.completeRequestLocked(req, spool.Stored{}, fmt.Errorf("wal: encode delivery: %w", err))
			continue
		}
		if len(payload) > maxRecord {
			w.completeRequestLocked(req, spool.Stored{}, ErrRecordTooLarge)
			continue
		}
		appendFrame(&buf, payload)
		next = seq
		frame := &pendingFrame{
			req: req,
			stored: spool.Stored{
				Receipt: d.Receipt,
				Seq:     d.Seq,
				Pos:     d.Pos,
			},
			size: int64(headerSize) + int64(len(payload)),
		}
		out = append(out, frame)
		byReceipt[d.Receipt] = frame
	}
	if buf.Len() == 0 {
		w.mu.Unlock()
		return
	}
	failAll := func(err error) {
		for _, p := range out {
			w.completeRequestLocked(p.req, spool.Stored{}, err)
		}
		for _, dup := range duplicates {
			w.completeRequestLocked(dup.req, spool.Stored{}, err)
		}
	}
	// #213：超过配额时先尝试回收已提交记录；未提交记录绝不丢弃。
	// 只有回收后确实能放行这一批时才重写，避免未提交积压很大时反复全量重写。
	// 若回收后仍放不下（消费端长期不 commit），返回错误形成背压。
	if w.maxBytes > 0 && w.logBytes+int64(buf.Len()) > w.maxBytes {
		if reclaimable, _ := w.reclaimableLocked(); reclaimable > 0 && w.logBytes-reclaimable+int64(buf.Len()) <= w.maxBytes {
			_ = w.compactLocked()
		}
		if w.failed != nil {
			err := w.failed
			failAll(err)
			w.mu.Unlock()
			return
		}
		if w.logBytes+int64(buf.Len()) > w.maxBytes {
			failAll(ErrQuotaExceeded)
			w.mu.Unlock()
			return
		}
	}
	if err := w.testFault("append.write", w.logBytes); err != nil {
		w.failed = fmt.Errorf("wal: write: %w", err)
		failAll(w.failed)
		w.mu.Unlock()
		return
	}
	if err := writeAll(w.file, buf.Bytes()); err != nil {
		w.failed = fmt.Errorf("wal: write: %w", err)
		failAll(w.failed)
		w.mu.Unlock()
		return
	}
	if err := w.testFault("append.sync", w.logBytes+int64(buf.Len())); err != nil {
		w.failed = fmt.Errorf("wal: sync: %w", err)
		failAll(w.failed)
		w.mu.Unlock()
		return
	}
	if err := w.file.Sync(); err != nil {
		w.failed = fmt.Errorf("wal: sync: %w", err)
		failAll(w.failed)
		w.mu.Unlock()
		return
	}
	for _, p := range out {
		e := &entry{delivery: cloneDelivery(p.req.delivery), size: p.size}
		e.delivery.Seq = p.stored.Seq
		e.delivery.Pos = p.stored.Pos
		w.entries = append(w.entries, e)
		w.byReceipt[e.delivery.Receipt] = e
		w.stats.Appended++
	}
	for _, p := range out {
		w.completeRequestLocked(p.req, p.stored, nil)
	}
	for _, dup := range duplicates {
		w.completeRequestLocked(dup.req, dup.target.stored, nil)
	}
	w.nextSeq = next
	w.logBytes += int64(buf.Len())
	w.mu.Unlock()
}

// compactIfNeededLocked 在达到回收阈值时压缩日志。调用者必须持有 w.mu。
//
// 回收条件（#213/#261）：
//   - 可回收字节数（已提交记录，包含乱序提交）达到 compactBytes；
//   - 且可回收字节数不少于存活字节数，保证重写成本摊还 O(1)。
//
// 配额不足由 flushChunk 在追加时按需回收，避免在未提交积压很大时
// 每次提交都全量重写。
func (w *WAL) compactIfNeededLocked() error {
	reclaimable, _ := w.reclaimableLocked()
	if reclaimable == 0 || reclaimable < w.compactBytes {
		return nil
	}
	live := max(w.logBytes-reclaimable, 0)
	if reclaimable < live {
		return nil
	}
	return w.compactLocked()
}

// reclaimableLocked 返回已提交记录的字节数与条数。
//
// #261：乱序提交的 done 记录同样可回收，因此不再在水位处提前结束；
// 一个未提交的早期记录不会钉住后面已提交的尾部。
func (w *WAL) reclaimableLocked() (bytes int64, count int) {
	for _, e := range w.entries {
		if e.committed || w.done[e.delivery.Seq] {
			bytes += e.size
			count++
		}
	}
	return bytes, count
}

// compactLocked 把未提交记录重写到 wal.log.tmp 后原子换入，回收所有已提交记录。
//
// 崩溃安全（#213）：
//  1. 先完整写 tmp 并 fsync；
//  2. 关闭旧句柄，wal.log → wal.log.bak；
//  3. wal.log.tmp → wal.log，再 syncDir；
//  4. 重新打开 wal.log 并清理 bak。
//
// 任一步崩溃，Open 都能从 wal.log 或 bak 恢复，未提交记录不会丢失；
// commit.json 的 Seq/Next/Done 已在水位推进时先行持久化。
//
// #261：回收后所有 done 标记对应的记录都已从日志移除，因此清空 done 并重写
// commit.json；崩溃在两步之间只会留下指向已回收 Seq 的 stale Done，重开时安全忽略。
func (w *WAL) compactLocked() error {
	if w.file == nil {
		if w.failed != nil {
			return w.failed
		}
		return ErrClosed
	}
	// 1. 只序列化未提交记录，Seq/Pos 保持不变。
	// #231：先把即将被回收的已提交记录（含乱序 commit 的 done Seq）追加到
	// 按天归档；归档失败则中止压缩，保留 wal.log 中的记录，宁可暂时不回收
	// 也不能丢历史。
	var reclaimed []*entry
	for _, e := range w.entries {
		if e.committed || w.done[e.delivery.Seq] {
			reclaimed = append(reclaimed, e)
		}
	}
	if err := w.testFault("compact.archive", 0); err != nil {
		return err
	}
	if err := w.archiveLocked(reclaimed); err != nil {
		return err
	}
	var buf bytes.Buffer
	tail := make([]*entry, 0, len(w.entries))
	for _, e := range w.entries {
		if e.committed || w.done[e.delivery.Seq] {
			continue
		}
		payload, err := jsonx.Marshal(e.delivery)
		if err != nil {
			return fmt.Errorf("wal: compact encode: %w", err)
		}
		if len(payload) > maxRecord {
			return fmt.Errorf("%w: compact record %d", ErrRecordTooLarge, e.delivery.Seq)
		}
		appendFrame(&buf, payload)
		tail = append(tail, &entry{
			delivery: e.delivery,
			size:     int64(headerSize) + int64(len(payload)),
		})
	}
	tmpPath := w.logPath + ".tmp"
	bakPath := w.logPath + ".bak"
	if err := w.testFault("compact.tmp", 0); err != nil {
		return fmt.Errorf("wal: write temp: %w", err)
	}
	if err := writeFileSync(tmpPath, buf.Bytes()); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	// 2. Windows 不允许 rename 仍打开的日志文件，先关闭旧句柄。
	if err := w.file.Close(); err != nil {
		w.file = nil
		w.failed = fmt.Errorf("wal: compact close: %w", err)
		return w.failed
	}
	w.file = nil
	_ = os.Remove(bakPath)
	if err := w.testFault("compact.rename_old", 0); err != nil {
		return w.recoverAfterCompact(fmt.Errorf("wal: compact rename old: %w", err))
	}
	if err := os.Rename(w.logPath, bakPath); err != nil {
		return w.recoverAfterCompact(fmt.Errorf("wal: compact rename old: %w", err))
	}
	if err := w.testFault("compact.rename_new", 0); err != nil {
		_ = os.Rename(bakPath, w.logPath)
		return w.recoverAfterCompact(fmt.Errorf("wal: compact swap: %w", err))
	}
	if err := os.Rename(tmpPath, w.logPath); err != nil {
		// 回滚到旧日志；tmp 只是未提交记录的副本，可安全丢弃。
		_ = os.Rename(bakPath, w.logPath)
		return w.recoverAfterCompact(fmt.Errorf("wal: compact swap: %w", err))
	}
	syncDir(w.dir)
	f, err := os.OpenFile(w.logPath, os.O_RDWR, 0o600)
	if err != nil {
		// 新日志打不开时回滚到 bak，保证未提交记录仍可加载。
		_ = os.Rename(bakPath, w.logPath)
		return w.recoverAfterCompact(fmt.Errorf("wal: compact reopen: %w", err))
	}
	// 3. 新文件就是完整尾部，从末尾继续追加。
	if _, err := f.Seek(0, io.SeekEnd); err != nil {
		_ = f.Close()
		_ = os.Rename(bakPath, w.logPath)
		return w.recoverAfterCompact(fmt.Errorf("wal: compact seek: %w", err))
	}
	w.file = f
	w.logBytes = int64(buf.Len())
	w.entries = tail
	w.byReceipt = make(map[deliverywire.Receipt]*entry, len(tail))
	for _, e := range tail {
		w.byReceipt[e.delivery.Receipt] = e
	}
	// 已提交记录已移出内存；累计计数 stats.Committed 不回退（#261）。
	w.done = make(map[uint64]bool)
	// 持久化裁剪后的 Done；失败不影响日志正确性，后续 Commit 会重试。
	_ = w.writeCommit(w.committedSeq, w.stats.Committed, 0)
	_ = os.Remove(bakPath)
	// #231：压缩成功后按保留窗口清理旧归档（尽力而为）。
	_ = w.pruneHistoryLocked()
	return nil
}

// recoverAfterCompact 在压缩换入失败后重新打开仍然存在的 wal.log，
// 使 WAL 继续可用；只有连旧日志都打不开时才标记为不可用。
func (w *WAL) recoverAfterCompact(cause error) error {
	f, err := os.OpenFile(w.logPath, os.O_RDWR, 0o600)
	if err != nil {
		w.failed = fmt.Errorf("wal: reopen after compact: %w (cause: %v)", err, cause)
		return w.failed
	}
	if _, err := f.Seek(0, io.SeekEnd); err != nil {
		_ = f.Close()
		w.failed = fmt.Errorf("wal: seek after compact: %w (cause: %v)", err, cause)
		return w.failed
	}
	w.file = f
	if info, statErr := f.Stat(); statErr == nil {
		w.logBytes = info.Size()
	}
	return cause
}

// Read 返回 Pos 大于 from 的记录。
//
// #213：已提交且被压缩回收的记录不再返回；未提交记录及其顺序保持不变。
func (w *WAL) Read(ctx context.Context, from deliverywire.Pos) ([]deliverywire.Delivery, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	after, err := parsePos(from)
	if err != nil {
		return nil, err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	out := make([]deliverywire.Delivery, 0, len(w.entries))
	for _, e := range w.entries {
		if e.delivery.Seq > after {
			out = append(out, cloneDelivery(e.delivery))
		}
	}
	return out, nil
}

// Commit 持久化处理水位；只前进，不后退。
//
// #261：乱序提交立即写入 commit.json 的 done 列表，而不是只留在内存里；
// 这样重启后既不会重放已提交记录，也可以安全回收它们。
func (w *WAL) Commit(ctx context.Context, receipt deliverywire.Receipt) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return ErrClosed
	}
	e, ok := w.byReceipt[receipt]
	if !ok {
		return fmt.Errorf("%w: %s", ErrNotFound, receipt)
	}
	seq := e.delivery.Seq
	if e.committed || w.done[seq] {
		return nil
	}
	// 预演连续水位：把本次提交视为已完成，推进到第一个未提交的 Seq 为止。
	next := w.committedSeq
	for {
		candidate := next + 1
		if candidate == seq || w.done[candidate] {
			next = candidate
			continue
		}
		break
	}
	committed := w.stats.Committed + 1
	if err := w.writeCommit(next, committed, seq); err != nil {
		return err
	}
	w.stats.Committed = committed
	w.done[seq] = true
	if next > w.committedSeq {
		w.committedSeq = next
		for doneSeq := range w.done {
			if doneSeq <= w.committedSeq {
				delete(w.done, doneSeq)
			}
		}
		for _, entry := range w.entries {
			if entry.delivery.Seq <= w.committedSeq && !entry.committed {
				entry.committed = true
			}
		}
	}
	// #213/#261：水位推进后按阈值回收已提交记录（包括乱序提交），防止
	// entries/byReceipt/wal.log 无界增长。压缩失败不影响已持久化的水位，下次提交会重试。
	_ = w.compactIfNeededLocked()
	return nil
}

// Replay 返回未 commit 的记录。
//
// #213：已提交记录可能已被压缩回收，因此内存中保留的只有未提交记录和
// 乱序提交但尚未越过连续水位的记录；返回值与回收前一致。
func (w *WAL) Replay(ctx context.Context) (<-chan deliverywire.Delivery, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	w.mu.Lock()
	pending := make([]deliverywire.Delivery, 0, len(w.entries))
	for _, e := range w.entries {
		if !e.committed && !w.done[e.delivery.Seq] {
			pending = append(pending, cloneDelivery(e.delivery))
		}
	}
	w.mu.Unlock()
	ch := make(chan deliverywire.Delivery, len(pending))
	go func() {
		defer close(ch)
		for _, d := range pending {
			select {
			case <-ctx.Done():
				return
			case ch <- d:
			}
		}
	}()
	return ch, nil
}

// Stats 返回计数。
func (w *WAL) Stats() spool.Stats {
	w.mu.Lock()
	defer w.mu.Unlock()
	s := w.stats
	// 逐条统计，避免压缩回收后 len(entries)-committed-len(done) 下溢。
	var pending uint64
	for _, e := range w.entries {
		if !e.committed && !w.done[e.delivery.Seq] {
			pending++
		}
	}
	s.Pending = pending
	return s
}

// Sync 等待此前入队的记录全部落盘。
func (w *WAL) Sync() error {
	w.life.RLock()
	defer w.life.RUnlock()
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return ErrClosed
	}
	if w.failed != nil {
		err := w.failed
		w.mu.Unlock()
		return err
	}
	w.mu.Unlock()

	req := &appendRequest{sync: true, result: make(chan appendResult, 1)}
	select {
	case w.appendCh <- req:
	case <-w.stopCh:
		return ErrClosed
	}
	return (<-req.result).err
}

// Close 刷盘、停止组提交并关闭文件；重复调用安全。
func (w *WAL) Close() error {
	w.life.Lock()
	defer w.life.Unlock()
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return nil
	}
	w.closed = true
	w.mu.Unlock()

	close(w.stopCh)
	<-w.flusherDone

	w.mu.Lock()
	defer w.mu.Unlock()
	if w.file == nil {
		// 压缩过程中不可恢复的失败可能已经关闭并放弃文件句柄（#213）。
		return w.failed
	}
	if err := w.file.Sync(); err != nil {
		_ = w.file.Close()
		return err
	}
	return w.file.Close()
}

func (w *WAL) writeCommit(seq uint64, committed uint64, extra uint64) error {
	// #213：同时持久化 Next，压缩把日志清空后仍能恢复单调 Seq。
	// #261：Done 保存水位之上的乱序提交（包含本次 extra），Committed 保存累计计数。
	done := make([]uint64, 0, len(w.done)+1)
	for doneSeq := range w.done {
		if doneSeq > seq {
			done = append(done, doneSeq)
		}
	}
	if extra > seq {
		done = append(done, extra)
	}
	slices.Sort(done)
	data, err := jsonx.Marshal(commitState{Seq: seq, Next: w.nextSeq, Done: done, Committed: committed})
	if err != nil {
		return fmt.Errorf("wal: encode commit: %w", err)
	}
	tmp := w.commitPath + ".tmp"
	if err := w.testFault("commit.open", 0); err != nil {
		return fmt.Errorf("wal: open commit tmp: %w", err)
	}
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("wal: open commit tmp: %w", err)
	}
	if err := w.testFault("commit.write", 0); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return fmt.Errorf("wal: write commit: %w", err)
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return fmt.Errorf("wal: write commit: %w", err)
	}
	if err := w.testFault("commit.sync", 0); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return fmt.Errorf("wal: sync commit: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("wal: sync commit: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("wal: close commit: %w", err)
	}
	if err := w.testFault("commit.rename", 0); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("wal: rename commit: %w", err)
	}
	if err := os.Rename(tmp, w.commitPath); err != nil {
		return fmt.Errorf("wal: rename commit: %w", err)
	}
	syncDir(w.dir)
	return nil
}

func parsePos(p deliverywire.Pos) (uint64, error) {
	if p == "" {
		return 0, nil
	}
	v, err := strconv.ParseUint(string(p), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("wal: invalid pos %q: %w", p, err)
	}
	return v, nil
}

func writeAll(f *os.File, data []byte) error {
	for len(data) > 0 {
		n, err := f.Write(data)
		if err != nil {
			return err
		}
		data = data[n:]
	}
	return nil
}

// writeFileSync 创建并 fsync 一个文件，供压缩临时文件使用（#213）。
func writeFileSync(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("wal: open temp: %w", err)
	}
	if err := writeAll(f, data); err != nil {
		_ = f.Close()
		return fmt.Errorf("wal: write temp: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("wal: sync temp: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("wal: close temp: %w", err)
	}
	return nil
}

func syncDir(dir string) {
	d, err := os.Open(dir)
	if err != nil {
		return
	}
	_ = d.Sync()
	_ = d.Close()
}

func cloneDelivery(d deliverywire.Delivery) deliverywire.Delivery {
	c := d
	c.Raw.Payload = append([]byte(nil), d.Raw.Payload...)
	if d.Raw.Headers != nil {
		c.Raw.Headers = make(map[string]string, len(d.Raw.Headers))
		maps.Copy(c.Raw.Headers, d.Raw.Headers)
	}
	if d.Cursor != nil {
		cursor := *d.Cursor
		c.Cursor = &cursor
	}
	return c
}
