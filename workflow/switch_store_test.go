package workflow

import (
	"errors"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/state"
)

// 修复 #540 配套：SwitchStore 必须把 TTLCAS 转发给当前底层 store，保证
// middleware.Dedup 在消息处理/预览库切换时仍走原子 CAS+TTL claim。
func TestSwitchStoreForwardsTTLCASToCurrentStore(t *testing.T) {
	now := time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)
	base := state.NewMemoryWithClock(func() time.Time { return now })
	sw := NewSwitchStore(base)
	ctx := t.Context()
	if _, ok := any(sw).(state.TTLCAS); !ok {
		t.Fatal("SwitchStore should implement state.TTLCAS")
	}
	if ok, err := state.CASWithTTL(ctx, sw, "ns", "k", nil, []byte("1"), time.Minute); err != nil || !ok {
		t.Fatalf("CASWithTTL create = %v, %v", ok, err)
	}
	if ok, err := state.CASWithTTL(ctx, sw, "ns", "k", nil, []byte("2"), time.Minute); err != nil || ok {
		t.Fatalf("CASWithTTL duplicate = %v, %v; want false, nil", ok, err)
	}
	now = now.Add(30 * time.Second)
	if got, err := base.Get(ctx, "ns", "k"); err != nil || string(got) != "1" {
		t.Fatalf("base Get before ttl = %q, %v", got, err)
	}
	now = now.Add(31 * time.Second)
	if _, err := base.Get(ctx, "ns", "k"); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("base Get after ttl = %v, want ErrNotFound", err)
	}

	preview := NewPreviewStore(state.NewMemory())
	sw.Set(preview)
	if ok, err := state.CASWithTTL(ctx, sw, "ns", "preview-k", nil, []byte("1"), time.Minute); err != nil || !ok {
		t.Fatalf("preview CASWithTTL = %v, %v", ok, err)
	}
	if got, err := preview.Get(ctx, "ns", "preview-k"); err != nil || string(got) != "1" {
		t.Fatalf("preview Get = %q, %v", got, err)
	}
	if _, err := base.Get(ctx, "ns", "preview-k"); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("base mutated through preview switch: %v", err)
	}
}
