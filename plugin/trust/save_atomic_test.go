package trust_test

// Regression coverage for #485 (atomic lockfile save, failure cleanup and concurrent writers).

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/plugin/trust"
)

func lockfileForVersion(version string) *trust.Lockfile {
	lock := trust.NewLockfile()
	_ = lock.Set(trust.Entry{
		Name:           "plugin-a",
		Version:        version,
		Source:         trust.SourceBuiltin,
		ManifestSHA256: strings.Repeat("a", 64),
	})
	return lock
}

func assertNoTempFiles(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir(%s): %v", dir, err)
	}
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".tmp") || strings.Contains(entry.Name(), "-*.tmp") {
			t.Fatalf("temporary lockfile left behind: %s", entry.Name())
		}
	}
}

func TestSaveLockfileAtomicFailurePreservesExistingAndCleansTemp(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "plugin.lock")
	good := lockfileForVersion("1.0.0")
	if err := trust.SaveLockfile(path, good); err != nil {
		t.Fatalf("SaveLockfile initial: %v", err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile initial: %v", err)
	}

	// 无效 lockfile 在写盘前失败，既有文件必须原样保留。
	if err := trust.SaveLockfile(path, &trust.Lockfile{Schema: 99}); err == nil {
		t.Fatal("SaveLockfile accepted invalid schema")
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile after invalid save: %v", err)
	}
	if string(after) != string(before) {
		t.Fatalf("invalid save modified existing lockfile:\nbefore=%s\nafter=%s", before, after)
	}

	// 目标路径是目录时 rename 失败；必须清理临时文件并返回错误。
	targetDir := filepath.Join(dir, "target-dir")
	if err := os.Mkdir(targetDir, 0o700); err != nil {
		t.Fatalf("Mkdir target: %v", err)
	}
	if err := trust.SaveLockfile(targetDir, good); err == nil || !strings.Contains(err.Error(), "write lockfile") {
		t.Fatalf("SaveLockfile(directory) = %v, want write error", err)
	}
	assertNoTempFiles(t, dir)
}

func TestSaveLockfileConcurrentWritersLeaveValidCompleteFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "plugin.lock")
	const writers = 16
	start := make(chan struct{})
	errCh := make(chan error, writers)
	var wg sync.WaitGroup
	for i := range writers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			errCh <- trust.SaveLockfile(path, lockfileForVersion("1.0."+string(rune('a'+i))))
		}(i)
	}
	close(start)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		if err != nil {
			t.Fatalf("concurrent SaveLockfile: %v", err)
		}
	}
	loaded, err := trust.LoadLockfile(path)
	if err != nil {
		t.Fatalf("LoadLockfile after concurrent writes: %v", err)
	}
	entry, ok := loaded.Entry("plugin-a")
	if !ok || len(entry.Version) != len("1.0.a") || !strings.HasPrefix(entry.Version, "1.0.") {
		t.Fatalf("final lockfile entry = %+v, want one complete writer version", entry)
	}
	assertNoTempFiles(t, dir)
}
