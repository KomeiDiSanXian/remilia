// Package filelease 实现单机多进程的租约：以独占文件锁判定 owner。
//
// 语义：锁由操作系统维护，进程崩溃/退出时自动释放；epoch 持久化在旁路文件，
// 每次接管单调 +1，供 fencing 使用。TTL 只用于观测和 lease 记录，锁本身不会
// 因超时自动释放。锁文件永远不删除，避免删除后重建导致的 inode 双 owner。
// .meta 的写入与删除都必须在持有 OS 锁期间完成，避免解锁后误删接任者 meta（#889）。
package filelease

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gofrs/flock"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/lease"
)

// Config 是本地文件租约配置。
type Config struct {
	// Dir 保存锁与 epoch 文件；必须位于所有 owner 都能访问的本地路径。
	Dir string
	// Owner 是当前进程的节点标识。
	Owner string
	// PollInterval 是 Watch 的轮询间隔，默认 1s。
	PollInterval time.Duration
}

// Assigner 是本地文件租约实现。
type Assigner struct {
	cfg Config
	// now 是观测用过期时间的时钟；生产固定为 time.Now，测试可注入假时钟（#397）。
	now func() time.Time

	mu     sync.Mutex
	held   map[string]*heldLease
	closed bool

	// afterUnlock 是测试钩子：在 Unlock 之后、Close 及任何 meta 删除之前调用，
	// 用于确定性验证解锁窗口内新 owner 写 meta 的竞态（生产路径为 nil，#889）。
	afterUnlock func(key string)
}

type heldLease struct {
	lease lease.Lease
	lock  *flock.Flock
}

// Open 创建本地文件租约目录。
func Open(cfg Config) (*Assigner, error) {
	return openWithClock(cfg, time.Now)
}

// openWithClock 是内部时钟注入入口；now 为 nil 时回退 time.Now（#397）。
func openWithClock(cfg Config, now func() time.Time) (*Assigner, error) {
	if cfg.Dir == "" {
		return nil, errors.New("filelease: dir is required")
	}
	if cfg.Owner == "" {
		return nil, errors.New("filelease: owner is required")
	}
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = time.Second
	}
	if now == nil {
		now = time.Now
	}
	if err := os.MkdirAll(cfg.Dir, 0o755); err != nil {
		return nil, fmt.Errorf("filelease: mkdir: %w", err)
	}
	return &Assigner{cfg: cfg, now: now, held: make(map[string]*heldLease)}, nil
}

// Acquire 尝试锁住 key；已被其他进程持有返回 lease.ErrHeld。
func (a *Assigner) Acquire(ctx context.Context, key string, ttl time.Duration) (lease.Lease, error) {
	if key == "" {
		return lease.Lease{}, errors.New("filelease: empty key")
	}
	if ttl <= 0 {
		return lease.Lease{}, errors.New("filelease: ttl must be positive")
	}
	if err := ctx.Err(); err != nil {
		return lease.Lease{}, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return lease.Lease{}, ErrClosed
	}
	if _, ok := a.held[key]; ok {
		return lease.Lease{}, lease.ErrHeld
	}
	id := hashKey(key)
	fl := flock.New(filepath.Join(a.cfg.Dir, id+".lock"))
	ok, err := fl.TryLock()
	if err != nil {
		_ = fl.Close()
		return lease.Lease{}, fmt.Errorf("filelease: lock: %w", err)
	}
	if !ok {
		_ = fl.Close()
		return lease.Lease{}, lease.ErrHeld
	}
	epoch, err := a.nextEpoch(id)
	if err != nil {
		_ = fl.Unlock()
		_ = fl.Close()
		return lease.Lease{}, err
	}
	l := lease.Lease{
		Key:     key,
		Owner:   a.cfg.Owner,
		Epoch:   epoch,
		Expires: a.now().Add(ttl),
	}
	if err := a.writeMeta(id, l); err != nil {
		_ = fl.Unlock()
		_ = fl.Close()
		return lease.Lease{}, err
	}
	a.held[key] = &heldLease{lease: l, lock: fl}
	return l, nil
}

// Renew 校验 owner/epoch 并刷新观测用过期时间。
func (a *Assigner) Renew(ctx context.Context, l lease.Lease) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	h, ok := a.held[l.Key]
	if !ok {
		return lease.ErrStale
	}
	if h.lease.Owner != l.Owner || h.lease.Epoch != l.Epoch {
		return lease.ErrStale
	}
	if !h.lock.Locked() {
		return lease.ErrStale
	}
	updated := h.lease
	if l.Expires.After(updated.Expires) {
		updated.Expires = l.Expires
	}
	// 先持久化再更新内存状态：写盘失败时不能留下“内存已延长期限但磁盘未写”
	// 的分叉（#397）。
	if err := a.writeMeta(hashKey(l.Key), updated); err != nil {
		return err
	}
	h.lease = updated
	return nil
}

// Release 释放锁并让 epoch 保留在磁盘上。
func (a *Assigner) Release(ctx context.Context, l lease.Lease) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	h, ok := a.held[l.Key]
	if !ok {
		return lease.ErrStale
	}
	if h.lease.Owner != l.Owner || h.lease.Epoch != l.Epoch {
		return lease.ErrStale
	}
	// 锁已丢失（例如文件锁被外部释放/替换）时，旧持有者不能再释放或删除
	// 可能属于新 owner 的 meta 文件（#397）。
	if !h.lock.Locked() {
		return lease.ErrStale
	}
	delete(a.held, l.Key)
	// #889：meta 必须在仍持锁时删除；解锁后新 owner 可能立即获得锁并写入
	// 自己的 meta，若在此之后删除会误删新 owner 的元数据。
	_ = removeMeta(a.cfg.Dir, hashKey(l.Key))
	// 解锁与钩子是不可分割的单一操作（#889）：钩子必须在 Unlock 后立即执行，
	// 使任何位于解锁调用点之后的延迟清理/删除都发生在钩子之后并能被测试捕获。
	unlockErr := a.unlockAndNotify(h, l.Key)
	closeErr := h.lock.Close()
	if unlockErr != nil {
		return fmt.Errorf("filelease: unlock: %w", unlockErr)
	}
	if closeErr != nil {
		return fmt.Errorf("filelease: close lock: %w", closeErr)
	}
	return nil
}

// unlockAndNotify 原子地执行解锁并立即调用 afterUnlock 测试钩子（#889）。
// Release/Close 不得在调用点直接调用 h.lock.Unlock：把解锁与钩子封装成单一
// 调用后，任何插在解锁调用点之后的延迟 meta 删除都会晚于钩子执行，从而被
// 解锁窗口 handoff 测试捕获。
func (a *Assigner) unlockAndNotify(h *heldLease, key string) error {
	err := h.lock.Unlock()
	if hook := a.afterUnlock; hook != nil {
		hook(key)
	}
	return err
}

// Watch 轮询 meta 文件，报告 owner/epoch 变化。
func (a *Assigner) Watch(ctx context.Context) (<-chan lease.Assignment, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ch := make(chan lease.Assignment, 16)
	go func() {
		defer close(ch)
		ticker := time.NewTicker(a.cfg.PollInterval)
		defer ticker.Stop()
		last := make(map[string]string)
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				current := make(map[string]string)
				entries, err := os.ReadDir(a.cfg.Dir)
				if err != nil {
					continue
				}
				for _, entry := range entries {
					if entry.IsDir() || filepath.Ext(entry.Name()) != ".meta" {
						continue
					}
					raw, err := os.ReadFile(filepath.Join(a.cfg.Dir, entry.Name()))
					if err != nil {
						continue
					}
					var l lease.Lease
					if err := jsonx.Unmarshal(raw, &l); err != nil {
						continue
					}
					value := fmt.Sprintf("%s|%d", l.Owner, l.Epoch)
					current[l.Key] = value
					if last[l.Key] == value {
						continue
					}
					select {
					case ch <- lease.Assignment{Key: l.Key, Owner: l.Owner, Epoch: l.Epoch}:
					default:
					}
				}
				last = current
			}
		}
	}()
	return ch, nil
}

// Close 释放所有持有的锁。
func (a *Assigner) Close() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return nil
	}
	a.closed = true
	var errs []error
	for key, h := range a.held {
		locked := h.lock.Locked()
		// 锁已丢失时 meta 可能属于接任者，不能误删（#397）；仍持锁时必须
		// 先删除自己的 meta 再解锁，避免解锁后接任者写入的新 meta 被旧
		// owner 的延迟删除覆盖（#889）。
		if locked {
			_ = removeMeta(a.cfg.Dir, hashKey(key))
		}
		unlockErr := a.unlockAndNotify(h, key)
		if unlockErr != nil {
			errs = append(errs, fmt.Errorf("filelease: unlock %s: %w", key, unlockErr))
		}
		if err := h.lock.Close(); err != nil {
			errs = append(errs, fmt.Errorf("filelease: close lock %s: %w", key, err))
		}
		delete(a.held, key)
	}
	return errors.Join(errs...)
}

func (a *Assigner) nextEpoch(id string) (uint64, error) {
	path := filepath.Join(a.cfg.Dir, id+".epoch")
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		raw = []byte("0")
	} else if err != nil {
		return 0, fmt.Errorf("filelease: read epoch: %w", err)
	}
	epoch, err := strconv.ParseUint(strings.TrimSpace(string(raw)), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("filelease: invalid epoch %q: %w", string(raw), err)
	}
	epoch++
	if err := writeAtomic(path, []byte(strconv.FormatUint(epoch, 10))); err != nil {
		return 0, fmt.Errorf("filelease: write epoch: %w", err)
	}
	return epoch, nil
}

func (a *Assigner) writeMeta(id string, l lease.Lease) error {
	raw, err := jsonx.Marshal(l)
	if err != nil {
		return fmt.Errorf("filelease: encode meta: %w", err)
	}
	return writeAtomic(filepath.Join(a.cfg.Dir, id+".meta"), raw)
}

func removeMeta(dir, id string) error {
	err := os.Remove(filepath.Join(dir, id+".meta"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func writeAtomic(path string, data []byte) error {
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := replaceFile(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// replaceFile 原子替换目标文件；Windows 上 Watcher 轮询读取目标文件时
// os.Rename 可能短暂返回 Access is denied（共享冲突），这里做有界重试（#491）。
func replaceFile(tmp, dst string) error {
	return replaceFileWithRename(tmp, dst, os.Rename, 2*time.Millisecond)
}

func replaceFileWithRename(tmp, dst string, rename func(string, string) error, delay time.Duration) error {
	const attempts = 10
	err := rename(tmp, dst)
	if err == nil {
		return nil
	}
	if runtime.GOOS != "windows" && !errors.Is(err, os.ErrPermission) {
		return err
	}
	for range attempts {
		if delay > 0 {
			time.Sleep(delay)
		} else {
			runtime.Gosched()
		}
		if err = rename(tmp, dst); err == nil {
			return nil
		}
	}
	return err
}

func hashKey(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:16])
}

var (
	// ErrClosed 表示租约已关闭。
	ErrClosed = errors.New("filelease: closed")
)
