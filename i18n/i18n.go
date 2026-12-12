// Package i18n 提供 v2 的 locale bundle、模板渲染与用户语言偏好。
//
// 语言文件为 <dir>/<locale>.yaml 或 .yml，内容为 key → 文案 的字符串映射。
// 查找顺序固定为：目标 locale → fallback locale → key 本身。因此缺失的 key
// 不会报错，而是原样返回 key，便于发现漏翻。
//
// Bundle.T 保持 v2 的 fmt 风格：T(locale, key, args...) 使用 fmt.Sprintf
// 格式化。Bundle.TData 用于 v1 兼容的 text/template 模板：文案包含 "{{" 时
// 按模板执行，否则原样返回（不做 fmt 格式化）。模板数据通常传 map[string]any：
//
//	b.Set("zh-CN", map[string]string{"welcome": "欢迎，{{.name}}！"})
//	msg, err := b.TData("zh-CN", "welcome", map[string]any{"name": "Alice"})
//	// msg == "欢迎，Alice！"
//
// 模板支持 {{.name}} 字段访问，并内置 upper、lower、default 三个函数。
// 模板解析结果按 locale+key 缓存在有界 LRU 中；缺失的 key 返回 key 本身且
// error 为 nil，只有模板解析/执行失败才返回 error。
//
// Reload（以及 LoadDir）会先把目录完整读入新 map，成功后再原子替换文案和
// 模板缓存；任一文件读取或解析失败都保留旧文案、旧目录并返回错误，不会出现
// 部分加载。LoadDir 是启动期入口，目录为空时保持旧的 no-op 语义；Reload 要求
// 非空目录，Bundle.Dir 返回最近一次成功加载的目录，供运行期热重载使用。
// 用户语言偏好独立于 bundle，由 SetUserLocale/UserLocale 持久化。
package i18n

import (
	"container/list"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"text/template"

	"gopkg.in/yaml.v3"

	"github.com/KomeiDiSanXian/remilia/v2/state"
)

const namespace = "i18n"

// defaultTemplateCacheSize 是模板 LRU 的默认容量（与 v1 保持一致）。
const defaultTemplateCacheSize = 2048

// Bundle 是并发安全的多语言文案集合；T/TData/Locales 只读，
// Set/LoadDir/Reload 会原子替换文案并清空模板缓存。
type Bundle struct {
	mu         sync.RWMutex
	fallback   string
	dir        string
	generation uint64
	locales    map[string]map[string]string
	templates  *templateCache
}

// New 创建 Bundle；fallback 为空时使用 "zh-CN"。
func New(fallback string) *Bundle {
	if fallback == "" {
		fallback = "zh-CN"
	}
	return &Bundle{
		fallback:  fallback,
		locales:   make(map[string]map[string]string),
		templates: newTemplateCache(defaultTemplateCacheSize),
	}
}

// LoadDir 加载目录下的 <locale>.yaml / <locale>.yml，并记录目录供 Reload 使用。
// 目录为空时不做任何事（保留启动期兼容语义）；加载失败时旧文案保持不变。
func (b *Bundle) LoadDir(dir string) error {
	if dir == "" {
		return nil
	}
	return b.reload(dir)
}

// Reload 从 dir 重新加载全部 locale 并原子替换现有文案。
// 成功后会记录 dir 并清空模板缓存；读取或解析失败时保留旧文案与旧目录。
func (b *Bundle) Reload(dir string) error {
	if dir == "" {
		return fmt.Errorf("i18n: reload requires a locale directory")
	}
	return b.reload(dir)
}

// Dir 返回最近一次成功加载的 locale 目录；未加载过时返回空字符串。
func (b *Bundle) Dir() string {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.dir
}

// reload 构建完整的新文案集合后再原子发布，保证不会出现部分加载。
func (b *Bundle) reload(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("i18n: read dir: %w", err)
	}
	next := make(map[string]map[string]string, len(entries))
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
		next[locale] = messages
	}
	b.mu.Lock()
	b.locales = next
	b.dir = dir
	b.generation++
	b.templates.clear()
	b.mu.Unlock()
	return nil
}

// Set 写入一个 locale 的文案（测试/内嵌默认值）。
func (b *Bundle) Set(locale string, messages map[string]string) {
	b.mu.Lock()
	b.locales[locale] = messages
	b.generation++
	b.templates.clear()
	b.mu.Unlock()
}

// T 按 locale → fallback → key 的顺序查找并格式化。
func (b *Bundle) T(locale, key string, args ...any) string {
	msg, _ := b.lookup(locale, key)
	if msg == "" {
		msg = key
	}
	if len(args) == 0 {
		return msg
	}
	return fmt.Sprintf(msg, args...)
}

// TData 渲染 v1 风格的 text/template 文案。
//
// 文案包含 "{{" 时按模板执行，否则原样返回（不做 fmt 格式化，格式化请用 T）。
// 查找顺序与 T 一致；缺失的 key 返回 key 本身且 error 为 nil。模板解析或执行
// 失败会返回 error，不会回退到原始文案。模板数据通常为 map[string]any。
func (b *Bundle) TData(locale, key string, data any) (string, error) {
	msg, generation := b.lookup(locale, key)
	if msg == "" {
		return key, nil
	}
	if !strings.Contains(msg, "{{") {
		return msg, nil
	}
	cacheKey := templateKey{generation: generation, locale: locale, key: key}
	t, ok := b.templates.get(cacheKey)
	if !ok {
		parsed, err := template.New(key).Funcs(templateFuncs()).Parse(msg)
		if err != nil {
			return "", fmt.Errorf("i18n: parse template %s/%s: %w", locale, key, err)
		}
		t = parsed
		b.templates.put(cacheKey, t)
	}
	var buf strings.Builder
	if err := t.Execute(&buf, data); err != nil {
		return "", fmt.Errorf("i18n: execute template %s/%s: %w", locale, key, err)
	}
	return buf.String(), nil
}

// lookup 返回目标 locale 或 fallback 的原文，以及用于模板缓存的代数。
// 空字符串与缺失 key 等价，保持 v2 既有语义。
func (b *Bundle) lookup(locale, key string) (string, uint64) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	msg := ""
	if m := b.locales[locale]; m != nil {
		msg = m[key]
	}
	if msg == "" {
		if m := b.locales[b.fallback]; m != nil {
			msg = m[key]
		}
	}
	return msg, b.generation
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

// templateFuncs 返回模板辅助函数；每次解析新建 FuncMap，避免共享可变状态。
//
//   - upper/lower：把参数转成字符串并转大小写；
//   - default：参数为 nil 或空字符串时返回第一个默认值，否则返回参数本身。
func templateFuncs() template.FuncMap {
	return template.FuncMap{
		"upper": func(v any) string { return strings.ToUpper(fmt.Sprint(v)) },
		"lower": func(v any) string { return strings.ToLower(fmt.Sprint(v)) },
		"default": func(def, v any) any {
			if v == nil {
				return def
			}
			if s, ok := v.(string); ok && s == "" {
				return def
			}
			return v
		},
	}
}

// templateKey 用 bundle 代数隔离重载前后的模板，避免读到旧文案的缓存。
type templateKey struct {
	generation uint64
	locale     string
	key        string
}

type templateEntry struct {
	key  templateKey
	tmpl *template.Template
}

// templateCache 是按 locale+key 缓存模板的有界 LRU。
type templateCache struct {
	mu       sync.Mutex
	capacity int
	order    *list.List
	entries  map[templateKey]*list.Element
}

func newTemplateCache(capacity int) *templateCache {
	if capacity <= 0 {
		capacity = defaultTemplateCacheSize
	}
	return &templateCache{
		capacity: capacity,
		order:    list.New(),
		entries:  make(map[templateKey]*list.Element, capacity),
	}
}

func (c *templateCache) get(key templateKey) (*template.Template, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.entries[key]
	if !ok {
		return nil, false
	}
	c.order.MoveToFront(el)
	return el.Value.(*templateEntry).tmpl, true
}

func (c *templateCache) put(key templateKey, tmpl *template.Template) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.entries[key]; ok {
		c.order.MoveToFront(el)
		el.Value.(*templateEntry).tmpl = tmpl
		return
	}
	el := c.order.PushFront(&templateEntry{key: key, tmpl: tmpl})
	c.entries[key] = el
	if c.order.Len() <= c.capacity {
		return
	}
	oldest := c.order.Back()
	if oldest == nil {
		return
	}
	c.order.Remove(oldest)
	delete(c.entries, oldest.Value.(*templateEntry).key)
}

func (c *templateCache) clear() {
	c.mu.Lock()
	c.order.Init()
	clear(c.entries)
	c.mu.Unlock()
}

func (c *templateCache) len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.order.Len()
}
