package app

import (
	"context"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/secret"
	"github.com/KomeiDiSanXian/remilia/v2/secret/envelope"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/state/encrypted"
	"github.com/KomeiDiSanXian/remilia/v2/state/filestore"
)

type offlineStateProbe struct {
	value []byte
	err   error
}

func stateProbeRegistry(t *testing.T, probe *offlineStateProbe) *plugin.Registry {
	t.Helper()
	reg := plugin.NewRegistry()
	err := reg.Register(func() *plugin.Descriptor {
		return &plugin.Descriptor{
			Manifest: plugin.Manifest{
				APIVersion: "v2",
				Name:       "stateprobe",
				Version:    "1.0.0",
				Scope:      plugin.ScopeAccount,
				Source:     plugin.SourceBuiltin,
				Isolation:  plugin.IsolationInProc,
				// 测试探针显式声明访问旧式 "secret" namespace，验证加密包装后的明文。
				StateNamespaces: []string{"secret"},
			},
			Setup: func(pctx *plugin.Context) (any, error) {
				if pctx.State == nil {
					probe.err = context.Canceled
					return nil, nil
				}
				probe.value, probe.err = pctx.State.Get(context.Background(), "secret", "k")
				return nil, nil
			},
		}
	})
	if err != nil {
		t.Fatalf("Register probe plugin: %v", err)
	}
	return reg
}

// TestBuildOfflineDecryptsEncryptedStateAndFailsWithoutKeys 是 #535 回归：
// BuildOffline 必须与生产 BuildState 一致，对传入的裸 store（以及默认 memory
// store）套上账号作用域信封包装；插件 Get 只看到明文，不能拿到 REMILIA-SEAL
// 密文。已包装的 store 不得重复加密；keyring 不可用时明确失败。
func TestBuildOfflineDecryptsEncryptedStateAndFailsWithoutKeys(t *testing.T) {
	ctx := context.Background()
	cfg, ac := baseConfig(t.TempDir())
	legacyFalse := false
	cfg.Secrets = secret.Config{Encryption: secret.EncryptionConfig{
		Enabled:              true,
		ActiveKeyID:          "k1",
		Keys:                 []secret.EncryptionKeyConfig{{ID: "k1", Key: "hex:" + strings.Repeat("11", 32)}},
		AllowLegacyPlaintext: &legacyFalse,
	}}
	ring, err := cfg.EncryptionKeyring()
	if err != nil {
		t.Fatalf("EncryptionKeyring: %v", err)
	}
	accountKey := ac.AccountRef().Key()
	stateDir := filepath.Join(t.TempDir(), "state")
	seedRaw, err := filestore.Open(filestore.Config{Dir: stateDir})
	if err != nil {
		t.Fatalf("filestore.Open seed: %v", err)
	}
	seedStore, err := encrypted.New(seedRaw, encrypted.Config{Scope: accountKey, Keyring: ring, AllowLegacyPlaintext: false})
	if err != nil {
		t.Fatalf("encrypted.New seed: %v", err)
	}
	if err := seedStore.Put(ctx, accountKey+"/secret", "k", []byte("plain-state-value")); err != nil {
		t.Fatalf("seed encrypted Put: %v", err)
	}
	rawCheck, err := filestore.Open(filestore.Config{Dir: stateDir})
	if err != nil {
		t.Fatalf("filestore.Open check: %v", err)
	}
	sealed, err := rawCheck.Get(ctx, accountKey+"/secret", "k")
	if err != nil || !envelope.IsSealed(sealed) {
		t.Fatalf("seeded raw value = (%q, %v), want sealed ciphertext", sealed, err)
	}

	run := func(t *testing.T, provided func() (state.Store, error)) {
		t.Helper()
		probe := &offlineStateProbe{}
		raw, err := provided()
		if err != nil {
			t.Fatalf("prepare provided state: %v", err)
		}
		acct, err := BuildOffline(ctx, cfg, ac, Deps{
			Registry: stateProbeRegistry(t, probe),
			Logger:   slog.New(slog.DiscardHandler),
		}, OfflineOptions{Emitter: &captureEmitter{}, State: raw})
		if err != nil {
			t.Fatalf("BuildOffline: %v", err)
		}
		t.Cleanup(func() { _ = acct.Close(context.Background()) })
		if probe.err != nil {
			t.Fatalf("plugin state Get error = %v, want decrypted plaintext", probe.err)
		}
		if string(probe.value) != "plain-state-value" {
			t.Fatalf("plugin state Get = %q, want plaintext (ciphertext must not reach plugins)", probe.value)
		}
		if envelope.IsSealed(probe.value) {
			t.Fatalf("plugin received sealed ciphertext: %q", probe.value)
		}
	}

	t.Run("raw_filestore_is_wrapped", func(t *testing.T) {
		run(t, func() (state.Store, error) {
			raw, err := filestore.Open(filestore.Config{Dir: stateDir})
			return raw, err
		})
	})

	t.Run("already_encrypted_store_is_not_double_wrapped", func(t *testing.T) {
		run(t, func() (state.Store, error) {
			raw, err := filestore.Open(filestore.Config{Dir: stateDir})
			if err != nil {
				return nil, err
			}
			return encrypted.New(raw, encrypted.Config{Scope: accountKey, Keyring: ring, AllowLegacyPlaintext: false})
		})
	})

	t.Run("missing_keys_fail_clearly", func(t *testing.T) {
		badCfg, _ := baseConfig(t.TempDir())
		badCfg.Secrets = secret.Config{Encryption: secret.EncryptionConfig{
			Enabled:     true,
			ActiveKeyID: "k1",
			Keys:        []secret.EncryptionKeyConfig{{ID: "k1", Key: "secret:env/MISSING_KEY_535"}},
		}}
		raw, err := filestore.Open(filestore.Config{Dir: stateDir})
		if err != nil {
			t.Fatalf("filestore.Open: %v", err)
		}
		probe := &offlineStateProbe{}
		_, err = BuildOffline(ctx, badCfg, ac, Deps{
			Registry: stateProbeRegistry(t, probe),
			Logger:   slog.New(slog.DiscardHandler),
		}, OfflineOptions{Emitter: &captureEmitter{}, State: raw})
		if err == nil {
			t.Fatal("BuildOffline with unresolved encryption key succeeded, want clear error")
		}
		if !strings.Contains(err.Error(), "encryption") || !strings.Contains(err.Error(), "unresolved secret reference") {
			t.Fatalf("BuildOffline error = %v, want clear encryption unresolved-key error", err)
		}
		if len(probe.value) != 0 {
			t.Fatalf("plugin Setup ran despite missing keys: %q", probe.value)
		}
	})
}
