package state

import (
	"context"
	"sort"
	"strings"
)

// Namespaces 实现 Exporter。
func (m *Memory) ListNamespaces(ctx context.Context) ([]string, error) {
	if m == nil {
		return nil, context.Canceled
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	out := make([]string, 0, len(m.data))
	for ns, entries := range m.data {
		for _, e := range entries {
			if e.expires.IsZero() || now.Before(e.expires) {
				out = append(out, ns)
				break
			}
		}
	}
	sort.Strings(out)
	return out, nil
}

// ExportNamespace 实现 Exporter。
func (m *Memory) ExportNamespace(ctx context.Context, namespace string) ([]Entry, error) {
	if m == nil {
		return nil, context.Canceled
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := ValidateNamespace(namespace); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	entries := m.data[namespace]
	keys := make([]string, 0, len(entries))
	for key, e := range entries {
		if e.expires.IsZero() || now.Before(e.expires) {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	out := make([]Entry, 0, len(keys))
	for _, key := range keys {
		e := entries[key]
		item := Entry{
			Namespace: namespace,
			Key:       key,
			Value:     CloneValue(e.value),
		}
		if !e.expires.IsZero() {
			t := e.expires.UTC()
			item.ExpiresAt = &t
		}
		out = append(out, item)
	}
	return out, nil
}

// ReplaceScope 实现 Replacer：锁内整体替换 scope 前缀内的记录。
func (m *Memory) ReplaceScope(ctx context.Context, prefix string, entries []Entry) error {
	if m == nil {
		return context.Canceled
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	items, err := ValidateEntries(prefix, entries)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	next := make(map[string]map[string]memoryEntry)
	if prefix != "" {
		for ns, nsEntries := range m.data {
			if strings.HasPrefix(ns, prefix) {
				continue
			}
			next[ns] = nsEntries
		}
	}
	for _, item := range items {
		if prefix != "" && !strings.HasPrefix(item.Namespace, prefix) {
			return nil
		}
		if item.Expired(now) {
			continue
		}
		ns := next[item.Namespace]
		if ns == nil {
			ns = make(map[string]memoryEntry)
			next[item.Namespace] = ns
		}
		e := memoryEntry{value: CloneValue(item.Value)}
		if item.ExpiresAt != nil {
			e.expires = *item.ExpiresAt
		}
		ns[item.Key] = e
	}
	m.data = next
	return nil
}

// 编译期接口断言。
var (
	_ Exporter = (*Memory)(nil)
	_ Replacer = (*Memory)(nil)
)
