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
	// #541：CASWithTTL 经 SwitchStore 转发到 PreviewStore 的原子实现，
	// 一次 claim 只能记录一条变更（不得退化为 CAS + Put 两条记录）。
	changes := preview.DiffsFrom(0)
	if len(changes) != 1 || changes[0] != (StateDiff{Namespace: "ns", Key: "preview-k", Op: "set", Before: "", After: "1"}) {
		t.Fatalf("preview CASWithTTL changes = %+v, want single set change", changes)
	}
	if _, err := base.Get(ctx, "ns", "preview-k"); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("base mutated through preview switch: %v", err)
	}
}

func TestSwitchStoreForwardsDeleteIfToCurrentStore541(t *testing.T) {
	ctx := t.Context()
	base := state.NewMemory()
	preview := NewPreviewStore(base)
	sw := NewSwitchStore(base)
	if _, ok := any(sw).(state.CondDelete); !ok {
		t.Fatal("SwitchStore should implement state.CondDelete")
	}
	if ok, err := state.CASWithTTL(ctx, sw, "ns", "k", nil, []byte("1"), time.Minute); err != nil || !ok {
		t.Fatalf("base CASWithTTL = %v, %v", ok, err)
	}
	sw.Set(preview)
	if ok, err := state.DeleteIf(ctx, sw, "ns", "k", []byte("wrong")); err != nil || ok {
		t.Fatalf("preview DeleteIf mismatched old for base key = %v, %v; want false, nil", ok, err)
	}
	if ok, err := state.CASWithTTL(ctx, sw, "ns", "preview-k", nil, []byte("1"), time.Minute); err != nil || !ok {
		t.Fatalf("preview CASWithTTL = %v, %v", ok, err)
	}
	if ok, err := state.DeleteIf(ctx, sw, "ns", "preview-k", []byte("wrong")); err != nil || ok {
		t.Fatalf("preview mismatched DeleteIf = %v, %v; want false, nil", ok, err)
	}
	if ok, err := state.DeleteIf(ctx, sw, "ns", "preview-k", []byte("1")); err != nil || !ok {
		t.Fatalf("preview matching DeleteIf = %v, %v", ok, err)
	}
	if _, err := preview.Get(ctx, "ns", "preview-k"); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("preview key after DeleteIf: %v", err)
	}
	changes := preview.DiffsFrom(0)
	want := []StateDiff{
		{Namespace: "ns", Key: "preview-k", Op: "set", Before: "", After: "1"},
		{Namespace: "ns", Key: "preview-k", Op: "delete", Before: "1", After: ""},
	}
	if len(changes) != len(want) || changes[0] != want[0] || changes[1] != want[1] {
		t.Fatalf("preview changes after DeleteIf = %+v, want %+v", changes, want)
	}
	if got, err := base.Get(ctx, "ns", "k"); err != nil || string(got) != "1" {
		t.Fatalf("base key mutated through switch = %q, %v", got, err)
	}
}
