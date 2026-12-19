package scheduler

import (
	"context"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/state"
)

func TestSchedulerSchemaLegacyMigrationAndFuturePreserved649(t *testing.T) {
	ctx := context.Background()
	store := state.NewMemory()
	legacy := []byte(`{"name":"legacy","kind":"every","interval":60000000000,"next":"2026-01-01T00:00:00Z","runs":1,"updated_at":"2025-12-31T23:00:00Z"}`)
	if err := store.Put(ctx, "scheduler", "job/legacy", legacy); err != nil {
		t.Fatal(err)
	}
	clk := time.Date(2025, 12, 31, 23, 30, 0, 0, time.UTC)
	s := New(WithClock(func() time.Time { return clk }), WithState(store), WithOwnership(newTestOwnership("node-a", 1, true)))
	st, ok := s.Status("legacy")
	if !ok || st.Name != "legacy" {
		t.Fatalf("legacy scheduler status = (%+v, %v)", st, ok)
	}
	// 重新注册同名任务触发持久化写回，升级 schema_version=1。
	if err := s.Every("legacy", time.Minute, func(context.Context) error { return nil }); err != nil {
		t.Fatalf("migrate legacy job: %v", err)
	}
	raw, err := store.Get(ctx, "scheduler", "job/legacy")
	if err != nil {
		t.Fatal(err)
	}
	rec, err := s.decodeJobRecord(raw)
	if err != nil || rec.SchemaVersion != schedulerSchemaVersion {
		t.Fatalf("migrated job = (%+v, %v)", rec, err)
	}

	future := []byte(`{"schema_version":99,"name":"future","kind":"every","interval":1000000000}`)
	if err := store.Put(ctx, "scheduler", "job/future", future); err != nil {
		t.Fatal(err)
	}
	if err := s.Every("future", time.Minute, func(context.Context) error { return nil }); err == nil {
		t.Fatal("future scheduler record overwritten")
	} else if !isErrRecordIncompatible(err) {
		t.Fatalf("future scheduler error = %v, want ErrRecordIncompatible", err)
	}
	if got, _ := store.Get(ctx, "scheduler", "job/future"); string(got) != string(future) {
		t.Fatalf("future scheduler bytes changed: %q", got)
	}
}

func isErrRecordIncompatible(err error) bool {
	for err != nil {
		if err == ErrRecordIncompatible {
			return true
		}
		u, ok := err.(interface{ Unwrap() error })
		if !ok {
			return false
		}
		err = u.Unwrap()
	}
	return false
}
