package dlq

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

func testEvent(id string) event.Event {
	return event.Event{ID: id, DedupKey: "dedup-" + id, Kind: event.KindGroupMessage, Chat: event.Chat{ID: "g"}}
}

func readRecords(t *testing.T, path string) []Record {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", path, err)
	}
	var records []Record
	for i, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if line == "" {
			continue
		}
		var rec Record
		if err := jsonx.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("decode line %d %q: %v", i+1, line, err)
		}
		records = append(records, rec)
	}
	return records
}

// TestOpenValidationAndParentCreation 覆盖 #394：空路径、父路径被文件占用、目标为
// 目录以及嵌套目录自动创建。
func TestOpenValidationAndParentCreation(t *testing.T) {
	if _, err := Open(""); err == nil || !strings.Contains(err.Error(), "dlq: path is required") {
		t.Fatalf("Open(empty) error = %v", err)
	}
	blocker := filepath.Join(t.TempDir(), "blocked")
	if err := os.WriteFile(blocker, []byte("file"), 0o600); err != nil {
		t.Fatalf("WriteFile blocker: %v", err)
	}
	if _, err := Open(filepath.Join(blocker, "handler.jsonl")); err == nil || !strings.Contains(err.Error(), "dlq: mkdir") {
		t.Fatalf("Open(parent file) error = %v, want mkdir error", err)
	}
	dir := t.TempDir()
	if _, err := Open(dir); err == nil || !strings.Contains(err.Error(), "dlq: open") {
		t.Fatalf("Open(path is dir) error = %v, want open error", err)
	}

	path := filepath.Join(t.TempDir(), "nested", "deeper", "handler.jsonl")
	file, err := Open(path)
	if err != nil {
		t.Fatalf("Open nested: %v", err)
	}
	if file.Path() != path {
		t.Fatalf("Path = %q, want %q", file.Path(), path)
	}
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		t.Fatalf("created DLQ file stat = %+v, %v", info, err)
	}
	if err := file.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

// TestAppendCanceledContextNilCauseAndEncodeFailure 覆盖取消上下文优先返回错误、
// nil cause 不落盘、事件编码失败返回明确错误且不写入部分字节。
func TestAppendCanceledContextNilCauseAndEncodeFailure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "handler.jsonl")
	file, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = file.Close() })
	ev := testEvent("e1")

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := file.Append(canceled, ev, errors.New("boom")); !errors.Is(err, context.Canceled) {
		t.Fatalf("Append canceled error = %v, want context.Canceled", err)
	}
	// 即使 cause 为 nil，取消上下文也必须直接被识别。
	if err := file.Append(canceled, ev, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("Append canceled nil cause error = %v, want context.Canceled", err)
	}
	if err := file.Append(context.Background(), ev, nil); err != nil {
		t.Fatalf("Append nil cause = %v", err)
	}
	if info, err := os.Stat(path); err != nil || info.Size() != 0 {
		t.Fatalf("no-op appends wrote bytes: %+v, %v", info, err)
	}

	badEvent := event.Event{
		ID: "bad", DedupKey: "bad", Kind: event.KindGroupMessage, Chat: event.Chat{ID: "g"},
		Refs: event.Refs{"broken": jsonx.RawMessage("{")},
	}
	if err := file.Append(context.Background(), badEvent, errors.New("boom")); err == nil ||
		!strings.Contains(err.Error(), "dlq: encode") {
		t.Fatalf("Append encode failure error = %v, want dlq: encode", err)
	}
	if info, err := os.Stat(path); err != nil || info.Size() != 0 {
		t.Fatalf("encode failure wrote partial bytes: %+v, %v", info, err)
	}

	if err := file.Append(context.Background(), ev, errors.New("boom")); err != nil {
		t.Fatalf("Append valid after failures: %v", err)
	}
	records := readRecords(t, path)
	if len(records) != 1 || records[0].Event.ID != "e1" || records[0].Error != "boom" || records[0].Time.IsZero() {
		t.Fatalf("records after failures = %+v", records)
	}
}

// TestAppendCloseIdempotentAndUseAfterClose 覆盖重复 Close、关闭后 Path 保留以及
// 关闭后 Append 返回明确错误且不写文件。
func TestAppendCloseIdempotentAndUseAfterClose(t *testing.T) {
	path := filepath.Join(t.TempDir(), "handler.jsonl")
	file, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := file.Append(context.Background(), testEvent("e1"), errors.New("boom")); err != nil {
		t.Fatalf("Append: %v", err)
	}
	if err := file.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := file.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if file.Path() != path {
		t.Fatalf("Path after close = %q, want %q", file.Path(), path)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile before: %v", err)
	}
	err = file.Append(context.Background(), testEvent("e2"), errors.New("late"))
	if err == nil || !strings.Contains(err.Error(), "dlq: file is closed") {
		t.Fatalf("Append after close error = %v, want file is closed", err)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile after: %v", err)
	}
	if string(after) != string(before) {
		t.Fatalf("Append after close changed file:\nbefore %q\nafter  %q", before, after)
	}
}

// TestAppendConcurrentWritesPreserveEveryCompleteLine 覆盖并发 Append 串行化与
// 并发 Close 幂等：每条记录完整可解析、不丢不重、关闭后所有写入失败。
func TestAppendConcurrentWritesPreserveEveryCompleteLine(t *testing.T) {
	path := filepath.Join(t.TempDir(), "handler.jsonl")
	file, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	const workers = 16
	start := make(chan struct{})
	errCh := make(chan error, workers)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			id := fmt.Sprintf("e%02d", i)
			errCh <- file.Append(context.Background(), testEvent(id), errors.New("failure-"+id))
		}(i)
	}
	close(start)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		if err != nil {
			t.Fatalf("concurrent Append: %v", err)
		}
	}

	// 并发 Close 必须全部成功且幂等。
	closeStart := make(chan struct{})
	closeErrCh := make(chan error, 4)
	var closeWG sync.WaitGroup
	for range 4 {
		closeWG.Add(1)
		go func() {
			defer closeWG.Done()
			<-closeStart
			closeErrCh <- file.Close()
		}()
	}
	close(closeStart)
	closeWG.Wait()
	close(closeErrCh)
	for err := range closeErrCh {
		if err != nil {
			t.Fatalf("concurrent Close: %v", err)
		}
	}
	if err := file.Append(context.Background(), testEvent("late"), errors.New("late")); err == nil ||
		!strings.Contains(err.Error(), "dlq: file is closed") {
		t.Fatalf("Append after concurrent Close error = %v", err)
	}

	records := readRecords(t, path)
	if len(records) != workers {
		t.Fatalf("records = %d, want %d", len(records), workers)
	}
	seen := make(map[string]bool, workers)
	for _, rec := range records {
		if seen[rec.Event.ID] {
			t.Fatalf("duplicate record id %q", rec.Event.ID)
		}
		seen[rec.Event.ID] = true
		if rec.Error != "failure-"+rec.Event.ID || rec.Time.IsZero() {
			t.Fatalf("corrupt record = %+v", rec)
		}
	}
}

// TestReopenAppendPersistenceAndExistingCorruptionPreserved 覆盖重开后继续追加
// 不截断旧记录，且预先存在的损坏行按原样保留并继续追加新的完整 JSONL 行。
func TestReopenAppendPersistenceAndExistingCorruptionPreserved(t *testing.T) {
	t.Run("reopen appends", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "handler.jsonl")
		first, err := Open(path)
		if err != nil {
			t.Fatalf("Open first: %v", err)
		}
		if err := first.Append(context.Background(), testEvent("e1"), errors.New("first")); err != nil {
			t.Fatalf("Append first: %v", err)
		}
		if err := first.Close(); err != nil {
			t.Fatalf("Close first: %v", err)
		}

		second, err := Open(path)
		if err != nil {
			t.Fatalf("reopen: %v", err)
		}
		if err := second.Append(context.Background(), testEvent("e2"), errors.New("second")); err != nil {
			t.Fatalf("Append second: %v", err)
		}
		if err := second.Close(); err != nil {
			t.Fatalf("Close second: %v", err)
		}
		records := readRecords(t, path)
		if len(records) != 2 || records[0].Event.ID != "e1" || records[1].Event.ID != "e2" ||
			records[0].Error != "first" || records[1].Error != "second" {
			t.Fatalf("records after reopen = %+v", records)
		}
	})

	t.Run("existing corrupt line preserved", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "handler.jsonl")
		initial := "garbage-line\n"
		if err := os.WriteFile(path, []byte(initial), 0o600); err != nil {
			t.Fatalf("WriteFile initial: %v", err)
		}
		file, err := Open(path)
		if err != nil {
			t.Fatalf("Open existing corrupt: %v", err)
		}
		if err := file.Append(context.Background(), testEvent("after-corrupt"), errors.New("boom")); err != nil {
			t.Fatalf("Append after corrupt prefix: %v", err)
		}
		if err := file.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("ReadFile: %v", err)
		}
		if !strings.HasPrefix(string(raw), initial) {
			t.Fatalf("existing corrupt bytes were modified/truncated: %q", raw)
		}
		lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
		if len(lines) != 2 || lines[0] != "garbage-line" {
			t.Fatalf("lines after corrupt reopen = %q", lines)
		}
		var rec Record
		if err := jsonx.Unmarshal([]byte(lines[1]), &rec); err != nil {
			t.Fatalf("appended line after corruption not valid JSON: %v (%q)", err, lines[1])
		}
		if rec.Event.ID != "after-corrupt" || rec.Error != "boom" || rec.Time.IsZero() {
			t.Fatalf("appended record = %+v", rec)
		}
		if rec.Time.Location() != time.UTC {
			t.Fatalf("record time location = %s, want UTC", rec.Time.Location())
		}
	})
}
