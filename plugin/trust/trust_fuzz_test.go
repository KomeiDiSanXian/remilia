package trust

import (
	"bytes"
	"crypto/ed25519"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

func FuzzParseLockfile(f *testing.F) {
	hash := strings.Repeat("a", 64)
	artifact := strings.Repeat("b", 64)
	sig := strings.Repeat("c", 86) + "=="
	validBuiltin := fmt.Sprintf(`{"schema":1,"entries":[{"name":"ping","version":"1.0.0","source":"builtin","manifest_sha256":%q}]}`, hash)
	validWasm := fmt.Sprintf(`{"schema":1,"entries":[{"name":"weather","version":"0.1.0","source":"wasm","manifest_sha256":%q,"artifact_sha256":%q,"key_id":"k1","signature":%q}]}`, hash, artifact, sig)
	for _, seed := range [][]byte{
		[]byte(validBuiltin),
		[]byte(validWasm),
		[]byte(`{"schema":1,"entries":[]}`),
		[]byte(`{"schema":2,"entries":[]}`),
		[]byte(`{"schema":1,"entries":[{"name":"a","version":"1","source":"builtin","manifest_sha256":"` + hash + `"},{"name":"a","version":"2","source":"builtin","manifest_sha256":"` + hash + `"}]}`),
		[]byte(`{"schema":1,"entries":[{"name":"a","version":"1","source":"builtin","manifest_sha256":"ABC"}]}`),
		[]byte(`{"schema":1,"entries":[{"name":"a","version":"1","source":"wasm","manifest_sha256":"` + hash + `"}]}`),
		[]byte(`{"schema":1,"entries":[{"name":"a","version":"1","source":"process","manifest_sha256":"` + hash + `","artifact_sha256":"` + artifact + `"}]}`),
		[]byte(`{"schema":1,"entries":[{"name":"a","version":"1","source":"builtin","manifest_sha256":"` + hash + `","key_id":"k1"}]}`),
		[]byte(`{"schema":1,"entries":[{"name":"a","version":"1","source":"builtin","manifest_sha256":"` + hash + `","key_id":"k1","signature":"not-base64!"}]}`),
		[]byte(`{"schema":1,"entries":[{"name":"a","version":"1","source":"builtin","manifest_sha256":"` + hash + `","key_id":"k1","signature":"AAAA"}]}`),
		[]byte(`{"schema":1}`),
		[]byte(`{"schema":1,"schema":2,"entries":null}`),
		[]byte(`null`),
		[]byte(`{`),
		[]byte(``),
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 64<<10 {
			return
		}
		lock, err := ParseLockfile(data)
		if err != nil {
			if lock != nil {
				t.Fatalf("ParseLockfile returned non-nil lock on error %v: %+v", err, lock)
			}
			return
		}
		if err := lock.Validate(); err != nil {
			t.Fatalf("ParseLockfile accepted invalid lockfile: %v", err)
		}
		raw1, err := MarshalLockfile(lock)
		if err != nil {
			t.Fatalf("MarshalLockfile(valid): %v", err)
		}
		raw2, err := MarshalLockfile(lock)
		if err != nil {
			t.Fatalf("MarshalLockfile second: %v", err)
		}
		if !bytes.Equal(raw1, raw2) {
			t.Fatalf("MarshalLockfile not deterministic:\n%s\n%s", raw1, raw2)
		}
		round, err := ParseLockfile(raw1)
		if err != nil {
			t.Fatalf("ParseLockfile(MarshalLockfile): %v\n%s", err, raw1)
		}
		if err := round.Validate(); err != nil {
			t.Fatalf("round-trip lockfile invalid: %v", err)
		}
		names := lock.Names()
		roundNames := round.Names()
		if len(names) != len(roundNames) {
			t.Fatalf("names len = %d, want %d", len(roundNames), len(names))
		}
		for i := range names {
			if names[i] != roundNames[i] {
				t.Fatalf("names[%d] = %q, want %q", i, roundNames[i], names[i])
			}
			entry, ok := lock.Entry(names[i])
			roundEntry, roundOK := round.Entry(roundNames[i])
			if !ok || !roundOK || entry != roundEntry {
				t.Fatalf("entry %q round-trip mismatch: %+v/%v vs %+v/%v", names[i], entry, ok, roundEntry, roundOK)
			}
		}
	})
}

func FuzzTrustConfigYAML(f *testing.F) {
	key := strings.Repeat("A", 43) + "="
	for _, seed := range []string{
		"keys:\n  - id: k1\n    public_key: \"" + key + "\"\nlockfile: plugin.lock\n",
		"",
		"keys: []\nrevoked: []\n",
		"keys:\n  - id: k1\n    public_key: \"" + key + "\"\n  - id: k1\n    public_key: \"" + key + "\"\nlockfile: plugin.lock\n",
		"keys:\n  - id: \"\"\n    public_key: \"" + key + "\"\nlockfile: plugin.lock\n",
		"keys:\n  - id: k1\n    public_key: actor\nlockfile: plugin.lock\n",
		"keys:\n  - id: k1\n    public_key: \"" + key + "\"\nlockfile: plugin.lock\n  extra: true\n",
		"revoked:\n  - k1\n  - k1\nlockfile: plugin.lock\n",
		"revoked:\n  - \"\"\nlockfile: plugin.lock\n",
		"require_signature: true\n",
		"require_signature: true\nlockfile: plugin.lock\n",
		"lockfile: plugin.lock\n",
		"not yaml: [\n",
		"null\n",
	} {
		f.Add([]byte(seed))
	}
	dir := f.TempDir()
	path := filepath.Join(dir, "trust.yaml")
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 64<<10 {
			return
		}
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		cfg, err := LoadConfig(path)
		if err != nil {
			return
		}
		if err := cfg.Validate(); err != nil {
			t.Fatalf("LoadConfig returned unvalidated config: %v", err)
		}
		keys, err := cfg.TrustedKeys()
		if err != nil {
			t.Fatalf("TrustedKeys on validated config: %v", err)
		}
		if len(keys) != len(cfg.Keys) {
			t.Fatalf("TrustedKeys len = %d, want %d", len(keys), len(cfg.Keys))
		}
		for id, pub := range keys {
			if pub == nil || len(pub) != ed25519.PublicKeySize {
				t.Fatalf("trusted key %q has invalid length %d", id, len(pub))
			}
		}
		if e1, e2 := cfg.Enabled(), cfg.Enabled(); e1 != e2 {
			t.Fatalf("Enabled not deterministic: %v vs %v", e1, e2)
		}
		if !cfg.Enabled() {
			if policy, err := cfg.Policy(); policy != nil || err != nil {
				t.Fatalf("disabled trust config returned policy %+v err %v", policy, err)
			}
		}
		if len([]byte(strings.TrimSpace(cfg.Lockfile))) > 64<<10 {
			t.Fatalf("unexpected lockfile value after validation: %d bytes", len(cfg.Lockfile))
		}
	})
}

func FuzzVerifyEntrySignature(f *testing.F) {
	hash := strings.Repeat("a", 64)
	artifact := strings.Repeat("b", 64)
	sig := strings.Repeat("c", 86) + "=="
	for _, seed := range [][]byte{
		[]byte(fmt.Sprintf(`{"name":"weather","version":"1.0.0","source":"wasm","manifest_sha256":%q,"artifact_sha256":%q,"key_id":"k1","signature":%q}`, hash, artifact, sig)),
		[]byte(fmt.Sprintf(`{"name":"weather","version":"1.0.0","source":"wasm","manifest_sha256":%q,"artifact_sha256":%q,"key_id":"revoked","signature":%q}`, hash, artifact, sig)),
		[]byte(fmt.Sprintf(`{"name":"weather","version":"1.0.0","source":"wasm","manifest_sha256":%q,"artifact_sha256":%q,"key_id":"unknown","signature":%q}`, hash, artifact, sig)),
		[]byte(fmt.Sprintf(`{"name":"weather","version":"1.0.0","source":"wasm","manifest_sha256":%q,"artifact_sha256":%q}`, hash, artifact)),
		[]byte(fmt.Sprintf(`{"name":"weather","version":"1.0.0","source":"wasm","manifest_sha256":%q,"artifact_sha256":%q,"key_id":"k1","signature":"AAAA"}`, hash, artifact)),
		[]byte(`{"name":"","version":"","source":"","manifest_sha256":""}`),
		[]byte(`null`),
		[]byte(`{`),
	} {
		f.Add(seed)
	}
	seedBytes := bytes.Repeat([]byte{7}, ed25519.SeedSize)
	priv := ed25519.NewKeyFromSeed(seedBytes)
	pub := priv.Public().(ed25519.PublicKey)
	trusted := map[string]ed25519.PublicKey{"k1": pub, "revoked": pub}
	revoked := []string{"revoked"}
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 64<<10 {
			return
		}
		var entry Entry
		if err := jsonx.Unmarshal(data, &entry); err != nil {
			return
		}
		err1 := VerifyEntrySignature(entry, trusted, revoked)
		err2 := VerifyEntrySignature(entry, trusted, revoked)
		if (err1 == nil) != (err2 == nil) {
			t.Fatalf("VerifyEntrySignature not deterministic: %v vs %v", err1, err2)
		}
		if err1 == nil {
			if !entry.Signed() {
				t.Fatalf("unsigned entry verified: %+v", entry)
			}
			if entry.KeyID == "revoked" {
				t.Fatalf("revoked key verified: %+v", entry)
			}
		}
		if entry.KeyID == "revoked" && entry.validate() == nil && (err1 == nil || !strings.Contains(err1.Error(), "revoked")) {
			t.Fatalf("revoked key error = %v, want revoked", err1)
		}
	})
}
