package backup_test

import (
	"context"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/backup"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

// TestBackupSnapshotRestoreWithStateStore 验证 legacy secret/backup 的 state
// 快照/恢复能力迁移到 backup 包后语义不变（#627）。
func TestBackupSnapshotRestoreWithStateStore(t *testing.T) {
	ctx := context.Background()
	src := state.NewMemory()
	if err := src.Put(ctx, "ns", "k1", []byte("value-1")); err != nil {
		t.Fatalf("Put: %v", err)
	}
	if err := src.Put(ctx, "ns", "k2", []byte("value-2")); err != nil {
		t.Fatalf("Put: %v", err)
	}
	records, err := backup.SnapshotState(ctx, src, []string{"ns"})
	if err != nil || len(records) != 2 {
		t.Fatalf("SnapshotState = (%d, %v)", len(records), err)
	}
	dst := state.NewMemory()
	if err := backup.RestoreState(ctx, dst, records); err != nil {
		t.Fatalf("RestoreState: %v", err)
	}
	for key, want := range map[string]string{"k1": "value-1", "k2": "value-2"} {
		got, err := dst.Get(ctx, "ns", key)
		if err != nil || string(got) != want {
			t.Fatalf("restored Get(%s) = (%q, %v)", key, got, err)
		}
	}
}
