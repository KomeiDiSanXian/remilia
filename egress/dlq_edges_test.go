package egress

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

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

func validEnvelope(t *testing.T, id string) Envelope {
	t.Helper()
	env := EnvelopeForEvent(testEvent(id))
	if err := env.Validate(); err != nil {
		t.Fatalf("test envelope %q invalid: %v", id, err)
	}
	return env
}

// TestDLQOpenNilAndCloseSafety 覆盖 #394：空目录/目录被文件占用、Close 幂等等
// 安全语义以及 nil 接收者在所有公开方法上的明确错误。
func TestDLQOpenNilAndCloseSafety(t *testing.T) {
	if _, err := OpenDLQ("   "); err == nil || !strings.Contains(err.Error(), "dlq dir is required") {
		t.Fatalf("OpenDLQ(blank) error = %v", err)
	}
	blocker := filepath.Join(t.TempDir(), "blocked")
	if err := os.WriteFile(blocker, []byte("file"), 0o600); err != nil {
		t.Fatalf("WriteFile blocker: %v", err)
	}
	if _, err := OpenDLQ(blocker); err == nil || !strings.Contains(err.Error(), "dlq mkdir") {
		t.Fatalf("OpenDLQ(file dir) error = %v", err)
	}

	dir := filepath.Join(t.TempDir(), "nested", "dlq")
	store, err := OpenDLQ("  " + dir + "  ")
	if err != nil {
		t.Fatalf("OpenDLQ: %v", err)
	}
	if store.Dir() != dir {
		t.Fatalf("DLQ.Dir = %q, want %q", store.Dir(), dir)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}

	var nilStore *DLQ
	if got := nilStore.Dir(); got != "" {
		t.Fatalf("nil DLQ.Dir = %q", got)
	}
	if err := nilStore.Close(); err != nil {
		t.Fatalf("nil DLQ.Close = %v", err)
	}
	ctx := context.Background()
	if err := nilStore.Append(DLQRecord{}); err == nil || !strings.Contains(err.Error(), "dlq is nil") {
		t.Fatalf("nil Append error = %v", err)
	}
	if _, err := nilStore.List(ctx, "sub"); err == nil || !strings.Contains(err.Error(), "dlq is nil") {
		t.Fatalf("nil List error = %v", err)
	}
	if _, err := nilStore.Requeue(ctx, "sub", "id"); err == nil || !strings.Contains(err.Error(), "dlq is nil") {
		t.Fatalf("nil Requeue error = %v", err)
	}
	if _, err := nilStore.Requeued("sub"); err == nil || !strings.Contains(err.Error(), "dlq is nil") {
		t.Fatalf("nil Requeued error = %v", err)
	}
	if err := nilStore.ReplaceRequeued("sub", nil); err == nil || !strings.Contains(err.Error(), "dlq is nil") {
		t.Fatalf("nil ReplaceRequeued error = %v", err)
	}
	if err := nilStore.ClearRequeued("sub"); err == nil || !strings.Contains(err.Error(), "dlq is nil") {
		t.Fatalf("nil ClearRequeued error = %v", err)
	}
}

// TestDLQInvalidNamesRejectedAcrossOperations 覆盖所有公开方法共享的名称校验与
// 合法名称边界（1 与 64 字符）。
func TestDLQInvalidNamesRejectedAcrossOperations(t *testing.T) {
	store, err := OpenDLQ(t.TempDir())
	if err != nil {
		t.Fatalf("OpenDLQ: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	ctx := context.Background()
	invalidNames := []string{
		"", " ", "../escape", "a/b", `a\b`, "-leading", ".hidden",
		"has space", "ümlaut", strings.Repeat("a", 65),
	}
	for _, name := range invalidNames {
		if err := store.Append(DLQRecord{Subscription: name}); err == nil || !strings.Contains(err.Error(), "invalid subscription name") {
			t.Fatalf("Append(%q) error = %v", name, err)
		}
		if _, err := store.List(ctx, name); err == nil || !strings.Contains(err.Error(), "invalid subscription name") {
			t.Fatalf("List(%q) error = %v", name, err)
		}
		if _, err := store.Requeue(ctx, name, "id"); err == nil || !strings.Contains(err.Error(), "invalid subscription name") {
			t.Fatalf("Requeue(%q) error = %v", name, err)
		}
		if _, err := store.Requeued(name); err == nil || !strings.Contains(err.Error(), "invalid subscription name") {
			t.Fatalf("Requeued(%q) error = %v", name, err)
		}
		if err := store.ReplaceRequeued(name, nil); err == nil || !strings.Contains(err.Error(), "invalid subscription name") {
			t.Fatalf("ReplaceRequeued(%q) error = %v", name, err)
		}
		if err := store.ClearRequeued(name); err == nil || !strings.Contains(err.Error(), "invalid subscription name") {
			t.Fatalf("ClearRequeued(%q) error = %v", name, err)
		}
	}

	for _, name := range []string{"A", "sub-1_2.3", strings.Repeat("a", 64)} {
		if err := store.Append(DLQRecord{
			Subscription: name, DeliveryID: "e1", Type: TypeEvent, Kind: "kind",
			BodyHash: BodyHash([]byte("{}")), Body: jsonx.RawMessage(`{}`),
		}); err != nil {
			t.Fatalf("Append valid name %q: %v", name, err)
		}
		records, err := store.List(ctx, name)
		if err != nil || len(records) != 1 || records[0].DeliveryID != "e1" || records[0].Time.IsZero() {
			t.Fatalf("List valid name %q = %+v, %v", name, records, err)
		}
	}
}

// TestDLQListRequeueCorruptionAndCancellation 覆盖损坏 JSONL、非法信封 JSON、
// 校验失败信封、取消上下文以及不存在的订阅。
func TestDLQListRequeueCorruptionAndCancellation(t *testing.T) {
	ctx := context.Background()
	store, err := OpenDLQ(t.TempDir())
	if err != nil {
		t.Fatalf("OpenDLQ: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	if records, err := store.List(ctx, "missing"); err != nil || len(records) != 0 {
		t.Fatalf("List missing subscription = %+v, %v; want empty nil error", records, err)
	}
	if envelopes, err := store.Requeued("missing"); err != nil || len(envelopes) != 0 {
		t.Fatalf("Requeued missing subscription = %+v, %v; want empty nil error", envelopes, err)
	}

	appendTestRecord(t, store, "corrupt", "e1")
	path := filepath.Join(store.Dir(), "corrupt.jsonl")
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatalf("OpenFile corrupted jsonl: %v", err)
	}
	if _, err := file.WriteString("{not-json}\n"); err != nil {
		t.Fatalf("WriteString corrupt line: %v", err)
	}
	if err := file.Close(); err != nil {
		t.Fatalf("Close corrupt file: %v", err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile before: %v", err)
	}
	if _, err := store.List(ctx, "corrupt"); err == nil || !strings.Contains(err.Error(), "corrupt line 2") {
		t.Fatalf("List corrupt JSONL error = %v, want line 2 error", err)
	}
	if _, err := store.Requeue(ctx, "corrupt", "e1"); err == nil || !strings.Contains(err.Error(), "corrupt line 2") {
		t.Fatalf("Requeue corrupt JSONL error = %v, want line 2 error", err)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile after: %v", err)
	}
	if string(after) != string(before) {
		t.Fatalf("failed Requeue modified corrupt DLQ file:\nbefore %q\nafter  %q", before, after)
	}
	if _, err := os.Stat(store.requeuePath("corrupt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed Requeue created requeue file: %v", err)
	}

	t.Run("invalid envelope json", func(t *testing.T) {
		body := []byte("[]")
		if err := store.Append(DLQRecord{
			Subscription: "badenvelope", DeliveryID: "e1", Type: TypeEvent,
			BodyHash: BodyHash(body), Body: jsonx.RawMessage(body),
		}); err != nil {
			t.Fatalf("Append: %v", err)
		}
		if _, err := store.Requeue(ctx, "badenvelope", "e1"); err == nil ||
			!strings.Contains(err.Error(), "invalid envelope") {
			t.Fatalf("Requeue invalid envelope JSON error = %v", err)
		}
	})

	t.Run("envelope validation failure", func(t *testing.T) {
		bad := validEnvelope(t, "bad-type")
		bad.Type = Type("bogus")
		body, err := jsonx.Marshal(bad)
		if err != nil {
			t.Fatalf("Marshal bad envelope: %v", err)
		}
		if err := store.Append(DLQRecord{
			Subscription: "badvalidate", DeliveryID: "bad-type", Type: TypeEvent,
			BodyHash: BodyHash(body), Body: body,
		}); err != nil {
			t.Fatalf("Append: %v", err)
		}
		if _, err := store.Requeue(ctx, "badvalidate", "bad-type"); err == nil ||
			!strings.Contains(err.Error(), "unsupported type") {
			t.Fatalf("Requeue validation failure error = %v, want unsupported type", err)
		}
	})

	t.Run("empty body hash accepted", func(t *testing.T) {
		env := validEnvelope(t, "legacy-hash")
		body, err := jsonx.Marshal(env)
		if err != nil {
			t.Fatalf("Marshal envelope: %v", err)
		}
		if err := store.Append(DLQRecord{
			Subscription: "legacy", DeliveryID: "legacy-hash", Type: TypeEvent, Body: body,
		}); err != nil {
			t.Fatalf("Append legacy record: %v", err)
		}
		got, err := store.Requeue(ctx, "legacy", "legacy-hash")
		if err != nil || got.ID != "legacy-hash" {
			t.Fatalf("Requeue legacy record = %+v, %v", got, err)
		}
	})

	t.Run("canceled context", func(t *testing.T) {
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		if _, err := store.List(canceled, "corrupt"); !errors.Is(err, context.Canceled) {
			t.Fatalf("List canceled error = %v, want context.Canceled", err)
		}
		if _, err := store.Requeue(canceled, "corrupt", "e1"); !errors.Is(err, context.Canceled) {
			t.Fatalf("Requeue canceled error = %v, want context.Canceled", err)
		}
	})

	t.Run("truncated final jsonl line", func(t *testing.T) {
		appendTestRecord(t, store, "truncated", "e1")
		path := filepath.Join(store.Dir(), "truncated.jsonl")
		file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatalf("OpenFile truncated jsonl: %v", err)
		}
		if _, err := file.WriteString(`{"subscription":`); err != nil {
			t.Fatalf("WriteString truncated line: %v", err)
		}
		if err := file.Close(); err != nil {
			t.Fatalf("Close truncated file: %v", err)
		}
		if _, err := store.List(ctx, "truncated"); err == nil || !strings.Contains(err.Error(), "truncated line 2") {
			t.Fatalf("List truncated final line error = %v, want line 2 error", err)
		}
		if _, err := store.Requeue(ctx, "truncated", "e1"); err == nil || !strings.Contains(err.Error(), "truncated line 2") {
			t.Fatalf("Requeue truncated final line error = %v, want line 2 error", err)
		}
	})

	t.Run("corrupt requeue file", func(t *testing.T) {
		if err := os.WriteFile(store.requeuePath("rq"), []byte("{bad}\n"), 0o600); err != nil {
			t.Fatalf("WriteFile requeue corrupt: %v", err)
		}
		if _, err := store.Requeued("rq"); err == nil || !strings.Contains(err.Error(), "requeue rq line 1") {
			t.Fatalf("Requeued corrupt line error = %v", err)
		}
		invalidLine := `{"schema":1,"id":"e1","type":"bogus","tenant":"t","platform":"p","account":"a","kind":"k","occurred_at":"2026-12-18T00:00:00Z"}` + "\n"
		if err := os.WriteFile(store.requeuePath("rq"), []byte(invalidLine), 0o600); err != nil {
			t.Fatalf("WriteFile requeue invalid envelope: %v", err)
		}
		if _, err := store.Requeued("rq"); err == nil || !strings.Contains(err.Error(), "requeue rq line 1") ||
			!strings.Contains(err.Error(), "unsupported type") {
			t.Fatalf("Requeued invalid envelope error = %v", err)
		}
	})
}

// TestDLQRequeueAtomicFailureAndReopenRecovery 覆盖 requeue 文件不可写时原死信
// 文件不被部分删除、失败后重试成功，以及新实例打开同一目录能恢复剩余记录。
func TestDLQRequeueAtomicFailureAndReopenRecovery(t *testing.T) {
	dir := t.TempDir()
	store, err := OpenDLQ(dir)
	if err != nil {
		t.Fatalf("OpenDLQ: %v", err)
	}
	appendTestRecord(t, store, "sub", "e1")
	appendTestRecord(t, store, "sub", "e2")
	ctx := context.Background()

	// 用同名目录占据 requeue 文件，使 appendLine 打开失败。
	if err := os.MkdirAll(store.requeuePath("sub"), 0o700); err != nil {
		t.Fatalf("MkdirAll requeue blocker: %v", err)
	}
	if _, err := store.Requeue(ctx, "sub", "e1"); err == nil || !strings.Contains(err.Error(), "egress: dlq") {
		t.Fatalf("Requeue with blocked requeue path = %v", err)
	}
	records, err := store.List(ctx, "sub")
	if err != nil {
		t.Fatalf("List after failed Requeue: %v", err)
	}
	if len(records) != 2 || records[0].DeliveryID != "e1" || records[1].DeliveryID != "e2" {
		t.Fatalf("failed Requeue partially removed records: %+v", records)
	}
	if err := os.Remove(store.requeuePath("sub")); err != nil {
		t.Fatalf("Remove requeue blocker: %v", err)
	}

	env, err := store.Requeue(ctx, "sub", "e1")
	if err != nil || env.ID != "e1" {
		t.Fatalf("Requeue retry = %+v, %v", env, err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	reopened, err := OpenDLQ(dir)
	if err != nil {
		t.Fatalf("reopen OpenDLQ: %v", err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	records, err = reopened.List(ctx, "sub")
	if err != nil || len(records) != 1 || records[0].DeliveryID != "e2" {
		t.Fatalf("reopened DLQ records = %+v, %v; want only e2", records, err)
	}
	pending, err := reopened.Requeued("sub")
	if err != nil || len(pending) != 1 || pending[0].ID != "e1" {
		t.Fatalf("reopened requeued = %+v, %v; want e1", pending, err)
	}
}

// TestDLQReplaceAndClearRequeuedAtomicity 覆盖批量替换校验失败不改写旧文件、
// 正常替换/删除持久化、以及清理不存在文件幂等。
func TestDLQReplaceAndClearRequeuedAtomicity(t *testing.T) {
	dir := t.TempDir()
	store, err := OpenDLQ(dir)
	if err != nil {
		t.Fatalf("OpenDLQ: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	env1 := validEnvelope(t, "e1")
	env2 := validEnvelope(t, "e2")

	if err := store.ReplaceRequeued("sub", []Envelope{env1, env2}); err != nil {
		t.Fatalf("ReplaceRequeued valid: %v", err)
	}
	got, err := store.Requeued("sub")
	if err != nil || len(got) != 2 || got[0].ID != "e1" || got[1].ID != "e2" {
		t.Fatalf("Requeued after replace = %+v, %v", got, err)
	}

	invalid := env2
	invalid.Schema = SchemaVersion + 1
	if err := store.ReplaceRequeued("sub", []Envelope{env1, invalid}); err == nil ||
		!strings.Contains(err.Error(), "requeue sub entry 2") {
		t.Fatalf("ReplaceRequeued invalid entry error = %v", err)
	}
	got, err = store.Requeued("sub")
	if err != nil || len(got) != 2 || got[0].ID != "e1" || got[1].ID != "e2" {
		t.Fatalf("atomic replace failure modified requeue file = %+v, %v", got, err)
	}

	reopened, err := OpenDLQ(dir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if got, err := reopened.Requeued("sub"); err != nil || len(got) != 2 || got[0].ID != "e1" {
		t.Fatalf("requeue file not persisted across reopen: %+v, %v", got, err)
	}

	if err := store.ReplaceRequeued("sub", nil); err != nil {
		t.Fatalf("ReplaceRequeued nil: %v", err)
	}
	if _, err := os.Stat(store.requeuePath("sub")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("ReplaceRequeued nil did not remove file: %v", err)
	}
	if got, err := store.Requeued("sub"); err != nil || len(got) != 0 {
		t.Fatalf("Requeued after nil replace = %+v, %v", got, err)
	}
	if err := store.ClearRequeued("sub"); err != nil {
		t.Fatalf("ClearRequeued nonexistent = %v", err)
	}
	if err := store.ClearRequeued("sub"); err != nil {
		t.Fatalf("second ClearRequeued = %v", err)
	}

	// requeue 临时文件创建失败时返回明确错误。
	blockedDir := filepath.Join(t.TempDir(), "requeue-blocked")
	blockedStore, err := OpenDLQ(blockedDir)
	if err != nil {
		t.Fatalf("OpenDLQ blocked: %v", err)
	}
	if err := os.RemoveAll(blockedDir); err != nil {
		t.Fatalf("RemoveAll: %v", err)
	}
	if err := os.WriteFile(blockedDir, []byte("blocker"), 0o600); err != nil {
		t.Fatalf("WriteFile blocker: %v", err)
	}
	if err := blockedStore.ReplaceRequeued("sub", []Envelope{env1}); err == nil ||
		!strings.Contains(err.Error(), "dlq temp") {
		t.Fatalf("ReplaceRequeued with blocked dir error = %v, want temp error", err)
	}
}

// TestDLQAppendValidationAndRoundTripDefaults 覆盖非法 Body 编码失败不创建文件、
// 空 Time 自动补 UTC 时间、显式 Time 保留以及文件路径被目录占用时的打开错误。
func TestDLQAppendValidationAndRoundTripDefaults(t *testing.T) {
	dir := t.TempDir()
	store, err := OpenDLQ(dir)
	if err != nil {
		t.Fatalf("OpenDLQ: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	ctx := context.Background()

	if err := store.Append(DLQRecord{
		Subscription: "badbody", DeliveryID: "e1", Body: jsonx.RawMessage("{"),
	}); err == nil || !strings.Contains(err.Error(), "dlq encode") {
		t.Fatalf("Append invalid raw body error = %v, want encode error", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "badbody.jsonl")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("encode failure created DLQ file: %v", err)
	}

	explicit := time.Date(2026, 12, 18, 7, 8, 9, 0, time.UTC)
	if err := store.Append(DLQRecord{
		Subscription: "times", DeliveryID: "fixed", Time: explicit,
		Body: jsonx.RawMessage(`{}`),
	}); err != nil {
		t.Fatalf("Append fixed time: %v", err)
	}
	if err := store.Append(DLQRecord{
		Subscription: "times", DeliveryID: "auto", Body: jsonx.RawMessage(`{}`),
	}); err != nil {
		t.Fatalf("Append auto time: %v", err)
	}
	records, err := store.List(ctx, "times")
	if err != nil || len(records) != 2 {
		t.Fatalf("List times = %+v, %v", records, err)
	}
	if !records[0].Time.Equal(explicit) {
		t.Fatalf("explicit time = %s, want %s", records[0].Time, explicit)
	}
	if records[1].Time.IsZero() || records[1].Time.Location() != time.UTC {
		t.Fatalf("auto time = %s, want non-zero UTC", records[1].Time)
	}

	if err := os.MkdirAll(filepath.Join(dir, "dirconflict.jsonl"), 0o700); err != nil {
		t.Fatalf("MkdirAll path conflict: %v", err)
	}
	if err := store.Append(DLQRecord{
		Subscription: "dirconflict", DeliveryID: "e1", Body: jsonx.RawMessage(`{}`),
	}); err == nil || !strings.Contains(err.Error(), "dlq open") {
		t.Fatalf("Append with file path occupied by dir = %v, want open error", err)
	}
}

// TestDLQConcurrentAppendPreservesAllRecords 覆盖并发 Append 串行化：每行完整
// JSONL 且无丢失，重开实例后仍能看到全部记录。
func TestDLQConcurrentAppendPreservesAllRecords(t *testing.T) {
	dir := t.TempDir()
	store, err := OpenDLQ(dir)
	if err != nil {
		t.Fatalf("OpenDLQ: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	const workers = 16
	bodies := make([][]byte, workers)
	for i := range workers {
		env := validEnvelope(t, fmt.Sprintf("e%02d", i))
		raw, err := jsonx.Marshal(env)
		if err != nil {
			t.Fatalf("Marshal envelope %d: %v", i, err)
		}
		bodies[i] = raw
	}
	start := make(chan struct{})
	errCh := make(chan error, workers)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			id := fmt.Sprintf("e%02d", i)
			errCh <- store.Append(DLQRecord{
				Subscription: "sub",
				DeliveryID:   id,
				Type:         TypeEvent,
				Kind:         string(testEvent(id).Kind),
				Attempts:     1,
				Reason:       "concurrent",
				BodyHash:     BodyHash(bodies[i]),
				Body:         bodies[i],
			})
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
	records, err := store.List(context.Background(), "sub")
	if err != nil {
		t.Fatalf("List concurrent records: %v", err)
	}
	if len(records) != workers {
		t.Fatalf("records = %d, want %d", len(records), workers)
	}
	seen := make(map[string]bool, workers)
	for _, record := range records {
		if seen[record.DeliveryID] {
			t.Fatalf("duplicate delivery id %q", record.DeliveryID)
		}
		seen[record.DeliveryID] = true
		if record.BodyHash != BodyHash(record.Body) {
			t.Fatalf("record %s body hash mismatch", record.DeliveryID)
		}
	}

	reopened, err := OpenDLQ(dir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	again, err := reopened.List(context.Background(), "sub")
	if err != nil || len(again) != workers {
		t.Fatalf("reopened concurrent records = %d, %v; want %d", len(again), err, workers)
	}
}
