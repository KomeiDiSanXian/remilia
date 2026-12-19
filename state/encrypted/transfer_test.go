package encrypted

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/secret/envelope"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

func transferKeyring(t *testing.T) *envelope.Keyring {
	t.Helper()
	ring, err := envelope.NewKeyring("k1", envelope.Key{ID: "k1", Material: bytes.Repeat([]byte{0x11}, 32)})
	if err != nil {
		t.Fatalf("NewKeyring: %v", err)
	}
	return ring
}

func TestEncryptedStoreExporterAndReplaceScopeSemantics(t *testing.T) {
	ctx := context.Background()
	inner := state.NewMemory()
	ring := transferKeyring(t)
	store, err := New(inner, Config{Scope: "acct/key", Keyring: ring})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := store.Put(ctx, "ns", "k", []byte("secret-value"), state.WithTTL(time.Hour)); err != nil {
		t.Fatalf("Put: %v", err)
	}
	raw, err := inner.Get(ctx, "ns", "k")
	if err != nil {
		t.Fatalf("inner Get: %v", err)
	}
	if !envelope.IsSealed(raw) || bytes.Contains(raw, []byte("secret-value")) {
		t.Fatalf("inner value is not sealed ciphertext: %q", raw)
	}
	namespaces, err := store.ListNamespaces(ctx)
	if err != nil || len(namespaces) != 1 || namespaces[0] != "ns" {
		t.Fatalf("ListNamespaces = (%v, %v)", namespaces, err)
	}
	entries, err := store.ExportNamespace(ctx, "ns")
	if err != nil || len(entries) != 1 {
		t.Fatalf("ExportNamespace = (%+v, %v)", entries, err)
	}
	if string(entries[0].Value) != "secret-value" || entries[0].ExpiresAt == nil {
		t.Fatalf("exported entry = %+v", entries[0])
	}
	// ReplaceScope 必须把明文重新加密后委托 inner 原子替换。
	expiry := time.Now().Add(20 * time.Minute).UTC()
	if err := store.ReplaceScope(ctx, "", []state.Entry{
		{Namespace: "ns", Key: "new", Value: []byte("new-secret"), ExpiresAt: &expiry},
	}); err != nil {
		t.Fatalf("ReplaceScope: %v", err)
	}
	rawNew, err := inner.Get(ctx, "ns", "new")
	if err != nil {
		t.Fatalf("inner new Get: %v", err)
	}
	if !envelope.IsSealed(rawNew) || bytes.Contains(rawNew, []byte("new-secret")) {
		t.Fatalf("ReplaceScope wrote plaintext: %q", rawNew)
	}
	got, err := store.Get(ctx, "ns", "new")
	if err != nil || string(got) != "new-secret" {
		t.Fatalf("Get after replace = (%q, %v)", got, err)
	}
	if _, err := store.Get(ctx, "ns", "k"); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("old key after replace = %v, want ErrNotFound", err)
	}
	entries, err = store.ExportNamespace(ctx, "ns")
	if err != nil || len(entries) != 1 || entries[0].ExpiresAt == nil {
		t.Fatalf("ExportNamespace after replace = (%+v, %v)", entries, err)
	}
	// CAS/TTL/DeleteIf 在替换后保持语义。
	if ok, err := state.CASWithTTL(ctx, store, "ns", "new", []byte("new-secret"), []byte("v2"), time.Minute); err != nil || !ok {
		t.Fatalf("CASWithTTL = (%v, %v)", ok, err)
	}
	if ok, err := state.DeleteIf(ctx, store, "ns", "new", []byte("v2")); err != nil || !ok {
		t.Fatalf("DeleteIf = (%v, %v)", ok, err)
	}
}

func TestEncryptedStoreExporterLegacyPlaintextPolicy(t *testing.T) {
	ctx := context.Background()
	inner := state.NewMemory()
	if err := inner.Put(ctx, "ns", "legacy", []byte("plain")); err != nil {
		t.Fatal(err)
	}
	ring := transferKeyring(t)
	legacy, err := New(inner, Config{Scope: "acct/key", Keyring: ring, AllowLegacyPlaintext: true})
	if err != nil {
		t.Fatal(err)
	}
	entries, err := legacy.ExportNamespace(ctx, "ns")
	if err != nil || len(entries) != 1 || string(entries[0].Value) != "plain" {
		t.Fatalf("legacy ExportNamespace = (%+v, %v)", entries, err)
	}
	strict, err := New(inner, Config{Scope: "acct/key", Keyring: ring, AllowLegacyPlaintext: false})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := strict.ExportNamespace(ctx, "ns"); !errors.Is(err, envelope.ErrPlaintext) {
		t.Fatalf("strict ExportNamespace legacy = %v, want ErrPlaintext", err)
	}
}
