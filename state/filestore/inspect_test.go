package filestore

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestInspectAndRepairFilestoreOrphansJournalAndCorruption(t *testing.T) {
	ctx := context.Background()
	parent := t.TempDir()
	dir := filepath.Join(parent, "state")
	store, err := Open(Config{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Put(ctx, "ns", "k1", []byte("v1")); err != nil {
		t.Fatal(err)
	}
	// 无 journal 的孤儿临时文件、stage 目录与 old 目录。
	tempPath := filepath.Join(dir, ".state-stale.tmp")
	if err := os.WriteFile(tempPath, []byte("tmp"), 0o600); err != nil {
		t.Fatal(err)
	}
	stageDir := filepath.Join(parent, ".state.stage-orphan")
	if err := os.MkdirAll(stageDir, 0o700); err != nil {
		t.Fatal(err)
	}
	oldDir := filepath.Join(parent, ".state.old-orphan")
	if err := os.MkdirAll(oldDir, 0o700); err != nil {
		t.Fatal(err)
	}
	info, err := Inspect(dir)
	if err != nil {
		t.Fatalf("Inspect: %v", err)
	}
	if !info.Exists || info.SnapshotFiles != 1 || info.Namespaces != 1 || info.Entries != 1 ||
		info.TempFiles != 1 || info.StageDirs != 1 || info.OldDirs != 1 || !info.NeedsRepair {
		t.Fatalf("inspect info = %+v", info)
	}
	// Inspect 必须只读。
	if _, err := os.Stat(tempPath); err != nil {
		t.Fatalf("Inspect removed temp file: %v", err)
	}
	if _, err := os.Stat(stageDir); err != nil {
		t.Fatalf("Inspect removed stage dir: %v", err)
	}
	res, err := Repair(dir)
	if err != nil {
		t.Fatalf("Repair: %v", err)
	}
	if !res.Changed || len(res.Actions) == 0 || res.After.NeedsRepair || res.After.TempFiles != 0 || res.After.StageDirs != 0 || res.After.OldDirs != 0 {
		t.Fatalf("repair result = %+v", res)
	}
	if _, err := os.Stat(tempPath); !os.IsNotExist(err) {
		t.Fatalf("temp file still exists: %v", err)
	}
	if _, err := os.Stat(stageDir); !os.IsNotExist(err) {
		t.Fatalf("stage dir still exists: %v", err)
	}
	reopened, err := Open(Config{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	got, err := reopened.Get(ctx, "ns", "k1")
	if err != nil || string(got) != "v1" {
		t.Fatalf("Get after repair = (%q, %v)", got, err)
	}
	again, err := Repair(dir)
	if err != nil || again.Changed || len(again.Actions) != 0 {
		t.Fatalf("second repair = (%+v, %v), want idempotent no-op", again, err)
	}

	// old_moved journal 崩溃窗口：目标已改名到 old，Repair 回滚旧目标。
	crashParent := t.TempDir()
	target := filepath.Join(crashParent, "state")
	oldPath := filepath.Join(crashParent, ".state.old-crash")
	if err := os.MkdirAll(oldPath, 0o700); err != nil {
		t.Fatal(err)
	}
	// 构造一个有效的旧目标快照目录。
	oldStore := &Store{dir: oldPath, sync: false, namespaces: make(map[string]*namespace), now: store.now}
	if err := oldStore.Put(ctx, "ns", "old", []byte("old-value")); err != nil {
		t.Fatal(err)
	}
	if err := writeReplaceJournal(replaceJournalPath(target), replaceJournal{
		Phase: replacePhaseOldMoved, Target: target, Stage: filepath.Join(crashParent, ".state.stage-missing"), Old: oldPath, HadTarget: true,
	}); err != nil {
		t.Fatal(err)
	}
	crashInfo, err := Inspect(target)
	if err != nil || !crashInfo.JournalPresent || !crashInfo.JournalValid || crashInfo.JournalPhase != replacePhaseOldMoved || !crashInfo.NeedsRepair {
		t.Fatalf("crash inspect = (%+v, %v)", crashInfo, err)
	}
	crashRepair, err := Repair(target)
	if err != nil {
		t.Fatalf("journal repair: %v", err)
	}
	if !crashRepair.Changed || crashRepair.After.JournalPresent || !crashRepair.After.Exists {
		t.Fatalf("journal repair result = %+v", crashRepair)
	}
	restored, err := Open(Config{Dir: target})
	if err != nil {
		t.Fatal(err)
	}
	got, err = restored.Get(ctx, "ns", "old")
	if err != nil || string(got) != "old-value" {
		t.Fatalf("restored old value = (%q, %v)", got, err)
	}

	// 损坏快照：Inspect 报告，Repair 拒绝覆盖/删除。
	corruptDir := filepath.Join(t.TempDir(), "state")
	if err := os.MkdirAll(corruptDir, 0o700); err != nil {
		t.Fatal(err)
	}
	corruptPath := filepath.Join(corruptDir, "bad.json")
	if err := os.WriteFile(corruptPath, []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	corruptInfo, err := Inspect(corruptDir)
	if err != nil || corruptInfo.CorruptFiles != 1 {
		t.Fatalf("corrupt inspect = (%+v, %v)", corruptInfo, err)
	}
	if _, err := Repair(corruptDir); err == nil {
		t.Fatal("repair of corrupt snapshot must fail")
	}
	if raw, err := os.ReadFile(corruptPath); err != nil || string(raw) != "{broken" {
		t.Fatalf("corrupt snapshot modified: %q %v", raw, err)
	}
}
