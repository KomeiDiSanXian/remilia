// Package wal 提供单机 append-only 的入口 spool。
//
// 记录格式：
//
//	magic(4) version(2) flags(2) length(4) crc32c(4) payload(length)
//
// payload 是 transport.Delivery 的 JSON。Append 在返回前完成 fsync；
// Commit 通过一个小型 commit.json + rename 持久化已处理水位。
package wal

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"sync"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

const (
	magic      uint32 = 0x52324C47 // "R2LG"
	version    uint16 = 1
	headerSize        = 16
	maxRecord         = 32 << 20

	// 组提交：一批最多 1MiB，写完后一次 fsync。
	batchBytes     = 1 << 20
	appendQueueCap = 4096
)

var (
	// ErrClosed 表示 spool 已关闭。
	ErrClosed = errors.New("wal: closed")
	// ErrEmptyReceipt 表示 delivery 没有幂等键。
	ErrEmptyReceipt = errors.New("wal: empty receipt")
	// ErrCorrupt 表示记录损坏。
	ErrCorrupt = errors.New("wal: corrupt record")
	// ErrRecordTooLarge 表示单条记录超过上限。
	ErrRecordTooLarge = errors.New("wal: record too large")
	// ErrNotFound 表示 receipt 不存在。
	ErrNotFound = errors.New("wal: receipt not found")
)

var castagnoli = crc32.MakeTable(crc32.Castagnoli)

type entry struct {
	delivery  transport.Delivery
	committed bool
}

type appendResult struct {
	stored spool.Stored
	err    error
}

type appendRequest struct {
	delivery transport.Delivery
	sync     bool
	result   chan appendResult
}

// WAL 是单账号的本地 spool。
type WAL struct {
	mu sync.Mutex

	dir        string
	file       *os.File
	commitPath string

	entries      []*entry
	byReceipt    map[transport.Receipt]*entry
	nextSeq      uint64
	committedSeq uint64
	done         map[uint64]bool
	committed    uint64
	stats        spool.Stats
	closed       bool
	failed       error

	// life 保证 Close 等待所有 Append/Sync 完成后再停 flusher。
	life        sync.RWMutex
	appendCh    chan *appendRequest
	stopCh      chan struct{}
	flusherDone chan struct{}
}

type commitState struct {
	Seq uint64 `json:"seq"`
}

// Open 打开或创建目录下的 spool。
func Open(dir string) (*WAL, error) {
	if dir == "" {
		return nil, errors.New("wal: empty dir")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("wal: mkdir: %w", err)
	}
	path := filepath.Join(dir, "wal.log")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("wal: open: %w", err)
	}
	w := &WAL{
		dir:         dir,
		file:        f,
		commitPath:  filepath.Join(dir, "commit.json"),
		byReceipt:   make(map[transport.Receipt]*entry),
		done:        make(map[uint64]bool),
		stats:       spool.Stats{},
		appendCh:    make(chan *appendRequest, appendQueueCap),
		stopCh:      make(chan struct{}),
		flusherDone: make(chan struct{}),
	}
	if err := w.load(); err != nil {
		_ = f.Close()
		return nil, err
	}
	if err := w.loadCommit(); err != nil {
		_ = f.Close()
		return nil, err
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
			return fmt.Errorf("%w: unsupported version %d", ErrCorrupt, got)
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
		var d transport.Delivery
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
			d.Pos = transport.Pos(strconv.FormatUint(d.Seq, 10))
		}
		if _, exists := w.byReceipt[d.Receipt]; exists {
			// 崩溃重试可能留下重复记录；按 receipt 取第一条。
			continue
		}
		e := &entry{delivery: cloneDelivery(d)}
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
	if st.Seq > w.nextSeq {
		return fmt.Errorf("%w: commit seq %d > next seq %d", ErrCorrupt, st.Seq, w.nextSeq)
	}
	w.committedSeq = st.Seq
	for _, e := range w.entries {
		if e.delivery.Seq <= st.Seq {
			e.committed = true
			w.committed++
		}
	}
	w.stats.Committed = w.committed
	return nil
}

// Append 把 delivery 加入组提交；返回前该记录已 fsync。按 receipt 去重。
func (w *WAL) Append(ctx context.Context, d transport.Delivery) (spool.Stored, error) {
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
	w.mu.Unlock()

	req := &appendRequest{delivery: cloneDelivery(d), result: make(chan appendResult, 1)}
	select {
	case w.appendCh <- req:
	case <-w.stopCh:
		return spool.Stored{}, ErrClosed
	}
	select {
	case res := <-req.result:
		return res.stored, res.err
	case <-ctx.Done():
		// 记录可能已经落盘；按 receipt 去重可容忍重复投递。
		return spool.Stored{}, ctx.Err()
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

func (w *WAL) flushChunk(reqs []*appendRequest) {
	if len(reqs) == 0 {
		return
	}
	w.mu.Lock()
	if w.failed != nil {
		err := w.failed
		w.mu.Unlock()
		for _, req := range reqs {
			req.result <- appendResult{err: err}
		}
		return
	}
	if w.closed {
		w.mu.Unlock()
		for _, req := range reqs {
			req.result <- appendResult{err: ErrClosed}
		}
		return
	}

	type pending struct {
		req    *appendRequest
		stored spool.Stored
	}
	var buf bytes.Buffer
	out := make([]pending, 0, len(reqs))
	for _, req := range reqs {
		d := req.delivery
		if e, ok := w.byReceipt[d.Receipt]; ok {
			w.stats.Deduped++
			req.result <- appendResult{stored: spool.Stored{
				Receipt: e.delivery.Receipt,
				Seq:     e.delivery.Seq,
				Pos:     e.delivery.Pos,
			}}
			continue
		}
		d.Seq = w.nextSeq + 1
		d.Pos = transport.Pos(strconv.FormatUint(d.Seq, 10))
		payload, err := jsonx.Marshal(d)
		if err != nil {
			req.result <- appendResult{err: fmt.Errorf("wal: encode delivery: %w", err)}
			continue
		}
		if len(payload) > maxRecord {
			req.result <- appendResult{err: ErrRecordTooLarge}
			continue
		}
		var header [headerSize]byte
		binary.BigEndian.PutUint32(header[0:4], magic)
		binary.BigEndian.PutUint16(header[4:6], version)
		binary.BigEndian.PutUint32(header[8:12], uint32(len(payload)))
		binary.BigEndian.PutUint32(header[12:16], crc32.Checksum(payload, castagnoli))
		buf.Write(header[:])
		buf.Write(payload)
		w.nextSeq = d.Seq
		out = append(out, pending{
			req: req,
			stored: spool.Stored{
				Receipt: d.Receipt,
				Seq:     d.Seq,
				Pos:     d.Pos,
			},
		})
	}
	if buf.Len() == 0 {
		w.mu.Unlock()
		return
	}
	if err := writeAll(w.file, buf.Bytes()); err != nil {
		w.failed = fmt.Errorf("wal: write: %w", err)
		w.mu.Unlock()
		for _, p := range out {
			p.req.result <- appendResult{err: w.failed}
		}
		return
	}
	if err := w.file.Sync(); err != nil {
		w.failed = fmt.Errorf("wal: sync: %w", err)
		w.mu.Unlock()
		for _, p := range out {
			p.req.result <- appendResult{err: w.failed}
		}
		return
	}
	for _, p := range out {
		e := &entry{delivery: cloneDelivery(p.req.delivery)}
		e.delivery.Seq = p.stored.Seq
		e.delivery.Pos = p.stored.Pos
		w.entries = append(w.entries, e)
		w.byReceipt[e.delivery.Receipt] = e
		w.stats.Appended++
		p.req.result <- appendResult{stored: p.stored}
	}
	w.mu.Unlock()
}

// Read 返回 Pos 大于 from 的记录。
func (w *WAL) Read(ctx context.Context, from transport.Pos) ([]transport.Delivery, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	after, err := parsePos(from)
	if err != nil {
		return nil, err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	out := make([]transport.Delivery, 0, len(w.entries))
	for _, e := range w.entries {
		if e.delivery.Seq > after {
			out = append(out, cloneDelivery(e.delivery))
		}
	}
	return out, nil
}

// Commit 持久化处理水位；只前进，不后退。
func (w *WAL) Commit(ctx context.Context, receipt transport.Receipt) error {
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
	if e.delivery.Seq <= w.committedSeq || w.done[e.delivery.Seq] {
		return nil
	}
	// 乱序提交先进 done；只有连续水位前进时才写 commit.json。
	w.done[e.delivery.Seq] = true
	next := w.committedSeq
	for w.done[next+1] {
		next++
	}
	if next > w.committedSeq {
		if err := w.writeCommit(next); err != nil {
			delete(w.done, e.delivery.Seq)
			return err
		}
		w.committedSeq = next
		for seq := range w.done {
			if seq <= w.committedSeq {
				delete(w.done, seq)
			}
		}
		for _, entry := range w.entries {
			if entry.delivery.Seq <= w.committedSeq {
				entry.committed = true
			}
		}
	}
	w.committed = uint64(countCommitted(w.entries))
	w.stats.Committed = w.committed
	return nil
}

// Replay 返回未 commit 的记录。
func (w *WAL) Replay(ctx context.Context) (<-chan transport.Delivery, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	w.mu.Lock()
	pending := make([]transport.Delivery, 0, len(w.entries)-int(w.committed)-len(w.done))
	for _, e := range w.entries {
		if !e.committed && !w.done[e.delivery.Seq] {
			pending = append(pending, cloneDelivery(e.delivery))
		}
	}
	w.mu.Unlock()
	ch := make(chan transport.Delivery, len(pending))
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
	s.Pending = uint64(len(w.entries)) - w.committed - uint64(len(w.done))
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
	if err := w.file.Sync(); err != nil {
		_ = w.file.Close()
		return err
	}
	return w.file.Close()
}

func (w *WAL) writeCommit(seq uint64) error {
	data, err := jsonx.Marshal(commitState{Seq: seq})
	if err != nil {
		return fmt.Errorf("wal: encode commit: %w", err)
	}
	tmp := w.commitPath + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("wal: open commit tmp: %w", err)
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return fmt.Errorf("wal: write commit: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("wal: sync commit: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("wal: close commit: %w", err)
	}
	if err := os.Rename(tmp, w.commitPath); err != nil {
		return fmt.Errorf("wal: rename commit: %w", err)
	}
	syncDir(w.dir)
	return nil
}

func parsePos(p transport.Pos) (uint64, error) {
	if p == "" {
		return 0, nil
	}
	v, err := strconv.ParseUint(string(p), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("wal: invalid pos %q: %w", p, err)
	}
	return v, nil
}

func countCommitted(entries []*entry) int {
	n := 0
	for _, e := range entries {
		if e.committed {
			n++
		}
	}
	return n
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

func syncDir(dir string) {
	d, err := os.Open(dir)
	if err != nil {
		return
	}
	_ = d.Sync()
	_ = d.Close()
}

func cloneDelivery(d transport.Delivery) transport.Delivery {
	c := d
	c.Raw.Payload = append([]byte(nil), d.Raw.Payload...)
	if d.Raw.Headers != nil {
		c.Raw.Headers = make(map[string]string, len(d.Raw.Headers))
		for k, v := range d.Raw.Headers {
			c.Raw.Headers[k] = v
		}
	}
	if d.Cursor != nil {
		cursor := *d.Cursor
		c.Cursor = &cursor
	}
	return c
}
