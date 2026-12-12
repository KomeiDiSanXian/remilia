// Package filestore 是 v2 的持久化 state.Store 实现。
//
// 每个 namespace 一个 JSON 快照文件（临时文件 + fsync + rename），进程内串行写入。
// 适用单节点/单 owner 场景：同一个 state 目录只能由一个进程持有
// （HA 下由账号 lease 保证），不支持跨进程并发写。
package filestore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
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
}

// Store 是文件后端的状态存储。
type Store struct {
	dir  string
	sync bool

	mu         sync.Mutex
	namespaces map[string]*namespace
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
	if err := os.MkdirAll(cfg.Dir, 0o700); err != nil {
		return nil, fmt.Errorf("filestore: mkdir: %w", err)
	}
	sync := true
	if cfg.Sync != nil {
		sync = *cfg.Sync
	}
	return &Store{
		dir:        cfg.Dir,
		sync:       sync,
		namespaces: make(map[string]*namespace),
	}, nil
}

// Dir 返回状态目录。
func (s *Store) Dir() string { return s.dir }

// Get 实现 state.Store。
func (s *Store) Get(_ context.Context, ns, key string) ([]byte, error) {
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
	if expired(e, time.Now()) {
		delete(n.entries, key)
		n.dirty = true
		if err := s.save(n); err != nil {
			return nil, err
		}
		return nil, state.ErrNotFound
	}
	return append([]byte(nil), e.Value...), nil
}

// Put 实现 state.Store。
func (s *Store) Put(_ context.Context, ns, key string, value []byte, opts ...state.Opt) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	n, err := s.namespace(ns)
	if err != nil {
		return err
	}
	e := entry{Value: append([]byte(nil), value...)}
	if ttl := state.TTL(opts...); ttl > 0 {
		exp := time.Now().Add(ttl).UTC()
		e.ExpiresAt = &exp
	}
	n.entries[key] = e
	n.dirty = true
	return s.save(n)
}

// CAS 实现 state.Store；old 为 nil 表示期望 key 不存在。
func (s *Store) CAS(_ context.Context, ns, key string, old, new []byte) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n, err := s.namespace(ns)
	if err != nil {
		return false, err
	}
	cur, ok := n.entries[key]
	if expired(cur, time.Now()) {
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
	e := entry{Value: append([]byte(nil), new...)}
	if ok {
		e.ExpiresAt = cur.ExpiresAt
	}
	n.entries[key] = e
	n.dirty = true
	return true, s.save(n)
}

// Delete 实现 state.Store。
func (s *Store) Delete(_ context.Context, ns, key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	n, err := s.namespace(ns)
	if err != nil {
		return err
	}
	if _, ok := n.entries[key]; !ok {
		return nil
	}
	delete(n.entries, key)
	n.dirty = true
	return s.save(n)
}

// List 实现 state.Store；结果按 key 升序。
func (s *Store) List(_ context.Context, ns, prefix string, limit int) ([]state.KV, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n, err := s.namespace(ns)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	changed := false
	for key, e := range n.entries {
		if expired(e, now) {
			delete(n.entries, key)
			changed = true
		}
	}
	if changed {
		n.dirty = true
		if err := s.save(n); err != nil {
			return nil, err
		}
	}
	keys := make([]string, 0, len(n.entries))
	for key := range n.entries {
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
		out = append(out, state.KV{Key: key, Value: append([]byte(nil), n.entries[key].Value...)})
	}
	return out, nil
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
		for key, e := range data.Entries {
			n.entries[key] = e
		}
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
	raw, err := jsonx.Marshal(fileData{Namespace: n.name, Entries: n.entries})
	if err != nil {
		return fmt.Errorf("filestore: encode: %w", err)
	}
	if err := writeFileAtomic(n.path, raw, s.sync); err != nil {
		return err
	}
	n.dirty = false
	return nil
}

func writeFileAtomic(path string, data []byte, sync bool) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".state-*.tmp")
	if err != nil {
		return fmt.Errorf("filestore: temp: %w", err)
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("filestore: write: %w", err)
	}
	if sync {
		if err := tmp.Sync(); err != nil {
			_ = tmp.Close()
			return fmt.Errorf("filestore: fsync: %w", err)
		}
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("filestore: close: %w", err)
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
