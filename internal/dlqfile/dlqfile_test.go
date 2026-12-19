package dlqfile

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

// 回归 #648：DLQ JSONL 有界保留（max_bytes/max_records/max_age/archive）与原子轮转。

type testLine struct {
	Time string `json:"time"`
	Seq  int    `json:"seq"`
}

func lineTime(raw []byte) (time.Time, error) {
	var rec testLine
	if err := jsonx.Unmarshal(raw, &rec); err != nil {
		return time.Time{}, err
	}
	if rec.Time == "" {
		return time.Time{}, errors.New("missing time")
	}
	return time.Parse(time.RFC3339Nano, rec.Time)
}

func makeLine(t *testing.T, at time.Time, seq int) []byte {
	t.Helper()
	raw, err := jsonx.Marshal(testLine{Time: at.UTC().Format(time.RFC3339Nano), Seq: seq})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func readSeqs(t *testing.T, path string) []testLine {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var out []testLine
	for line := range bytes.SplitSeq(bytes.TrimSpace(raw), []byte("\n")) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var rec testLine
		if err := jsonx.Unmarshal(line, &rec); err != nil {
			t.Fatalf("decode %q: %v", line, err)
		}
		out = append(out, rec)
	}
	return out
}

func TestWriterRetentionMaxRecordsBytesAgeAndArchive(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	path := filepath.Join(t.TempDir(), "dlq.jsonl")
	archiveDir := filepath.Join(t.TempDir(), "archive")
	policy := Policy{MaxRecords: 3, MaxBytes: 4096, MaxAge: time.Hour, ArchiveDir: archiveDir, MaxArchives: 2}
	w := NewWriter(path, policy, func() time.Time { return now }, lineTime)
	for i := range 5 {
		if err := w.Append(makeLine(t, now, i)); err != nil {
			t.Fatalf("Append %d: %v", i, err)
		}
	}
	got := readSeqs(t, path)
	if len(got) != 3 || got[0].Seq != 2 || got[2].Seq != 4 {
		t.Fatalf("records after max_records rotation = %+v, want seq 2..4", got)
	}
	archives, err := os.ReadDir(archiveDir)
	if err != nil || len(archives) == 0 {
		t.Fatalf("archive files = %v err=%v, want >=1", archives, err)
	}
	// 年龄保留：时钟推进超过 max_age 后新追加触发裁剪，仅保留新记录（以及新时钟下的记录）。
	now = now.Add(3 * time.Hour)
	if err := w.Append(makeLine(t, now, 99)); err != nil {
		t.Fatalf("Append after age: %v", err)
	}
	got = readSeqs(t, path)
	if len(got) != 1 || got[0].Seq != 99 {
		t.Fatalf("records after age rotation = %+v, want only seq 99", got)
	}
	// 归档数量有界。
	for i := range 4 {
		now = now.Add(2 * time.Hour)
		if err := w.Append(makeLine(t, now, 100+i)); err != nil {
			t.Fatalf("Append archive %d: %v", i, err)
		}
	}
	archives, err = os.ReadDir(archiveDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(archives) > 2 {
		t.Fatalf("archives = %d, want <= 2", len(archives))
	}
	stats, err := ScanFile(path, lineTime)
	if err != nil || stats.Records == 0 {
		t.Fatalf("ScanFile = (%+v, %v)", stats, err)
	}
}

func TestWriterMaxBytesAndOversizedRecordPreservesFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dlq.jsonl")
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	line := makeLine(t, now, 1)
	// 限制为约 2 条记录，追加 5 条后文件仍受 max_bytes 约束。
	policy := Policy{MaxRecords: -1, MaxBytes: int64(len(line)+1) * 2, MaxAge: -1}
	w := NewWriter(path, policy, func() time.Time { return now }, lineTime)
	for i := range 5 {
		if err := w.Append(makeLine(t, now, i)); err != nil {
			t.Fatal(err)
		}
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() > policy.MaxBytes {
		t.Fatalf("size=%d > max_bytes=%d", info.Size(), policy.MaxBytes)
	}
	before, _ := os.ReadFile(path)
	tooBig := append([]byte(`{"time":"`), bytes.Repeat([]byte("x"), int(policy.MaxBytes))...)
	tooBig = append(tooBig, []byte(`"}`)...)
	if err := w.Append(tooBig); !errors.Is(err, ErrRecordTooLarge) {
		t.Fatalf("oversized Append err = %v, want ErrRecordTooLarge", err)
	}
	after, _ := os.ReadFile(path)
	if !bytes.Equal(before, after) {
		t.Fatal("oversized record modified existing DLQ bytes")
	}
}

func TestWriterTornTailRepairAndMalformedCompleteLine(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dlq.jsonl")
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	first := makeLine(t, now, 1)
	initial := append(append([]byte("garbage-line\n"), first...), []byte("\n{\"time\":\"2026-01-01")...)
	if err := os.WriteFile(path, initial, 0o600); err != nil {
		t.Fatal(err)
	}
	policy := Policy{MaxRecords: 10, MaxBytes: 4096, MaxAge: -1}
	w := NewWriter(path, policy, func() time.Time { return now }, lineTime)
	if err := w.Append(makeLine(t, now, 2)); err != nil {
		t.Fatalf("Append after torn tail: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(raw, []byte("garbage-line\n"+string(first)+"\n")) {
		t.Fatalf("complete prefix lost/rewritten: %q", raw)
	}
	if bytes.Contains(raw, []byte("2026-01-01\n")) || strings.HasSuffix(string(raw), `{"time":"2026-01-01`) {
		t.Fatalf("torn tail not removed: %q", raw)
	}
	if stats, err := ScanFile(path, lineTime); err != nil || stats.TornTail || stats.Malformed != 1 || stats.Records != 3 {
		t.Fatalf("stats = (%+v, %v), want 3 records (1 malformed), no torn tail", stats, err)
	}
}

func TestPruneFailurePreservesActiveFileAndDisabledRepairsTornTail(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "dlq.jsonl")
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var buf bytes.Buffer
	for i := range 4 {
		buf.Write(makeLine(t, now, i))
		buf.WriteByte('\n')
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	// 归档目录被普通文件占用：归档创建失败时活跃文件必须保持原字节。
	blocker := filepath.Join(dir, "archive-file")
	if err := os.WriteFile(blocker, []byte("block"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := PruneFile(path, Policy{MaxRecords: 1, MaxBytes: -1, MaxAge: -1, ArchiveDir: blocker}, func() time.Time { return now }, lineTime); err == nil {
		t.Fatal("PruneFile with blocked archive dir succeeded")
	}
	after, _ := os.ReadFile(path)
	if !bytes.Equal(after, buf.Bytes()) {
		t.Fatal("failed prune modified active file")
	}
	// Disabled 策略也修复撕裂尾（半帧不是有效记录）。
	torn := append(append([]byte(nil), buf.Bytes()...), []byte("{\"time\":")...)
	if err := os.WriteFile(path, torn, 0o600); err != nil {
		t.Fatal(err)
	}
	stats, err := PruneFile(path, DisabledPolicy(), func() time.Time { return now }, lineTime)
	if err != nil || stats.TornTail || stats.Records != 4 {
		t.Fatalf("disabled prune stats = (%+v, %v), want repaired 4 records", stats, err)
	}
}

func TestWriterConcurrentAppendAndScan(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dlq.jsonl")
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	w := NewWriter(path, Policy{MaxRecords: 50, MaxBytes: 1 << 20, MaxAge: -1}, func() time.Time { return now }, lineTime)
	const workers = 16
	const perWorker = 10
	var wg sync.WaitGroup
	start := make(chan struct{})
	for worker := range workers {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			<-start
			for i := range perWorker {
				if err := w.Append(makeLine(t, now, worker*perWorker+i)); err != nil {
					t.Errorf("Append: %v", err)
				}
			}
		}(worker)
	}
	close(start)
	wg.Wait()
	stats, err := ScanFile(path, lineTime)
	if err != nil || stats.TornTail || stats.Malformed != 0 || stats.Records > 50 || stats.Records == 0 {
		t.Fatalf("concurrent stats = (%+v, %v), want bounded valid records <= 50", stats, err)
	}
}
