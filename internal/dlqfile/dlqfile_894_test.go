package dlqfile

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 回归 #894：CompactFile 在 trimToMaxBytes 成功后必须清理遗留的轮转临时文件，
// max_records 必须按有效记录数而非行号（含空行）裁剪；Writer.Prune 必须使用
// 注入时钟并同步缓存统计。

func assertNoDLQFileTemps894(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir(%s): %v", dir, err)
	}
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".tmp") {
			t.Fatalf("leftover temp file after compaction/prune: %s", entry.Name())
		}
	}
}

func TestCompactFileTrimRemovesAllTempFiles894(t *testing.T) {
	now := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)

	t.Run("direct CompactFile trim cleans rotate temp", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "handler.jsonl")
		content := "{\"seq\":1}\n{\"seq\":2}\n{\"seq\":3}\n"
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		stats, err := CompactFile(path, Policy{MaxRecords: -1, MaxBytes: 20, MaxAge: -1}, func() time.Time { return now }, nil)
		if err != nil {
			t.Fatalf("CompactFile: %v", err)
		}
		if stats.Records != 2 || stats.Bytes != 20 {
			t.Fatalf("stats after trim = %+v, want 2 records / 20 bytes", stats)
		}
		got := readSeqs(t, path)
		if len(got) != 2 || got[0].Seq != 2 || got[1].Seq != 3 {
			t.Fatalf("records after trim = %+v, want seq 2,3", got)
		}
		assertNoDLQFileTemps894(t, dir)
	})

	t.Run("writer append rotation trim cleans rotate temp", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "handler.jsonl")
		w := NewWriter(path, Policy{MaxRecords: -1, MaxBytes: 12, MaxAge: -1}, func() time.Time { return now }, nil)
		if err := w.Append([]byte(`{"seq":1}`)); err != nil {
			t.Fatalf("Append seq 1: %v", err)
		}
		if err := w.Append([]byte(`{"seq":2}`)); err != nil {
			t.Fatalf("Append seq 2: %v", err)
		}
		raw := mustReadDLQFile894(t, path)
		if string(raw) != "{\"seq\":2}\n" {
			t.Fatalf("file after trim rotation = %q, want only seq 2", raw)
		}
		if stats, err := ScanFile(path, nil); err != nil || stats.Records != 1 || stats.Bytes != 10 {
			t.Fatalf("stats after writer trim = (%+v, %v), want 1 record / 10 bytes", stats, err)
		}
		assertNoDLQFileTemps894(t, dir)

		// 再次追加再次触发 trim，仍只保留最新记录且无临时文件残留。
		if err := w.Append([]byte(`{"seq":3}`)); err != nil {
			t.Fatalf("Append seq 3: %v", err)
		}
		raw = mustReadDLQFile894(t, path)
		if string(raw) != "{\"seq\":3}\n" {
			t.Fatalf("file after second trim rotation = %q, want only seq 3", raw)
		}
		assertNoDLQFileTemps894(t, dir)
	})

	t.Run("trim ErrRecordTooLarge preserves active file and cleans temp", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "handler.jsonl")
		line := strings.Repeat("x", 40) + "\n"
		if err := os.WriteFile(path, []byte(line), 0o600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		_, err := CompactFile(path, Policy{MaxRecords: -1, MaxBytes: 10, MaxAge: -1}, func() time.Time { return now }, nil)
		if !errors.Is(err, ErrRecordTooLarge) {
			t.Fatalf("CompactFile oversized trim error = %v, want ErrRecordTooLarge", err)
		}
		if after := mustReadDLQFile894(t, path); string(after) != line {
			t.Fatalf("failed trim modified active file: %q", after)
		}
		assertNoDLQFileTemps894(t, dir)
	})

	t.Run("archive failure cleans temp files and preserves active file", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "handler.jsonl")
		content := "{\"seq\":1}\n{\"seq\":2}\n"
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		blocker := filepath.Join(dir, "archive-blocker")
		if err := os.WriteFile(blocker, []byte("not a directory"), 0o600); err != nil {
			t.Fatalf("WriteFile blocker: %v", err)
		}
		_, err := CompactFile(path, Policy{
			MaxRecords: 1, MaxBytes: -1, MaxAge: -1, ArchiveDir: blocker,
		}, func() time.Time { return now }, nil)
		if err == nil {
			t.Fatal("CompactFile with blocked archive dir succeeded")
		}
		if after := mustReadDLQFile894(t, path); string(after) != content {
			t.Fatalf("failed archive compaction modified active file: %q", after)
		}
		assertNoDLQFileTemps894(t, dir)
	})
}

func TestCompactFileMaxRecordsIgnoresBlankLines894(t *testing.T) {
	now := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	clock := func() time.Time { return now }

	t.Run("blank lines do not consume max_records skip budget", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "handler.jsonl")
		lines := make([][]byte, 5)
		for i := range lines {
			lines[i] = makeLine(t, now.Add(time.Duration(i)*time.Minute), i)
		}
		var input bytes.Buffer
		input.WriteString("\n")
		input.Write(lines[0])
		input.WriteString("\n\n")
		input.Write(lines[1])
		input.WriteByte('\n')
		input.Write(lines[2])
		input.WriteString("\n\n")
		input.Write(lines[3])
		input.WriteByte('\n')
		input.Write(lines[4])
		input.WriteString("\n\n")
		if err := os.WriteFile(path, input.Bytes(), 0o600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		before, err := ScanFile(path, lineTime)
		if err != nil || before.Records != 5 {
			t.Fatalf("initial stats = (%+v, %v), want 5 records", before, err)
		}

		policy := Policy{MaxRecords: 3, MaxBytes: -1, MaxAge: -1}
		stats, err := CompactFile(path, policy, clock, lineTime)
		if err != nil {
			t.Fatalf("CompactFile: %v", err)
		}
		if stats.Records != 3 || stats.Malformed != 0 || stats.TornTail {
			t.Fatalf("stats after max_records = %+v, want 3 valid records", stats)
		}
		got := readSeqs(t, path)
		if len(got) != 3 || got[0].Seq != 2 || got[1].Seq != 3 || got[2].Seq != 4 {
			t.Fatalf("records after max_records with blanks = %+v, want seq 2,3,4", got)
		}
		raw := mustReadDLQFile894(t, path)
		if len(raw) == 0 || raw[len(raw)-1] != '\n' {
			t.Fatalf("compacted file does not end with newline: %q", raw)
		}
		for i, line := range bytes.Split(bytes.TrimSuffix(raw, []byte("\n")), []byte("\n")) {
			if len(bytes.TrimSpace(line)) == 0 {
				t.Fatalf("blank line %d left in compacted file: %q", i+1, raw)
			}
		}
		assertNoDLQFileTemps894(t, dir)

		// 重复裁剪幂等。
		again, err := CompactFile(path, policy, clock, lineTime)
		if err != nil || again.Records != 3 || again.Bytes != stats.Bytes {
			t.Fatalf("repeat CompactFile = (%+v, %v), want idempotent 3 records", again, err)
		}
		if gotAgain := readSeqs(t, path); len(gotAgain) != 3 || gotAgain[0].Seq != 2 {
			t.Fatalf("records after repeat compaction = %+v", gotAgain)
		}
		assertNoDLQFileTemps894(t, dir)

		// 重开 writer 后继续追加遵守同一 max_records 约束。
		w := NewWriter(path, policy, clock, lineTime)
		if err := w.Append(makeLine(t, now.Add(10*time.Minute), 5)); err != nil {
			t.Fatalf("writer Append after compaction: %v", err)
		}
		got = readSeqs(t, path)
		if len(got) != 3 || got[0].Seq != 3 || got[1].Seq != 4 || got[2].Seq != 5 {
			t.Fatalf("records after reopen+append = %+v, want seq 3,4,5", got)
		}
		assertNoDLQFileTemps894(t, dir)
	})

	t.Run("records equal max_records drops only blank lines", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "handler.jsonl")
		var input bytes.Buffer
		input.WriteString("\n\n")
		input.Write(makeLine(t, now, 0))
		input.WriteString("\n\n")
		input.Write(makeLine(t, now, 1))
		input.WriteString("\n\n")
		if err := os.WriteFile(path, input.Bytes(), 0o600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		stats, err := CompactFile(path, Policy{MaxRecords: 2, MaxBytes: -1, MaxAge: -1}, clock, lineTime)
		if err != nil || stats.Records != 2 {
			t.Fatalf("CompactFile = (%+v, %v), want both records kept", stats, err)
		}
		got := readSeqs(t, path)
		if len(got) != 2 || got[0].Seq != 0 || got[1].Seq != 1 {
			t.Fatalf("records = %+v, want seq 0,1", got)
		}
		raw := mustReadDLQFile894(t, path)
		if bytes.Contains(raw, []byte("\n\n")) || bytes.HasPrefix(raw, []byte("\n")) {
			t.Fatalf("blank lines remained after compaction: %q", raw)
		}
		assertNoDLQFileTemps894(t, dir)
	})

	t.Run("blank lines only becomes empty file", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "handler.jsonl")
		if err := os.WriteFile(path, []byte("\n  \n\t\n\n"), 0o600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		stats, err := CompactFile(path, Policy{MaxRecords: 2, MaxBytes: -1, MaxAge: -1}, clock, lineTime)
		if err != nil {
			t.Fatalf("CompactFile blank-only: %v", err)
		}
		if stats.Records != 0 || stats.Bytes != 0 {
			t.Fatalf("blank-only stats = %+v, want empty file", stats)
		}
		if raw := mustReadDLQFile894(t, path); len(raw) != 0 {
			t.Fatalf("blank-only file after compaction = %q, want empty", raw)
		}
		if _, err := CompactFile(path, Policy{MaxRecords: 2, MaxBytes: -1, MaxAge: -1}, clock, lineTime); err != nil {
			t.Fatalf("repeat CompactFile blank-only: %v", err)
		}
		assertNoDLQFileTemps894(t, dir)
	})
}

func TestWriterPruneUsesClockRefreshesCachedStats894(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "handler.jsonl")
	now0 := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	now := now0
	w := NewWriter(path, Policy{MaxRecords: 10, MaxBytes: -1, MaxAge: -1}, func() time.Time { return now }, lineTime)
	for i := range 4 {
		if err := w.Append(makeLine(t, now0.Add(time.Duration(i)*time.Minute), i)); err != nil {
			t.Fatalf("Append %d: %v", i, err)
		}
	}

	stats, err := w.Prune(Policy{MaxRecords: 2, MaxBytes: -1, MaxAge: -1})
	if err != nil {
		t.Fatalf("Writer.Prune max_records: %v", err)
	}
	if stats.Records != 2 {
		t.Fatalf("Prune stats = %+v, want 2 records", stats)
	}
	got := readSeqs(t, path)
	if len(got) != 2 || got[0].Seq != 2 || got[1].Seq != 3 {
		t.Fatalf("records after prune = %+v, want seq 2,3", got)
	}
	// 缓存统计必须与裁剪后的磁盘文件一致，否则后续 Append 会基于过期计数决策。
	if w.records != stats.Records || w.bytes != stats.Bytes {
		t.Fatalf("cached records/bytes = %d/%d, want %d/%d", w.records, w.bytes, stats.Records, stats.Bytes)
	}
	if !w.oldest.Equal(now0.Add(2*time.Minute)) || !w.newest.Equal(now0.Add(3*time.Minute)) {
		t.Fatalf("cached oldest/newest = %s/%s, want %s/%s",
			w.oldest, w.newest, now0.Add(2*time.Minute), now0.Add(3*time.Minute))
	}
	if !w.initialized || w.tornTail {
		t.Fatalf("writer state initialized=%t tornTail=%t, want true/false", w.initialized, w.tornTail)
	}
	assertNoDLQFileTemps894(t, dir)

	now = now0.Add(4 * time.Minute)
	if err := w.Append(makeLine(t, now, 4)); err != nil {
		t.Fatalf("Append after prune: %v", err)
	}
	if w.records != 3 || w.bytes != stats.Bytes+int64(len(makeLine(t, now, 4))+1) {
		t.Fatalf("cached stats after append = %d/%d, want 3/%d", w.records, w.bytes, stats.Bytes+int64(len(makeLine(t, now, 4))+1))
	}
	got = readSeqs(t, path)
	if len(got) != 3 || got[0].Seq != 2 || got[2].Seq != 4 {
		t.Fatalf("records after append = %+v, want seq 2,3,4", got)
	}

	// 年龄裁剪必须使用 Writer 注入时钟；旧真实时间不会把 2030 年记录判为过期。
	now = now0.Add(24 * time.Hour)
	stats, err = w.Prune(Policy{MaxRecords: -1, MaxBytes: -1, MaxAge: time.Hour})
	if err != nil {
		t.Fatalf("Writer.Prune max_age: %v", err)
	}
	if stats.Records != 0 {
		t.Fatalf("age prune stats = %+v, want 0 records", stats)
	}
	if w.records != 0 || w.bytes != 0 || !w.oldest.IsZero() || !w.newest.IsZero() {
		t.Fatalf("cached stats after age prune = records %d bytes %d oldest %s newest %s, want zero",
			w.records, w.bytes, w.oldest, w.newest)
	}
	assertNoDLQFileTemps894(t, dir)

	// 零策略使用 Writer 打开时的策略；负 max_age 禁用年龄裁剪。
	if err := w.Append(makeLine(t, now, 5)); err != nil {
		t.Fatalf("Append after age prune: %v", err)
	}
	if stats, err = w.Prune(Policy{}); err != nil || stats.Records != 1 || w.records != 1 {
		t.Fatalf("zero-policy Prune = (%+v, %v), cache records=%d; want 1", stats, err, w.records)
	}
	now = now.Add(100 * time.Hour)
	if err := w.Append(makeLine(t, now, 6)); err != nil {
		t.Fatalf("Append before negative-age prune: %v", err)
	}
	if stats, err = w.Prune(Policy{MaxRecords: -1, MaxBytes: -1, MaxAge: -1}); err != nil || stats.Records != 2 || w.records != 2 {
		t.Fatalf("negative-age Prune = (%+v, %v), cache records=%d; want 2", stats, err, w.records)
	}
	got = readSeqs(t, path)
	if len(got) != 2 || got[0].Seq != 5 || got[1].Seq != 6 {
		t.Fatalf("records after negative-age prune = %+v, want seq 5,6", got)
	}
	assertNoDLQFileTemps894(t, dir)
}

func mustReadDLQFile894(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", path, err)
	}
	return raw
}
