package encrypted_test

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/secret/envelope"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/state/encrypted"
	"github.com/KomeiDiSanXian/remilia/v2/state/statetest"
)

func makeRing(t *testing.T, active string, keys map[string]byte) *envelope.Keyring {
	t.Helper()
	var list []envelope.Key
	for id, fill := range keys {
		list = append(list, envelope.Key{ID: id, Material: bytes.Repeat([]byte{fill}, 32)})
	}
	ring, err := envelope.NewKeyring(active, list...)
	if err != nil {
		t.Fatalf("NewKeyring: %v", err)
	}
	return ring
}

func wrappedMemory(t *testing.T, ring *envelope.Keyring, scope string, allowLegacy bool) *encrypted.Store {
	t.Helper()
	s, err := encrypted.New(state.NewMemory(), encrypted.Config{Scope: scope, Keyring: ring, AllowLegacyPlaintext: allowLegacy})
	if err != nil {
		t.Fatalf("encrypted.New: %v", err)
	}
	return s
}

func TestEncryptedStoreConformance(t *testing.T) {
	statetest.RunSuite(t, statetest.Suite{
		New: func(t *testing.T) state.Store {
			return wrappedMemory(t, makeRing(t, "k1", map[string]byte{"k1": 1}), "t/p/a", true)
		},
		NewClocked: func(t *testing.T, now func() time.Time) state.Store {
			inner := state.NewMemoryWithClock(now)
			s, err := encrypted.New(inner, encrypted.Config{
				Scope: "t/p/a", Keyring: makeRing(t, "k1", map[string]byte{"k1": 1}), AllowLegacyPlaintext: true,
			})
			if err != nil {
				t.Fatalf("encrypted.New: %v", err)
			}
			return s
		},
	})
}

func TestEncryptedStoreCiphertextAtRestAndTypedErrors(t *testing.T) {
	ctx := context.Background()
	inner := state.NewMemory()
	ringA := makeRing(t, "k1", map[string]byte{"k1": 0x11})
	store, err := encrypted.New(inner, encrypted.Config{Scope: "tenant/onebot/a", Keyring: ringA, AllowLegacyPlaintext: true})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	const sentinel = "STATE-SENTINEL-VALUE-429"
	if err := store.Put(ctx, "ns", "k1", []byte(sentinel)); err != nil {
		t.Fatalf("Put: %v", err)
	}
	if err := store.Put(ctx, "ns", "k2", []byte("second-value")); err != nil {
		t.Fatalf("Put k2: %v", err)
	}
	raw, err := inner.Get(ctx, "ns", "k1")
	if err != nil {
		t.Fatalf("inner.Get: %v", err)
	}
	if !envelope.IsSealed(raw) || bytes.Contains(raw, []byte(sentinel)) {
		t.Fatal("underlying store contains plaintext or lacks envelope")
	}
	got, err := store.Get(ctx, "ns", "k1")
	if err != nil || string(got) != sentinel {
		t.Fatalf("Get = (%q, %v)", got, err)
	}

	// 同 key id 错误材料 -> ErrWrongKey；损坏密文 -> ErrCorrupt，且不影响其他 key。
	wrongRing := makeRing(t, "k1", map[string]byte{"k1": 0x99})
	wrongStore, err := encrypted.New(inner, encrypted.Config{Scope: "tenant/onebot/a", Keyring: wrongRing, AllowLegacyPlaintext: true})
	if err != nil {
		t.Fatalf("New wrong: %v", err)
	}
	if _, err := wrongStore.Get(ctx, "ns", "k1"); !errors.Is(err, envelope.ErrWrongKey) {
		t.Fatalf("wrong key Get = %v, want ErrWrongKey", err)
	}
	if _, err := wrongStore.Get(ctx, "ns", "k2"); !errors.Is(err, envelope.ErrWrongKey) {
		t.Fatalf("wrong key k2 Get = %v, want ErrWrongKey", err)
	}
	// 其他 scope 读取 -> ErrScopeMismatch。
	otherScope, err := encrypted.New(inner, encrypted.Config{Scope: "tenant/onebot/b", Keyring: ringA, AllowLegacyPlaintext: true})
	if err != nil {
		t.Fatalf("New other scope: %v", err)
	}
	if _, err := otherScope.Get(ctx, "ns", "k1"); !errors.Is(err, envelope.ErrScopeMismatch) {
		t.Fatalf("other scope Get = %v, want ErrScopeMismatch", err)
	}
	// 损坏 k2 密文：k1 仍可读，损坏 key 返回 ErrCorrupt。
	rawK2, _ := inner.Get(ctx, "ns", "k2")
	corrupt := append([]byte(nil), rawK2...)
	corrupt[len(corrupt)-1] ^= 0x01
	if err := inner.Put(ctx, "ns", "k2", corrupt); err != nil {
		t.Fatalf("corrupt Put: %v", err)
	}
	if got, err := store.Get(ctx, "ns", "k1"); err != nil || string(got) != sentinel {
		t.Fatalf("healthy key after corruption = (%q, %v)", got, err)
	}
	if _, err := store.Get(ctx, "ns", "k2"); !errors.Is(err, envelope.ErrCorrupt) {
		t.Fatalf("corrupt Get = %v, want ErrCorrupt", err)
	}
	if _, err := store.List(ctx, "ns", "", 0); !errors.Is(err, envelope.ErrCorrupt) {
		t.Fatalf("List with corrupt record = %v, want ErrCorrupt", err)
	}
}

func TestEncryptedStoreLegacyPlaintextPolicy(t *testing.T) {
	ctx := context.Background()
	inner := state.NewMemory()
	if err := inner.Put(ctx, "ns", "legacy", []byte("legacy-plaintext")); err != nil {
		t.Fatalf("Put legacy: %v", err)
	}
	ring := makeRing(t, "k1", map[string]byte{"k1": 0x21})
	compat, err := encrypted.New(inner, encrypted.Config{Scope: "acct", Keyring: ring, AllowLegacyPlaintext: true})
	if err != nil {
		t.Fatalf("New compat: %v", err)
	}
	got, err := compat.Get(ctx, "ns", "legacy")
	if err != nil || string(got) != "legacy-plaintext" {
		t.Fatalf("legacy Get = (%q, %v)", got, err)
	}
	items, err := compat.List(ctx, "ns", "", 0)
	if err != nil || len(items) != 1 || string(items[0].Value) != "legacy-plaintext" {
		t.Fatalf("legacy List = (%+v, %v)", items, err)
	}
	// 新写入始终加密，即使允许读取历史明文。
	if err := compat.Put(ctx, "ns", "new", []byte("new-plaintext")); err != nil {
		t.Fatalf("Put new: %v", err)
	}
	rawNew, _ := inner.Get(ctx, "ns", "new")
	if !envelope.IsSealed(rawNew) || bytes.Contains(rawNew, []byte("new-plaintext")) {
		t.Fatal("new write under compat mode was not encrypted")
	}
	strict, err := encrypted.New(inner, encrypted.Config{Scope: "acct", Keyring: ring, AllowLegacyPlaintext: false})
	if err != nil {
		t.Fatalf("New strict: %v", err)
	}
	if _, err := strict.Get(ctx, "ns", "legacy"); !errors.Is(err, envelope.ErrPlaintext) {
		t.Fatalf("strict legacy Get = %v, want ErrPlaintext", err)
	}
	if _, err := strict.Get(ctx, "ns", "new"); err != nil {
		t.Fatalf("strict encrypted Get = %v", err)
	}
}

func TestEncryptedStoreKeyRotationMigrationIdempotent(t *testing.T) {
	ctx := context.Background()
	inner := state.NewMemory()
	if err := inner.Put(ctx, "ns", "legacy", []byte("legacy-value")); err != nil {
		t.Fatalf("Put legacy: %v", err)
	}
	k1 := makeRing(t, "k1", map[string]byte{"k1": 0x31})
	oldStore, _ := encrypted.New(inner, encrypted.Config{Scope: "acct", Keyring: k1, AllowLegacyPlaintext: true})
	if err := oldStore.Put(ctx, "ns", "oldkey", []byte("old-key-value")); err != nil {
		t.Fatalf("Put oldkey: %v", err)
	}
	oldRaw, _ := inner.Get(ctx, "ns", "oldkey")
	if id, _ := envelope.HeaderKeyID(oldRaw); id != "k1" {
		t.Fatalf("old key id = %q", id)
	}

	rotated := makeRing(t, "k2", map[string]byte{"k1": 0x31, "k2": 0x32})
	newStore, err := encrypted.New(inner, encrypted.Config{Scope: "acct", Keyring: rotated, AllowLegacyPlaintext: true})
	if err != nil {
		t.Fatalf("New rotated: %v", err)
	}
	// 轮换后旧密文与历史明文仍可读。
	for key, want := range map[string]string{"legacy": "legacy-value", "oldkey": "old-key-value"} {
		got, err := newStore.Get(ctx, "ns", key)
		if err != nil || string(got) != want {
			t.Fatalf("pre-migration Get(%s) = (%q, %v)", key, got, err)
		}
	}
	migrated, err := newStore.MigrateNamespace(ctx, "ns")
	if err != nil {
		t.Fatalf("MigrateNamespace: %v", err)
	}
	if migrated.Scanned != 2 || migrated.Migrated != 2 {
		t.Fatalf("migration result = %+v, want scanned=2 migrated=2", migrated)
	}
	for _, key := range []string{"legacy", "oldkey"} {
		raw, _ := inner.Get(ctx, "ns", key)
		if id, err := envelope.HeaderKeyID(raw); err != nil || id != "k2" {
			t.Fatalf("%s key id after migration = (%q, %v), want k2", key, id, err)
		}
	}
	again, err := newStore.MigrateNamespace(ctx, "ns")
	if err != nil {
		t.Fatalf("second MigrateNamespace: %v", err)
	}
	if again.Migrated != 0 || again.Scanned != 2 {
		t.Fatalf("second migration = %+v, want idempotent 0 migrated", again)
	}
	// 移除旧 key 后迁移后的数据仍可读；写入使用新 active key。
	onlyNew := makeRing(t, "k2", map[string]byte{"k2": 0x32})
	finalStore, err := encrypted.New(inner, encrypted.Config{Scope: "acct", Keyring: onlyNew, AllowLegacyPlaintext: false})
	if err != nil {
		t.Fatalf("New final: %v", err)
	}
	for key, want := range map[string]string{"legacy": "legacy-value", "oldkey": "old-key-value"} {
		got, err := finalStore.Get(ctx, "ns", key)
		if err != nil || string(got) != want {
			t.Fatalf("post-rotation Get(%s) = (%q, %v)", key, got, err)
		}
	}
	if err := finalStore.Put(ctx, "ns", "fresh", []byte("fresh-value")); err != nil {
		t.Fatalf("Put fresh: %v", err)
	}
	rawFresh, _ := inner.Get(ctx, "ns", "fresh")
	if id, _ := envelope.HeaderKeyID(rawFresh); id != "k2" {
		t.Fatalf("fresh key id = %q, want k2", id)
	}
}

func TestEncryptedStoreConcurrentReadsWritesAndMigration(t *testing.T) {
	ctx := context.Background()
	inner := state.NewMemory()
	k1 := makeRing(t, "k1", map[string]byte{"k1": 0x41})
	oldStore, _ := encrypted.New(inner, encrypted.Config{Scope: "acct", Keyring: k1, AllowLegacyPlaintext: true})
	for i := range 16 {
		if err := oldStore.Put(ctx, "ns", "key-"+strings.Repeat("x", i%3)+string(rune('a'+i)), []byte("value")); err != nil {
			t.Fatalf("seed Put: %v", err)
		}
	}
	rotated := makeRing(t, "k2", map[string]byte{"k1": 0x41, "k2": 0x42})
	newStore, _ := encrypted.New(inner, encrypted.Config{Scope: "acct", Keyring: rotated, AllowLegacyPlaintext: true})
	var wg sync.WaitGroup
	errCh := make(chan error, 32)
	start := make(chan struct{})
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		if _, err := newStore.MigrateNamespace(ctx, "ns"); err != nil {
			errCh <- err
		}
	}()
	go func() {
		defer wg.Done()
		<-start
		for range 40 {
			key := "concurrent"
			if err := newStore.Put(ctx, "ns", key, []byte("value")); err != nil {
				errCh <- err
				return
			}
			if _, err := newStore.Get(ctx, "ns", key); err != nil {
				errCh <- err
				return
			}
		}
	}()
	close(start)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent operation failed: %v", err)
	}
	if got, err := newStore.Get(ctx, "ns", "concurrent"); err != nil || string(got) != "value" {
		t.Fatalf("final Get = (%q, %v)", got, err)
	}
}
