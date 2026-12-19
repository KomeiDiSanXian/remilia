package fileoutbox

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
)

func TestInspectAndRepairOutboxTornTailAndCompactTemps(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	o, err := Open(ctx, Config{Dir: dir, Send: func(context.Context, effect.Effect) error { return nil }})
	if err != nil {
		t.Fatal(err)
	}
	// 测试中直接标记 started 以仅写盘（不启动 worker 立即消费效果）。
	o.started = true
	if err := o.Enqueue(ctx, effect.Effect{
		ID: "e1", DedupKey: "d1", ShardKey: "s1", Action: effect.ActionSend, Chat: event.Chat{ID: "c1"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := o.Close(ctx); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(dir, "outbox.log")
	f, err := os.OpenFile(logPath, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write([]byte{0x01, 0x02, 0x03}); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	stale := filepath.Join(dir, "outbox.log.compact-1700000000")
	if err := os.WriteFile(stale, []byte("stale"), 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := Inspect(dir)
	if err != nil {
		t.Fatalf("Inspect: %v", err)
	}
	if !info.Truncated || info.Corrupted || info.OrphanTemps != 1 || info.Effects != 1 || info.Pending != 1 {
		t.Fatalf("inspect info = %+v", info)
	}
	if _, err := os.Stat(stale); err != nil {
		t.Fatalf("Inspect removed stale temp: %v", err)
	}
	if err := Repair(ctx, dir); err != nil {
		t.Fatalf("Repair: %v", err)
	}
	after, err := Inspect(dir)
	if err != nil {
		t.Fatalf("Inspect after repair: %v", err)
	}
	if after.Truncated || after.Corrupted || after.OrphanTemps != 0 || after.Effects != 1 || after.Pending != 1 {
		t.Fatalf("inspect after repair = %+v", after)
	}
	if _, err := os.Stat(stale); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale temp remains: %v", err)
	}
}
