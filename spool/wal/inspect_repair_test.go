package wal

import (
	"context"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func TestInspectRepairTornTailOrphansAndHistoryTail(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	w, err := OpenConfig(Config{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Append(ctx, transport.Delivery{Receipt: "r1", Raw: transport.RawEvent{Payload: []byte(`{"x":1}`)}}); err != nil {
		t.Fatalf("Append: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	// 尾部追加半个 header（仅 4 字节魔数）模拟撕裂写。
	logPath := filepath.Join(dir, "wal.log")
	beforeBytes, _ := os.ReadFile(logPath)
	var partial [4]byte
	binary.BigEndian.PutUint32(partial[:], magic)
	f, err := os.OpenFile(logPath, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(partial[:]); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	// 压缩孤儿文件与历史归档撕裂尾部。
	if err := os.WriteFile(logPath+".tmp", []byte("orphan"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(logPath+".bak", []byte("orphan"), 0o600); err != nil {
		t.Fatal(err)
	}
	historyDir := filepath.Join(dir, "history")
	if err := os.MkdirAll(historyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	historyPath := filepath.Join(historyDir, "2026-12-19.jsonl")
	validLine := []byte(`{"receipt":"old","raw":{"payload":""}}` + "\n")
	if err := os.WriteFile(historyPath, append(validLine, []byte(`{"receipt":"torn`)...), 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := Inspect(dir)
	if err != nil {
		t.Fatalf("Inspect: %v", err)
	}
	if !info.Truncated || info.Records != 1 || info.Pending != 1 || info.OrphanTempFiles != 1 || info.OrphanBackupFiles != 1 ||
		info.HistoryFiles != 1 || info.HistoryBytes == 0 || !info.HistoryTornTail {
		t.Fatalf("inspect info = %+v", info)
	}
	// Inspect 不修改文件。
	if raw, _ := os.ReadFile(logPath); len(raw) != len(beforeBytes)+4 {
		t.Fatalf("Inspect changed wal.log size: %d want %d", len(raw), len(beforeBytes)+4)
	}
	if err := Repair(ctx, Config{Dir: dir}); err != nil {
		t.Fatalf("Repair: %v", err)
	}
	after, err := Inspect(dir)
	if err != nil {
		t.Fatalf("Inspect after repair: %v", err)
	}
	if after.Truncated || after.HistoryTornTail || after.OrphanTempFiles != 0 || after.OrphanBackupFiles != 0 ||
		after.Records != 1 || after.Pending != 1 || after.NextSeq != 1 {
		t.Fatalf("inspect after repair = %+v", after)
	}
	if _, err := os.Stat(logPath + ".tmp"); !os.IsNotExist(err) {
		t.Fatalf("tmp orphan remains: %v", err)
	}
	if _, err := os.Stat(logPath + ".bak"); !os.IsNotExist(err) {
		t.Fatalf("bak orphan remains: %v", err)
	}
	rawHistory, _ := os.ReadFile(historyPath)
	if string(rawHistory) != string(validLine) {
		t.Fatalf("history after repair = %q, want only valid line %q", rawHistory, validLine)
	}
	// 修复后 WAL 可正常重开并保留 pending delivery。
	w2, err := OpenConfig(Config{Dir: dir})
	if err != nil {
		t.Fatalf("Open after repair: %v", err)
	}
	defer func() { _ = w2.Close() }()
	if w2.Stats().Pending != 1 {
		t.Fatalf("pending after repair = %d, want 1", w2.Stats().Pending)
	}
}
