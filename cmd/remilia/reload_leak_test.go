package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/internal/leaktest"
)

// TestConfigReloaderCloseLeavesNoGoroutines 验证配置热加载 watcher 在 Close
// 后等待循环 goroutine 退出，不泄漏后台 goroutine。
func TestConfigReloaderCloseLeavesNoGoroutines(t *testing.T) {
	leaktest.Check(t)
	path := filepath.Join(t.TempDir(), "config.yaml")
	initial := reloadConfigBody("info", "text")
	if err := os.WriteFile(path, initial, 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	rec := &loggingRecorder{}
	r := newTestReloader(t, path, parseBody(t, initial), rec, 0)
	r.Start(t.Context())
	r.Close()
}
