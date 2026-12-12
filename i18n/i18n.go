// Package i18n 提供 v2 的 locale bundle 与用户语言偏好。
package i18n

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"gopkg.in/yaml.v3"

	"github.com/KomeiDiSanXian/remilia/v2/state"
)

const namespace = "i18n"

// Bundle 是只读的多语言文案集合。
type Bundle struct {
	mu       sync.RWMutex
	fallback string
	locales  map[string]map[string]string
}

// New 创建 Bundle；fallback 为空时使用 "zh-CN"。
func New(fallback string) *Bundle {
	if fallback == "" {
		fallback = "zh-CN"
	}
	return &Bundle{fallback: fallback, locales: make(map[string]map[string]string)}
}

// LoadDir 加载目录下的 <locale>.yaml / <locale>.yml。
func (b *Bundle) LoadDir(dir string) error {
	if dir == "" {
		return nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("i18n: read dir: %w", err)
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		ext := strings.ToLower(filepath.Ext(entry.Name()))
		if ext != ".yaml" && ext != ".yml" {
			continue
		}
		locale := strings.TrimSuffix(entry.Name(), filepath.Ext(entry.Name()))
		raw, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			return fmt.Errorf("i18n: read %s: %w", entry.Name(), err)
		}
		var messages map[string]string
		if err := yaml.Unmarshal(raw, &messages); err != nil {
			return fmt.Errorf("i18n: parse %s: %w", entry.Name(), err)
		}
		b.mu.Lock()
		b.locales[locale] = messages
		b.mu.Unlock()
	}
	return nil
}

// Set 写入一个 locale 的文案（测试/内嵌默认值）。
func (b *Bundle) Set(locale string, messages map[string]string) {
	b.mu.Lock()
	b.locales[locale] = messages
	b.mu.Unlock()
}

// T 按 locale → fallback → key 的顺序查找并格式化。
func (b *Bundle) T(locale, key string, args ...any) string {
	b.mu.RLock()
	msg := ""
	if m := b.locales[locale]; m != nil {
		msg = m[key]
	}
	if msg == "" {
		if m := b.locales[b.fallback]; m != nil {
			msg = m[key]
		}
	}
	b.mu.RUnlock()
	if msg == "" {
		msg = key
	}
	if len(args) == 0 {
		return msg
	}
	return fmt.Sprintf(msg, args...)
}

// Locales 返回已加载的 locale（排序）。
func (b *Bundle) Locales() []string {
	b.mu.RLock()
	defer b.mu.RUnlock()
	out := make([]string, 0, len(b.locales))
	for locale := range b.locales {
		out = append(out, locale)
	}
	sort.Strings(out)
	return out
}

// Fallback 返回默认 locale。
func (b *Bundle) Fallback() string { return b.fallback }

// SetUserLocale 持久化用户语言偏好。
func SetUserLocale(ctx context.Context, store state.Store, userID, locale string) error {
	if userID == "" || locale == "" {
		return fmt.Errorf("i18n: user id and locale are required")
	}
	return store.Put(ctx, namespace, "user:"+userID, []byte(locale))
}

// UserLocale 读取用户语言偏好；未设置返回 fallback。
func UserLocale(ctx context.Context, store state.Store, userID, fallback string) string {
	raw, err := store.Get(ctx, namespace, "user:"+userID)
	if err != nil || len(raw) == 0 {
		return fallback
	}
	return string(raw)
}
