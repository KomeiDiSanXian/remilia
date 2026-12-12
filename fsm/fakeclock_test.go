package fsm

import (
	"context"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/state"
)

// fakeClock 是测试用可控时钟；fakeStore 的 TTL 与 Manager 缓存都基于它。
type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock(now time.Time) *fakeClock {
	return &fakeClock{now: now}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

type fakeEntry struct {
	value   []byte
	expires time.Time
}

// fakeStore 是带 fake clock 的内存 StateStore，用于确定性验证 TTL/墓碑行为。
type fakeStore struct {
	clock *fakeClock
	mu    sync.Mutex
	data  map[string]map[string]fakeEntry
}

func newFakeStore(clock *fakeClock) *fakeStore {
	return &fakeStore{clock: clock, data: make(map[string]map[string]fakeEntry)}
}

func (s *fakeStore) entry(namespace, key string) (fakeEntry, bool) {
	entries := s.data[namespace]
	if entries == nil {
		return fakeEntry{}, false
	}
	e, ok := entries[key]
	if !ok {
		return fakeEntry{}, false
	}
	if !e.expires.IsZero() && !s.clock.Now().Before(e.expires) {
		delete(entries, key)
		return fakeEntry{}, false
	}
	return e, true
}

func (s *fakeStore) Get(_ context.Context, namespace, key string) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.entry(namespace, key)
	if !ok {
		return nil, state.ErrNotFound
	}
	return append([]byte(nil), e.value...), nil
}

func (s *fakeStore) Put(_ context.Context, namespace, key string, value []byte, opts ...state.Opt) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.putLocked(namespace, key, value, state.TTL(opts...))
	return nil
}

func (s *fakeStore) putLocked(namespace, key string, value []byte, ttl time.Duration) {
	if s.data[namespace] == nil {
		s.data[namespace] = make(map[string]fakeEntry)
	}
	e := fakeEntry{value: append([]byte(nil), value...)}
	if ttl > 0 {
		e.expires = s.clock.Now().Add(ttl)
	}
	s.data[namespace][key] = e
}

func (s *fakeStore) CAS(_ context.Context, namespace, key string, old, new []byte) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, ok := s.entry(namespace, key)
	if old == nil {
		if ok {
			return false, nil
		}
	} else if !ok || string(cur.value) != string(old) {
		return false, nil
	}
	ttl := time.Duration(0)
	if ok && !cur.expires.IsZero() {
		ttl = cur.expires.Sub(s.clock.Now())
	}
	s.putLocked(namespace, key, new, ttl)
	return true, nil
}

// CASWithTTL 实现 state.TTLCAS，供 fsm 的代数 CAS + TTL 刷新使用（修复 #279）。
func (s *fakeStore) CASWithTTL(_ context.Context, namespace, key string, old, new []byte, ttl time.Duration) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, ok := s.entry(namespace, key)
	if old == nil {
		if ok {
			return false, nil
		}
	} else if !ok || string(cur.value) != string(old) {
		return false, nil
	}
	s.putLocked(namespace, key, new, ttl)
	return true, nil
}

// DeleteIf 实现 state.CondDelete（修复 #279）。
func (s *fakeStore) DeleteIf(_ context.Context, namespace, key string, old []byte) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, ok := s.entry(namespace, key)
	if !ok || string(cur.value) != string(old) {
		return false, nil
	}
	delete(s.data[namespace], key)
	return true, nil
}

func (s *fakeStore) Delete(_ context.Context, namespace, key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.data[namespace], key)
	return nil
}

func (s *fakeStore) List(_ context.Context, namespace, prefix string, limit int) ([]state.KV, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.clock.Now()
	keys := make([]string, 0, len(s.data[namespace]))
	for key, e := range s.data[namespace] {
		if !e.expires.IsZero() && !now.Before(e.expires) {
			delete(s.data[namespace], key)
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
		out = append(out, state.KV{Key: key, Value: append([]byte(nil), s.data[namespace][key].value...)})
	}
	return out, nil
}
