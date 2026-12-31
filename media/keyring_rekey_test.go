package media

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

func testKey(seed byte) []byte {
	key := make([]byte, 32)
	for i := range key {
		key[i] = seed + byte(i)
	}
	return key
}

func TestMediaKeyringValidationAndErrors583(t *testing.T) {
	key := testKey(1)
	if _, err := NewKeyring("", EncryptionKey{ID: "k1", Material: key}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("empty active err = %v", err)
	}
	if _, err := NewKeyring("missing", EncryptionKey{ID: "k1", Material: key}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("missing active err = %v", err)
	}
	if _, err := NewKeyring("k1", EncryptionKey{ID: "k1", Material: key}, EncryptionKey{ID: "k1", Material: key}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("duplicate id err = %v", err)
	}
	if _, err := NewKeyring("k1", EncryptionKey{ID: "k1", Material: []byte("short")}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("short key err = %v", err)
	}
	if _, err := NewKeyring("k1", EncryptionKey{ID: "bad id", Material: key}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("invalid id err = %v", err)
	}
	if _, err := NewKeyring("k1", EncryptionKey{ID: "\x00bad", Material: key}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("control id err = %v", err)
	}

	oldKey := testKey(10)
	k1 := testKey(20)
	k2 := testKey(30)
	dir := t.TempDir()
	ctx := context.Background()

	// 历史 RMEDIAC1：只用 encrypt_key 写入，保持兼容格式。
	legacy, err := Open(Config{Dir: dir, EncryptKey: oldKey})
	if err != nil {
		t.Fatalf("Open legacy: %v", err)
	}
	oldData := []byte("legacy rmmediac1 payload")
	oldRef, err := legacy.Put(ctx, oldData, Meta{MIME: "image/png", Name: "old.png"})
	if err != nil {
		t.Fatalf("Put legacy: %v", err)
	}
	rawOld, err := os.ReadFile(mustObjectPath907(t, legacy, oldRef.Hash))
	if err != nil {
		t.Fatalf("read legacy raw: %v", err)
	}
	if !bytes.HasPrefix(rawOld, encryptMagic) || bytes.HasPrefix(rawOld, encryptMagicV2) {
		t.Fatalf("legacy write prefix = %q, want RMEDIAC1", rawOld[:8])
	}
	if err := legacy.Close(); err != nil {
		t.Fatalf("Close legacy: %v", err)
	}

	ring12, err := NewKeyring("k2", EncryptionKey{ID: "k1", Material: k1}, EncryptionKey{ID: "k2", Material: k2})
	if err != nil {
		t.Fatalf("NewKeyring: %v", err)
	}
	rotated, err := Open(Config{Dir: dir, EncryptKey: oldKey, Keyring: ring12})
	if err != nil {
		t.Fatalf("Open rotated: %v", err)
	}
	if got, err := rotated.Get(ctx, oldRef); err != nil || !bytes.Equal(got, oldData) {
		t.Fatalf("rotated Get legacy object = %q, %v", got, err)
	}
	newData := []byte("keyed rmmediac2 payload")
	newRef, err := rotated.Put(ctx, newData, Meta{MIME: "text/plain", Name: "new.txt"})
	if err != nil {
		t.Fatalf("Put keyed: %v", err)
	}
	rawNew, err := os.ReadFile(mustObjectPath907(t, rotated, newRef.Hash))
	if err != nil {
		t.Fatalf("read keyed raw: %v", err)
	}
	if !bytes.HasPrefix(rawNew, encryptMagicV2) || !bytes.Contains(rawNew, []byte("k2")) {
		t.Fatalf("keyed object missing RMEDIAC2/k2 header: %q", rawNew[:min(32, len(rawNew))])
	}
	report, err := rotated.KeyReport(ctx)
	if err != nil {
		t.Fatalf("KeyReport: %v", err)
	}
	if report.ActiveKeyID != "k2" || report.Scanned != 2 || report.LegacyFormat != 1 || report.OldKeyObjects != 1 ||
		report.UnknownKeyObjects != 0 || report.ByKeyID["k2"] != 1 || report.ByKeyID[LegacyKeyID] != 1 {
		t.Fatalf("KeyReport = %+v", report)
	}
	// 活跃 key 之外仍保留旧 key 时，切换到新 active key 的写入可读且旧对象不受影响。
	if got, err := rotated.Get(ctx, newRef); err != nil || !bytes.Equal(got, newData) {
		t.Fatalf("Get new object = %q, %v", got, err)
	}
	if err := rotated.Close(); err != nil {
		t.Fatalf("Close rotated: %v", err)
	}

	// 移除 legacy encrypt_key 且 keyring 不含 legacy：旧 RMEDIAC1 返回 typed ErrUnknownKey。
	ring2, err := NewKeyring("k2", EncryptionKey{ID: "k2", Material: k2})
	if err != nil {
		t.Fatalf("NewKeyring k2: %v", err)
	}
	activeOnly, err := Open(Config{Dir: dir, Keyring: ring2})
	if err != nil {
		t.Fatalf("Open active-only: %v", err)
	}
	_, err = activeOnly.Get(ctx, oldRef)
	if !errors.Is(err, ErrUnknownKey) {
		t.Fatalf("legacy object without legacy key err = %v, want ErrUnknownKey", err)
	}
	if !strings.Contains(err.Error(), "rekey") || !strings.Contains(err.Error(), LegacyKeyID) {
		t.Fatalf("unknown legacy key error not actionable: %v", err)
	}
	if got, err := activeOnly.Get(ctx, newRef); err != nil || !bytes.Equal(got, newData) {
		t.Fatalf("active-only Get new = %q, %v", got, newData)
	}

	// key id 存在但材料错误：typed ErrWrongKey；不删除索引/对象。
	wrongRing, err := NewKeyring("k2", EncryptionKey{ID: "k2", Material: testKey(99)})
	if err != nil {
		t.Fatalf("NewKeyring wrong: %v", err)
	}
	wrong, err := Open(Config{Dir: dir, Keyring: wrongRing})
	if err != nil {
		t.Fatalf("Open wrong: %v", err)
	}
	if _, err := wrong.Get(ctx, newRef); !errors.Is(err, ErrWrongKey) {
		t.Fatalf("wrong key err = %v, want ErrWrongKey", err)
	}
	if stats := wrong.Stats(); stats.Entries != 2 {
		t.Fatalf("wrong key altered entries: %+v", stats)
	}
	// 密文损坏（同 key id）同样 typed ErrWrongKey。
	corruptPath := mustObjectPath907(t, activeOnly, newRef.Hash)
	rawCorrupt, err := os.ReadFile(corruptPath)
	if err != nil {
		t.Fatalf("read raw corrupt target: %v", err)
	}
	rawCorrupt[len(rawCorrupt)-1] ^= 0xff
	if err := os.WriteFile(corruptPath, rawCorrupt, 0o600); err != nil {
		t.Fatalf("write corrupt: %v", err)
	}
	if _, err := activeOnly.Get(ctx, newRef); !errors.Is(err, ErrWrongKey) {
		t.Fatalf("corrupt keyed object err = %v, want ErrWrongKey", err)
	}

	// 开启 keyring 时历史明文对象仍可读取，并计入 KeyReport.Plaintext。
	plainDir := t.TempDir()
	plainStore, err := Open(Config{Dir: plainDir})
	if err != nil {
		t.Fatalf("Open plain: %v", err)
	}
	plainData := []byte("legacy plaintext media")
	plainRef, err := plainStore.Put(ctx, plainData, Meta{})
	if err != nil {
		t.Fatalf("Put plain: %v", err)
	}
	if err := plainStore.Close(); err != nil {
		t.Fatalf("Close plain: %v", err)
	}
	plainEnc, err := Open(Config{Dir: plainDir, Keyring: ring2})
	if err != nil {
		t.Fatalf("Open plain encrypted: %v", err)
	}
	if got, err := plainEnc.Get(ctx, plainRef); err != nil || !bytes.Equal(got, plainData) {
		t.Fatalf("plaintext compatibility Get = %q, %v", got, err)
	}
	preport, err := plainEnc.KeyReport(ctx)
	if err != nil || preport.Plaintext != 1 || preport.OldKeyObjects != 0 {
		t.Fatalf("plaintext KeyReport = %+v, %v", preport, err)
	}
	_ = wrong.Close()
	_ = activeOnly.Close()
	_ = plainEnc.Close()
}

func readLocalEntryMeta(t *testing.T, dir, hash string) Entry {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, indexFileName))
	if err != nil {
		t.Fatalf("read index: %v", err)
	}
	var idx indexFile
	if err := jsonx.Unmarshal(raw, &idx); err != nil {
		t.Fatalf("decode index: %v", err)
	}
	entry, ok := idx.Entries[hash]
	if !ok {
		t.Fatalf("index missing %s", hash)
	}
	return entry
}

func TestMediaRekeyLocalAndObjectParity583(t *testing.T) {
	ctx := context.Background()
	oldKey := testKey(41)
	k1 := testKey(42)
	k2 := testKey(43)
	ring1, err := NewKeyring("k1", EncryptionKey{ID: "k1", Material: k1})
	if err != nil {
		t.Fatalf("NewKeyring k1: %v", err)
	}
	ring2, err := NewKeyring("k2", EncryptionKey{ID: "k1", Material: k1}, EncryptionKey{ID: "k2", Material: k2})
	if err != nil {
		t.Fatalf("NewKeyring k2: %v", err)
	}
	ringActiveOnly, err := NewKeyring("k2", EncryptionKey{ID: "k2", Material: k2})
	if err != nil {
		t.Fatalf("NewKeyring active-only: %v", err)
	}
	fixedNow := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)

	type harness struct {
		name string
		open func(tweak func(*Config)) *Cache
		raw  func(hash string) ([]byte, error)
	}
	var harnesses []harness

	dir := t.TempDir()
	harnesses = append(harnesses, harness{
		name: "local",
		open: func(tweak func(*Config)) *Cache {
			cfg := Config{
				Dir: dir, MaxBytes: 8 << 20, MaxEntries: 100, TTL: 24 * time.Hour, UploadTTL: 24 * time.Hour,
				Now: func() time.Time { return fixedNow },
			}
			if tweak != nil {
				tweak(&cfg)
			}
			cache, err := NewCache(cfg)
			if err != nil {
				t.Fatalf("NewCache local: %v", err)
			}
			return cache
		},
		raw: func(hash string) ([]byte, error) {
			return os.ReadFile(filepath.Join(dir, hash[:2], hash[2:4], hash))
		},
	})

	f := newFakeS3(t, "rekey-bucket")
	const prefix = "rekey"
	harnesses = append(harnesses, harness{
		name: "object-s3",
		open: func(tweak func(*Config)) *Cache {
			cfg := Config{
				Backend: "object", MaxBytes: 8 << 20, MaxEntries: 100, TTL: 24 * time.Hour, UploadTTL: 24 * time.Hour,
				ObjectStoreConfig: f.objectConfig(prefix),
				Now:               func() time.Time { return fixedNow },
			}
			if tweak != nil {
				tweak(&cfg)
			}
			cache, err := NewCache(cfg)
			if err != nil {
				t.Fatalf("NewCache object: %v", err)
			}
			return cache
		},
		raw: func(hash string) ([]byte, error) {
			obj, ok := f.rawObject(recordFullKey(prefix, hash))
			if !ok {
				return nil, os.ErrNotExist
			}
			return append([]byte(nil), obj.data...), nil
		},
	})

	for _, h := range harnesses {
		t.Run(h.name, func(t *testing.T) {
			plainData := []byte("rekey plaintext object")
			legacyData := []byte("rekey legacy object")
			keyedData := []byte("rekey old-keyed object")

			// 1) plaintext（无加密配置）
			cachePlain := h.open(nil)
			refPlain, err := cachePlain.Store.Put(ctx, plainData, Meta{MIME: "text/plain", Name: "plain.txt"})
			if err != nil {
				t.Fatalf("Put plain: %v", err)
			}
			if err := cachePlain.Close(); err != nil {
				t.Fatalf("Close plain: %v", err)
			}

			// 2) legacy encrypt_key（RMEDIAC1）
			cacheLegacy := h.open(func(c *Config) { c.EncryptKey = oldKey })
			refLegacy, err := cacheLegacy.Store.Put(ctx, legacyData, Meta{MIME: "image/png", Name: "legacy.png", SourceURL: "https://cdn.example/legacy.png"})
			if err != nil {
				t.Fatalf("Put legacy: %v", err)
			}
			if err := cacheLegacy.Uploads.Remember("satori", "acct", refLegacy.Hash, "legacy-media-id"); err != nil {
				t.Fatalf("Remember legacy upload: %v", err)
			}
			if err := cacheLegacy.Close(); err != nil {
				t.Fatalf("Close legacy: %v", err)
			}

			// 3) keyring k1 active（RMEDIAC2/k1）带 TTL 元数据
			cacheK1 := h.open(func(c *Config) {
				c.Keyring = ring1
				c.TTL = 6 * time.Hour
			})
			refKeyed, err := cacheK1.Store.Put(ctx, keyedData, Meta{MIME: "application/pdf", Name: "keyed.pdf", SourceKey: "in:keyed"})
			if err != nil {
				t.Fatalf("Put k1: %v", err)
			}
			if err := cacheK1.Uploads.Remember("satori", "acct", refKeyed.Hash, "keyed-media-id"); err != nil {
				t.Fatalf("Remember keyed upload: %v", err)
			}
			if err := cacheK1.Close(); err != nil {
				t.Fatalf("Close k1: %v", err)
			}

			beforePlain, err := h.raw(refPlain.Hash)
			if err != nil {
				t.Fatalf("raw plain before: %v", err)
			}
			beforeLegacyRaw, err := h.raw(refLegacy.Hash)
			if err != nil {
				t.Fatalf("raw legacy before: %v", err)
			}
			beforeLegacy := beforeLegacyRaw
			if strings.HasPrefix(h.name, "object") {
				_, body, err := decodeObjectRecord(beforeLegacyRaw)
				if err != nil {
					t.Fatalf("decode legacy record: %v", err)
				}
				beforeLegacy = body
			}
			beforeKeyed, err := h.raw(refKeyed.Hash)
			if err != nil {
				t.Fatalf("raw keyed before: %v", err)
			}
			if !bytes.HasPrefix(beforeLegacy, encryptMagic) {
				t.Fatalf("legacy object raw missing RMEDIAC1")
			}

			// 混合 keyring：保留 legacy encrypt_key + k1，active k2。
			cacheRot := h.open(func(c *Config) {
				c.EncryptKey = oldKey
				c.Keyring = ring2
				c.TTL = 6 * time.Hour
			})
			// 元数据快照（rekey 前）
			var keyedMetaBefore Entry
			if st, ok := cacheRot.Store.(*ObjectStore); ok {
				key := recordKeyForHash(refKeyed.Hash)
				entry, _, err := st.readRecordHeader(ctx, refKeyed.Hash, nil)
				if err != nil {
					t.Fatalf("read keyed header: %v", err)
				}
				_ = key
				keyedMetaBefore = entry
			} else {
				keyedMetaBefore = readLocalEntryMeta(t, dir, refKeyed.Hash)
			}

			beforeReport, err := cacheRot.KeyReport(ctx)
			if err != nil {
				t.Fatalf("KeyReport before: %v", err)
			}
			if beforeReport.Scanned != 3 || beforeReport.Plaintext != 1 || beforeReport.LegacyFormat != 1 ||
				beforeReport.OldKeyObjects != 2 || beforeReport.UnknownKeyObjects != 0 ||
				beforeReport.ByKeyID["k1"] != 1 || beforeReport.ByKeyID[LegacyKeyID] != 1 || beforeReport.ActiveKeyID != "k2" {
				t.Fatalf("KeyReport before = %+v", beforeReport)
			}

			// Dry-run：计数准确且不修改任何对象字节。
			dry, err := cacheRot.Rekey(ctx, RekeyOptions{DryRun: true})
			if err != nil {
				t.Fatalf("dry-run Rekey: %v", err)
			}
			if !dry.DryRun || dry.Scanned != 3 || dry.Migrated != 3 || dry.AlreadyActive != 0 ||
				dry.LegacyMigrated != 1 || dry.PlaintextMigrated != 1 || dry.OldKeyObjects != 2 || dry.Failed != 0 {
				t.Fatalf("dry-run report = %+v", dry)
			}
			for hash, before := range map[string][]byte{
				refPlain.Hash: beforePlain, refLegacy.Hash: beforeLegacyRaw, refKeyed.Hash: beforeKeyed,
			} {
				after, err := h.raw(hash)
				if err != nil {
					t.Fatalf("raw after dry-run: %v", err)
				}
				if !bytes.Equal(before, after) {
					t.Fatalf("dry-run modified object %s", hash)
				}
			}

			// 实际迁移。
			applied, err := cacheRot.Rekey(ctx, RekeyOptions{})
			if err != nil {
				t.Fatalf("Rekey apply: %v", err)
			}
			if applied.Migrated != 3 || applied.AlreadyActive != 0 || applied.LegacyMigrated != 1 ||
				applied.PlaintextMigrated != 1 || applied.OldKeyObjects != 0 || applied.Failed != 0 {
				t.Fatalf("apply report = %+v", applied)
			}
			// 每个对象现在都是 RMEDIAC2 / k2（且无明文残留）。
			for hash, plain := range map[string][]byte{
				refPlain.Hash: plainData, refLegacy.Hash: legacyData, refKeyed.Hash: keyedData,
			} {
				raw, err := h.raw(hash)
				if err != nil {
					t.Fatalf("raw after rekey: %v", err)
				}
				if bytes.Contains(raw, plain) {
					t.Fatalf("object %s still contains plaintext after rekey", hash)
				}
				var payload []byte
				if strings.HasPrefix(h.name, "object") {
					entry, rawBody, err := decodeObjectRecord(raw)
					if err != nil {
						t.Fatalf("decode object record: %v", err)
					}
					if entry.Hash != hash {
						t.Fatalf("record hash = %s, want %s", entry.Hash, hash)
					}
					payload = rawBody
				} else {
					payload = raw
				}
				if !bytes.HasPrefix(payload, encryptMagicV2) || !bytes.Contains(payload[:min(64, len(payload))], []byte("k2")) {
					t.Fatalf("object %s not rekeyed to RMEDIAC2/k2: %q", hash, payload[:min(32, len(payload))])
				}
			}
			// 元数据/TTL/上传映射保留。
			if st, ok := cacheRot.Store.(*ObjectStore); ok {
				entry, _, err := st.readRecordHeader(ctx, refKeyed.Hash, nil)
				if err != nil {
					t.Fatalf("read keyed header after: %v", err)
				}
				if entry.Hash != keyedMetaBefore.Hash || entry.Size != keyedMetaBefore.Size || entry.MIME != keyedMetaBefore.MIME ||
					entry.Name != keyedMetaBefore.Name || entry.SourceKey != keyedMetaBefore.SourceKey ||
					!entry.Created.Equal(keyedMetaBefore.Created) || !entry.Expires.Equal(keyedMetaBefore.Expires) {
					t.Fatalf("metadata changed after rekey:\nbefore=%+v\nafter=%+v", keyedMetaBefore, entry)
				}
			} else {
				afterMeta := readLocalEntryMeta(t, dir, refKeyed.Hash)
				if !afterMeta.Created.Equal(keyedMetaBefore.Created) || !afterMeta.Expires.Equal(keyedMetaBefore.Expires) ||
					afterMeta.MIME != keyedMetaBefore.MIME || afterMeta.Name != keyedMetaBefore.Name ||
					afterMeta.SourceKey != keyedMetaBefore.SourceKey || afterMeta.Size != keyedMetaBefore.Size {
					t.Fatalf("metadata changed after rekey:\nbefore=%+v\nafter=%+v", keyedMetaBefore, afterMeta)
				}
			}
			if entry, ok := cacheRot.Uploads.Lookup("satori", "acct", refLegacy.Hash); !ok || entry.MediaID != "legacy-media-id" {
				t.Fatalf("legacy upload mapping lost: %+v, %v", entry, ok)
			}
			if entry, ok := cacheRot.Uploads.Lookup("satori", "acct", refKeyed.Hash); !ok || entry.MediaID != "keyed-media-id" {
				t.Fatalf("keyed upload mapping lost: %+v, %v", entry, ok)
			}

			// 幂等重跑：全部 already_active，不重写。
			rerun, err := cacheRot.Rekey(ctx, RekeyOptions{})
			if err != nil {
				t.Fatalf("rerun Rekey: %v", err)
			}
			if rerun.Migrated != 0 || rerun.AlreadyActive != 3 || rerun.OldKeyObjects != 0 {
				t.Fatalf("rerun report = %+v", rerun)
			}
			if err := cacheRot.Close(); err != nil {
				t.Fatalf("Close rotated: %v", err)
			}

			// 仅 active key 重新打开：所有对象可读，hash/metadata 一致。
			activeOnly := h.open(func(c *Config) {
				c.Keyring = ringActiveOnly
				c.TTL = 6 * time.Hour
			})
			for ref, want := range map[Ref][]byte{
				refPlain: plainData, refLegacy: legacyData, refKeyed: keyedData,
			} {
				got, err := activeOnly.Store.Get(ctx, ref)
				if err != nil || !bytes.Equal(got, want) {
					t.Fatalf("active-only Get %+v = %q, %v", ref, got, err)
				}
			}
			finalReport, err := activeOnly.KeyReport(ctx)
			if err != nil || finalReport.OldKeyObjects != 0 || finalReport.UnknownKeyObjects != 0 || finalReport.Scanned != 3 {
				t.Fatalf("active-only KeyReport = %+v, %v", finalReport, err)
			}
			if err := activeOnly.Close(); err != nil {
				t.Fatalf("Close active-only: %v", err)
			}
		})
	}
}

func TestMediaRekeyInterruptResumeWrongKeyAndConcurrentOpen583(t *testing.T) {
	ctx := context.Background()
	oldKey := testKey(51)
	k2 := testKey(52)
	ringOld, err := NewKeyring("k2", EncryptionKey{ID: "k2", Material: k2})
	if err != nil {
		t.Fatalf("NewKeyring: %v", err)
	}

	t.Run("local-interrupt-resume", func(t *testing.T) {
		dir := t.TempDir()
		seed, err := Open(Config{Dir: dir, EncryptKey: oldKey})
		if err != nil {
			t.Fatalf("Open seed: %v", err)
		}
		data := [][]byte{[]byte("cancel object one"), []byte("cancel object two"), []byte("cancel object three")}
		var refs []Ref
		for _, d := range data {
			ref, err := seed.Put(ctx, d, Meta{MIME: "text/plain", Name: "f.txt"})
			if err != nil {
				t.Fatalf("Put seed: %v", err)
			}
			refs = append(refs, ref)
		}
		if err := seed.Close(); err != nil {
			t.Fatalf("Close seed: %v", err)
		}
		store, err := Open(Config{Dir: dir, EncryptKey: oldKey, Keyring: ringOld})
		if err != nil {
			t.Fatalf("Open store: %v", err)
		}
		defer store.Close()
		runCtx, cancel := context.WithCancel(ctx)
		var calls int
		store.afterRekeyObject = func() {
			calls++
			if calls == 1 {
				cancel()
			}
		}
		report, err := store.Rekey(runCtx, RekeyOptions{})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled rekey err = %v, want context.Canceled", err)
		}
		if report.Migrated != 1 || report.OldKeyObjects != 2 || report.Failed != 0 {
			t.Fatalf("partial report = %+v", report)
		}
		store.afterRekeyObject = nil
		// 未迁移对象仍可用旧 key 读取；已迁移对象用新 key 读取。
		for i, ref := range refs {
			if got, err := store.Get(ctx, ref); err != nil || !bytes.Equal(got, data[i]) {
				t.Fatalf("object %d after cancel = %q, %v", i, got, err)
			}
		}
		resumed, err := store.Rekey(ctx, RekeyOptions{})
		if err != nil {
			t.Fatalf("resumed Rekey: %v", err)
		}
		if resumed.Migrated != 2 || resumed.AlreadyActive != 1 || resumed.OldKeyObjects != 0 {
			t.Fatalf("resumed report = %+v", resumed)
		}
		// 并发 Open/Get 与 rekey 无竞态（-race）且字节一致。
		dir2 := t.TempDir()
		seed2, err := Open(Config{Dir: dir2, EncryptKey: oldKey})
		if err != nil {
			t.Fatalf("Open seed2: %v", err)
		}
		refs2 := make([]Ref, 0, 8)
		payloads := make([][]byte, 0, 8)
		for i := range 8 {
			p := []byte("concurrent rekey payload " + string(rune('a'+i)))
			ref, err := seed2.Put(ctx, p, Meta{})
			if err != nil {
				t.Fatalf("Put seed2: %v", err)
			}
			refs2 = append(refs2, ref)
			payloads = append(payloads, p)
		}
		_ = seed2.Close()
		store2, err := Open(Config{Dir: dir2, EncryptKey: oldKey, Keyring: ringOld})
		if err != nil {
			t.Fatalf("Open store2: %v", err)
		}
		defer store2.Close()
		var wg sync.WaitGroup
		stop := make(chan struct{})
		errCh := make(chan error, 16)
		for range 4 {
			wg.Go(func() {
				for {
					select {
					case <-stop:
						return
					default:
					}
					for i, ref := range refs2 {
						got, err := store2.Get(ctx, ref)
						if err != nil || !bytes.Equal(got, payloads[i]) {
							errCh <- errors.New("concurrent read failed: " + errString(err))
							return
						}
					}
				}
			})
		}
		if _, err := store2.Rekey(ctx, RekeyOptions{}); err != nil {
			close(stop)
			wg.Wait()
			t.Fatalf("concurrent Rekey: %v", err)
		}
		close(stop)
		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Fatal(err)
		}
	})

	t.Run("wrong-key-and-missing-key-fail-cleanly", func(t *testing.T) {
		dir := t.TempDir()
		seed, err := Open(Config{Dir: dir, EncryptKey: oldKey})
		if err != nil {
			t.Fatalf("Open seed: %v", err)
		}
		ref, err := seed.Put(ctx, []byte("must stay readable"), Meta{Name: "keep.txt"})
		if err != nil {
			t.Fatalf("Put seed: %v", err)
		}
		rawBefore, _ := os.ReadFile(mustObjectPath907(t, seed, ref.Hash))
		_ = seed.Close()

		// 旧 key 缺失：rekey 返回 ErrUnknownKey，不修改对象。
		store, err := Open(Config{Dir: dir, Keyring: ringOld})
		if err != nil {
			t.Fatalf("Open missing legacy key: %v", err)
		}
		if _, err := store.Rekey(ctx, RekeyOptions{}); !errors.Is(err, ErrUnknownKey) {
			t.Fatalf("rekey missing key err = %v, want ErrUnknownKey", err)
		}
		if rawAfter, _ := os.ReadFile(mustObjectPath907(t, store, ref.Hash)); !bytes.Equal(rawBefore, rawAfter) {
			t.Fatal("failed rekey corrupted object bytes")
		}
		_ = store.Close()

		// 旧 key 材料错误（RMEDIAC1 使用 EncryptKey 错误材料）：typed ErrWrongKey，原数据仍可由正确 key 读。
		storeWrong, err := Open(Config{Dir: dir, EncryptKey: testKey(200), Keyring: ringOld})
		if err != nil {
			t.Fatalf("Open wrong legacy key: %v", err)
		}
		if _, err := storeWrong.Rekey(ctx, RekeyOptions{}); !errors.Is(err, ErrWrongKey) {
			t.Fatalf("rekey wrong key err = %v, want ErrWrongKey", err)
		}
		if rawAfter, _ := os.ReadFile(mustObjectPath907(t, storeWrong, ref.Hash)); !bytes.Equal(rawBefore, rawAfter) {
			t.Fatal("wrong-key rekey corrupted object bytes")
		}
		_ = storeWrong.Close()
		restored, err := Open(Config{Dir: dir, EncryptKey: oldKey, Keyring: ringOld})
		if err != nil {
			t.Fatalf("Open restored: %v", err)
		}
		if got, err := restored.Get(ctx, ref); err != nil || string(got) != "must stay readable" {
			t.Fatalf("restored Get = %q, %v", got, err)
		}
		_ = restored.Close()
	})

	t.Run("object-interrupt-resume", func(t *testing.T) {
		f := newFakeS3(t, "rekey-cancel-bucket")
		const prefix = "cancel"
		seedCache, err := NewCache(Config{
			Backend: "object", MaxBytes: 1 << 20, MaxEntries: 100,
			ObjectStoreConfig: f.objectConfig(prefix), EncryptKey: oldKey,
		})
		if err != nil {
			t.Fatalf("NewCache seed: %v", err)
		}
		data := [][]byte{[]byte("object cancel one"), []byte("object cancel two"), []byte("object cancel three")}
		var refs []Ref
		for _, d := range data {
			ref, err := seedCache.Store.Put(ctx, d, Meta{MIME: "image/png", Name: "a.png"})
			if err != nil {
				t.Fatalf("Put: %v", err)
			}
			refs = append(refs, ref)
		}
		_ = seedCache.Close()

		runCtx, cancel := context.WithCancel(ctx)
		cache, err := NewCache(Config{Backend: "object", MaxBytes: 1 << 20, MaxEntries: 100, ObjectStoreConfig: f.objectConfig(prefix), EncryptKey: oldKey, Keyring: ringOld})
		if err != nil {
			t.Fatalf("NewCache rotated: %v", err)
		}
		objStore := cache.Store.(*ObjectStore)
		var processed int
		objStore.afterRekeyObject = func() {
			processed++
			if processed == 1 {
				cancel()
			}
		}
		report, err := cache.Rekey(runCtx, RekeyOptions{})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("object canceled rekey err = %v, want context.Canceled", err)
		}
		if report.Migrated != 1 || report.OldKeyObjects != 2 {
			t.Fatalf("object partial report = %+v", report)
		}
		objStore.afterRekeyObject = nil
		resumed, err := cache.Rekey(ctx, RekeyOptions{})
		if err != nil {
			t.Fatalf("object resumed Rekey: %v", err)
		}
		if resumed.Migrated != 2 || resumed.AlreadyActive != 1 || resumed.OldKeyObjects != 0 {
			t.Fatalf("object resumed report = %+v", resumed)
		}
		for i, ref := range refs {
			if got, err := cache.Store.Get(ctx, ref); err != nil || !bytes.Equal(got, data[i]) {
				t.Fatalf("object %d after resume = %q, %v", i, got, err)
			}
		}
		_ = cache.Close()
	})
}

func errString(err error) string {
	if err == nil {
		return "<nil>"
	}
	return err.Error()
}

func TestMediaRekeyFaultInjectionWrongKeyAndConcurrentRead583(t *testing.T) {
	ctx := context.Background()
	oldKey := testKey(61)
	k1 := testKey(62)
	k2 := testKey(63)
	ringRot, err := NewKeyring("k2", EncryptionKey{ID: "k1", Material: k1}, EncryptionKey{ID: "k2", Material: k2})
	if err != nil {
		t.Fatalf("NewKeyring: %v", err)
	}

	t.Run("local-mirror-put-failure-restores-old-object", func(t *testing.T) {
		dir := t.TempDir()
		mirror := &rekeyMirrorBackend{objects: map[string][]byte{}}
		store, err := Open(Config{Dir: dir, EncryptKey: oldKey, ObjectStore: mirror})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer store.Close()
		data := []byte("mirror failure object")
		ref, err := store.Put(ctx, data, Meta{MIME: "image/png"})
		if err != nil {
			t.Fatalf("Put: %v", err)
		}
		rawPath := mustObjectPath907(t, store, ref.Hash)
		oldRaw, _ := os.ReadFile(rawPath)
		mirror.putErr = errors.New("mirror write failed")
		store2, err := Open(Config{Dir: dir, EncryptKey: oldKey, Keyring: ringRot, ObjectStore: mirror})
		if err != nil {
			t.Fatalf("Open rotated: %v", err)
		}
		defer store2.Close()
		if _, err := store2.Rekey(ctx, RekeyOptions{}); err == nil || !strings.Contains(err.Error(), "mirror") {
			t.Fatalf("mirror-failing rekey err = %v, want mirror error", err)
		}
		if got, _ := os.ReadFile(rawPath); !bytes.Equal(got, oldRaw) {
			t.Fatal("mirror put failure did not restore old local object")
		}
		if got, err := store2.Get(ctx, ref); err != nil || !bytes.Equal(got, data) {
			t.Fatalf("object unreadable after failed rekey = %q, %v", got, err)
		}
		if got := mirror.objects[ref.Hash]; !bytes.Equal(got, oldRaw) {
			t.Fatal("mirror object corrupted after failed put")
		}
		mirror.putErr = nil
		if report, err := store2.Rekey(ctx, RekeyOptions{}); err != nil || report.Migrated != 1 {
			t.Fatalf("mirror rekey retry = %+v, %v", report, err)
		}
		newRaw, _ := os.ReadFile(rawPath)
		if !bytes.HasPrefix(newRaw, encryptMagicV2) || !bytes.Equal(mirror.objects[ref.Hash], newRaw) {
			t.Fatal("local and mirror not both migrated to active key after retry")
		}
	})

	t.Run("object-put-failure-leaves-old-readable-and-resumable", func(t *testing.T) {
		f := newFakeS3(t, "rekey-fault-bucket")
		const prefix = "fault"
		seedCache, err := NewCache(Config{Backend: "object", MaxBytes: 1 << 20, MaxEntries: 100, ObjectStoreConfig: f.objectConfig(prefix), EncryptKey: oldKey})
		if err != nil {
			t.Fatalf("NewCache seed: %v", err)
		}
		data := []byte("object put failure object")
		ref, err := seedCache.Store.Put(ctx, data, Meta{MIME: "application/pdf", Name: "f.pdf"})
		if err != nil {
			t.Fatalf("Put: %v", err)
		}
		_ = seedCache.Close()
		key := recordFullKey(prefix, ref.Hash)
		before, ok := f.rawObject(key)
		if !ok {
			t.Fatal("seed record missing")
		}

		cache, err := NewCache(Config{Backend: "object", MaxBytes: 1 << 20, MaxEntries: 100, ObjectStoreConfig: f.objectConfig(prefix), EncryptKey: oldKey, Keyring: ringRot})
		if err != nil {
			t.Fatalf("NewCache rotated: %v", err)
		}
		defer cache.Close()
		failed := false
		f.setBeforeStorePut(func(k string) int {
			if k == key && !failed {
				failed = true
				return http.StatusInternalServerError
			}
			return 0
		})
		if _, err := cache.Rekey(ctx, RekeyOptions{}); !errors.Is(err, ErrBackendUnavailable) {
			t.Fatalf("object failed rekey err = %v, want ErrBackendUnavailable", err)
		}
		after, _ := f.rawObject(key)
		if !bytes.Equal(before.data, after.data) {
			t.Fatal("failed object PUT corrupted old record")
		}
		if got, err := cache.Store.Get(ctx, ref); err != nil || !bytes.Equal(got, data) {
			t.Fatalf("object unreadable after failed rekey = %q, %v", got, err)
		}
		f.setBeforeStorePut(nil)
		if report, err := cache.Rekey(ctx, RekeyOptions{}); err != nil || report.Migrated != 1 {
			t.Fatalf("object retry rekey = %+v, %v", report, err)
		}
		if raw, err := cache.Store.Get(ctx, ref); err != nil || !bytes.Equal(raw, data) {
			t.Fatalf("object after retry = %q, %v", raw, err)
		}
	})

	t.Run("object-wrong-key-fails-without-corruption", func(t *testing.T) {
		f := newFakeS3(t, "rekey-wrong-bucket")
		const prefix = "wrong"
		seed, err := NewCache(Config{Backend: "object", MaxBytes: 1 << 20, MaxEntries: 100, ObjectStoreConfig: f.objectConfig(prefix), Keyring: mustRing(t, "k1", EncryptionKey{ID: "k1", Material: k1})})
		if err != nil {
			t.Fatalf("NewCache seed: %v", err)
		}
		data := []byte("wrong key object")
		ref, err := seed.Store.Put(ctx, data, Meta{})
		if err != nil {
			t.Fatalf("Put: %v", err)
		}
		_ = seed.Close()
		key := recordFullKey(prefix, ref.Hash)
		before, _ := f.rawObject(key)
		wrongRing, err := NewKeyring("k2", EncryptionKey{ID: "k1", Material: testKey(120)}, EncryptionKey{ID: "k2", Material: k2})
		if err != nil {
			t.Fatalf("NewKeyring wrong: %v", err)
		}
		wrong, err := NewCache(Config{Backend: "object", MaxBytes: 1 << 20, MaxEntries: 100, ObjectStoreConfig: f.objectConfig(prefix), Keyring: wrongRing})
		if err != nil {
			t.Fatalf("NewCache wrong: %v", err)
		}
		defer wrong.Close()
		if _, err := wrong.Rekey(ctx, RekeyOptions{}); !errors.Is(err, ErrWrongKey) {
			t.Fatalf("wrong-key object rekey err = %v, want ErrWrongKey", err)
		}
		after, _ := f.rawObject(key)
		if !bytes.Equal(before.data, after.data) {
			t.Fatal("wrong-key rekey corrupted object record")
		}
	})

	t.Run("object-concurrent-read-during-rekey-atomic", func(t *testing.T) {
		f := newFakeS3(t, "rekey-concurrent-bucket")
		const prefix = "concurrent"
		seed, err := NewCache(Config{Backend: "object", MaxBytes: 1 << 20, MaxEntries: 100, ObjectStoreConfig: f.objectConfig(prefix), EncryptKey: oldKey})
		if err != nil {
			t.Fatalf("NewCache seed: %v", err)
		}
		data := []byte("concurrent object read payload")
		ref, err := seed.Store.Put(ctx, data, Meta{Name: "c.bin"})
		if err != nil {
			t.Fatalf("Put: %v", err)
		}
		_ = seed.Close()
		cache, err := NewCache(Config{Backend: "object", MaxBytes: 1 << 20, MaxEntries: 100, ObjectStoreConfig: f.objectConfig(prefix), EncryptKey: oldKey, Keyring: ringRot})
		if err != nil {
			t.Fatalf("NewCache rotated: %v", err)
		}
		defer cache.Close()
		started := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once
		f.setBeforeStorePut(func(key string) int {
			if strings.Contains(key, "/records/") {
				once.Do(func() {
					close(started)
					<-release
				})
			}
			return 0
		})
		done := make(chan error, 1)
		go func() {
			_, err := cache.Rekey(ctx, RekeyOptions{})
			done <- err
		}()
		<-started
		// Rekey 正在 PUT 新对象期间，读取旧记录仍必须完整可解密。
		if got, err := cache.Store.Get(ctx, ref); err != nil || !bytes.Equal(got, data) {
			close(release)
			t.Fatalf("concurrent Get while rekey PUT blocked = %q, %v", got, err)
		}
		close(release)
		if err := <-done; err != nil {
			t.Fatalf("rekey: %v", err)
		}
		if got, err := cache.Store.Get(ctx, ref); err != nil || !bytes.Equal(got, data) {
			t.Fatalf("Get after rekey = %q, %v", got, err)
		}
	})
}

func mustRing(t *testing.T, active string, keys ...EncryptionKey) *Keyring {
	t.Helper()
	ring, err := NewKeyring(active, keys...)
	if err != nil {
		t.Fatalf("NewKeyring: %v", err)
	}
	return ring
}

type rekeyMirrorBackend struct {
	objects map[string][]byte
	putErr  error
}

func (b *rekeyMirrorBackend) Put(_ context.Context, ref Ref, data []byte) error {
	if b.putErr != nil {
		return b.putErr
	}
	b.objects[ref.Hash] = append([]byte(nil), data...)
	return nil
}

func (b *rekeyMirrorBackend) Get(_ context.Context, ref Ref) ([]byte, error) {
	data, ok := b.objects[ref.Hash]
	if !ok {
		return nil, ErrNotFound
	}
	return append([]byte(nil), data...), nil
}

func (b *rekeyMirrorBackend) Delete(_ context.Context, ref Ref) error {
	delete(b.objects, ref.Hash)
	return nil
}
