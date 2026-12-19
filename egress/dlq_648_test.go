package egress

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

func testRetainedEnvelope(t *testing.T, id string) Envelope {
	t.Helper()
	env := EnvelopeForEvent(testEvent(id))
	env.OccurredAt = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	return env
}

func appendRetainedRecord(t *testing.T, store *DLQ, subscription, id string, at time.Time) {
	t.Helper()
	env := testRetainedEnvelope(t, id)
	env.OccurredAt = at
	body, err := jsonx.Marshal(env)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Append(DLQRecord{
		Time: at, Subscription: subscription, DeliveryID: id, Type: TypeEvent,
		Kind: env.Kind, Attempts: 1, Reason: "receiver down", BodyHash: BodyHash(body), Body: body,
	}); err != nil {
		t.Fatalf("Append %s: %v", id, err)
	}
}

func TestEgressDLQRetentionRotationStatsPruneAndRequeue648(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	now := time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC)
	archiveDir := filepath.Join(dir, "archive")
	store, err := OpenDLQWithOptions(dir, DLQOptions{
		Retention: RetentionPolicy{MaxRecords: 3, MaxBytes: 1 << 20, MaxAge: 24 * time.Hour, ArchiveDir: archiveDir, MaxArchives: 2},
		Now:       func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	for i, id := range []string{"e1", "e2", "e3", "e4", "e5"} {
		appendRetainedRecord(t, store, "audit", id, now.Add(time.Duration(i)*time.Minute))
	}
	records, err := store.List(ctx, "audit")
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 3 || records[0].DeliveryID != "e3" || records[2].DeliveryID != "e5" {
		t.Fatalf("records after rotation = %+v, want e3..e5", records)
	}
	stats, err := store.Stats("audit")
	if err != nil || stats.Records != 3 || stats.TornTail {
		t.Fatalf("Stats = (%+v, %v)", stats, err)
	}
	archives, err := os.ReadDir(archiveDir)
	if err != nil || len(archives) == 0 {
		t.Fatalf("archives = %v err=%v, want >=1", archives, err)
	}
	// rotation 后 requeue 仍可读取并原子移除记录。
	env, err := store.Requeue(ctx, "audit", "e3")
	if err != nil || env.ID != "e3" {
		t.Fatalf("Requeue after rotation = (%+v, %v)", env, err)
	}
	if pending, err := store.Requeued("audit"); err != nil || len(pending) != 1 || pending[0].ID != "e3" {
		t.Fatalf("requeued = (%+v, %v)", pending, err)
	}
	records, err = store.List(ctx, "audit")
	if err != nil || len(records) != 2 || records[0].DeliveryID != "e4" {
		t.Fatalf("list after requeue = (%+v, %v)", records, err)
	}
	// 显式 prune 按年龄清理旧记录；该接口可重入（重复 prune 幂等）。
	now = now.Add(72 * time.Hour)
	after, err := store.Prune(ctx, "audit", RetentionPolicy{MaxRecords: 10, MaxBytes: -1, MaxAge: time.Hour})
	if err != nil || after.Records != 0 {
		t.Fatalf("Prune = (%+v, %v), want 0 records", after, err)
	}
	if _, err := store.Prune(ctx, "audit", RetentionPolicy{MaxRecords: 10, MaxBytes: -1, MaxAge: time.Hour}); err != nil {
		t.Fatalf("repeat Prune: %v", err)
	}
}

func TestEgressDLQListLimitAndTornTailRotation648(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	now := time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC)
	store, err := OpenDLQWithOptions(dir, DLQOptions{
		Retention:      RetentionPolicy{MaxRecords: 2, MaxBytes: 1 << 20, MaxAge: -1},
		MaxListRecords: 1,
		Now:            func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	appendRetainedRecord(t, store, "audit", "e1", now)
	appendRetainedRecord(t, store, "audit", "e2", now)
	if _, err := store.List(ctx, "audit"); !errors.Is(err, ErrListLimitExceeded) {
		t.Fatalf("List with limit err = %v, want ErrListLimitExceeded", err)
	}
	if records, err := store.ListLimit(ctx, "audit", 5); err != nil || len(records) != 2 {
		t.Fatalf("ListLimit(5) = (%d, %v), want 2", len(records), err)
	}
	// 撕裂尾：半帧后继续 append 必须修复，rotation 不丢完整记录。
	path := filepath.Join(dir, "audit.jsonl")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	torn := append(append([]byte(nil), raw...), []byte(`{"time":"2026-01-02T12:00:00Z"`)...)
	if err := os.WriteFile(path, torn, 0o600); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenDLQWithOptions(dir, DLQOptions{
		Retention: RetentionPolicy{MaxRecords: 2, MaxBytes: 1 << 20, MaxAge: -1},
		Now:       func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reopened.Close() }()
	appendRetainedRecord(t, reopened, "audit", "e3", now.Add(time.Minute))
	records, err := reopened.List(ctx, "audit")
	if err != nil || len(records) != 2 || records[0].DeliveryID != "e2" || records[1].DeliveryID != "e3" {
		t.Fatalf("records after torn-tail repair/rotation = (%+v, %v)", records, err)
	}
	rawAfter := string(mustReadFile(t, path))
	if !strings.HasSuffix(rawAfter, "\n") || strings.HasSuffix(strings.TrimRight(rawAfter, "\n"), `{"time":"2026-01-02T12:00:00Z"`) {
		t.Fatalf("torn tail not repaired: %q", rawAfter)
	}
	stats, err := reopened.Stats("audit")
	if err != nil || stats.TornTail {
		t.Fatalf("stats after repair = (%+v, %v)", stats, err)
	}
}

func mustReadFile(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}
