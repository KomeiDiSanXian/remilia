package plugin

import (
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/plugin/trust"
)

func externalManifest(name, version string) Manifest {
	return Manifest{
		APIVersion: "v2",
		Name:       name,
		Version:    version,
		Scope:      ScopeAccount,
		Source:     SourceWASM,
		Isolation:  IsolationSandbox,
	}
}

func trustPolicy(t *testing.T, pub ed25519.PublicKey, lock *trust.Lockfile, requireSignature bool) *trust.Policy {
	t.Helper()
	policy := &trust.Policy{
		TrustedKeys:          map[string]ed25519.PublicKey{"k1": pub},
		RequireSignature:     requireSignature,
		AllowUnsignedBuiltin: true,
		Lockfile:             lock,
	}
	if err := policy.Validate(); err != nil {
		t.Fatalf("policy.Validate: %v", err)
	}
	return policy
}

func signManifest(t *testing.T, priv ed25519.PrivateKey, m Manifest, artifact []byte) trust.Entry {
	t.Helper()
	signer, err := trust.NewSigner("k1", priv)
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	entry, err := signer.SignDescriptor(trust.Descriptor{
		Name:    m.Name,
		Version: m.Version,
		Source:  string(m.Source),
	}, m, artifact)
	if err != nil {
		t.Fatalf("SignDescriptor: %v", err)
	}
	return entry
}

func TestRegistryRejectsUnsignedExternalPlugin(t *testing.T) {
	pub, _ := mustTrustKey(t)
	lock := trust.NewLockfile()
	reg := NewRegistry()
	reg.SetTrustPolicy(trustPolicy(t, pub, lock, true))

	err := reg.Register(func() *Descriptor {
		m := externalManifest("weather", "1.0.0")
		return &Descriptor{Manifest: m}
	})
	if err == nil {
		t.Fatal("unsigned wasm plugin should be rejected")
	}
	if !errors.Is(err, trust.ErrUnsigned) && !strings.Contains(err.Error(), "missing from lockfile") {
		t.Fatalf("error = %v, want unsigned or missing lockfile entry", err)
	}
}

func TestRegistryLoadsSignedExternalPlugin(t *testing.T) {
	pub, priv := mustTrustKey(t)
	m := externalManifest("weather", "1.0.0")
	artifact := []byte("wasm-bytes")
	entry := signManifest(t, priv, m, artifact)
	lock := trust.NewLockfile()
	if err := lock.Set(entry); err != nil {
		t.Fatalf("lock.Set: %v", err)
	}

	reg := NewRegistry()
	reg.SetTrustPolicy(trustPolicy(t, pub, lock, true))
	factory := func() *Descriptor { return &Descriptor{Manifest: m} }
	if err := reg.Register(factory); err != nil {
		t.Fatalf("Register signed plugin: %v", err)
	}
	if err := reg.Verify(factory(), artifact); err != nil {
		t.Fatalf("Verify correct artifact: %v", err)
	}
	if err := reg.Verify(factory(), []byte("tampered")); err == nil || !strings.Contains(err.Error(), "artifact hash mismatch") {
		t.Fatalf("Verify tampered artifact = %v", err)
	}
}

func TestRegistryVerifyRequiresPolicyForExternal(t *testing.T) {
	reg := NewRegistry()
	d := &Descriptor{Manifest: externalManifest("weather", "1.0.0")}
	err := reg.Verify(d, []byte("wasm"))
	if !errors.Is(err, trust.ErrNoPolicy) {
		t.Fatalf("Verify without policy = %v, want ErrNoPolicy", err)
	}
}

func TestRegistryBuiltinBypassesTrustPolicy(t *testing.T) {
	pub, _ := mustTrustKey(t)
	lock := trust.NewLockfile()
	reg := NewRegistry()
	reg.SetTrustPolicy(trustPolicy(t, pub, lock, true))

	native := Manifest{
		APIVersion: "v2",
		Name:       "native-plugin",
		Version:    "1.0.0",
		Scope:      ScopeAccount,
		Source:     SourceNative,
		Isolation:  IsolationInProc,
	}
	if err := reg.Register(func() *Descriptor { return &Descriptor{Manifest: native} }); err != nil {
		t.Fatalf("native plugin should bypass: %v", err)
	}
	if err := reg.Verify(&Descriptor{Manifest: native}, []byte("ignored")); err != nil {
		t.Fatalf("Verify native plugin: %v", err)
	}

	builtin := Manifest{
		APIVersion: "v2",
		Name:       "builtin-plugin",
		Version:    "1.0.0",
		Scope:      ScopeAccount,
		Source:     SourceBuiltin,
		Isolation:  IsolationInProc,
	}
	if err := reg.Register(func() *Descriptor { return &Descriptor{Manifest: builtin} }); err != nil {
		t.Fatalf("builtin plugin should bypass: %v", err)
	}
	if err := reg.Verify(&Descriptor{Manifest: builtin}, nil); err != nil {
		t.Fatalf("Verify builtin plugin: %v", err)
	}
}

func TestRegistryRejectsTamperedExternalManifest(t *testing.T) {
	pub, priv := mustTrustKey(t)
	m := externalManifest("weather", "1.0.0")
	entry := signManifest(t, priv, m, []byte("wasm"))
	lock := trust.NewLockfile()
	if err := lock.Set(entry); err != nil {
		t.Fatalf("lock.Set: %v", err)
	}
	reg := NewRegistry()
	reg.SetTrustPolicy(trustPolicy(t, pub, lock, true))

	tampered := m
	tampered.Version = "1.0.1"
	err := reg.Register(func() *Descriptor { return &Descriptor{Manifest: tampered} })
	if err == nil || !strings.Contains(err.Error(), "version drift") {
		t.Fatalf("Register tampered version = %v, want version drift", err)
	}
}

func TestRegistryRotatedKeyVerifiesLockfile(t *testing.T) {
	newPub, newPriv := mustTrustKey(t)
	m := externalManifest("weather", "1.0.0")
	artifact := []byte("wasm")
	entry := signManifest(t, newPriv, m, artifact)
	lock := trust.NewLockfile()
	if err := lock.Set(entry); err != nil {
		t.Fatalf("lock.Set: %v", err)
	}
	// 旧 key 已撤销；新 key 验证新 lockfile。
	policy := &trust.Policy{
		TrustedKeys:          map[string]ed25519.PublicKey{"k1": newPub},
		RevokedKeys:          []string{"old"},
		RequireSignature:     true,
		AllowUnsignedBuiltin: true,
		Lockfile:             lock,
	}
	reg := NewRegistry()
	reg.SetTrustPolicy(policy)
	if err := reg.Register(func() *Descriptor { return &Descriptor{Manifest: m} }); err != nil {
		t.Fatalf("Register with rotated key: %v", err)
	}
	if err := reg.Verify(&Descriptor{Manifest: m}, artifact); err != nil {
		t.Fatalf("Verify with rotated key: %v", err)
	}
}

func mustTrustKey(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	return pub, priv
}
