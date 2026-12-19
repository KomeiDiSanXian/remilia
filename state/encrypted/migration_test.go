package encrypted_test

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/secret/envelope"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/state/encrypted"
)

func TestMigrateNamespaceDryRunCountsVerifyAndTTL(t *testing.T) {
	ctx := context.Background()
	inner := state.NewMemory()
	if err := inner.Put(ctx, "ns", "legacy", []byte("legacy-value"), state.WithTTL(time.Hour)); err != nil {
		t.Fatalf("seed legacy: %v", err)
	}
	oldRing := makeRing(t, "k1", map[string]byte{"k1": 0x21})
	oldStore, err := encrypted.New(inner, encrypted.Config{Scope: "acct", Keyring: oldRing, AllowLegacyPlaintext: true})
	if err != nil {
		t.Fatalf("new old store: %v", err)
	}
	if err := oldStore.Put(ctx, "ns", "oldkey", []byte("old-key-value"), state.WithTTL(2*time.Hour)); err != nil {
		t.Fatalf("seed oldkey: %v", err)
	}
	rotatedRing := makeRing(t, "k2", map[string]byte{"k1": 0x21, "k2": 0x22})
	activeSeed, err := encrypted.New(inner, encrypted.Config{Scope: "acct", Keyring: rotatedRing, AllowLegacyPlaintext: true})
	if err != nil {
		t.Fatalf("new active store: %v", err)
	}
	if err := activeSeed.Put(ctx, "ns", "active", []byte("active-value")); err != nil {
		t.Fatalf("seed active: %v", err)
	}
	beforeLegacy, _ := inner.Get(ctx, "ns", "legacy")
	beforeOld, _ := inner.Get(ctx, "ns", "oldkey")
	beforeActive, _ := inner.Get(ctx, "ns", "active")

	store, err := encrypted.New(inner, encrypted.Config{Scope: "acct", Keyring: rotatedRing, AllowLegacyPlaintext: true})
	if err != nil {
		t.Fatalf("New rotated: %v", err)
	}
	if _, err := store.VerifyNamespace(ctx, "ns"); !errors.Is(err, encrypted.ErrIncompleteMigration) {
		t.Fatalf("VerifyNamespace before migration = %v, want ErrIncompleteMigration", err)
	}
	dry, err := store.MigrateNamespaceWithOptions(ctx, "ns", encrypted.MigrateOptions{DryRun: true})
	if err != nil {
		t.Fatalf("dry-run migrate: %v", err)
	}
	if dry.Scanned != 3 || dry.Migrated != 0 || dry.AlreadyActive != 1 || dry.LegacyPlaintext != 1 || dry.WouldMigrate != 2 {
		t.Fatalf("dry-run stats = %+v, want scanned=3 migrated=0 already_active=1 legacy=1 would_migrate=2", dry)
	}
	afterLegacy, _ := inner.Get(ctx, "ns", "legacy")
	afterOld, _ := inner.Get(ctx, "ns", "oldkey")
	afterActive, _ := inner.Get(ctx, "ns", "active")
	if !bytes.Equal(beforeLegacy, afterLegacy) || !bytes.Equal(beforeOld, afterOld) || !bytes.Equal(beforeActive, afterActive) {
		t.Fatal("dry-run modified raw records")
	}

	first, err := store.MigrateNamespace(ctx, "ns")
	if err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if first.Scanned != 3 || first.Migrated != 2 || first.AlreadyActive != 1 || first.LegacyPlaintext != 1 || first.WouldMigrate != 0 {
		t.Fatalf("first stats = %+v", first)
	}
	for _, key := range []string{"legacy", "oldkey", "active"} {
		raw, err := inner.Get(ctx, "ns", key)
		if err != nil {
			t.Fatalf("raw Get(%s): %v", key, err)
		}
		id, err := envelope.HeaderKeyID(raw)
		if err != nil || id != "k2" {
			t.Fatalf("%s raw key id = (%q, %v), want k2", key, id, err)
		}
	}
	rawActiveAfter, _ := inner.Get(ctx, "ns", "active")
	if !bytes.Equal(beforeActive, rawActiveAfter) {
		t.Fatal("already-active record bytes changed during migration")
	}
	// TTL 在重加密后保留（legacy/oldkey 都带 TTL）。
	rawEntries, err := inner.ExportNamespace(ctx, "ns")
	if err != nil {
		t.Fatalf("raw export: %v", err)
	}
	ttlSeen := map[string]bool{}
	for _, item := range rawEntries {
		ttlSeen[item.Key] = item.ExpiresAt != nil
	}
	if !ttlSeen["legacy"] || !ttlSeen["oldkey"] || ttlSeen["active"] {
		t.Fatalf("TTL flags after migration = %+v", ttlSeen)
	}
	count, err := store.VerifyNamespace(ctx, "ns")
	if err != nil || count != 3 {
		t.Fatalf("VerifyNamespace = (%d, %v), want 3 nil", count, err)
	}
	again, err := store.MigrateNamespace(ctx, "ns")
	if err != nil || again.Migrated != 0 || again.AlreadyActive != 3 || again.Scanned != 3 {
		t.Fatalf("second migration = (%+v, %v)", again, err)
	}
	onlyActive, err := encrypted.New(inner, encrypted.Config{Scope: "acct", Keyring: rotatedRing.ActiveOnly(), AllowLegacyPlaintext: false})
	if err != nil {
		t.Fatalf("new active-only store: %v", err)
	}
	for key, want := range map[string]string{"legacy": "legacy-value", "oldkey": "old-key-value", "active": "active-value"} {
		got, err := onlyActive.Get(ctx, "ns", key)
		if err != nil || string(got) != want {
			t.Fatalf("active-only Get(%s) = (%q, %v), want %q", key, got, err, want)
		}
	}
}

func TestMigrateNamespaceTypedErrorsPreserveOtherRecords(t *testing.T) {
	ctx := context.Background()
	t.Run("corrupt ciphertext", func(t *testing.T) {
		inner := state.NewMemory()
		ring1 := makeRing(t, "k1", map[string]byte{"k1": 0x31})
		oldStore, _ := encrypted.New(inner, encrypted.Config{Scope: "acct", Keyring: ring1, AllowLegacyPlaintext: true})
		if err := oldStore.Put(ctx, "ns", "a-good", []byte("value-a")); err != nil {
			t.Fatal(err)
		}
		if err := oldStore.Put(ctx, "ns", "b-corrupt", []byte("value-b")); err != nil {
			t.Fatal(err)
		}
		if err := oldStore.Put(ctx, "ns", "c-good", []byte("value-c")); err != nil {
			t.Fatal(err)
		}
		rawCorrupt, _ := inner.Get(ctx, "ns", "b-corrupt")
		tampered := append([]byte(nil), rawCorrupt...)
		tampered[len(tampered)-1] ^= 0x01
		if err := inner.Put(ctx, "ns", "b-corrupt", tampered); err != nil {
			t.Fatal(err)
		}
		ring2 := makeRing(t, "k2", map[string]byte{"k1": 0x31, "k2": 0x32})
		store, _ := encrypted.New(inner, encrypted.Config{Scope: "acct", Keyring: ring2, AllowLegacyPlaintext: true})
		_, err := store.MigrateNamespace(ctx, "ns")
		if !errors.Is(err, envelope.ErrCorrupt) {
			t.Fatalf("migrate corrupt error = %v, want ErrCorrupt", err)
		}
		gotRaw, _ := inner.Get(ctx, "ns", "b-corrupt")
		if !bytes.Equal(gotRaw, tampered) {
			t.Fatal("corrupt record was modified during failed migration")
		}
		// 另一个损坏记录之前的 key 已完整迁移到 active key，可从失败点重跑。
		goodRaw, _ := inner.Get(ctx, "ns", "a-good")
		if id, err := envelope.HeaderKeyID(goodRaw); err != nil || id != "k2" {
			t.Fatalf("a-good key id = (%q, %v), want k2", id, err)
		}
		// 修复损坏记录后可重跑完成剩余迁移。
		if err := inner.Put(ctx, "ns", "b-corrupt", rawCorrupt); err != nil {
			t.Fatal(err)
		}
		res, err := store.MigrateNamespace(ctx, "ns")
		if err != nil || res.Migrated != 2 || res.AlreadyActive != 1 {
			t.Fatalf("rerun = (%+v, %v), want migrated=2 already_active=1", res, err)
		}
		if _, err := store.VerifyNamespace(ctx, "ns"); err != nil {
			t.Fatalf("VerifyNamespace after rerun: %v", err)
		}
	})
	t.Run("wrong key", func(t *testing.T) {
		inner := state.NewMemory()
		goodRing := makeRing(t, "k1", map[string]byte{"k1": 0x41})
		oldStore, _ := encrypted.New(inner, encrypted.Config{Scope: "acct", Keyring: goodRing, AllowLegacyPlaintext: true})
		if err := oldStore.Put(ctx, "ns", "k", []byte("v")); err != nil {
			t.Fatal(err)
		}
		wrongRing := makeRing(t, "k2", map[string]byte{"k1": 0x99, "k2": 0x42})
		store, _ := encrypted.New(inner, encrypted.Config{Scope: "acct", Keyring: wrongRing, AllowLegacyPlaintext: true})
		if _, err := store.MigrateNamespace(ctx, "ns"); !errors.Is(err, envelope.ErrWrongKey) {
			t.Fatalf("wrong key migrate error = %v, want ErrWrongKey", err)
		}
	})
}

type cancelAfterFirstCASStore struct {
	*state.Memory
	cancel context.CancelFunc
	calls  int
}

func (s *cancelAfterFirstCASStore) CAS(ctx context.Context, namespace, key string, old, new []byte) (bool, error) {
	ok, err := s.Memory.CAS(ctx, namespace, key, old, new)
	if ok && err == nil {
		s.calls++
		if s.calls == 1 && s.cancel != nil {
			s.cancel()
		}
	}
	return ok, err
}

func TestMigrateNamespaceInterruptedByCancellationResumes(t *testing.T) {
	baseCtx := context.Background()
	mem := state.NewMemory()
	ring1 := makeRing(t, "k1", map[string]byte{"k1": 0x51})
	oldStore, _ := encrypted.New(mem, encrypted.Config{Scope: "acct", Keyring: ring1, AllowLegacyPlaintext: true})
	for _, key := range []string{"k1", "k2", "k3"} {
		if err := oldStore.Put(baseCtx, "ns", key, []byte("value-"+key)); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(baseCtx)
	defer cancel()
	wrapped := &cancelAfterFirstCASStore{Memory: mem, cancel: cancel}
	ring2 := makeRing(t, "k2", map[string]byte{"k1": 0x51, "k2": 0x52})
	store, _ := encrypted.New(wrapped, encrypted.Config{Scope: "acct", Keyring: ring2, AllowLegacyPlaintext: true})
	partial, err := store.MigrateNamespace(ctx, "ns")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("interrupted migrate error = %v, want context.Canceled (partial=%+v)", err, partial)
	}
	if partial.Migrated != 1 {
		t.Fatalf("partial migrated = %+v, want 1", partial)
	}
	if _, err := store.VerifyNamespace(baseCtx, "ns"); !errors.Is(err, encrypted.ErrIncompleteMigration) {
		t.Fatalf("Verify after interrupt = %v, want ErrIncompleteMigration", err)
	}
	wrapped.cancel = nil
	resumed, err := store.MigrateNamespace(baseCtx, "ns")
	if err != nil {
		t.Fatalf("resume migrate: %v", err)
	}
	if resumed.Migrated != 2 || resumed.AlreadyActive != 1 || resumed.Scanned != 3 {
		t.Fatalf("resumed stats = %+v, want migrated=2 already_active=1 scanned=3", resumed)
	}
	if count, err := store.VerifyNamespace(baseCtx, "ns"); err != nil || count != 3 {
		t.Fatalf("Verify after resume = (%d, %v)", count, err)
	}
	for _, key := range []string{"k1", "k2", "k3"} {
		raw, _ := mem.Get(baseCtx, "ns", key)
		if id, err := envelope.HeaderKeyID(raw); err != nil || id != "k2" {
			t.Fatalf("%s key id = (%q, %v), want k2", key, id, err)
		}
	}
}
