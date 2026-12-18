package trust_test

import (
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/plugin/trust"
)

func TestVerifyDescriptorDriftAndPolicyEdges(t *testing.T) {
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

	t.Run("version drift", func(t *testing.T) {
		drifted := desc
		drifted.Version = "2.0.0"
		err := policy.VerifyDescriptor(drifted, manifest, artifact)
		if err == nil || !strings.Contains(err.Error(), "version drift") {
			t.Fatalf("version drift error = %v", err)
		}
	})
	t.Run("source drift", func(t *testing.T) {
		drifted := desc
		drifted.Source = trust.SourceProcess
		err := policy.VerifyDescriptor(drifted, manifest, artifact)
		if err == nil || !strings.Contains(err.Error(), "source drift") {
			t.Fatalf("source drift error = %v", err)
		}
	})
	t.Run("external missing from lockfile even when builtin allowed unsigned", func(t *testing.T) {
		other := trust.Descriptor{Name: "other", Version: "1.0.0", Source: trust.SourceWASM}
		otherManifest := map[string]any{"name": "other"}
		err := policy.VerifyDescriptor(other, otherManifest, artifact)
		if err == nil || !strings.Contains(err.Error(), "missing from lockfile") {
			t.Fatalf("missing lockfile entry error = %v", err)
		}
	})
	t.Run("desc validation errors", func(t *testing.T) {
		if err := policy.VerifyDescriptor(trust.Descriptor{Name: "", Version: "1", Source: trust.SourceBuiltin}, manifest, nil); err == nil {
			t.Fatal("empty descriptor name accepted")
		}
		if err := policy.VerifyDescriptor(trust.Descriptor{Name: "x", Version: "", Source: trust.SourceBuiltin}, manifest, nil); err == nil {
			t.Fatal("empty descriptor version accepted")
		}
		if err := policy.VerifyDescriptor(trust.Descriptor{Name: "x", Version: "1", Source: "bogus"}, manifest, nil); err == nil {
			t.Fatal("invalid descriptor source accepted")
		}
		if (*trust.Policy)(nil).VerifyDescriptor(desc, manifest, artifact) != trust.ErrNoPolicy {
			t.Fatal("nil policy should return ErrNoPolicy")
		}
	})
	t.Run("external entry without artifact hash", func(t *testing.T) {
		badLock := &trust.Lockfile{Schema: trust.LockfileSchema, Entries: []trust.Entry{{
			Name:           desc.Name,
			Version:        desc.Version,
			Source:         trust.SourceWASM,
			ManifestSHA256: mustHash(t, manifest),
		}}}
		badPolicy := &trust.Policy{
			TrustedKeys:          map[string]ed25519.PublicKey{"k1": pub},
			RequireSignature:     true,
			AllowUnsignedBuiltin: true,
			Lockfile:             badLock,
		}
		if err := badPolicy.VerifyDescriptor(desc, manifest, nil); err == nil || !strings.Contains(err.Error(), "missing artifact_sha256") {
			t.Fatalf("missing artifact hash (nil artifact) error = %v", err)
		}
		if err := badPolicy.VerifyDescriptor(desc, manifest, artifact); err == nil || !strings.Contains(err.Error(), "has no artifact hash") {
			t.Fatalf("missing artifact hash (with artifact) error = %v", err)
		}
	})
}

func TestAllowUnsignedBuiltinFalse(t *testing.T) {
	pub, priv := newKey(t)
	manifest := map[string]any{"name": "ping", "version": "1.0.0", "source": "builtin"}
	builtin := trust.Descriptor{Name: "ping", Version: "1.0.0", Source: trust.SourceBuiltin}
	native := trust.Descriptor{Name: "native", Version: "1.0.0", Source: trust.SourceNative}
	nativeManifest := map[string]any{"name": "native", "version": "1.0.0", "source": "native"}

	t.Run("no lockfile rejects", func(t *testing.T) {
		p := &trust.Policy{
			TrustedKeys:          map[string]ed25519.PublicKey{"k1": pub},
			AllowUnsignedBuiltin: false,
		}
		if err := p.VerifyDescriptor(builtin, manifest, nil); !errors.Is(err, trust.ErrNoLockfile) {
			t.Fatalf("builtin without lockfile = %v, want ErrNoLockfile", err)
		}
		if err := p.VerifyDescriptor(native, nativeManifest, nil); !errors.Is(err, trust.ErrNoLockfile) {
			t.Fatalf("native without lockfile = %v, want ErrNoLockfile", err)
		}
	})

	t.Run("lockfile requires entry and signature", func(t *testing.T) {
		lock := trust.NewLockfile()
		p := &trust.Policy{
			TrustedKeys:          map[string]ed25519.PublicKey{"k1": pub},
			AllowUnsignedBuiltin: false,
			Lockfile:             lock,
		}
		if err := p.VerifyDescriptor(builtin, manifest, nil); err == nil || !strings.Contains(err.Error(), "missing from lockfile") {
			t.Fatalf("builtin missing entry = %v", err)
		}
		unsigned := trust.Entry{
			Name: builtin.Name, Version: builtin.Version, Source: trust.SourceBuiltin,
			ManifestSHA256: mustHash(t, manifest),
		}
		if err := lock.Set(unsigned); err != nil {
			t.Fatalf("Set builtin: %v", err)
		}
		if err := p.VerifyDescriptor(builtin, manifest, nil); !errors.Is(err, trust.ErrUnsigned) {
			t.Fatalf("unsigned builtin = %v, want ErrUnsigned", err)
		}
		unsignedNative := trust.Entry{
			Name: native.Name, Version: native.Version, Source: trust.SourceNative,
			ManifestSHA256: mustHash(t, nativeManifest),
		}
		if err := lock.Set(unsignedNative); err != nil {
			t.Fatalf("Set native: %v", err)
		}
		if err := p.VerifyDescriptor(native, nativeManifest, nil); !errors.Is(err, trust.ErrUnsigned) {
			t.Fatalf("unsigned native = %v, want ErrUnsigned", err)
		}

		signed := trust.Entry{
			Name: builtin.Name, Version: builtin.Version, Source: trust.SourceBuiltin,
			ManifestSHA256: mustHash(t, manifest),
			KeyID:          "k1",
			Signature:      mustSignature(t, priv, builtin, manifest),
		}
		if err := lock.Set(signed); err != nil {
			t.Fatalf("Set signed: %v", err)
		}
		if err := p.VerifyDescriptor(builtin, manifest, nil); err != nil {
			t.Fatalf("signed builtin with AllowUnsignedBuiltin=false: %v", err)
		}
	})
}

func TestVerifyEntrySignatureTamperedAndMalformed(t *testing.T) {
	pub, priv := newKey(t)
	otherPub, _ := newKey(t)
	desc := externalDescriptor("1.0.0")
	manifest := map[string]any{"name": "weather", "version": "1.0.0", "source": "wasm"}
	artifact := []byte("wasm")
	entry := signedEntry(t, mustSigner(t, "k1", priv), desc, manifest, artifact)
	trusted := map[string]ed25519.PublicKey{"k1": pub}
	if err := trust.VerifyEntrySignature(entry, trusted, nil); err != nil {
		t.Fatalf("valid signature rejected: %v", err)
	}

	cases := []struct {
		name  string
		entry trust.Entry
		want  string
	}{
		{"version changed", func() trust.Entry { e := entry; e.Version = "1.0.1"; return e }(), "signature verification failed"},
		{"source changed", func() trust.Entry { e := entry; e.Source = trust.SourceNative; return e }(), "signature verification failed"},
		{"manifest hash changed", func() trust.Entry { e := entry; e.ManifestSHA256 = strings.Repeat("b", 64); return e }(), "signature verification failed"},
		{"artifact hash changed", func() trust.Entry { e := entry; e.ArtifactSHA256 = strings.Repeat("c", 64); return e }(), "signature verification failed"},
		{"signature invalid base64", func() trust.Entry { e := entry; e.Signature = "!!!"; return e }(), "not valid base64"},
		{"signature short base64", func() trust.Entry {
			e := entry
			e.Signature = base64.StdEncoding.EncodeToString([]byte("short"))
			return e
		}(), "want 64"},
		{"signature bit flipped", func() trust.Entry {
			e := entry
			raw, err := base64.StdEncoding.DecodeString(e.Signature)
			if err != nil {
				t.Fatalf("decode signature: %v", err)
			}
			raw[0] ^= 0x01
			e.Signature = base64.StdEncoding.EncodeToString(raw)
			return e
		}(), "signature verification failed"},
		{"unsigned", func() trust.Entry { e := entry; e.KeyID = ""; e.Signature = ""; return e }(), "unsigned"},
		{"missing key id", func() trust.Entry { e := entry; e.KeyID = ""; return e }(), "requires key_id"},
		{"missing signature", func() trust.Entry { e := entry; e.Signature = ""; return e }(), "requires a signature"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := trust.VerifyEntrySignature(tc.entry, trusted, nil)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("VerifyEntrySignature = %v, want %q", err, tc.want)
			}
		})
	}
	if err := trust.VerifyEntrySignature(entry, map[string]ed25519.PublicKey{"k1": otherPub}, nil); err == nil || !strings.Contains(err.Error(), "signature verification failed") {
		t.Fatalf("wrong public key error = %v", err)
	}
	if err := trust.VerifyEntrySignature(entry, map[string]ed25519.PublicKey{}, nil); !errors.Is(err, trust.ErrUnknownKey) {
		t.Fatalf("unknown key error = %v, want ErrUnknownKey", err)
	}
	if err := trust.VerifyEntrySignature(entry, trusted, []string{"k1"}); !errors.Is(err, trust.ErrRevoked) {
		t.Fatalf("revoked key error = %v, want ErrRevoked", err)
	}
}

func TestLockfileMalformedAndSetBehavior(t *testing.T) {
	validHash := strings.Repeat("a", 64)
	parseCases := []struct {
		name string
		data string
		want string
	}{
		{"empty", "   \n", "empty lockfile"},
		{"malformed json", "{bad", "decode lockfile"},
		{"schema zero", `{"schema":0,"entries":[]}`, "unsupported lockfile schema"},
		{"schema two", `{"schema":2,"entries":[]}`, "unsupported lockfile schema"},
		{"trailing garbage", `{"schema":1,"entries":[]} trailing`, "decode lockfile"},
		{"invalid entry", `{"schema":1,"entries":[{"name":"x","version":"1","source":"wasm","manifest_sha256":"` + validHash + `"}]}`, "artifact_sha256"},
		{"signature invalid base64", `{"schema":1,"entries":[{"name":"x","version":"1","source":"builtin","manifest_sha256":"` + validHash + `","key_id":"k","signature":"!!!"}]}`, "not valid base64"},
		{"signature short", `{"schema":1,"entries":[{"name":"x","version":"1","source":"builtin","manifest_sha256":"` + validHash + `","key_id":"k","signature":"c2hvcnQ="}]}`, "decoded to 5 bytes"},
	}
	for _, tc := range parseCases {
		t.Run("parse/"+tc.name, func(t *testing.T) {
			if _, err := trust.ParseLockfile([]byte(tc.data)); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("ParseLockfile = %v, want %q", err, tc.want)
			}
		})
	}

	if _, err := trust.MarshalLockfile(nil); err == nil {
		t.Fatal("MarshalLockfile(nil) accepted")
	}
	if _, err := trust.MarshalLockfile(&trust.Lockfile{Schema: 99}); err == nil {
		t.Fatal("MarshalLockfile accepted invalid schema")
	}
	if err := trust.SaveLockfile(filepath.Join(t.TempDir(), "missing", "plugin.lock"), trust.NewLockfile()); err == nil {
		t.Fatal("SaveLockfile to missing directory succeeded")
	}
	if _, err := trust.LoadLockfile(filepath.Join(t.TempDir(), "missing.lock")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("LoadLockfile missing = %v, want not exist", err)
	}

	lock := trust.NewLockfile()
	entryA := trust.Entry{Name: "alpha", Version: "1.0.0", Source: trust.SourceBuiltin, ManifestSHA256: validHash}
	entryB := trust.Entry{Name: "beta", Version: "1.0.0", Source: trust.SourceBuiltin, ManifestSHA256: validHash}
	if err := lock.Set(entryA); err != nil {
		t.Fatalf("Set alpha: %v", err)
	}
	if err := lock.Set(entryB); err != nil {
		t.Fatalf("Set beta: %v", err)
	}
	replacement := entryA
	replacement.Version = "2.0.0"
	if err := lock.Set(replacement); err != nil {
		t.Fatalf("Set replacement: %v", err)
	}
	if names := lock.Names(); len(names) != 2 || names[0] != "alpha" || names[1] != "beta" {
		t.Fatalf("Names after replace = %v, want [alpha beta]", names)
	}
	gotA, ok := lock.Entry("alpha")
	if !ok || gotA.Version != "2.0.0" {
		t.Fatalf("alpha after replace = %+v, ok=%v", gotA, ok)
	}
	gotB, ok := lock.Entry("beta")
	if !ok || gotB != entryB {
		t.Fatalf("beta changed after replacing alpha: %+v", gotB)
	}
	if err := lock.Set(trust.Entry{Name: "bad"}); err == nil {
		t.Fatal("Set accepted invalid entry")
	}
	if err := (*trust.Lockfile)(nil).Set(entryA); err == nil {
		t.Fatal("nil Lockfile.Set accepted entry")
	}
	if _, ok := (*trust.Lockfile)(nil).Entry("alpha"); ok {
		t.Fatal("nil Lockfile.Entry found entry")
	}
}

func TestConfigMalformedAndPolicyEdges(t *testing.T) {
	pub, _ := newKey(t)
	dir := t.TempDir()
	if _, err := trust.LoadConfig(filepath.Join(dir, "missing.yaml")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("LoadConfig missing = %v", err)
	}
	badFiles := []struct {
		name string
		data string
		want string
	}{
		{"malformed yaml", "keys: [", "config"},
		{"unknown field", "unknown_field: true\n", "field unknown_field"},
		{"missing key id", "keys:\n  - public_key: " + base64.StdEncoding.EncodeToString(pub) + "\nlockfile: x.lock\n", "id is required"},
		{"duplicate key id", "keys:\n  - id: k\n    public_key: " + base64.StdEncoding.EncodeToString(pub) + "\n  - id: k\n    public_key: " + base64.StdEncoding.EncodeToString(pub) + "\nlockfile: x.lock\n", "duplicate trusted key"},
		{"duplicate revoked", "revoked: [k, k]\nlockfile: x.lock\n", "duplicate revoked"},
		{"keys without lockfile", "keys:\n  - id: k\n    public_key: " + base64.StdEncoding.EncodeToString(pub) + "\n", "lockfile is required"},
		{"require signature no keys", "lockfile: x.lock\nrequire_signature: true\n", "at least one trusted key"},
		{"require signature no lockfile", "keys:\n  - id: k\n    public_key: " + base64.StdEncoding.EncodeToString(pub) + "\nrequire_signature: true\n", "lockfile is required"},
	}
	for _, tc := range badFiles {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "trust.yaml")
			if err := os.WriteFile(path, []byte(tc.data), 0o600); err != nil {
				t.Fatalf("WriteFile: %v", err)
			}
			_, err := trust.LoadConfig(path)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("LoadConfig = %v, want %q", err, tc.want)
			}
		})
	}

	if (trust.Config{}).Enabled() {
		t.Fatal("zero Config reported Enabled")
	}
	if policy, err := (trust.Config{}).Policy(); err != nil || policy != nil {
		t.Fatalf("zero Config.Policy = (%+v, %v), want (nil, nil)", policy, err)
	}
	noLockCfg := trust.Config{Keys: []trust.Key{{ID: "k", PublicKey: base64.StdEncoding.EncodeToString(pub)}}}
	if _, err := noLockCfg.Policy(); err == nil {
		t.Fatal("Config.Policy accepted keys without lockfile")
	}
	if _, err := (trust.Config{Lockfile: filepath.Join(dir, "missing.lock")}).Policy(); err == nil {
		t.Fatal("Config.Policy accepted missing lockfile")
	}
	// RawStdEncoding（无填充）公钥也可接受。
	rawKeyCfg := trust.Config{
		Keys:     []trust.Key{{ID: "k", PublicKey: base64.RawStdEncoding.EncodeToString(pub)}},
		Lockfile: "x.lock",
	}
	if err := rawKeyCfg.Validate(); err != nil {
		t.Fatalf("Config.Validate raw base64 key: %v", err)
	}

	if err := (&trust.Policy{}).Validate(); err != nil {
		t.Fatalf("empty Policy.Validate: %v", err)
	}
	if err := (*trust.Policy)(nil).Validate(); !errors.Is(err, trust.ErrNoPolicy) {
		t.Fatalf("nil Policy.Validate = %v, want ErrNoPolicy", err)
	}
	if err := (&trust.Policy{TrustedKeys: map[string]ed25519.PublicKey{" ": pub}}).Validate(); err == nil {
		t.Fatal("Policy accepted blank trusted key id")
	}
	if err := (&trust.Policy{TrustedKeys: map[string]ed25519.PublicKey{"k": []byte("short")}}).Validate(); err == nil {
		t.Fatal("Policy accepted short trusted key")
	}
	if err := (&trust.Policy{RevokedKeys: []string{" "}}).Validate(); err == nil {
		t.Fatal("Policy accepted blank revoked key")
	}
	if err := (&trust.Policy{RequireSignature: true, TrustedKeys: map[string]ed25519.PublicKey{"k": pub}}).Validate(); !errors.Is(err, trust.ErrNoLockfile) {
		t.Fatalf("Policy require_signature without lockfile = %v, want ErrNoLockfile", err)
	}
}

func TestSignerValidationEdges(t *testing.T) {
	pub, priv := newKey(t)
	if _, err := trust.NewSigner("", priv); err == nil {
		t.Fatal("NewSigner accepted empty key id")
	}
	if _, err := trust.NewSigner("k", []byte("short")); err == nil {
		t.Fatal("NewSigner accepted short private key")
	}
	var nilSigner *trust.Signer
	if _, err := nilSigner.SignDescriptor(externalDescriptor("1.0.0"), map[string]any{"name": "x"}, []byte("wasm")); err == nil {
		t.Fatal("nil Signer.SignDescriptor succeeded")
	}
	if _, err := nilSigner.Sign(externalDescriptor("1.0.0"), strings.Repeat("a", 64), ""); err == nil {
		t.Fatal("nil Signer.Sign succeeded")
	}
	signer := mustSigner(t, "k1", priv)
	if _, err := signer.SignDescriptor(externalDescriptor("1.0.0"), map[string]any{"name": "x"}, nil); err == nil || !strings.Contains(err.Error(), "requires an artifact") {
		t.Fatalf("external SignDescriptor without artifact = %v", err)
	}
	builtinDesc := trust.Descriptor{Name: "ping", Version: "1.0.0", Source: trust.SourceBuiltin}
	entry, err := signer.SignDescriptor(builtinDesc, map[string]any{"name": "ping"}, nil)
	if err != nil || entry.ArtifactSHA256 != "" || !entry.Signed() {
		t.Fatalf("builtin SignDescriptor = (%+v, %v)", entry, err)
	}
	if err := trust.VerifyEntrySignature(entry, map[string]ed25519.PublicKey{"k1": pub}, nil); err != nil {
		t.Fatalf("builtin signature verify: %v", err)
	}
	if _, err := signer.Sign(trust.Descriptor{Name: "bad", Version: "1", Source: "nope"}, strings.Repeat("a", 64), ""); err == nil {
		t.Fatal("Sign accepted invalid descriptor")
	}
	if _, err := signer.Sign(builtinDesc, "not-a-hash", ""); err == nil {
		t.Fatal("Sign accepted invalid manifest hash")
	}
	if _, err := signer.Sign(builtinDesc, strings.Repeat("a", 64), "bad-artifact-hash"); err == nil {
		t.Fatal("Sign accepted invalid artifact hash")
	}
}
