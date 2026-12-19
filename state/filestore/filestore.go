// Package filestore 是 v2 的持久化 state.Store 实现。
//
// 每个 namespace 一个 JSON 快照文件（临时文件 + fsync + rename），进程内串行写入。
// 适用单节点/单 owner 场景：同一个 state 目录只能由一个进程持有
// （HA 下由账号 lease 保证），不支持跨进程并发写。
//
// 大 namespace 注意（修复 #181）：每次 Put 都会序列化并重写整个 namespace 文件，
// 写入成本随 key 数量线性增长（10 key 约 0.8ms，1000 key 约 1.7ms）。ACL/权限/
// 欢迎词等大状态应使用 state/sqlitestore（单行更新）或 state/redisstore；
// 必须继续使用 file 时，可用 Config.MaxEntries 给单个 namespace 设置硬上限，
// 超限 Put 返回 ErrNamespaceFull。
package filestore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

// Config 是 Store 配置。
type Config struct {
	// Dir 是状态目录；必须与 v1 的 data/ 分开。
	Dir string
	// Sync 为 true 时每次写入都 fsync 文件与目录（默认 true）。
	Sync *bool
	// MaxEntries 限制单个 namespace 的条目数；0 表示不限制（默认）。
	// filestore 每次写入都重写整个 namespace 文件，超过几十/几百个 key 后
	// 写放大明显（修复 #181）；大 namespace 应改用 sqlitestore 或 redisstore。
	MaxEntries int
}

// listSweepLimit 限制单次 List 顺带清理的过期条目数，与 memory/sqlitestore 一致。
const listSweepLimit = 128

// ErrNamespaceFull 表示 namespace 达到 Config.MaxEntries 上限（修复 #181）。
var ErrNamespaceFull = errors.New("filestore: namespace entry limit reached")

// Store 是文件后端的状态存储。
type Store struct {
	dir        string
	sync       bool
	maxEntries int

	mu         sync.Mutex
	namespaces map[string]*namespace
	// now 用于 TTL 计算；生产固定为 time.Now，测试可在包内注入确定性时钟。
	now func() time.Time
	// hook 是测试故障/崩溃注入点；生产为 nil。
	hook func(op string) error
	// replaceHook/replaceRename 是 ReplaceScope 的测试故障注入点；生产为 nil。
	replaceHook   func(op string) error
	replaceRename func(oldPath, newPath string) error
}

type namespace struct {
	name    string
	path    string
	entries map[string]entry
	dirty   bool
}

type entry struct {
	Value     []byte     `json:"value"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
}

type fileData struct {
	Namespace string           `json:"namespace"`
	Entries   map[string]entry `json:"entries"`
}

// Open 打开/创建状态目录。
func Open(cfg Config) (*Store, error) {
	if cfg.Dir == "" {
		return nil, errors.New("filestore: dir is required")
	}
	if cfg.MaxEntries < 0 {
		return nil, errors.New("filestore: MaxEntries must be >= 0")
	}
	// 崩溃可能发生在 ReplaceScope 的激活/清理窗口；必须在创建目标目录前
	// 按 journal 恢复到一致状态，避免空目录掩盖“旧目标应恢复”的状态。
	if err := recoverReplaceJournal(cfg.Dir); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(cfg.Dir, 0o700); err != nil {
		return nil, fmt.Errorf("filestore: mkdir: %w", err)
	}
	// 单 owner 语义下，上次崩溃留下的临时快照没有价值，打开时清理避免累积。
	if stale, err := filepath.Glob(filepath.Join(cfg.Dir, ".state-*.tmp")); err == nil {
		for _, path := range stale {
			_ = os.Remove(path)
		}
	}
	sync := true
	if cfg.Sync != nil {
		sync = *cfg.Sync
	}
	return &Store{
		dir:        cfg.Dir,
		sync:       sync,
		maxEntries: cfg.MaxEntries,
		namespaces: make(map[string]*namespace),
		now:        time.Now,
	}, nil
}

// Dir 返回状态目录。
func (s *Store) Dir() string { return s.dir }

func (s *Store) testFault(op string) error {
	if s.hook == nil {
		return nil
	}
	return s.hook(op)
}

// rollbackEntry 撤销一次未成功落盘的内存修改。
func rollbackEntry(n *namespace, key string, old entry, existed, oldDirty bool) {
	if existed {
		n.entries[key] = old
	} else {
		delete(n.entries, key)
	}
	n.dirty = oldDirty
}

// Get 实现 state.Store。
func (s *Store) Get(ctx context.Context, ns, key string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := state.ValidateKey(ns, key); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	n, err := s.namespace(ns)
	if err != nil {
		return nil, err
	}
	e, ok := n.entries[key]
	if !ok {
		return nil, state.ErrNotFound
	}
	if expired(e, s.now()) {
		oldDirty := n.dirty
		delete(n.entries, key)
		n.dirty = true
		if err := s.save(n); err != nil {
			n.entries[key] = e
			n.dirty = oldDirty
			return nil, err
		}
		return nil, state.ErrNotFound
	}
	return state.CloneValue(e.Value), nil
}

// Put 实现 state.Store。
func (s *Store) Put(ctx context.Context, ns, key string, value []byte, opts ...state.Opt) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := state.ValidateKey(ns, key); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	n, err := s.namespace(ns)
	if err != nil {
		return err
	}
	old, existed := n.entries[key]
	oldDirty := n.dirty
	now := s.now()
	swept, err := s.checkCapacity(n, ns, key, now)
	if err != nil {
		return err
	}
	if len(swept) > 0 {
		n.dirty = true
	}
	e := entry{Value: state.CloneValue(value)}
	if ttl := state.TTL(opts...); ttl > 0 {
		exp := now.Add(ttl).UTC()
		e.ExpiresAt = &exp
	}
	n.entries[key] = e
	n.dirty = true
	if err := s.save(n); err != nil {
		rollbackEntry(n, key, old, existed, oldDirty)
		maps.Copy(n.entries, swept)
		return err
	}
	return nil
}

// CAS 实现 state.Store；old 为 nil 表示期望 key 不存在。
func (s *Store) CAS(ctx context.Context, ns, key string, old, new []byte) (bool, error) {
	return s.cas(ctx, ns, key, old, new, 0)
}

// CASWithTTL 实现 state.TTLCAS：CAS 成功时用 ttl 刷新过期时间（修复 #279）。
// ttl <= 0 时保留当前 TTL，与 CAS 行为一致。
func (s *Store) CASWithTTL(ctx context.Context, ns, key string, old, new []byte, ttl time.Duration) (bool, error) {
	return s.cas(ctx, ns, key, old, new, ttl)
}

func (s *Store) cas(ctx context.Context, ns, key string, old, new []byte, ttl time.Duration) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if err := state.ValidateKey(ns, key); err != nil {
		return false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	n, err := s.namespace(ns)
	if err != nil {
		return false, err
	}
	cur, ok := n.entries[key]
	now := s.now()
	if expired(cur, now) {
		delete(n.entries, key)
		ok = false
	}
	if old == nil {
		if ok {
			return false, nil
		}
	} else if !ok || !bytes.Equal(cur.Value, old) {
		return false, nil
	}
	oldDirty := n.dirty
	swept, err := s.checkCapacity(n, ns, key, now)
	if err != nil {
		return false, err
	}
	if len(swept) > 0 {
		n.dirty = true
	}
	oldEntry, existed := n.entries[key]
	e := entry{Value: state.CloneValue(new)}
	if ok {
		e.ExpiresAt = cur.ExpiresAt
	}
	if ttl > 0 {
		exp := now.Add(ttl).UTC()
		e.ExpiresAt = &exp
	}
	n.entries[key] = e
	n.dirty = true
	if err := s.save(n); err != nil {
		rollbackEntry(n, key, oldEntry, existed, oldDirty)
		maps.Copy(n.entries, swept)
		return false, err
	}
	return true, nil
}

// Delete 实现 state.Store。
func (s *Store) Delete(ctx context.Context, ns, key string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := state.ValidateKey(ns, key); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	n, err := s.namespace(ns)
	if err != nil {
		return err
	}
	if _, ok := n.entries[key]; !ok {
		return nil
	}
	old, _ := n.entries[key]
	oldDirty := n.dirty
	delete(n.entries, key)
	n.dirty = true
	if err := s.save(n); err != nil {
		rollbackEntry(n, key, old, true, oldDirty)
		return err
	}
	return nil
}

// DeleteIf 实现 state.CondDelete：仅当当前值等于 old 时才删除（修复 #279）。
func (s *Store) DeleteIf(ctx context.Context, ns, key string, old []byte) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if err := state.ValidateKey(ns, key); err != nil {
		return false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	n, err := s.namespace(ns)
	if err != nil {
		return false, err
	}
	e, ok := n.entries[key]
	if !ok || expired(e, s.now()) || !bytes.Equal(e.Value, old) {
		return false, nil
	}
	oldDirty := n.dirty
	delete(n.entries, key)
	n.dirty = true
	if err := s.save(n); err != nil {
		rollbackEntry(n, key, e, true, oldDirty)
		return false, err
	}
	return true, nil
}

// List 实现 state.Store；结果按 key 升序。
func (s *Store) List(ctx context.Context, ns, prefix string, limit int) ([]state.KV, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := state.ValidateNamespace(ns); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	n, err := s.namespace(ns)
	if err != nil {
		return nil, err
	}
	now := s.now()
	removed := make(map[string]entry)
	for key, e := range n.entries {
		if !expired(e, now) {
			continue
		}
		if len(removed) < listSweepLimit {
			removed[key] = e
			delete(n.entries, key)
		}
	}
	if len(removed) > 0 {
		oldDirty := n.dirty
		n.dirty = true
		if err := s.save(n); err != nil {
			maps.Copy(n.entries, removed)
			n.dirty = oldDirty
			return nil, err
		}
	}
	keys := make([]string, 0, len(n.entries))
	for key, e := range n.entries {
		if expired(e, now) {
			// 达到清理上限时仍过滤过期项，不返回给调用方。
			continue
		}
		if strings.HasPrefix(key, prefix) {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	if limit > 0 && len(keys) > limit {
		keys = keys[:limit]
	}
	out := make([]state.KV, 0, len(keys))
	for _, key := range keys {
		out = append(out, state.KV{Key: key, Value: state.CloneValue(n.entries[key].Value)})
	}
	return out, nil
}

// checkCapacity 阻止 namespace 条目数超过 Config.MaxEntries（修复 #181）。
// 已存在的 key 仍允许更新，避免容量限制阻断正常的覆盖写；达到上限时先清理
// 过期条目再判断容量（#603），避免过期项占用配额误报 ErrNamespaceFull。
// 返回被清理的过期条目，调用方写入失败时需恢复它们以保持内存与磁盘一致。
func (s *Store) checkCapacity(n *namespace, ns, key string, now time.Time) (map[string]entry, error) {
	if s.maxEntries <= 0 {
		return nil, nil
	}
	if _, exists := n.entries[key]; exists {
		return nil, nil
	}
	if len(n.entries) < s.maxEntries {
		return nil, nil
	}
	var swept map[string]entry
	live := 0
	for k, e := range n.entries {
		if expired(e, now) {
			if swept == nil {
				swept = make(map[string]entry)
			}
			swept[k] = e
			delete(n.entries, k)
			continue
		}
		live++
	}
	if live >= s.maxEntries {
		// 拒绝写入时不改变内存/磁盘状态。
		maps.Copy(n.entries, swept)
		return nil, fmt.Errorf("%w: namespace %q has %d entries (filestore Config.MaxEntries=%d); use sqlitestore or redisstore for large state",
			ErrNamespaceFull, ns, live, s.maxEntries)
	}
	return swept, nil
}

// Namespaces 返回已经加载的 namespace 名称，用于诊断。
func (s *Store) Namespaces() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.namespaces))
	for name := range s.namespaces {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

func (s *Store) namespace(name string) (*namespace, error) {
	if name == "" {
		return nil, errors.New("filestore: namespace is required")
	}
	if n, ok := s.namespaces[name]; ok {
		return n, nil
	}
	sum := sha256.Sum256([]byte(name))
	path := filepath.Join(s.dir, hex.EncodeToString(sum[:16])+".json")
	n := &namespace{name: name, path: path, entries: make(map[string]entry)}
	raw, err := os.ReadFile(path)
	switch {
	case err == nil:
		var data fileData
		if err := jsonx.Unmarshal(raw, &data); err != nil {
			return nil, fmt.Errorf("filestore: decode %s: %w", path, err)
		}
		if data.Namespace != "" && data.Namespace != name {
			return nil, fmt.Errorf("filestore: namespace hash collision at %s", path)
		}
		maps.Copy(n.entries, data.Entries)
	case errors.Is(err, os.ErrNotExist):
	default:
		return nil, fmt.Errorf("filestore: read %s: %w", path, err)
	}
	s.namespaces[name] = n
	return n, nil
}

func (s *Store) save(n *namespace) error {
	if !n.dirty {
		return nil
	}
	if err := s.testFault("save.encode"); err != nil {
		return fmt.Errorf("filestore: encode: %w", err)
	}
	raw, err := jsonx.Marshal(fileData{Namespace: n.name, Entries: n.entries})
	if err != nil {
		return fmt.Errorf("filestore: encode: %w", err)
	}
	if err := writeFileAtomic(n.path, raw, s.sync, s.testFault); err != nil {
		return err
	}
	n.dirty = false
	return nil
}

func writeFileAtomic(path string, data []byte, sync bool, hook func(string) error) error {
	fault := func(op string) error {
		if hook == nil {
			return nil
		}
		return hook(op)
	}
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".state-*.tmp")
	if err != nil {
		return fmt.Errorf("filestore: temp: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}
	defer func() { _ = os.Remove(tmpName) }()
	if err := fault("save.write"); err != nil {
		cleanup()
		return fmt.Errorf("filestore: write: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		cleanup()
		return fmt.Errorf("filestore: write: %w", err)
	}
	if sync {
		if err := fault("save.sync"); err != nil {
			cleanup()
			return fmt.Errorf("filestore: fsync: %w", err)
		}
		if err := tmp.Sync(); err != nil {
			cleanup()
			return fmt.Errorf("filestore: fsync: %w", err)
		}
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("filestore: close: %w", err)
	}
	if err := fault("save.rename"); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("filestore: rename: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("filestore: rename: %w", err)
	}
	if sync {
		if d, err := os.Open(dir); err == nil {
			_ = d.Sync()
			_ = d.Close()
		}
	}
	return nil
}

func expired(e entry, now time.Time) bool {
	return e.ExpiresAt != nil && !e.ExpiresAt.After(now)
}
