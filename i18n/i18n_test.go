package i18n

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"text/template"

	"github.com/KomeiDiSanXian/remilia/v2/state"
)

func TestBundleFallbackAndFormat(t *testing.T) {
	b := New("zh-CN")
	b.Set("zh-CN", map[string]string{
		"welcome": "欢迎 %s",
		"only_zh": "只有中文",
	})
	b.Set("en-US", map[string]string{
		"welcome": "Welcome %s",
	})
	if got := b.T("en-US", "welcome", "alice"); got != "Welcome alice" {
		t.Fatalf("en welcome = %q", got)
	}
	if got := b.T("en-US", "only_zh"); got != "只有中文" {
		t.Fatalf("fallback = %q", got)
	}
	if got := b.T("fr-FR", "missing"); got != "missing" {
		t.Fatalf("missing = %q", got)
	}
	locales := b.Locales()
	if len(locales) != 2 || locales[0] != "en-US" || locales[1] != "zh-CN" {
		t.Fatalf("locales = %+v", locales)
	}
}

func TestTemplateData(t *testing.T) {
	b := New("zh-CN")
	b.Set("en-US", map[string]string{
		"greet":  "Hello {{.name}}!",
		"nested": "{{.user.name}}",
		"funcs":  "{{upper .name}}/{{lower .name}}/{{default \"anon\" .missing}}",
		"fmt":    "Welcome %s",
	})
	tests := []struct {
		key  string
		data any
		want string
	}{
		{"greet", map[string]any{"name": "Alice"}, "Hello Alice!"},
		{"nested", map[string]any{"user": map[string]any{"name": "Bob"}}, "Bob"},
		{"funcs", map[string]any{"name": "Alice"}, "ALICE/alice/anon"},
		{"fmt", map[string]any{"name": "Alice"}, "Welcome %s"},
	}
	for _, tc := range tests {
		got, err := b.TData("en-US", tc.key, tc.data)
		if err != nil {
			t.Fatalf("TData(%s): %v", tc.key, err)
		}
		if got != tc.want {
			t.Fatalf("TData(%s) = %q, want %q", tc.key, got, tc.want)
		}
	}
}

func TestTemplateDataMissingKeyAndFallback(t *testing.T) {
	b := New("zh-CN")
	b.Set("zh-CN", map[string]string{"hello": "你好，{{.name}}！"})
	got, err := b.TData("en-US", "hello", map[string]any{"name": "Alice"})
	if err != nil {
		t.Fatalf("TData fallback: %v", err)
	}
	if got != "你好，Alice！" {
		t.Fatalf("TData fallback = %q", got)
	}
	got, err = b.TData("fr-FR", "missing", map[string]any{"name": "Alice"})
	if err != nil {
		t.Fatalf("TData missing: %v", err)
	}
	if got != "missing" {
		t.Fatalf("TData missing = %q, want key", got)
	}
}

func TestTemplateDataParseError(t *testing.T) {
	b := New("zh-CN")
	b.Set("zh-CN", map[string]string{"bad": "Hello {{.name"})
	if _, err := b.TData("zh-CN", "bad", map[string]any{"name": "Alice"}); err == nil {
		t.Fatal("expected template parse error")
	}
}

func TestSetInvalidatesTemplateCache(t *testing.T) {
	b := New("zh-CN")
	b.Set("zh-CN", map[string]string{"greet": "Hi {{.name}}"})
	if got, err := b.TData("zh-CN", "greet", map[string]any{"name": "Alice"}); err != nil || got != "Hi Alice" {
		t.Fatalf("first TData = %q, %v", got, err)
	}
	b.Set("zh-CN", map[string]string{"greet": "Yo {{.name}}"})
	if got, err := b.TData("zh-CN", "greet", map[string]any{"name": "Alice"}); err != nil || got != "Yo Alice" {
		t.Fatalf("second TData = %q, %v", got, err)
	}
}

func TestLoadDir(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "zh-CN.yaml"), []byte("hello: 你好\nbye: 再见\n"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	b := New("zh-CN")
	if err := b.LoadDir(dir); err != nil {
		t.Fatalf("LoadDir: %v", err)
	}
	if got := b.T("zh-CN", "hello"); got != "你好" {
		t.Fatalf("hello = %q", got)
	}
	if got := b.Dir(); got != dir {
		t.Fatalf("Dir = %q, want %q", got, dir)
	}
}

func TestReloadPicksUpChanges(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "zh-CN.yaml")
	writeFile(t, path, "hello: \"你好，{{.name}}！\"\n")
	b := New("zh-CN")
	if err := b.LoadDir(dir); err != nil {
		t.Fatalf("LoadDir: %v", err)
	}
	if got, err := b.TData("zh-CN", "hello", map[string]any{"name": "Alice"}); err != nil || got != "你好，Alice！" {
		t.Fatalf("before reload = %q, %v", got, err)
	}
	writeFile(t, path, "hello: \"您好，{{.name}}！\"\nbye: 再见\n")
	if err := b.Reload(dir); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	if got, err := b.TData("zh-CN", "hello", map[string]any{"name": "Alice"}); err != nil || got != "您好，Alice！" {
		t.Fatalf("after reload = %q, %v", got, err)
	}
	if got := b.T("zh-CN", "bye"); got != "再见" {
		t.Fatalf("new key after reload = %q", got)
	}
}

func TestReloadErrorKeepsOldMessages(t *testing.T) {
	dir := t.TempDir()
	enPath := filepath.Join(dir, "en-US.yaml")
	zhPath := filepath.Join(dir, "zh-CN.yaml")
	writeFile(t, enPath, "hello: Hello\n")
	writeFile(t, zhPath, "hello: 你好\n")
	b := New("zh-CN")
	if err := b.LoadDir(dir); err != nil {
		t.Fatalf("LoadDir: %v", err)
	}
	// en-US 已写入新值，但 zh-CN 解析失败：整个 reload 必须回滚。
	writeFile(t, enPath, "hello: Hi\n")
	writeFile(t, zhPath, "hello: [unclosed\n")
	if err := b.Reload(dir); err == nil {
		t.Fatal("Reload should fail on invalid YAML")
	}
	if got := b.T("en-US", "hello"); got != "Hello" {
		t.Fatalf("en-US after failed reload = %q, want old message", got)
	}
	if got := b.T("zh-CN", "hello"); got != "你好" {
		t.Fatalf("zh-CN after failed reload = %q, want old message", got)
	}
	if got := b.Dir(); got != dir {
		t.Fatalf("Dir after failed reload = %q, want %q", got, dir)
	}
}

func TestReloadEmptyOrMissingDirKeepsOldMessages(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "zh-CN.yaml"), "hello: 你好\n")
	b := New("zh-CN")
	if err := b.LoadDir(dir); err != nil {
		t.Fatalf("LoadDir: %v", err)
	}
	if err := b.Reload(""); err == nil {
		t.Fatal("Reload(\"\") should fail")
	}
	if err := b.Reload(filepath.Join(dir, "missing")); err == nil {
		t.Fatal("Reload(missing) should fail")
	}
	if got := b.T("zh-CN", "hello"); got != "你好" {
		t.Fatalf("hello after failed reloads = %q", got)
	}
}

func TestConcurrentTDataAndReload(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "zh-CN.yaml")
	writeFile(t, path, "hello: \"你好，{{.name}}！\"\nwelcome: 你好 %s\n")
	b := New("zh-CN")
	if err := b.LoadDir(dir); err != nil {
		t.Fatalf("LoadDir: %v", err)
	}

	const readers = 4
	const iterations = 200
	errs := make(chan error, readers*iterations+64)
	var wg sync.WaitGroup
	for i := 0; i < readers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < iterations; j++ {
				got, err := b.TData("zh-CN", "hello", map[string]any{"name": "Alice"})
				if err != nil {
					errs <- fmt.Errorf("TData: %w", err)
					continue
				}
				if !strings.Contains(got, "Alice") {
					errs <- fmt.Errorf("TData = %q", got)
				}
				if got := b.T("zh-CN", "welcome", "Bob"); !strings.Contains(got, "Bob") {
					errs <- fmt.Errorf("T = %q", got)
				}
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for j := 0; j < 50; j++ {
			text := "你好"
			if j%2 == 1 {
				text = "您好"
			}
			writeFile(t, path, fmt.Sprintf("hello: \"%s，{{.name}}！\"\nwelcome: 你好 %%s\n", text))
			if err := b.Reload(dir); err != nil {
				errs <- fmt.Errorf("Reload: %w", err)
				return
			}
		}
	}()
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}

func TestTemplateCacheBounded(t *testing.T) {
	b := New("zh-CN")
	b.templates = newTemplateCache(2)
	b.Set("zh-CN", map[string]string{
		"a": "{{.v}}",
		"b": "{{.v}}",
		"c": "{{.v}}",
	})
	for _, key := range []string{"a", "b", "c"} {
		if _, err := b.TData("zh-CN", key, map[string]any{"v": key}); err != nil {
			t.Fatalf("TData(%s): %v", key, err)
		}
	}
	if got := b.templates.len(); got != 2 {
		t.Fatalf("cache size = %d, want 2", got)
	}
	b.mu.RLock()
	generation := b.generation
	b.mu.RUnlock()
	if _, ok := b.templates.get(templateKey{generation: generation, locale: "zh-CN", key: "a"}); ok {
		t.Fatal("oldest template should be evicted")
	}
}

func TestTemplateCacheLRU(t *testing.T) {
	cache := newTemplateCache(2)
	tmpl := template.Must(template.New("x").Parse("x"))
	k1 := templateKey{locale: "zh", key: "one"}
	k2 := templateKey{locale: "zh", key: "two"}
	k3 := templateKey{locale: "zh", key: "three"}
	cache.put(k1, tmpl)
	cache.put(k2, tmpl)
	if _, ok := cache.get(k1); !ok {
		t.Fatal("k1 should be cached")
	}
	cache.put(k3, tmpl)
	if _, ok := cache.get(k2); ok {
		t.Fatal("k2 should be evicted as least recently used")
	}
	if _, ok := cache.get(k1); !ok {
		t.Fatal("k1 should remain cached")
	}
}

func TestUserLocalePersistence(t *testing.T) {
	ctx := context.Background()
	store := state.Scoped(state.Scoped(state.NewMemory(), "a"), "b")
	if got := UserLocale(ctx, store, "u1", "zh-CN"); got != "zh-CN" {
		t.Fatalf("default = %q", got)
	}
	if err := SetUserLocale(ctx, store, "u1", "en-US"); err != nil {
		t.Fatalf("SetUserLocale: %v", err)
	}
	if got := UserLocale(ctx, store, "u1", "zh-CN"); got != "en-US" {
		t.Fatalf("stored = %q", got)
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}
