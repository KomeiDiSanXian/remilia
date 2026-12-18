package wasm

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/leaktest"
)

// TestCallTimeoutCloseLeavesNoGoroutines 验证 WASM 调用超时（wazero 关闭实例）
// 后显式 Close 释放运行时并回收全部 goroutine。
func TestCallTimeoutCloseLeavesNoGoroutines(t *testing.T) {
	leaktest.Check(t)
	path := writeFixture(t, fixtureOptions{loop: true})
	p, err := New(context.Background(), path, testManifest("spin"), Options{CallTimeout: 30 * time.Millisecond})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := p.Handle(context.Background(), testEvent()); !errors.Is(err, ErrCallTimeout) {
		t.Fatalf("Handle error = %v, want ErrCallTimeout", err)
	}
	if err := p.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}
