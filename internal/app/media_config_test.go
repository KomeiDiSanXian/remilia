package app

import (
	"context"
	"encoding/base64"
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/media"
)

func parseMediaConfig(t *testing.T, mediaYAML string) (*Config, error) {
	t.Helper()
	body := `
version: 1
` + mediaYAML + `
accounts:
  - account: "10001"
    onebot: {listen: "127.0.0.1:8080"}
`
	return ParseConfig([]byte(body))
}

// TestMediaConfigDefaults 对应 #238：media.dir 配置后补齐容量/保留时间默认值。
func TestMediaConfigDefaults(t *testing.T) {
	cfg, err := parseMediaConfig(t, "media:\n  dir: data/media-cache\n")
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	if cfg.Media.MaxBytes != 256<<20 {
		t.Fatalf("max_bytes = %d", cfg.Media.MaxBytes)
	}
	if cfg.Media.MaxEntries != 10000 {
		t.Fatalf("max_entries = %d", cfg.Media.MaxEntries)
	}
	if cfg.Media.TTL != "168h" || cfg.Media.UploadTTL != "24h" || cfg.Media.GCInterval != "1h" {
		t.Fatalf("defaults = %+v", cfg.Media)
	}
	if got := Duration(cfg.Media.TTL); got != 168*time.Hour {
		t.Fatalf("ttl duration = %v", got)
	}
}

// TestMediaConfigValidation 拒绝没有 dir 的孤立字段和非法密钥。
func TestMediaConfigValidation(t *testing.T) {
	if _, err := parseMediaConfig(t, "media:\n  ttl: 1h\n"); err == nil ||
		!strings.Contains(err.Error(), "media.dir is required") {
		t.Fatalf("missing dir error = %v", err)
	}
	if _, err := parseMediaConfig(t, "media:\n  dir: data/media\n  encrypt_key: short\n"); err == nil ||
		!strings.Contains(err.Error(), "encrypt_key") {
		t.Fatalf("bad key error = %v", err)
	}
	if _, err := parseMediaConfig(t, "media:\n  dir: data/media\n  max_bytes: -1\n"); err == nil ||
		!strings.Contains(err.Error(), "max_bytes") {
		t.Fatalf("negative max_bytes error = %v", err)
	}
	if _, err := parseMediaConfig(t, "media:\n  dir: data/media\n  ttl: nope\n"); err == nil ||
		!strings.Contains(err.Error(), "media.ttl") {
		t.Fatalf("bad ttl error = %v", err)
	}
}

// TestBuildMedia 验证配置到 media.Cache 的构造与基本读写。
func TestBuildMedia(t *testing.T) {
	key := base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef"))
	cfg := &Config{Media: MediaConfig{
		Dir:        t.TempDir(),
		MaxBytes:   1 << 20,
		MaxEntries: 10,
		TTL:        "1h",
		UploadTTL:  "1h",
		GCInterval: "1h",
		EncryptKey: key,
	}}
	cache, err := BuildMedia(cfg)
	if err != nil {
		t.Fatalf("BuildMedia: %v", err)
	}
	if cache == nil || cache.Store == nil || cache.Uploads == nil {
		t.Fatalf("incomplete cache: %+v", cache)
	}
	defer cache.Close()
	ctx := context.Background()
	ref, err := cache.Store.Put(ctx, []byte("media bytes"), media.Meta{MIME: "image/png"})
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	got, err := cache.Store.Get(ctx, ref)
	if err != nil || string(got) != "media bytes" {
		t.Fatalf("Get = %q, %v", got, err)
	}
	if err := cache.Uploads.Remember("telegram", "bot", ref.Hash, "file-id"); err != nil {
		t.Fatalf("Remember: %v", err)
	}
	if stats := cache.Stats(); stats.Entries != 1 {
		t.Fatalf("stats = %+v", stats)
	}
}

// TestBuildMediaDisabled 不创建任何目录。
func TestBuildMediaDisabled(t *testing.T) {
	cache, err := BuildMedia(&Config{})
	if err != nil {
		t.Fatalf("BuildMedia: %v", err)
	}
	if cache != nil {
		t.Fatalf("cache = %+v, want nil", cache)
	}
}
