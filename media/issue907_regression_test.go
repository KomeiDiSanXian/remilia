// issue907_regression_test.go 覆盖 #907 的媒体缓存安全回归：
//  1. FileStore.GC 与 UploadCache/FileStore 临时文件原子提交通过目录锁协调，
//     并发 GC 不会删除正在 CreateTemp → rename 的 .uploads-*/.tmp-*/.index-*；
//  2. InspectFileKeys、objectPath 与对象 key 解析拒绝非规范 hash 与路径穿越；
//  3. DecodeKey 使用显式 raw: 前缀与确定性 hex → base64 → raw 优先级，覆盖
//     16/24/32 字节与大小写/编码歧义；
//  4. Fetcher URL 解析错误完全脱敏，不泄漏原始 URL 查询串或 userinfo。
package media

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func mustObjectPath907(t *testing.T, store *FileStore, hash string) string {
	t.Helper()
	path, err := store.objectPath(hash)
	if err != nil {
		t.Fatalf("objectPath(%q): %v", hash, err)
	}
	return path
}

// TestMediaIssue907UploadCachePersistSurvivesConcurrentGC 复现原缺陷：
// UploadCache.persistLocked 创建 .uploads-* 临时文件后、rename 前，FileStore.GC
// 的孤儿扫描不能删除该临时文件；目录写锁必须等待临时提交读锁释放。
func TestMediaIssue907UploadCachePersistSurvivesConcurrentGC(t *testing.T) {
	dir := t.TempDir()
	fixed := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	cache, err := NewCache(Config{Dir: dir, UploadTTL: time.Hour, Now: func() time.Time { return fixed }})
	if err != nil {
		t.Fatalf("NewCache: %v", err)
	}
	t.Cleanup(func() { _ = cache.Close() })
	store, ok := cache.Store.(*FileStore)
	if !ok {
		t.Fatalf("Store = %T, want *FileStore", cache.Store)
	}
	uploads := cache.Uploads
	if uploads == nil {
		t.Fatal("Cache.Uploads is nil")
	}
	hash := HashBytes([]byte("issue907 active upload temp"))

	synctest.Test(t, func(t *testing.T) {
		created := make(chan string, 1)
		release := make(chan struct{})
		var releaseOnce sync.Once
		unblock := func() { releaseOnce.Do(func() { close(release) }) }
		defer unblock()
		uploads.afterPersistTempCreate = func(tmpPath string) {
			created <- tmpPath
			<-release
		}
		defer func() { uploads.afterPersistTempCreate = nil }()

		rememberDone := make(chan error, 1)
		go func() {
			rememberDone <- uploads.Remember("telegram", "acct", hash, "media-907")
		}()
		var tempPath string
		select {
		case tempPath = <-created:
		case <-time.After(2 * time.Second):
			t.Fatal("upload cache persist did not create temp file")
		}
		if !strings.HasPrefix(filepath.Base(tempPath), ".uploads-") {
			t.Fatalf("upload cache temp name = %q, want .uploads-*", tempPath)
		}

		gcDone := make(chan error, 1)
		go func() {
			_, err := store.GC(context.Background(), time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC))
			gcDone <- err
		}()
		synctest.Wait()
		select {
		case err := <-gcDone:
			t.Fatalf("GC completed while upload cache had an active temp file: %v", err)
		default:
		}
		if _, err := os.Stat(tempPath); err != nil {
			t.Fatalf("GC removed active upload temp before persist release: %v", err)
		}

		unblock()
		select {
		case err := <-rememberDone:
			if err != nil {
				t.Fatalf("Remember: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("Remember did not complete after releasing temp hook")
		}
		select {
		case err := <-gcDone:
			if err != nil {
				t.Fatalf("GC: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("GC did not complete after upload cache commit")
		}
		if _, err := os.Stat(tempPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("upload temp survived commit: %v", err)
		}
	})

	reopened, err := OpenUploadCache(UploadCacheConfig{Dir: dir, TTL: time.Hour, Now: func() time.Time { return fixed }})
	if err != nil {
		t.Fatalf("OpenUploadCache after GC: %v", err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	if entry, ok := reopened.Lookup("telegram", "acct", hash); !ok || entry.MediaID != "media-907" {
		t.Fatalf("reopened upload entry = %+v, %v; want media-907", entry, ok)
	}
	matches, err := filepath.Glob(filepath.Join(dir, ".uploads-*"))
	if err != nil {
		t.Fatalf("Glob upload temps: %v", err)
	}
	if len(matches) != 0 {
		t.Fatalf("upload temp files leaked after commit: %v", matches)
	}
}

// TestMediaIssue907FileStoreIndexTempCommitSurvivesConcurrentGC 覆盖 .index-* 路径：
// 另一个 FileStore 实例的 GC 不能删除正在 create→fsync→rename 的索引临时文件。
func TestMediaIssue907FileStoreIndexTempCommitSurvivesConcurrentGC(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	payload := []byte("issue907 index temp payload")
	seed, err := Open(Config{Dir: dir})
	if err != nil {
		t.Fatalf("Open seed: %v", err)
	}
	if _, err := seed.Put(ctx, payload, Meta{MIME: "text/plain", Name: "seed.txt"}); err != nil {
		t.Fatalf("seed Put: %v", err)
	}
	if err := seed.Close(); err != nil {
		t.Fatalf("seed Close: %v", err)
	}
	writer, err := Open(Config{Dir: dir})
	if err != nil {
		t.Fatalf("Open writer: %v", err)
	}
	t.Cleanup(func() { _ = writer.Close() })
	gcStore, err := Open(Config{Dir: dir})
	if err != nil {
		t.Fatalf("Open gcStore: %v", err)
	}
	t.Cleanup(func() { _ = gcStore.Close() })

	synctest.Test(t, func(t *testing.T) {
		created := make(chan string, 1)
		release := make(chan struct{})
		var releaseOnce sync.Once
		unblock := func() { releaseOnce.Do(func() { close(release) }) }
		defer unblock()
		writer.afterTempCreate = func(kind, tmpPath string) {
			if kind != "index" {
				return
			}
			created <- tmpPath
			<-release
		}
		defer func() { writer.afterTempCreate = nil }()

		putDone := make(chan error, 1)
		go func() {
			_, err := writer.Put(ctx, payload, Meta{MIME: "text/plain", Name: "updated.txt"})
			putDone <- err
		}()
		var tempPath string
		select {
		case tempPath = <-created:
		case <-time.After(2 * time.Second):
			t.Fatal("index persist did not create temp file")
		}
		if !strings.HasPrefix(filepath.Base(tempPath), ".index-") {
			t.Fatalf("index temp name = %q, want .index-*", tempPath)
		}

		gcDone := make(chan error, 1)
		go func() {
			_, err := gcStore.GC(ctx, time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC))
			gcDone <- err
		}()
		synctest.Wait()
		select {
		case err := <-gcDone:
			t.Fatalf("GC completed while index temp commit was active: %v", err)
		default:
		}
		if _, err := os.Stat(tempPath); err != nil {
			t.Fatalf("GC removed active index temp before persist release: %v", err)
		}

		unblock()
		select {
		case err := <-putDone:
			if err != nil {
				t.Fatalf("Put: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("Put did not complete after releasing temp hook")
		}
		select {
		case err := <-gcDone:
			if err != nil {
				t.Fatalf("GC: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("GC did not complete after index commit")
		}
		if _, err := os.Stat(tempPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("index temp survived commit: %v", err)
		}
	})

	hash := HashBytes(payload)
	for name, store := range map[string]*FileStore{"writer": writer, "gcStore": gcStore} {
		got, err := store.Get(ctx, Ref{Hash: hash})
		if err != nil || !bytes.Equal(got, payload) {
			t.Fatalf("%s Get after concurrent GC = %q, %v; want payload", name, got, err)
		}
	}
	matches, err := filepath.Glob(filepath.Join(dir, ".index-*"))
	if err != nil {
		t.Fatalf("Glob index temps: %v", err)
	}
	if len(matches) != 0 {
		t.Fatalf("index temp files leaked: %v", matches)
	}
}

// TestMediaIssue907InspectFileKeysRejectsTraversalAndNonCanonicalHashes 复现原缺陷：
// 索引键 aa/../../../secret.bin 在旧实现中会拼出缓存目录之外的路径并被读取；
// 新实现只接受规范 64 位小写 hex，非法/非规范键计入 Errors 并跳过，外部文件不被读取。
func TestMediaIssue907InspectFileKeysRejectsTraversalAndNonCanonicalHashes(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	dir := filepath.Join(root, "cache")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("MkdirAll cache dir: %v", err)
	}
	// 旧 objectPath("aa/../../../secret.bin") 会落到 <dir>/../secret.bin。
	secretPath := filepath.Join(root, "secret.bin")
	secretBytes := []byte("external secret bytes")
	if err := os.WriteFile(secretPath, secretBytes, 0o600); err != nil {
		t.Fatalf("WriteFile external secret: %v", err)
	}

	validData := []byte("valid cached plaintext object")
	validHash := HashBytes(validData)
	validPath := filepath.Join(dir, validHash[:2], validHash[2:4], validHash)
	if err := os.MkdirAll(filepath.Dir(validPath), 0o700); err != nil {
		t.Fatalf("MkdirAll valid shard: %v", err)
	}
	if err := os.WriteFile(validPath, validData, 0o600); err != nil {
		t.Fatalf("WriteFile valid object: %v", err)
	}

	invalidKeys := []string{
		"aa/../../../secret.bin",
		"../../secret.bin",
		strings.ToUpper(validHash),
		"sha256:" + validHash,
		" " + validHash,
		"aa\\..\\..\\secret.bin",
	}
	entries := map[string]Entry{
		validHash: {Ref: Ref{Hash: validHash, Size: int64(len(validData)), MIME: "text/plain"}},
	}
	for _, key := range invalidKeys {
		entries[key] = Entry{Hash: key}
	}
	raw, err := jsonx.MarshalIndent(indexFile{Version: indexVersion, Entries: entries})
	if err != nil {
		t.Fatalf("MarshalIndent index: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, indexFileName), raw, 0o600); err != nil {
		t.Fatalf("WriteFile index: %v", err)
	}

	report, err := InspectFileKeys(ctx, Config{Dir: dir})
	if err != nil {
		t.Fatalf("InspectFileKeys: %v", err)
	}
	if report.Scanned != 1 || report.Plaintext != 1 {
		t.Fatalf("report = %+v, want only valid plaintext object scanned", report)
	}
	if report.Errors != len(invalidKeys) {
		t.Fatalf("report.Errors = %d, want %d (invalid index keys skipped)", report.Errors, len(invalidKeys))
	}
	if report.OldKeyObjects != 0 || report.UnknownKeyObjects != 0 {
		t.Fatalf("invalid index entries affected key report: %+v", report)
	}
	if got, err := os.ReadFile(secretPath); err != nil || !bytes.Equal(got, secretBytes) {
		t.Fatalf("external secret changed: %q, %v", got, err)
	}
}

// TestMediaIssue907ObjectPathRejectsNonCanonicalHashes 验证所有对象路径拼接只接受
// 规范 64 位小写 hex，带前缀/大写/空白/traversal/分隔符的输入返回 ErrInvalidHash。
func TestMediaIssue907ObjectPathRejectsNonCanonicalHashes(t *testing.T) {
	dir := t.TempDir()
	store := &FileStore{cfg: Config{Dir: dir}}
	valid := HashBytes([]byte("issue907 valid object path"))
	path, err := store.objectPath(valid)
	if err != nil {
		t.Fatalf("objectPath(valid): %v", err)
	}
	want := filepath.Join(dir, valid[:2], valid[2:4], valid)
	if path != want {
		t.Fatalf("objectPath(valid) = %q, want %q", path, want)
	}
	rel, err := filepath.Rel(dir, path)
	if err != nil || strings.HasPrefix(rel, "..") || filepath.IsAbs(rel) {
		t.Fatalf("objectPath escaped cache dir: rel=%q err=%v", rel, err)
	}

	invalid := []string{
		"",
		"abc",
		strings.Repeat("a", 63),
		strings.Repeat("a", 65),
		strings.Repeat("g", 64),
		"aa/../../../secret.bin",
		"../../secret.bin",
		"aa\\..\\..\\secret.bin",
		strings.ToUpper(valid),
		"sha256:" + valid,
		" " + valid,
		valid + "\n",
	}
	for _, hash := range invalid {
		got, err := store.objectPath(hash)
		if !errors.Is(err, ErrInvalidHash) || got != "" {
			t.Fatalf("objectPath(%q) = %q, %v; want ErrInvalidHash and empty path", hash, got, err)
		}
	}
}

// TestMediaIssue907ObjectStoreKeyHelpersRejectNonCanonicalHashes 验证对象存储 key
// 解析拒绝大写/前缀/traversal 等非规范 hash，避免从枚举结果构造越界路径。
func TestMediaIssue907ObjectStoreKeyHelpersRejectNonCanonicalHashes(t *testing.T) {
	valid := HashBytes([]byte("issue907 object key"))
	if got := hashFromRecordKey("records/" + valid[:2] + "/" + valid[2:4] + "/" + valid); got != valid {
		t.Fatalf("hashFromRecordKey(valid) = %q, want %q", got, valid)
	}
	if got := hashFromContentKey("objects/" + valid[:2] + "/" + valid[2:4] + "/" + valid); got != valid {
		t.Fatalf("hashFromContentKey(valid) = %q, want %q", got, valid)
	}
	if got := hashFromAccessKey("access/" + valid + ".json"); got != valid {
		t.Fatalf("hashFromAccessKey(valid) = %q, want %q", got, valid)
	}

	upper := strings.ToUpper(valid)
	invalidRecordKeys := []string{
		"records/aa/../../../secret.bin",
		"records/" + upper[:2] + "/" + upper[2:4] + "/" + upper,
		"records/" + valid[:2] + "/" + valid[2:4] + "/sha256:" + valid,
	}
	for _, key := range invalidRecordKeys {
		if got := hashFromRecordKey(key); got != "" {
			t.Fatalf("hashFromRecordKey(%q) = %q, want empty", key, got)
		}
	}
	if got := hashFromAccessKey("access/" + upper + ".json"); got != "" {
		t.Fatalf("hashFromAccessKey(upper) = %q, want empty", got)
	}
	if got := hashFromAccessKey("access/../../secret.json"); got != "" {
		t.Fatalf("hashFromAccessKey(traversal) = %q, want empty", got)
	}
	if got := hashFromContentKey("objects/" + upper[:2] + "/" + upper[2:4] + "/" + upper); got != "" {
		t.Fatalf("hashFromContentKey(upper) = %q, want empty", got)
	}
	if got := hashFromContentKey("objects/aa/../../../secret.bin"); got != "" {
		t.Fatalf("hashFromContentKey(traversal) = %q, want empty", got)
	}
}

// TestMediaIssue907OpenIndexDropsInvalidHashesWithoutTouchingOutside 覆盖恢复路径：
// Open 解析索引时拒绝穿越/非规范键、移除无效条目并重写索引，外部文件保持不变。
func TestMediaIssue907OpenIndexDropsInvalidHashesWithoutTouchingOutside(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	dir := filepath.Join(root, "cache")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	secretPath := filepath.Join(root, "secret.bin")
	if err := os.WriteFile(secretPath, []byte("outside"), 0o600); err != nil {
		t.Fatalf("WriteFile secret: %v", err)
	}
	validData := []byte("valid on open")
	validHash := HashBytes(validData)
	validPath := filepath.Join(dir, validHash[:2], validHash[2:4], validHash)
	if err := os.MkdirAll(filepath.Dir(validPath), 0o700); err != nil {
		t.Fatalf("MkdirAll shard: %v", err)
	}
	if err := os.WriteFile(validPath, validData, 0o600); err != nil {
		t.Fatalf("WriteFile object: %v", err)
	}
	entries := map[string]Entry{
		validHash:                  {Ref: Ref{Hash: validHash, Size: int64(len(validData))}},
		"aa/../../../secret.bin":   {Ref: Ref{Hash: "aa/../../../secret.bin"}},
		strings.ToUpper(validHash): {Ref: Ref{Hash: strings.ToUpper(validHash)}},
	}
	raw, err := jsonx.MarshalIndent(indexFile{Version: indexVersion, Entries: entries})
	if err != nil {
		t.Fatalf("MarshalIndent: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, indexFileName), raw, 0o600); err != nil {
		t.Fatalf("WriteFile index: %v", err)
	}

	store, err := Open(Config{Dir: dir})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	got, err := store.Get(ctx, Ref{Hash: validHash})
	if err != nil || !bytes.Equal(got, validData) {
		t.Fatalf("Get valid object = %q, %v", got, err)
	}
	if store.Stats().Entries != 1 {
		t.Fatalf("entries after Open = %d, want 1", store.Stats().Entries)
	}
	if _, err := os.Stat(secretPath); err != nil {
		t.Fatalf("external file removed/corrupted: %v", err)
	}
	if idx := readPersistedIndex(t, dir); len(idx.Entries) != 1 {
		t.Fatalf("persisted index entries = %+v, want only valid hash", idx.Entries)
	}
}

// TestMediaIssue907DecodeKeyPrecedenceAndUnambiguousFormats 验证 16/24/32 字节
// raw/base64/hex 输入矩阵、显式前缀、hex→base64→raw 确定性优先级与错误不回显密钥。
func TestMediaIssue907DecodeKeyPrecedenceAndUnambiguousFormats(t *testing.T) {
	for _, size := range []int{16, 24, 32} {
		material := make([]byte, size)
		for i := range material {
			// 包含 +/ 等字节以覆盖标准/URL base64 变体。
			material[i] = byte(0xfb - i*3)
		}
		hexText := hex.EncodeToString(material)
		b64Std := base64.StdEncoding.EncodeToString(material)
		b64Raw := base64.RawStdEncoding.EncodeToString(material)
		b64URL := base64.URLEncoding.EncodeToString(material)
		b64RawURL := base64.RawURLEncoding.EncodeToString(material)

		rawLiteral := strings.Repeat("!", size)
		rawAlphabet32 := strings.Repeat("z", size)
		cases := []struct {
			name  string
			input string
			want  []byte
		}{
			{"raw fallback unprefixed", rawLiteral, []byte(rawLiteral)},
			{"raw prefix", "raw:" + rawLiteral, []byte(rawLiteral)},
			{"raw prefix uppercase", "RAW:" + rawAlphabet32, []byte(rawAlphabet32)},
			{"hex prefix", "hex:" + hexText, material},
			{"hex prefix uppercase key/hex", "HEX:" + strings.ToUpper(hexText), material},
			{"base64 std prefix", "base64:" + b64Std, material},
			{"base64 raw prefix", "BASE64:" + b64Raw, material},
			{"base64 url prefix", "base64:" + b64URL, material},
			{"base64 raw url prefix", "base64:" + b64RawURL, material},
			{"unprefixed hex", hexText, material},
		}
		if size == 24 {
			// 24 位 base64 字母表解码为 18 字节非法长度，回退 raw 24。
			cases = append(cases, struct {
				name  string
				input string
				want  []byte
			}{"unprefixed base64 alphabet raw fallback 24", rawAlphabet32, []byte(rawAlphabet32)})
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				first, err := DecodeKey(tc.input)
				if err != nil {
					t.Fatalf("DecodeKey(%d bytes material) error: %v", size, err)
				}
				if !bytes.Equal(first, tc.want) {
					t.Fatalf("DecodeKey = %x (len %d), want %x (len %d)", first, len(first), tc.want, len(tc.want))
				}
				second, err := DecodeKey(tc.input)
				if err != nil || !bytes.Equal(second, first) {
					t.Fatalf("DecodeKey repeated = %x, %v; want deterministic %x", second, err, first)
				}
			})
		}
	}

	t.Run("ambiguous 32-char inputs follow documented precedence", func(t *testing.T) {
		ambiguousHex := strings.Repeat("a", 32)
		wantHex, err := hex.DecodeString(ambiguousHex)
		if err != nil {
			t.Fatalf("DecodeString: %v", err)
		}
		got, err := DecodeKey(ambiguousHex)
		if err != nil || !bytes.Equal(got, wantHex) || len(got) != 16 {
			t.Fatalf("DecodeKey(32 hex chars) = %x (len %d), %v; want 16-byte hex %x", got, len(got), err, wantHex)
		}
		gotRaw, err := DecodeKey("raw:" + ambiguousHex)
		if err != nil || !bytes.Equal(gotRaw, []byte(ambiguousHex)) || len(gotRaw) != 32 {
			t.Fatalf("DecodeKey(raw:32 hex chars) = %q (len %d), %v; want literal 32 bytes", gotRaw, len(gotRaw), err)
		}
		gotB64, err := DecodeKey("base64:" + ambiguousHex)
		wantB64, b64Err := base64.RawStdEncoding.DecodeString(ambiguousHex)
		if b64Err != nil {
			t.Fatalf("RawStdEncoding.DecodeString: %v", b64Err)
		}
		if err != nil || !bytes.Equal(gotB64, wantB64) || len(gotB64) != 24 {
			t.Fatalf("DecodeKey(base64:32 hex chars) = %x (len %d), %v; want 24-byte base64 %x", gotB64, len(gotB64), err, wantB64)
		}

		ambiguousBase64 := strings.Repeat("z", 32)
		got, err = DecodeKey(ambiguousBase64)
		wantPlainB64, b64Err := base64.RawStdEncoding.DecodeString(ambiguousBase64)
		if b64Err != nil {
			t.Fatalf("RawStdEncoding.DecodeString(ambiguous): %v", b64Err)
		}
		if err != nil || !bytes.Equal(got, wantPlainB64) || len(got) != 24 {
			t.Fatalf("DecodeKey(32 base64 chars) = %x (len %d), %v; want 24-byte base64 %x", got, len(got), err, wantPlainB64)
		}
		gotRaw, err = DecodeKey("raw:" + ambiguousBase64)
		if err != nil || !bytes.Equal(gotRaw, []byte(ambiguousBase64)) || len(gotRaw) != 32 {
			t.Fatalf("DecodeKey(raw:32 base64 chars) = %q (len %d), %v; want literal 32 bytes", gotRaw, len(gotRaw), err)
		}
	})

	t.Run("malformed prefixed inputs error without leaking material", func(t *testing.T) {
		bad := []string{
			"raw:" + strings.Repeat("r", 15),
			"raw:" + strings.Repeat("r", 33),
			"hex:" + strings.Repeat("z", 32),
			"base64:" + strings.Repeat("%", 32),
		}
		for _, input := range bad {
			got, err := DecodeKey(input)
			if err == nil || got != nil {
				t.Fatalf("DecodeKey(%q) = %x, %v; want error", input, got, err)
			}
			if strings.Contains(err.Error(), input) || strings.Contains(err.Error(), input[strings.Index(input, ":")+1:]) {
				t.Fatalf("DecodeKey error leaked key material: %v", err)
			}
		}
	})
}

// TestMediaIssue907FetcherParseErrorsRedactURLSecrets 复现原缺陷：url.Parse 错误
// 曾通过 %w 携带完整原始 URL（含 %zz 后的查询串 token 与 userinfo）；新实现只返回
// 固定脱敏分类，不触发 HTTP 请求、不写缓存。
func TestMediaIssue907FetcherParseErrorsRedactURLSecrets(t *testing.T) {
	const secret = "SUPERSECRET907"
	parseErrors := []string{
		"https://example.invalid/%zz?token=" + secret,
		"https://user:" + secret + "@example.invalid:bad-port/path?q=" + secret,
		"http://[::1/?token=" + secret,
		"https://user:" + secret + "@example.invalid/%zz?q=" + secret,
		"https://example.invalid/\x7f?token=" + secret,
	}
	for i, rawURL := range parseErrors {
		t.Run("malformed_"+string(rune('a'+i)), func(t *testing.T) {
			store := newTestStore(t, Config{})
			fetcher := &Fetcher{
				Store: store,
				Client: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
					t.Fatalf("transport called for malformed URL %q", rawURL)
					return nil, nil
				})},
			}
			_, err := fetcher.Fetch(context.Background(), rawURL, Meta{})
			if err == nil {
				t.Fatalf("Fetch(%q) error = nil", rawURL)
			}
			if !errors.Is(err, transport.ErrMediaInvalid) {
				t.Fatalf("Fetch(%q) error = %v, want transport.ErrMediaInvalid", rawURL, err)
			}
			msg := err.Error()
			if !strings.Contains(msg, "media: parse url") {
				t.Fatalf("Fetch parse error = %q, want media: parse url", msg)
			}
			for _, leaked := range []string{rawURL, secret, "example.invalid", "user:", "%zz"} {
				if strings.Contains(msg, leaked) {
					t.Fatalf("parse error leaked %q: %v", leaked, err)
				}
			}
			if stats := store.Stats(); stats.Entries != 0 || stats.Bytes != 0 {
				t.Fatalf("malformed fetch wrote cache entries: %+v", stats)
			}
		})
	}

	t.Run("unsupported scheme redacts userinfo query", func(t *testing.T) {
		store := newTestStore(t, Config{})
		fetcher := &Fetcher{Store: store, Client: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			t.Fatal("transport called for unsupported scheme")
			return nil, nil
		})}}
		rawURL := "ftp://user:" + secret + "@example.invalid/path?token=" + secret
		_, err := fetcher.Fetch(context.Background(), rawURL, Meta{})
		if err == nil || !strings.Contains(err.Error(), "unsupported url scheme") {
			t.Fatalf("Fetch unsupported scheme error = %v", err)
		}
		for _, leaked := range []string{rawURL, secret, "example.invalid", "user:"} {
			if strings.Contains(err.Error(), leaked) {
				t.Fatalf("unsupported scheme error leaked %q: %v", leaked, err)
			}
		}
		if stats := store.Stats(); stats.Entries != 0 {
			t.Fatalf("unsupported scheme wrote cache entries: %+v", stats)
		}
	})
}

// TestMediaIssue907GCStaleTempCleanupIdempotent 覆盖恢复与幂等：崩溃遗留的
// .tmp-*/.index-*/.uploads-* 仍由 GC 清理，合法索引/上传缓存与对象不受影响，
// 重复 GC 不再删除任何内容且不留下临时文件。
func TestMediaIssue907GCStaleTempCleanupIdempotent(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	cache, err := NewCache(Config{Dir: dir, UploadTTL: time.Hour})
	if err != nil {
		t.Fatalf("NewCache: %v", err)
	}
	t.Cleanup(func() { _ = cache.Close() })
	payload := []byte("issue907 keep object")
	ref, err := cache.Store.Put(ctx, payload, Meta{MIME: "text/plain", Name: "keep.txt"})
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	hash := HashBytes([]byte("issue907 keep upload"))
	if err := cache.Uploads.Remember("telegram", "acct", hash, "media-keep"); err != nil {
		t.Fatalf("Remember: %v", err)
	}
	stale := []string{".tmp-stale907", ".index-stale907", ".uploads-stale907"}
	for _, name := range stale {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("stale"), 0o600); err != nil {
			t.Fatalf("WriteFile(%s): %v", name, err)
		}
	}
	now := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	result, err := cache.GC(ctx, now)
	if err != nil {
		t.Fatalf("GC: %v", err)
	}
	if result.Orphans != len(stale) || result.Removed != len(stale) {
		t.Fatalf("GC result = %+v, want %d stale temps removed", result, len(stale))
	}
	for _, name := range stale {
		if _, err := os.Stat(filepath.Join(dir, name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("stale temp %s survived GC: %v", name, err)
		}
	}
	if got, err := cache.Store.Get(ctx, ref); err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("GC removed committed object: %q, %v", got, err)
	}
	if entry, ok := cache.Uploads.Lookup("telegram", "acct", hash); !ok || entry.MediaID != "media-keep" {
		t.Fatalf("GC removed committed upload mapping: %+v, %v", entry, ok)
	}
	second, err := cache.GC(ctx, now)
	if err != nil {
		t.Fatalf("second GC: %v", err)
	}
	if second.Orphans != 0 || second.Removed != 0 || second.UploadRemoved != 0 {
		t.Fatalf("second GC result = %+v, want idempotent no-op", second)
	}
}

// TestMediaIssue907ConcurrentUploadCacheGCAndMutationsRaceClean 覆盖并发行为矩阵：
// 多 goroutine 并发 GC 与 Remember/Invalidate 不产生错误或损坏缓存；配合 -race 验证。
func TestMediaIssue907ConcurrentUploadCacheGCAndMutationsRaceClean(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	fixed := time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)
	cache, err := NewCache(Config{Dir: dir, UploadTTL: time.Hour, Now: func() time.Time { return fixed }})
	if err != nil {
		t.Fatalf("NewCache: %v", err)
	}
	t.Cleanup(func() { _ = cache.Close() })

	const (
		workers = 4
		rounds  = 8
	)
	start := make(chan struct{})
	var wg sync.WaitGroup
	errCh := make(chan error, workers+2)
	for i := range workers {
		wg.Go(func() {
			<-start
			hash := HashBytes([]byte{byte(i), 'g', 'c'})
			for round := range rounds {
				if err := cache.Uploads.Remember("telegram", "acct", hash, "media-"+strings.Repeat("x", round+1)); err != nil {
					errCh <- err
					return
				}
				if err := cache.Uploads.Invalidate("telegram", "acct", hash); err != nil {
					errCh <- err
					return
				}
			}
		})
	}
	wg.Go(func() {
		<-start
		for range rounds {
			if _, err := cache.GC(ctx, fixed); err != nil {
				errCh <- err
				return
			}
		}
	})
	wg.Go(func() {
		<-start
		for range rounds {
			if err := cache.Uploads.Remember("discord", "acct", HashBytes([]byte("stable")), "stable-id"); err != nil {
				errCh <- err
				return
			}
		}
	})
	close(start)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent upload cache operation: %v", err)
	}
	if entry, ok := cache.Uploads.Lookup("discord", "acct", HashBytes([]byte("stable"))); !ok || entry.MediaID != "stable-id" {
		t.Fatalf("stable upload entry = %+v, %v; want stable-id", entry, ok)
	}
	matches, err := filepath.Glob(filepath.Join(dir, ".uploads-*"))
	if err != nil {
		t.Fatalf("Glob upload temps: %v", err)
	}
	if len(matches) != 0 {
		t.Fatalf("upload temp files leaked after concurrent mutations: %v", matches)
	}
}
