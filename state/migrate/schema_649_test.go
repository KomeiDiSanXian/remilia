package migrate

import (
	"context"
	"errors"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/state/schema"
)

func snapshotMap649(t *testing.T, store state.Store) map[string]string {
	t.Helper()
	entries, err := state.SnapshotAll(context.Background(), store)
	if err != nil {
		t.Fatalf("SnapshotAll: %v", err)
	}
	out := make(map[string]string, len(entries))
	for _, entry := range entries {
		out[entry.Namespace+"\x00"+entry.Key] = string(entry.Value)
	}
	return out
}

func assertSnapshotEqual649(t *testing.T, before, after map[string]string) {
	t.Helper()
	if len(before) != len(after) {
		t.Fatalf("destination record count changed: before=%d after=%d", len(before), len(after))
	}
	for key, want := range before {
		if got := after[key]; got != want {
			t.Fatalf("destination record %q changed: got %q want %q", key, got, want)
		}
	}
}

func TestMigrateSchemaLegacyAcceptedFutureCorruptPreserveDestination649(t *testing.T) {
	ctx := context.Background()
	src := state.NewMemory()
	dst := state.NewMemory()
	validFSM := []byte(`{"schema_version":1,"machine":"signup","state":"name"}`)
	validSession := []byte(`{"schema_version":1,"chat_id":"g","entries":[]}`)
	if err := src.Put(ctx, "default/onebot/10001/fsm", "signup/g/u", validFSM); err != nil {
		t.Fatal(err)
	}
	if err := src.Put(ctx, "default/onebot/10001/ai.session", "chat:g", validSession); err != nil {
		t.Fatal(err)
	}
	// #679：缺失 schema_version 的预发布记录不再接受，目标保持不变。
	missing := []byte(`{"machine":"signup","state":"name"}`)
	if err := src.Put(ctx, "default/onebot/10001/fsm", "signup/missing", missing); err != nil {
		t.Fatal(err)
	}
	if _, err := Run(ctx, src, dst, Options{}); !errors.Is(err, schema.ErrMissingSchemaVersion) {
		t.Fatalf("migrate missing schema err = %v, want schema.ErrMissingSchemaVersion", err)
	}
	if len(snapshotMap649(t, dst)) != 0 {
		t.Fatalf("destination written after missing schema refusal: %+v", snapshotMap649(t, dst))
	}
	if err := src.Delete(ctx, "default/onebot/10001/fsm", "signup/missing"); err != nil {
		t.Fatal(err)
	}
	result, err := Run(ctx, src, dst, Options{})
	if err != nil {
		t.Fatalf("migrate current records: %v", err)
	}
	if result.RecordsWritten != 2 || !result.Verified {
		t.Fatalf("migrate result = %+v, want 2 written verified", result)
	}
	// 历史记录原始字节不变（读取方负责迁移）。
	after := snapshotMap649(t, dst)
	if after["default/onebot/10001/fsm\x00signup/g/u"] != string(validFSM) ||
		after["default/onebot/10001/ai.session\x00chat:g"] != string(validSession) {
		t.Fatalf("migrated destination = %+v", after)
	}
	if err := dst.Put(ctx, "default/onebot/10001/state", "marker", []byte("keep")); err != nil {
		t.Fatal(err)
	}

	// 未来 schema：typed ErrFutureVersion，源/目标原始字节保持不变，不写任何记录。
	future := []byte(`{"schema_version":99,"chat_id":"future"}`)
	if err := src.Put(ctx, "default/onebot/10001/ai.session", "chat:future", future); err != nil {
		t.Fatal(err)
	}
	beforeFuture := snapshotMap649(t, dst)
	if _, err := Run(ctx, src, dst, Options{}); !errors.Is(err, schema.ErrFutureVersion) {
		t.Fatalf("migrate future schema err = %v, want schema.ErrFutureVersion", err)
	}
	assertSnapshotEqual649(t, beforeFuture, snapshotMap649(t, dst))
	if got, _ := src.Get(ctx, "default/onebot/10001/ai.session", "chat:future"); string(got) != string(future) {
		t.Fatalf("source future bytes changed: %q", got)
	}
	if err := src.Delete(ctx, "default/onebot/10001/ai.session", "chat:future"); err != nil {
		t.Fatal(err)
	}

	// 损坏 JSON：typed ErrCorrupt，同样 fail closed。
	corrupt := []byte(`{broken`)
	if err := src.Put(ctx, "default/onebot/10001/fsm", "signup/corrupt", corrupt); err != nil {
		t.Fatal(err)
	}
	before := snapshotMap649(t, dst)
	if _, err := Run(ctx, src, dst, Options{}); !errors.Is(err, schema.ErrCorrupt) {
		t.Fatalf("migrate corrupt schema err = %v, want schema.ErrCorrupt", err)
	}
	assertSnapshotEqual649(t, before, snapshotMap649(t, dst))
	if got, _ := src.Get(ctx, "default/onebot/10001/fsm", "signup/corrupt"); string(got) != string(corrupt) {
		t.Fatalf("source corrupt bytes changed: %q", got)
	}
}
