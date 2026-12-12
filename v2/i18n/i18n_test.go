package i18n

import (
	"context"
	"os"
	"path/filepath"
	"testing"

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
