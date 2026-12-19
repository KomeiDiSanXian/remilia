package sqlitestore

import (
	"context"
	"crypto/sha256"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/state"
)

func TestInspectFileReadOnlyCountsAndIntegrity(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "state.db")
	store, err := Open(Config{Path: path})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Put(ctx, "ns-a", "k1", []byte("v1")); err != nil {
		t.Fatal(err)
	}
	if err := store.Put(ctx, "ns-a", "k2", []byte("v2"), state.WithTTL(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := store.Put(ctx, "ns-b", "k3", []byte("v3")); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	before := hashDirFiles(t, dir)
	info, err := InspectFile(ctx, path)
	if err != nil {
		t.Fatalf("InspectFile: %v", err)
	}
	if !info.Exists || !info.IntegrityOK || !info.SchemaOK || info.Rows != 3 || info.LiveRows != 3 || info.Namespaces != 2 {
		t.Fatalf("inspect info = %+v", info)
	}
	after := hashDirFiles(t, dir)
	if len(before) != len(after) {
		t.Fatalf("InspectFile changed file set: before=%v after=%v", before, after)
	}
	for name, sum := range before {
		if after[name] != sum {
			t.Fatalf("InspectFile modified %s", name)
		}
	}
	// 损坏/非 SQLite 文件返回错误或 integrity 失败。
	bad := filepath.Join(t.TempDir(), "bad.db")
	if err := os.WriteFile(bad, []byte("not a sqlite database at all"), 0o600); err != nil {
		t.Fatal(err)
	}
	badInfo, badErr := InspectFile(ctx, bad)
	if badErr == nil && badInfo.IntegrityOK {
		t.Fatalf("corrupt DB reported healthy: %+v", badInfo)
	}
	if _, err := InspectFile(ctx, filepath.Join(t.TempDir(), "missing.db")); !os.IsNotExist(err) {
		t.Fatalf("missing DB error = %v, want os.ErrNotExist", err)
	}
}

func hashDirFiles(t *testing.T, dir string) map[string][32]byte {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	out := make(map[string][32]byte)
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		out[entry.Name()] = sha256.Sum256(raw)
	}
	return out
}
