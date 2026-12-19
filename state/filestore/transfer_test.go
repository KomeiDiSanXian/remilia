package filestore

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/state"
)

func TestFilestoreExporterReplaceScopePreservesTTLAndUnicode(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "state")
	store, err := Open(Config{Dir: dir})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	future := time.Now().Add(time.Hour).UTC().Truncate(time.Millisecond)
	if err := store.Put(ctx, "acct/fsm", "会话", []byte("值"), state.WithTTL(time.Hour)); err != nil {
		t.Fatalf("Put TTL: %v", err)
	}
	if err := store.Put(ctx, "acct/fsm", "empty", nil); err != nil {
		t.Fatalf("Put empty: %v", err)
	}
	if err := store.Put(ctx, "acct/other", "k", []byte("v")); err != nil {
		t.Fatalf("Put other: %v", err)
	}
	namespaces, err := store.ListNamespaces(ctx)
	if err != nil {
		t.Fatalf("ListNamespaces: %v", err)
	}
	if len(namespaces) != 2 || namespaces[0] != "acct/fsm" || namespaces[1] != "acct/other" {
		t.Fatalf("ListNamespaces = %v", namespaces)
	}
	entries, err := store.ExportNamespace(ctx, "acct/fsm")
	if err != nil {
		t.Fatalf("ExportNamespace: %v", err)
	}
	if len(entries) != 2 || entries[0].Key != "empty" || entries[0].Value == nil || len(entries[1].Value) != len("值") {
		t.Fatalf("ExportNamespace = %+v", entries)
	}
	if entries[1].ExpiresAt == nil || !entries[1].ExpiresAt.After(time.Now()) {
		t.Fatalf("exported TTL missing: %+v", entries[1])
	}
	_ = future
	// ReplaceScope 替换整个 store，写入精确 ExpiresAt 并跳过过期项。
	expiry := time.Now().Add(30 * time.Minute).UTC().Truncate(time.Nanosecond)
	past := time.Now().Add(-time.Minute)
	if err := store.ReplaceScope(ctx, "", []state.Entry{
		{Namespace: "new/ns", Key: "ttl", Value: []byte("v2"), ExpiresAt: &expiry},
		{Namespace: "new/ns", Key: "nil", Value: nil},
		{Namespace: "new/ns", Key: "dead", Value: []byte("x"), ExpiresAt: &past},
	}); err != nil {
		t.Fatalf("ReplaceScope: %v", err)
	}
	if _, err := store.Get(ctx, "acct/fsm", "会话"); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("old entry after replace = %v, want ErrNotFound", err)
	}
	if _, err := store.Get(ctx, "new/ns", "dead"); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("expired entry written: %v", err)
	}
	gotEntries, err := store.ExportNamespace(ctx, "new/ns")
	if err != nil {
		t.Fatalf("ExportNamespace new: %v", err)
	}
	if len(gotEntries) != 2 || gotEntries[0].Key != "nil" || gotEntries[1].ExpiresAt == nil || !gotEntries[1].ExpiresAt.Equal(expiry) {
		t.Fatalf("new entries = %+v", gotEntries)
	}
	// 重开验证磁盘快照已替换且无残留临时/旧目录。
	reopened, err := Open(Config{Dir: dir})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	ns, err := reopened.ListNamespaces(ctx)
	if err != nil || len(ns) != 1 || ns[0] != "new/ns" {
		t.Fatalf("reopened namespaces = (%v, %v)", ns, err)
	}
	if leftovers := replaceLeftovers(t, dir); len(leftovers) != 0 {
		t.Fatalf("leftover staging/journal entries: %v", leftovers)
	}
	if err := store.ReplaceScope(ctx, "prefix", nil); !errors.Is(err, state.ErrUnsupportedOperation) {
		t.Fatalf("ReplaceScope prefix error = %v, want ErrUnsupportedOperation", err)
	}
}

func TestFilestoreReplaceScopeFaultsPreserveOldOrCommitCompleteTarget(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name      string
		op        string
		wantErr   bool
		wantValue string
	}{
		{"prepared", "replace.prepared", true, "old"},
		{"old-moved", "replace.old_moved", true, "old"},
		{"activated", "replace.activated", false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "state")
			store, err := Open(Config{Dir: dir})
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			if err := store.Put(ctx, "ns", "k", []byte("old")); err != nil {
				t.Fatalf("Put old: %v", err)
			}
			store.replaceHook = func(op string) error {
				if op == tc.op {
					return storeENOSPC
				}
				return nil
			}
			err = store.ReplaceScope(ctx, "", []state.Entry{{Namespace: "ns", Key: "k", Value: []byte("new")}})
			if tc.wantErr {
				if !errors.Is(err, storeENOSPC) {
					t.Fatalf("ReplaceScope error = %v, want ENOSPC", err)
				}
				got, getErr := store.Get(ctx, "ns", "k")
				if getErr != nil || string(got) != "old" {
					t.Fatalf("old target after failed replace = (%q, %v), want old", got, getErr)
				}
				reopened, err := Open(Config{Dir: dir})
				if err != nil {
					t.Fatalf("reopen after failed replace: %v", err)
				}
				got, getErr = reopened.Get(ctx, "ns", "k")
				if getErr != nil || string(got) != "old" {
					t.Fatalf("reopened after failed replace = (%q, %v), want old", got, getErr)
				}
				if leftovers := replaceLeftovers(t, dir); len(leftovers) != 0 {
					t.Fatalf("failed replace leaked journal/stage/old: %v", leftovers)
				}
				return
			}
			if err == nil {
				t.Fatal("ReplaceScope activated fault unexpectedly succeeded")
			}
			// 激活完成后失败：新目标已经是完整快照，下一次 Open/ReplaceScope 恢复清理旧目录与 journal。
			reopened, err := Open(Config{Dir: dir})
			if err != nil {
				t.Fatalf("Open recovery: %v", err)
			}
			got, getErr := reopened.Get(ctx, "ns", "k")
			if getErr != nil || string(got) != "new" {
				t.Fatalf("recovered activated target = (%q, %v), want new", got, getErr)
			}
			if leftovers := replaceLeftovers(t, dir); len(leftovers) != 0 {
				t.Fatalf("recovery leaked journal/stage/old: %v", leftovers)
			}
		})
	}
}

// TestFilestoreReplaceScopeActivatedFailureInvalidatesStaleCache603 覆盖 #603：
// 激活 rename 成功后即使 journal/清理/fault 失败，内存缓存也必须立即失效，
// 读取与后续写入只能作用于新激活快照，不能继续提供旧值或把旧缓存写回磁盘。
func TestFilestoreReplaceScopeActivatedFailureInvalidatesStaleCache603(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "state")
	store, err := Open(Config{Dir: dir})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := store.Put(ctx, "ns", "old", []byte("old-value")); err != nil {
		t.Fatalf("Put old: %v", err)
	}
	// 触发懒加载，使旧 namespace 缓存存在。
	if got, err := store.Get(ctx, "ns", "old"); err != nil || string(got) != "old-value" {
		t.Fatalf("Get old before replace = (%q, %v)", got, err)
	}
	store.replaceHook = func(op string) error {
		if op == "replace.activated" {
			return storeENOSPC
		}
		return nil
	}
	err = store.ReplaceScope(ctx, "", []state.Entry{{Namespace: "ns", Key: "new", Value: []byte("new-value")}})
	if !errors.Is(err, storeENOSPC) {
		t.Fatalf("ReplaceScope error = %v, want ENOSPC", err)
	}
	if got, err := store.Get(ctx, "ns", "new"); err != nil || string(got) != "new-value" {
		t.Fatalf("Get new after activated failure = (%q, %v), want new-value", got, err)
	}
	if _, err := store.Get(ctx, "ns", "old"); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("Get old after activated failure = %v, want ErrNotFound", err)
	}
	// 后续写入不得用旧缓存覆盖新激活目录中已有的 new key。
	if err := store.Put(ctx, "ns", "after", []byte("after-value")); err != nil {
		t.Fatalf("Put after activated failure: %v", err)
	}
	reopened, err := Open(Config{Dir: dir})
	if err != nil {
		t.Fatalf("Open recovery: %v", err)
	}
	for key, want := range map[string]string{"new": "new-value", "after": "after-value"} {
		got, err := reopened.Get(ctx, "ns", key)
		if err != nil || string(got) != want {
			t.Fatalf("reopened Get %s = (%q, %v), want %q", key, got, err, want)
		}
	}
	if _, err := reopened.Get(ctx, "ns", "old"); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("reopened Get old = %v, want ErrNotFound", err)
	}
	if leftovers := replaceLeftovers(t, dir); len(leftovers) != 0 {
		t.Fatalf("recovery leaked journal/stage/old: %v", leftovers)
	}
}

func TestFilestoreReplaceScopeRenameFailureRollsBackOldTarget(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "state")
	store, err := Open(Config{Dir: dir})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := store.Put(ctx, "ns", "k", []byte("old")); err != nil {
		t.Fatal(err)
	}
	calls := 0
	store.replaceRename = func(oldPath, newPath string) error {
		calls++
		// 第二次 rename 是从 stage 激活到 target；注入失败验证旧目标恢复。
		if calls == 2 {
			return storeENOSPC
		}
		return os.Rename(oldPath, newPath)
	}
	if err := store.ReplaceScope(ctx, "", []state.Entry{{Namespace: "ns", Key: "k", Value: []byte("new")}}); !errors.Is(err, storeENOSPC) {
		t.Fatalf("ReplaceScope error = %v, want ENOSPC", err)
	}
	got, err := store.Get(ctx, "ns", "k")
	if err != nil || string(got) != "old" {
		t.Fatalf("old target after activation failure = (%q, %v), want old", got, err)
	}
	if leftovers := replaceLeftovers(t, dir); len(leftovers) != 0 {
		t.Fatalf("activation failure leaked journal/stage/old: %v", leftovers)
	}
	store.replaceRename = nil
	if err := store.ReplaceScope(ctx, "", []state.Entry{{Namespace: "ns", Key: "k", Value: []byte("new")}}); err != nil {
		t.Fatalf("retry ReplaceScope: %v", err)
	}
	got, err = store.Get(ctx, "ns", "k")
	if err != nil || string(got) != "new" {
		t.Fatalf("retried target = (%q, %v), want new", got, err)
	}
}

func TestFilestoreReplaceScopeRecoversCrashJournals(t *testing.T) {
	ctx := context.Background()
	t.Run("old-moved-before-stage-rename-rolls-back", func(t *testing.T) {
		base := t.TempDir()
		dir := filepath.Join(base, "state")
		oldStore, err := Open(Config{Dir: dir})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		if err := oldStore.Put(ctx, "ns", "k", []byte("old")); err != nil {
			t.Fatal(err)
		}
		stage := filepath.Join(base, ".state.stage-crash1")
		newStore, err := Open(Config{Dir: stage})
		if err != nil {
			t.Fatalf("Open stage: %v", err)
		}
		if err := newStore.Put(ctx, "ns", "k", []byte("new")); err != nil {
			t.Fatal(err)
		}
		oldDir := filepath.Join(base, ".state.old-crash1")
		if err := os.Rename(dir, oldDir); err != nil {
			t.Fatalf("rename old: %v", err)
		}
		writeReplaceJournal(replaceJournalPath(dir), replaceJournal{
			Phase: replacePhaseOldMoved, Target: dir, Stage: stage, Old: oldDir, HadTarget: true,
		})
		recovered, err := Open(Config{Dir: dir})
		if err != nil {
			t.Fatalf("Open recovery: %v", err)
		}
		got, err := recovered.Get(ctx, "ns", "k")
		if err != nil || string(got) != "old" {
			t.Fatalf("recovered target = (%q, %v), want old rollback", got, err)
		}
		if _, err := os.Stat(stage); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("stage not cleaned: %v", err)
		}
		if _, err := os.Stat(oldDir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("old dir not cleaned: %v", err)
		}
	})
	t.Run("activated-before-journal-cleanup-commits-new", func(t *testing.T) {
		base := t.TempDir()
		dir := filepath.Join(base, "state")
		oldStore, err := Open(Config{Dir: dir})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		if err := oldStore.Put(ctx, "ns", "k", []byte("old")); err != nil {
			t.Fatal(err)
		}
		oldDir := filepath.Join(base, ".state.old-crash2")
		if err := os.Rename(dir, oldDir); err != nil {
			t.Fatalf("rename old: %v", err)
		}
		stage := filepath.Join(base, ".state.stage-crash2")
		stageStore, err := Open(Config{Dir: stage})
		if err != nil {
			t.Fatalf("Open stage: %v", err)
		}
		if err := stageStore.Put(ctx, "ns", "k", []byte("new")); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(stage, dir); err != nil {
			t.Fatalf("rename stage: %v", err)
		}
		writeReplaceJournal(replaceJournalPath(dir), replaceJournal{
			Phase: replacePhaseOldMoved, Target: dir, Stage: stage, Old: oldDir, HadTarget: true,
		})
		recovered, err := Open(Config{Dir: dir})
		if err != nil {
			t.Fatalf("Open recovery: %v", err)
		}
		got, err := recovered.Get(ctx, "ns", "k")
		if err != nil || string(got) != "new" {
			t.Fatalf("recovered target = (%q, %v), want new commit", got, err)
		}
		if _, err := os.Stat(oldDir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("old dir not cleaned after commit recovery: %v", err)
		}
	})
}

func replaceLeftovers(t *testing.T, dir string) []string {
	t.Helper()
	parent := filepath.Dir(dir)
	entries, err := os.ReadDir(parent)
	if err != nil {
		t.Fatalf("ReadDir(%s): %v", parent, err)
	}
	var out []string
	base := filepath.Base(dir)
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, "."+base+".stage-") ||
			strings.HasPrefix(name, "."+base+".old-") ||
			name == "."+base+".remilia-replace.json" ||
			strings.HasPrefix(name, ".remilia-journal-") {
			out = append(out, name)
		}
	}
	return out
}
