package egress

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

// 回归 #894：egress DLQ 包装 dlqfile 错误时必须保留 errors.Is/Unwrap 链，
// 同时补充 egress 上下文，并保持原有 sentinel 分类与文件状态。

func assertNoEgressDLQTemps894(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir(%s): %v", dir, err)
	}
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".tmp") {
			t.Fatalf("leftover temp file after egress DLQ operation: %s", entry.Name())
		}
	}
}

func egressOversizedRecord894(t *testing.T, now time.Time, id string) DLQRecord {
	t.Helper()
	env := validEnvelope(t, id)
	body, err := jsonx.Marshal(env)
	if err != nil {
		t.Fatalf("Marshal envelope: %v", err)
	}
	return DLQRecord{
		Time:         now,
		Subscription: "audit",
		DeliveryID:   id,
		Type:         TypeEvent,
		Kind:         env.Kind,
		Attempts:     1,
		Reason:       strings.Repeat("oversized-", 128),
		BodyHash:     BodyHash(body),
		Body:         body,
	}
}

func TestEgressDLQPreservesSentinelErrorChain894(t *testing.T) {
	now := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)

	t.Run("oversized append preserves ErrRecordTooLarge", func(t *testing.T) {
		dir := t.TempDir()
		store, err := OpenDLQWithOptions(dir, DLQOptions{
			Retention: RetentionPolicy{MaxBytes: 200, MaxRecords: -1, MaxAge: -1},
			Now:       func() time.Time { return now },
		})
		if err != nil {
			t.Fatalf("OpenDLQWithOptions: %v", err)
		}
		t.Cleanup(func() { _ = store.Close() })

		rec := egressOversizedRecord894(t, now, "oversized")
		raw, err := jsonx.Marshal(rec)
		if err != nil {
			t.Fatalf("Marshal record: %v", err)
		}
		if int64(len(raw)+1) <= 200 {
			t.Fatalf("test record size = %d, want > 200", len(raw)+1)
		}
		err = store.Append(rec)
		if err == nil {
			t.Fatal("Append oversized record succeeded")
		}
		// 旧实现用 errors.New 重写字符串，会丢失 ErrRecordTooLarge 链。
		if !errors.Is(err, ErrRecordTooLarge) {
			t.Fatalf("Append oversized error = %v, want errors.Is(err, ErrRecordTooLarge)", err)
		}
		if !strings.Contains(err.Error(), "egress: dlq") || !strings.Contains(err.Error(), "max_bytes") {
			t.Fatalf("Append oversized error lacks egress/retention context: %v", err)
		}
		if _, statErr := os.Stat(filepath.Join(dir, "audit.jsonl")); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("oversized Append created DLQ file or stat failed unexpectedly: %v", statErr)
		}
	})

	t.Run("repeated oversized append keeps classification and bytes", func(t *testing.T) {
		dir := t.TempDir()
		store, err := OpenDLQWithOptions(dir, DLQOptions{
			Retention: RetentionPolicy{MaxBytes: 1024, MaxRecords: -1, MaxAge: -1},
			Now:       func() time.Time { return now },
		})
		if err != nil {
			t.Fatalf("OpenDLQWithOptions: %v", err)
		}
		t.Cleanup(func() { _ = store.Close() })
		if err := store.Append(DLQRecord{
			Time:         now,
			Subscription: "audit",
			DeliveryID:   "small",
			Type:         TypeEvent,
			Kind:         "group_message",
			Attempts:     1,
			Reason:       "small",
			BodyHash:     BodyHash([]byte(`{}`)),
			Body:         jsonx.RawMessage(`{}`),
		}); err != nil {
			t.Fatalf("Append small record: %v", err)
		}
		path := filepath.Join(dir, "audit.jsonl")
		before, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("ReadFile before: %v", err)
		}
		rec := egressOversizedRecord894(t, now, "too-large")
		for attempt := 1; attempt <= 2; attempt++ {
			err := store.Append(rec)
			if !errors.Is(err, ErrRecordTooLarge) {
				t.Fatalf("attempt %d error = %v, want ErrRecordTooLarge", attempt, err)
			}
			if !strings.Contains(err.Error(), "egress: dlq") {
				t.Fatalf("attempt %d error lacks egress context: %v", attempt, err)
			}
			after, readErr := os.ReadFile(path)
			if readErr != nil {
				t.Fatalf("ReadFile after attempt %d: %v", attempt, readErr)
			}
			if string(after) != string(before) {
				t.Fatalf("attempt %d modified active DLQ file", attempt)
			}
		}
		stats, err := store.Stats("audit")
		if err != nil || stats.Records != 1 || stats.Malformed != 0 {
			t.Fatalf("Stats after rejected appends = (%+v, %v), want original 1 record", stats, err)
		}
	})

	t.Run("record exactly max_bytes is accepted", func(t *testing.T) {
		dir := t.TempDir()
		rec := DLQRecord{
			Time:         now,
			Subscription: "audit",
			DeliveryID:   "exact",
			Type:         TypeEvent,
			Kind:         "group_message",
			Attempts:     1,
			Reason:       "exact boundary",
			BodyHash:     BodyHash([]byte(`{}`)),
			Body:         jsonx.RawMessage(`{}`),
		}
		raw, err := jsonx.Marshal(rec)
		if err != nil {
			t.Fatalf("Marshal record: %v", err)
		}
		maxBytes := int64(len(raw) + 1) // 含换行与 max_bytes 完全相等
		store, err := OpenDLQWithOptions(dir, DLQOptions{
			Retention: RetentionPolicy{MaxBytes: maxBytes, MaxRecords: -1, MaxAge: -1},
			Now:       func() time.Time { return now },
		})
		if err != nil {
			t.Fatalf("OpenDLQWithOptions: %v", err)
		}
		t.Cleanup(func() { _ = store.Close() })
		if err := store.Append(rec); err != nil {
			t.Fatalf("Append at exact max_bytes: %v", err)
		}
		info, err := os.Stat(filepath.Join(dir, "audit.jsonl"))
		if err != nil || info.Size() != maxBytes {
			t.Fatalf("file stat = (%+v, %v), want size %d", info, err, maxBytes)
		}
		// 第二次追加触发 trim 轮转，仍应保留恰好 max_bytes 的最新记录且清理临时文件。
		if err := store.Append(rec); err != nil {
			t.Fatalf("second Append at exact max_bytes: %v", err)
		}
		info, err = os.Stat(filepath.Join(dir, "audit.jsonl"))
		if err != nil || info.Size() != maxBytes {
			t.Fatalf("file stat after trim rotation = (%+v, %v), want size %d", info, err, maxBytes)
		}
		records, err := store.List(context.Background(), "audit")
		if err != nil || len(records) != 1 || records[0].DeliveryID != "exact" {
			t.Fatalf("List after trim rotation = (%+v, %v), want exact record", records, err)
		}
		assertNoEgressDLQTemps894(t, dir)
	})

	t.Run("requeue appendLine error keeps underlying path error", func(t *testing.T) {
		dir := t.TempDir()
		store, err := OpenDLQ(dir)
		if err != nil {
			t.Fatalf("OpenDLQ: %v", err)
		}
		t.Cleanup(func() { _ = store.Close() })
		appendTestRecord(t, store, "sub", "e1")
		if err := os.MkdirAll(store.requeuePath("sub"), 0o700); err != nil {
			t.Fatalf("MkdirAll requeue blocker: %v", err)
		}
		_, err = store.Requeue(context.Background(), "sub", "e1")
		if err == nil {
			t.Fatal("Requeue with blocked requeue path succeeded")
		}
		if !strings.Contains(err.Error(), "egress: dlq") {
			t.Fatalf("Requeue error lacks egress context: %v", err)
		}
		if _, ok := errors.AsType[*os.PathError](err); !ok {
			t.Fatalf("Requeue error = %v, want wrapped *os.PathError in chain", err)
		}
		records, listErr := store.List(context.Background(), "sub")
		if listErr != nil || len(records) != 1 || records[0].DeliveryID != "e1" {
			t.Fatalf("failed Requeue modified active DLQ: %+v, %v", records, listErr)
		}
	})

	t.Run("wrapper is idempotent and preserves arbitrary sentinel", func(t *testing.T) {
		sentinel := errors.New("underlying failure")
		wrapped := wrapEgressDLQError(fmt.Errorf("dlq: write: %w", sentinel))
		if !errors.Is(wrapped, sentinel) {
			t.Fatalf("wrapped error = %v, want errors.Is underlying sentinel", wrapped)
		}
		if !strings.Contains(wrapped.Error(), "egress: dlq write") {
			t.Fatalf("wrapped error text = %q, want egress: dlq context", wrapped.Error())
		}
		if again := wrapEgressDLQError(wrapped); again != wrapped {
			t.Fatalf("wrapper is not idempotent: %v -> %v", wrapped, again)
		}
	})
}
