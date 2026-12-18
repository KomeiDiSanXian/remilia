package wasm

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/plugin/trust"
)

func signedWasmPolicy(t *testing.T, manifest plugin.Manifest, artifact []byte, requireSignature bool) (*trust.Policy, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	signer, err := trust.NewSigner("deploy", priv)
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	desc := trust.Descriptor{Name: manifest.Name, Version: manifest.Version, Source: string(manifest.Source)}
	entry, err := signer.SignDescriptor(desc, manifest, artifact)
	if err != nil {
		t.Fatalf("SignDescriptor: %v", err)
	}
	lock := trust.NewLockfile()
	if err := lock.Set(entry); err != nil {
		t.Fatalf("Set: %v", err)
	}
	policy := &trust.Policy{
		TrustedKeys:          map[string]ed25519.PublicKey{"deploy": pub},
		RequireSignature:     requireSignature,
		AllowUnsignedBuiltin: true,
		Lockfile:             lock,
	}
	return policy, priv
}

func TestWasmTrustPolicyCheckedBeforeInstantiation(t *testing.T) {
	ctx := context.Background()
	path := writeFixture(t, fixtureOptions{})
	artifact, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	manifest := testManifest("echo")

	t.Run("valid signed artifact loads", func(t *testing.T) {
		policy, _ := signedWasmPolicy(t, manifest, artifact, true)
		registry := plugin.NewRegistry()
		registry.SetTrustPolicy(policy)
		p, err := New(ctx, path, manifest, Options{Registry: registry})
		if err != nil {
			t.Fatalf("New signed: %v", err)
		}
		defer func() { _ = p.Close() }()
		effects, err := p.Handle(ctx, testEvent())
		if err != nil || len(effects) != 1 {
			t.Fatalf("Handle = (%+v, %v)", effects, err)
		}
	})

	t.Run("tampered artifact rejected before execution", func(t *testing.T) {
		policy, _ := signedWasmPolicy(t, manifest, artifact, true)
		tampered := append([]byte(nil), artifact...)
		tampered[len(tampered)-1] ^= 0xff
		tamperedPath := filepath.Join(t.TempDir(), "tampered.wasm")
		if err := os.WriteFile(tamperedPath, tampered, 0o600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		registry := plugin.NewRegistry()
		registry.SetTrustPolicy(policy)
		_, err := New(ctx, tamperedPath, manifest, Options{Registry: registry})
		if !errors.Is(err, ErrUntrusted) || !strings.Contains(err.Error(), "artifact hash mismatch") {
			t.Fatalf("tampered artifact error = %v, want ErrUntrusted artifact hash mismatch", err)
		}
	})

	t.Run("unsigned external rejected", func(t *testing.T) {
		lock := trust.NewLockfile()
		entry := trust.Entry{
			Name:           manifest.Name,
			Version:        manifest.Version,
			Source:         string(manifest.Source),
			ManifestSHA256: mustWasmHash(t, manifest),
			ArtifactSHA256: trust.HashBytes(artifact),
		}
		if err := lock.Set(entry); err != nil {
			t.Fatalf("Set: %v", err)
		}
		pub := make(ed25519.PublicKey, ed25519.PublicKeySize)
		policy := &trust.Policy{
			TrustedKeys:          map[string]ed25519.PublicKey{"deploy": pub},
			RequireSignature:     true,
			AllowUnsignedBuiltin: true,
			Lockfile:             lock,
		}
		registry := plugin.NewRegistry()
		registry.SetTrustPolicy(policy)
		_, err := New(ctx, path, manifest, Options{Registry: registry})
		if !errors.Is(err, ErrUntrusted) || !errors.Is(err, trust.ErrUnsigned) {
			t.Fatalf("unsigned error = %v, want ErrUntrusted wrapping ErrUnsigned", err)
		}
	})

	t.Run("unknown signing key and tampered signature rejected", func(t *testing.T) {
		policy, _ := signedWasmPolicy(t, manifest, artifact, true)
		// 未知 key：签名有效但策略只信任另一把公钥。
		otherPub, _, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatalf("GenerateKey: %v", err)
		}
		policy.TrustedKeys = map[string]ed25519.PublicKey{"other": otherPub}
		registry := plugin.NewRegistry()
		registry.SetTrustPolicy(policy)
		if _, err := New(ctx, path, manifest, Options{Registry: registry}); !errors.Is(err, ErrUntrusted) || !errors.Is(err, trust.ErrUnknownKey) {
			t.Fatalf("unknown key error = %v, want ErrUntrusted wrapping ErrUnknownKey", err)
		}

		policy, _ = signedWasmPolicy(t, manifest, artifact, true)
		entry, ok := policy.Lockfile.Entry(manifest.Name)
		if !ok {
			t.Fatal("signed entry missing")
		}
		raw, err := base64.StdEncoding.DecodeString(entry.Signature)
		if err != nil {
			t.Fatalf("decode signature: %v", err)
		}
		raw[0] ^= 0x01
		entry.Signature = base64.StdEncoding.EncodeToString(raw)
		if err := policy.Lockfile.Set(entry); err != nil {
			t.Fatalf("Set tampered signature: %v", err)
		}
		registry = plugin.NewRegistry()
		registry.SetTrustPolicy(policy)
		_, err = New(ctx, path, manifest, Options{Registry: registry})
		if !errors.Is(err, ErrUntrusted) || !strings.Contains(err.Error(), "signature verification failed") {
			t.Fatalf("tampered signature error = %v", err)
		}
	})

	t.Run("missing policy entry fails load and factory", func(t *testing.T) {
		policy := &trust.Policy{Lockfile: trust.NewLockfile()}
		registry := plugin.NewRegistry()
		registry.SetTrustPolicy(policy)
		if _, err := New(ctx, path, manifest, Options{Registry: registry}); !errors.Is(err, ErrUntrusted) {
			t.Fatalf("New missing entry error = %v, want ErrUntrusted", err)
		}
		if _, err := Factory(path, manifest, Options{Registry: registry}); !errors.Is(err, ErrUntrusted) {
			t.Fatalf("Factory missing entry error = %v, want ErrUntrusted", err)
		}
	})
}

func mustWasmHash(t *testing.T, manifest plugin.Manifest) string {
	t.Helper()
	hash, err := trust.HashManifest(manifest)
	if err != nil {
		t.Fatalf("HashManifest: %v", err)
	}
	return hash
}

func TestWasmModuleSizeAndPathLimits(t *testing.T) {
	ctx := context.Background()
	path := writeFixture(t, fixtureOptions{})
	artifact, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	manifest := testManifest("echo")
	if _, err := New(ctx, path, manifest, Options{MaxModuleBytes: int64(len(artifact)) - 1}); !errors.Is(err, ErrModuleTooLarge) {
		t.Fatalf("oversized module error = %v, want ErrModuleTooLarge", err)
	}
	p, err := New(ctx, path, manifest, Options{MaxModuleBytes: int64(len(artifact))})
	if err != nil {
		t.Fatalf("module at exact limit rejected: %v", err)
	}
	defer func() { _ = p.Close() }()
	if _, err := p.Handle(ctx, testEvent()); err != nil {
		t.Fatalf("Handle exact limit module: %v", err)
	}

	dir := t.TempDir()
	if _, err := New(ctx, dir, manifest, Options{}); err == nil || !strings.Contains(err.Error(), "directory") {
		t.Fatalf("directory module error = %v", err)
	}
	if _, err := New(ctx, filepath.Join(dir, "missing.wasm"), manifest, Options{}); err == nil || !strings.Contains(err.Error(), "stat module") {
		t.Fatalf("missing module error = %v", err)
	}
	if _, err := New(ctx, path, manifest, Options{Events: []event.Kind{event.Kind("bogus")}}); !errors.Is(err, ErrInvalidEventKind) {
		t.Fatalf("invalid event kind error = %v, want ErrInvalidEventKind", err)
	}
	if _, err := New(ctx, path, manifest, Options{MemoryLimitPages: maxMemoryPages + 1}); !errors.Is(err, ErrInvalidOptions) {
		t.Fatalf("invalid memory limit error = %v, want ErrInvalidOptions", err)
	}

	t.Run("empty effects response", func(t *testing.T) {
		emptyPath := writeFixture(t, fixtureOptions{response: `{"schema":1,"effects":[]}`})
		empty, err := New(ctx, emptyPath, testManifest("empty"), Options{})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer func() { _ = empty.Close() }()
		effects, err := empty.Handle(ctx, testEvent())
		if err != nil || len(effects) != 0 {
			t.Fatalf("Handle empty effects = (%+v, %v)", effects, err)
		}
	})

	t.Run("invalid effect rejects whole response", func(t *testing.T) {
		badPath := writeFixture(t, fixtureOptions{response: `{"schema":1,"effects":[` +
			`{"action":"send","message":{"segments":[{"type":"text","text":"first"}]}},` +
			`{"action":""}]}`})
		bad, err := New(ctx, badPath, testManifest("bad-effect"), Options{})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer func() { _ = bad.Close() }()
		effects, err := bad.Handle(ctx, testEvent())
		if !errors.Is(err, ErrProtocol) || len(effects) != 0 {
			t.Fatalf("Handle invalid effect = (%+v, %v), want ErrProtocol and no partial effects", effects, err)
		}
	})
}

func TestWasmHostLogBoundsAndCancellation(t *testing.T) {
	ctx := context.Background()
	t.Run("host_log out of bounds logs warning and continues", func(t *testing.T) {
		var logs bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
		path := writeFixture(t, fixtureOptions{badLogPtr: true})
		p, err := New(ctx, path, testManifest("badlog"), Options{Logger: logger})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer func() { _ = p.Close() }()
		effects, err := p.Handle(ctx, testEvent())
		if err != nil || len(effects) != 1 || effects[0].Message.Segments[0].Text != "pong" {
			t.Fatalf("Handle = (%+v, %v)", effects, err)
		}
		if !strings.Contains(logs.String(), "invalid memory range") || !strings.Contains(logs.String(), "badlog") {
			t.Fatalf("host_log bounds warning missing: %s", logs.String())
		}
	})

	t.Run("caller cancellation surfaces and closes instance", func(t *testing.T) {
		path := writeFixture(t, fixtureOptions{})
		p, err := New(ctx, path, testManifest("cancel"), Options{})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer func() { _ = p.Close() }()
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		_, err = p.Handle(canceled, testEvent())
		if !errors.Is(err, ErrCallTimeout) || !strings.Contains(err.Error(), "alloc") {
			t.Fatalf("canceled Handle = %v, want ErrCallTimeout on alloc", err)
		}
		if _, err := p.Handle(ctx, testEvent()); !errors.Is(err, ErrClosed) {
			t.Fatalf("Handle after cancellation = %v, want ErrClosed", err)
		}
		if p.MemorySize() != 0 {
			t.Fatalf("MemorySize after closed = %d, want 0", p.MemorySize())
		}
	})

	t.Run("concurrent handle calls serialize safely", func(t *testing.T) {
		path := writeFixture(t, fixtureOptions{})
		p, err := New(ctx, path, testManifest("concurrent"), Options{})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer func() { _ = p.Close() }()
		const workers = 8
		start := make(chan struct{})
		var wg sync.WaitGroup
		errs := make(chan error, workers)
		for range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				effects, err := p.Handle(ctx, testEvent())
				if err != nil {
					errs <- err
					return
				}
				if len(effects) != 1 || effects[0].Message.Segments[0].Text != "pong" {
					errs <- errors.New("unexpected effects")
				}
			}()
		}
		close(start)
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatalf("concurrent Handle: %v", err)
		}
	})
}
