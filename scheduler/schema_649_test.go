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
	// #679：缺失 schema_version 的预发布记录拒绝，不得被注册覆盖。
	legacy := []byte(`{"name":"legacy","kind":"every","interval":60000000000,"next":"2026-01-01T00:00:00Z","runs":1,"updated_at":"2025-12-31T23:00:00Z"}`)
	if err := store.Put(ctx, "scheduler", "job/legacy", legacy); err != nil {
		t.Fatal(err)
	}
	// 当前 schema 记录可读取。
	current := []byte(`{"schema_version":1,"name":"current","kind":"every","interval":60000000000,"next":"2026-01-01T00:00:00Z","runs":1,"updated_at":"2025-12-31T23:00:00Z"}`)
	if err := store.Put(ctx, "scheduler", "job/current", current); err != nil {
		t.Fatal(err)
	}
	clk := time.Date(2025, 12, 31, 23, 30, 0, 0, time.UTC)
	s := New(WithClock(func() time.Time { return clk }), WithState(store), WithOwnership(newTestOwnership("node-a", 1, true)))
	if _, ok := s.Status("legacy"); ok {
		t.Fatal("schema-0 scheduler record unexpectedly loaded")
	}
	if err := s.Every("legacy", time.Minute, func(context.Context) error { return nil }); !isErrRecordIncompatible(err) {
		t.Fatalf("schema-0 scheduler error = %v, want ErrRecordIncompatible", err)
	}
	if got, _ := store.Get(ctx, "scheduler", "job/legacy"); string(got) != string(legacy) {
		t.Fatalf("schema-0 scheduler bytes changed: %q", got)
	}
	if st, ok := s.Status("current"); !ok || st.Name != "current" {
		t.Fatalf("current scheduler status = (%+v, %v)", st, ok)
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
