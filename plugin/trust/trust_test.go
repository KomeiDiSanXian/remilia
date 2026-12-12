package trust_test

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/plugin/trust"
)

func newKey(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	return pub, priv
}

func mustSigner(t *testing.T, id string, priv ed25519.PrivateKey) *trust.Signer {
	t.Helper()
	signer, err := trust.NewSigner(id, priv)
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	return signer
}

func externalDescriptor(version string) trust.Descriptor {
	return trust.Descriptor{Name: "weather", Version: version, Source: trust.SourceWASM}
}

func signedEntry(t *testing.T, signer *trust.Signer, desc trust.Descriptor, manifest map[string]any, artifact []byte) trust.Entry {
	t.Helper()
	entry, err := signer.SignDescriptor(desc, manifest, artifact)
	if err != nil {
		t.Fatalf("SignDescriptor: %v", err)
	}
	return entry
}

func TestLockfileRoundTripIsDeterministic(t *testing.T) {
	_, priv := newKey(t)
	desc := externalDescriptor("1.0.0")
	manifest := map[string]any{"name": "weather", "version": "1.0.0", "source": "wasm"}
	entry := signedEntry(t, mustSigner(t, "k1", priv), desc, manifest, []byte("wasm-bytes"))
	builtin := trust.Entry{
		Name:           "ping",
		Version:        "1.0.0",
		Source:         trust.SourceBuiltin,
		ManifestSHA256: trust.HashBytes([]byte(`{"name":"ping"}`)),
	}

	lock := trust.NewLockfile()
	if err := lock.Set(entry); err != nil {
		t.Fatalf("Set(entry): %v", err)
	}
	if err := lock.Set(builtin); err != nil {
		t.Fatalf("Set(builtin): %v", err)
	}
	path := filepath.Join(t.TempDir(), "plugin.lock")
	if err := trust.SaveLockfile(path, lock); err != nil {
		t.Fatalf("SaveLockfile: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if !strings.HasSuffix(string(data), "\n") {
		t.Fatal("lockfile must end with a newline")
	}
	loaded, err := trust.LoadLockfile(path)
	if err != nil {
		t.Fatalf("LoadLockfile: %v", err)
	}
	if got := loaded.Names(); len(got) != 2 || got[0] != "ping" || got[1] != "weather" {
		t.Fatalf("names = %v, want [ping weather]", got)
	}
	got, ok := loaded.Entry("weather")
	if !ok {
		t.Fatal("weather entry missing")
	}
	if got != entry {
		t.Fatalf("entry = %+v, want %+v", got, entry)
	}

	// 同样的 lockfile 再序列化必须字节一致。
	other := filepath.Join(t.TempDir(), "plugin.lock")
	if err := trust.SaveLockfile(other, loaded); err != nil {
		t.Fatalf("SaveLockfile again: %v", err)
	}
	again, err := os.ReadFile(other)
	if err != nil {
		t.Fatalf("ReadFile again: %v", err)
	}
	if string(again) != string(data) {
		t.Fatalf("lockfile is not deterministic:\n%s\n---\n%s", data, again)
	}
}

func TestLockfileValidateRejectsMalformedEntries(t *testing.T) {
	validHash := strings.Repeat("a", 64)
	cases := []struct {
		name  string
		lock  *trust.Lockfile
		match string
	}{
		{
			name:  "schema",
			lock:  &trust.Lockfile{Schema: 2},
			match: "unsupported lockfile schema",
		},
		{
			name: "duplicate",
			lock: &trust.Lockfile{Schema: 1, Entries: []trust.Entry{
				{Name: "a", Version: "1", Source: "builtin", ManifestSHA256: validHash},
				{Name: "a", Version: "2", Source: "builtin", ManifestSHA256: validHash},
			}},
			match: "duplicate entry",
		},
		{
			name: "bad hash",
			lock: &trust.Lockfile{Schema: 1, Entries: []trust.Entry{
				{Name: "a", Version: "1", Source: "builtin", ManifestSHA256: "ABC"},
			}},
			match: "manifest_sha256",
		},
		{
			name: "external missing artifact",
			lock: &trust.Lockfile{Schema: 1, Entries: []trust.Entry{
				{Name: "a", Version: "1", Source: "wasm", ManifestSHA256: validHash},
			}},
			match: "artifact_sha256",
		},
		{
			name: "key without signature",
			lock: &trust.Lockfile{Schema: 1, Entries: []trust.Entry{
				{Name: "a", Version: "1", Source: "builtin", ManifestSHA256: validHash, KeyID: "k1"},
			}},
			match: "requires a signature",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.lock.Validate()
			if err == nil || !strings.Contains(err.Error(), tc.match) {
				t.Fatalf("Validate() = %v, want error containing %q", err, tc.match)
			}
		})
	}
}

func TestVerifyDescriptorHappyPath(t *testing.T) {
	pub, priv := newKey(t)
	desc := externalDescriptor("1.0.0")
	manifest := map[string]any{"name": "weather", "version": "1.0.0", "source": "wasm"}
	artifact := []byte("wasm-bytes")
	entry := signedEntry(t, mustSigner(t, "k1", priv), desc, manifest, artifact)
	lock := trust.NewLockfile()
	if err := lock.Set(entry); err != nil {
		t.Fatalf("Set: %v", err)
	}
	policy := &trust.Policy{
		TrustedKeys:          map[string]ed25519.PublicKey{"k1": pub},
		RequireSignature:     true,
		AllowUnsignedBuiltin: true,
		Lockfile:             lock,
	}
	if err := policy.VerifyDescriptor(desc, manifest, artifact); err != nil {
		t.Fatalf("VerifyDescriptor: %v", err)
	}
	if err := policy.VerifyDescriptor(desc, manifest, nil); err != nil {
		t.Fatalf("VerifyDescriptor without artifact bytes: %v", err)
	}
}

func TestVerifyDescriptorRejectsTampering(t *testing.T) {
	pub, priv := newKey(t)
	desc := externalDescriptor("1.0.0")
	manifest := map[string]any{"name": "weather", "version": "1.0.0", "source": "wasm", "entry": "run"}
	artifact := []byte("wasm-v1")
	entry := signedEntry(t, mustSigner(t, "k1", priv), desc, manifest, artifact)
	lock := trust.NewLockfile()
	if err := lock.Set(entry); err != nil {
		t.Fatalf("Set: %v", err)
	}
	policy := &trust.Policy{
		TrustedKeys:          map[string]ed25519.PublicKey{"k1": pub},
		RequireSignature:     true,
		AllowUnsignedBuiltin: true,
		Lockfile:             lock,
	}

	tamperedManifest := map[string]any{"name": "weather", "version": "1.0.0", "source": "wasm", "entry": "exfiltrate"}
	if err := policy.VerifyDescriptor(desc, tamperedManifest, artifact); err == nil || !strings.Contains(err.Error(), "manifest hash mismatch") {
		t.Fatalf("tampered manifest error = %v", err)
	}

	if err := policy.VerifyDescriptor(desc, manifest, []byte("wasm-v2")); err == nil || !strings.Contains(err.Error(), "artifact hash mismatch") {
		t.Fatalf("tampered artifact error = %v", err)
	}
}

func TestVerifyDescriptorRejectsUnknownKey(t *testing.T) {
	pub := mustKey(t)
	_, otherPriv := newKey(t)
	desc := externalDescriptor("1.0.0")
	manifest := map[string]any{"name": "weather"}
	artifact := []byte("wasm")
	entry := signedEntry(t, mustSigner(t, "unknown", otherPriv), desc, manifest, artifact)
	lock := trust.NewLockfile()
	if err := lock.Set(entry); err != nil {
		t.Fatalf("Set: %v", err)
	}
	policy := &trust.Policy{
		TrustedKeys:          map[string]ed25519.PublicKey{"k1": pub},
		AllowUnsignedBuiltin: true,
		Lockfile:             lock,
	}
	err := policy.VerifyDescriptor(desc, manifest, artifact)
	if !errors.Is(err, trust.ErrUnknownKey) {
		t.Fatalf("error = %v, want ErrUnknownKey", err)
	}
}

func TestVerifyDescriptorRejectsRevokedKey(t *testing.T) {
	pub, priv := newKey(t)
	desc := externalDescriptor("1.0.0")
	manifest := map[string]any{"name": "weather"}
	artifact := []byte("wasm")
	entry := signedEntry(t, mustSigner(t, "old", priv), desc, manifest, artifact)
	lock := trust.NewLockfile()
	if err := lock.Set(entry); err != nil {
		t.Fatalf("Set: %v", err)
	}
	policy := &trust.Policy{
		TrustedKeys:          map[string]ed25519.PublicKey{"old": pub},
		RevokedKeys:          []string{"old"},
		RequireSignature:     true,
		AllowUnsignedBuiltin: true,
		Lockfile:             lock,
	}
	err := policy.VerifyDescriptor(desc, manifest, artifact)
	if !errors.Is(err, trust.ErrRevoked) {
		t.Fatalf("error = %v, want ErrRevoked", err)
	}
}

func TestKeyRotation(t *testing.T) {
	oldPub, oldPriv := newKey(t)
	newPub, newPriv := newKey(t)
	desc := externalDescriptor("1.0.0")
	manifest := map[string]any{"name": "weather", "version": "1.0.0"}
	artifact := []byte("wasm")

	oldEntry := signedEntry(t, mustSigner(t, "old", oldPriv), desc, manifest, artifact)
	oldLock := trust.NewLockfile()
	if err := oldLock.Set(oldEntry); err != nil {
		t.Fatalf("Set old: %v", err)
	}
	oldPolicy := &trust.Policy{
		TrustedKeys:          map[string]ed25519.PublicKey{"old": oldPub},
		RequireSignature:     true,
		AllowUnsignedBuiltin: true,
		Lockfile:             oldLock,
	}
	if err := oldPolicy.VerifyDescriptor(desc, manifest, artifact); err != nil {
		t.Fatalf("old key should verify before rotation: %v", err)
	}

	// 轮换：新 key 重签同一插件，旧 key 保留在 keys 中但被撤销。
	newEntry := signedEntry(t, mustSigner(t, "new", newPriv), desc, manifest, artifact)
	newLock := trust.NewLockfile()
	if err := newLock.Set(newEntry); err != nil {
		t.Fatalf("Set new: %v", err)
	}
	rotated := &trust.Policy{
		TrustedKeys: map[string]ed25519.PublicKey{
			"old": oldPub,
			"new": newPub,
		},
		RevokedKeys:          []string{"old"},
		RequireSignature:     true,
		AllowUnsignedBuiltin: true,
		Lockfile:             newLock,
	}
	if err := rotated.VerifyDescriptor(desc, manifest, artifact); err != nil {
		t.Fatalf("rotated key should verify new lockfile: %v", err)
	}

	rotated.Lockfile = oldLock
	err := rotated.VerifyDescriptor(desc, manifest, artifact)
	if !errors.Is(err, trust.ErrRevoked) {
		t.Fatalf("old signature error = %v, want ErrRevoked", err)
	}
}

func TestUnsignedExternalRejectedWhenRequired(t *testing.T) {
	desc := externalDescriptor("1.0.0")
	manifest := map[string]any{"name": "weather"}
	artifact := []byte("wasm")
	entry := trust.Entry{
		Name:           desc.Name,
		Version:        desc.Version,
		Source:         desc.Source,
		ManifestSHA256: mustHash(t, manifest),
		ArtifactSHA256: trust.HashBytes(artifact),
	}
	lock := trust.NewLockfile()
	if err := lock.Set(entry); err != nil {
		t.Fatalf("Set: %v", err)
	}
	policy := &trust.Policy{
		TrustedKeys:          map[string]ed25519.PublicKey{"k1": mustKey(t)},
		RequireSignature:     true,
		AllowUnsignedBuiltin: true,
		Lockfile:             lock,
	}
	err := policy.VerifyDescriptor(desc, manifest, artifact)
	if !errors.Is(err, trust.ErrUnsigned) {
		t.Fatalf("error = %v, want ErrUnsigned", err)
	}

	// 显式关闭 require_signature 时允许未签名，但仍校验哈希。
	policy.RequireSignature = false
	if err := policy.VerifyDescriptor(desc, manifest, artifact); err != nil {
		t.Fatalf("unsigned allowed when not required: %v", err)
	}
}

func TestBuiltinBypass(t *testing.T) {
	pub, priv := newKey(t)
	desc := trust.Descriptor{Name: "ping", Version: "1.0.0", Source: trust.SourceBuiltin}
	manifest := map[string]any{"name": "ping", "version": "1.0.0", "source": "builtin"}
	policy := &trust.Policy{
		TrustedKeys:          map[string]ed25519.PublicKey{"k1": pub},
		RequireSignature:     true,
		AllowUnsignedBuiltin: true,
	}
	if err := policy.VerifyDescriptor(desc, manifest, nil); err != nil {
		t.Fatalf("builtin without lockfile should bypass: %v", err)
	}

	entry := trust.Entry{
		Name:           desc.Name,
		Version:        desc.Version,
		Source:         desc.Source,
		ManifestSHA256: mustHash(t, manifest),
		KeyID:          "k1",
		Signature:      mustSignature(t, priv, desc, manifest),
	}
	lock := trust.NewLockfile()
	if err := lock.Set(entry); err != nil {
		t.Fatalf("Set: %v", err)
	}
	policy.Lockfile = lock
	if err := policy.VerifyDescriptor(desc, manifest, nil); err != nil {
		t.Fatalf("builtin signed entry: %v", err)
	}
	if err := policy.VerifyDescriptor(desc, map[string]any{"name": "ping", "source": "builtin"}, nil); err == nil || !strings.Contains(err.Error(), "manifest hash mismatch") {
		t.Fatalf("tampered builtin error = %v", err)
	}
}

func TestPolicyValidate(t *testing.T) {
	p := &trust.Policy{RequireSignature: true}
	err := p.Validate()
	if err == nil || !strings.Contains(err.Error(), "no trusted keys") {
		t.Fatalf("Validate() = %v", err)
	}
	p = &trust.Policy{
		TrustedKeys:      map[string]ed25519.PublicKey{"k1": mustKey(t)},
		RequireSignature: true,
	}
	err = p.Validate()
	if !errors.Is(err, trust.ErrNoLockfile) {
		t.Fatalf("Validate() = %v, want ErrNoLockfile", err)
	}
}

func TestConfigPolicyAndLoadConfig(t *testing.T) {
	pub, priv := newKey(t)
	desc := externalDescriptor("1.0.0")
	manifest := map[string]any{"name": "weather"}
	artifact := []byte("wasm")
	entry := signedEntry(t, mustSigner(t, "k1", priv), desc, manifest, artifact)

	dir := t.TempDir()
	lockPath := filepath.Join(dir, "plugin.lock")
	lock := trust.NewLockfile()
	if err := lock.Set(entry); err != nil {
		t.Fatalf("Set: %v", err)
	}
	if err := trust.SaveLockfile(lockPath, lock); err != nil {
		t.Fatalf("SaveLockfile: %v", err)
	}
	cfgPath := filepath.Join(dir, "trust.yaml")
	cfgYAML := "keys:\n  - id: k1\n    public_key: " + base64.StdEncoding.EncodeToString(pub) +
		"\nlockfile: " + lockPath + "\nrequire_signature: true\n"
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	cfg, err := trust.LoadConfig(cfgPath)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	policy, err := cfg.Policy()
	if err != nil {
		t.Fatalf("Policy: %v", err)
	}
	if err := policy.VerifyDescriptor(desc, manifest, artifact); err != nil {
		t.Fatalf("VerifyDescriptor: %v", err)
	}
	if policy.AllowUnsignedBuiltin != true {
		t.Fatal("builtin exemption should be enabled by Policy()")
	}
}

func TestConfigValidateRejectsBadKeys(t *testing.T) {
	cases := []struct {
		name  string
		cfg   trust.Config
		match string
	}{
		{"missing id", trust.Config{Keys: []trust.Key{{PublicKey: "AAAA"}}}, "id is required"},
		{"bad base64", trust.Config{Keys: []trust.Key{{ID: "k", PublicKey: "!!!"}}}, "base64"},
		{"short key", trust.Config{Keys: []trust.Key{{ID: "k", PublicKey: "AAAA"}}}, "want 32"},
		{"duplicate revoked", trust.Config{Revoked: []string{"k", "k"}}, "duplicate revoked"},
		{"require without lockfile", trust.Config{RequireSignature: true}, "lockfile is required"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.cfg.Validate()
			if err == nil || !strings.Contains(err.Error(), tc.match) {
				t.Fatalf("Validate() = %v, want %q", err, tc.match)
			}
		})
	}
}

func mustHash(t *testing.T, v any) string {
	t.Helper()
	h, err := trust.HashManifest(v)
	if err != nil {
		t.Fatalf("HashManifest: %v", err)
	}
	return h
}

func mustKey(t *testing.T) ed25519.PublicKey {
	t.Helper()
	pub, _ := newKey(t)
	return pub
}

func mustSignature(t *testing.T, priv ed25519.PrivateKey, desc trust.Descriptor, manifest any) string {
	t.Helper()
	h := mustHash(t, manifest)
	sig, err := mustSigner(t, "k1", priv).Sign(desc, h, "")
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}
	return sig
}
