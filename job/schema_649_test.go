package job

import (
	"context"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/state"
)

func TestJobSchemaLegacyMigrationAndFuturePreserved649(t *testing.T) {
	ctx := context.Background()
	store := state.NewMemory()
	// #679：缺失 schema_version 的预发布记录拒绝，不得被注册覆盖。
	legacy := []byte(`{"spec":{"id":"legacy"},"state":"pending","updated_at":"2025-12-31T23:00:00Z"}`)
	if err := store.Put(ctx, "jobs", "job/legacy", legacy); err != nil {
		t.Fatal(err)
	}
	// 当前 schema 记录可读取。
	current := []byte(`{"schema_version":1,"spec":{"id":"current"},"state":"pending","updated_at":"2025-12-31T23:00:00Z"}`)
	if err := store.Put(ctx, "jobs", "job/current", current); err != nil {
		t.Fatal(err)
	}
	clk := time.Date(2025, 12, 31, 23, 30, 0, 0, time.UTC)
	m := NewManager(WithClock(func() time.Time { return clk }), WithState(store), WithOwnership(newDurableOwnership("node-a", 1, true)))
	if _, ok := m.Status("legacy"); ok {
		t.Fatal("schema-0 job record unexpectedly loaded")
	}
	if err := m.Register(Spec{ID: "legacy"}, func(context.Context) error { return nil }); err == nil || !containsErr(err, ErrRecordIncompatible) {
		t.Fatalf("schema-0 job error = %v, want ErrRecordIncompatible", err)
	}
	if got, _ := store.Get(ctx, "jobs", "job/legacy"); string(got) != string(legacy) {
		t.Fatalf("schema-0 job bytes changed: %q", got)
	}
	if st, ok := m.Status("current"); !ok || st.ID != "current" {
		t.Fatalf("current job status = (%+v, %v)", st, ok)
	}

	future := []byte(`{"schema_version":99,"spec":{"id":"future"},"state":"pending"}`)
	if err := store.Put(ctx, "jobs", "job/future", future); err != nil {
		t.Fatal(err)
	}
	if err := m.Register(Spec{ID: "future"}, func(context.Context) error { return nil }); err == nil {
		t.Fatal("future job record overwritten")
	} else if err != ErrRecordIncompatible && err.Error() == "" {
		t.Fatalf("future job error = %v, want ErrRecordIncompatible", err)
	} else if !containsErr(err, ErrRecordIncompatible) {
		t.Fatalf("future job error = %v, want ErrRecordIncompatible", err)
	}
	if got, _ := store.Get(ctx, "jobs", "job/future"); string(got) != string(future) {
		t.Fatalf("future job bytes changed: %q", got)
	}
}

func containsErr(err error, target error) bool {
	for err != nil {
		if err == target {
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
