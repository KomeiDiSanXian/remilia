package backup

// Regression tests for #922: chunked media payloads must stay below the record
// line limit with bounded per-record memory and verify reassembly/hash, while
// state snapshot/restore must preserve TTL metadata and drop expired records.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/secret/envelope"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

func issue922Pattern(n int) []byte {
	out := make([]byte, n)
	for i := range out {
		out[i] = byte((i*31 + 7) & 0xff)
	}
	return out
}

func issue922ChunkCount(n int) int {
	if n == 0 {
		return 1
	}
	return (n + mediaChunkBytes - 1) / mediaChunkBytes
}

func issue922MaxLineLen(payload []byte) int {
	maxLen := 0
	for line := range bytes.SplitSeq(bytes.TrimSuffix(payload, []byte{'\n'}), []byte{'\n'}) {
		if len(line) > maxLen {
			maxLen = len(line)
		}
	}
	return maxLen
}

func issue922EncodeMediaPayload(t *testing.T, ring *envelope.Keyring, files []MediaFile) []byte {
	t.Helper()
	var payload bytes.Buffer
	if err := EncodeMediaFiles(context.Background(), &payload, MediaScope(""), ring, files); err != nil {
		t.Fatalf("EncodeMediaFiles: %v", err)
	}
	return payload.Bytes()
}

func issue922MediaArchive(t *testing.T, payload []byte, records int, ring *envelope.Keyring) []byte {
	t.Helper()
	comp := validComponent("node/media", "media", KindMedia, "", MediaPayloadFormat, records, payload)
	if ring != nil {
		comp.Encryption = EncryptionMetadata(MediaScope(""), ring)
	}
	man := testManifest(nil, comp)
	var archive bytes.Buffer
	if err := WriteArchive(&archive, man, []ArchiveEntry{{Component: comp, Data: payload}}); err != nil {
		t.Fatalf("WriteArchive media: %v", err)
	}
	return archive.Bytes()
}

func issue922HashHex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func issue922PlainChunkLine(t *testing.T, meta mediaChunkMeta, data []byte) []byte {
	t.Helper()
	raw, err := jsonx.Marshal(mediaChunkLine{
		Schema:      mediaSchemaChunkPlain,
		Path:        meta.Path,
		Mode:        meta.Mode,
		Index:       meta.Index,
		Final:       meta.Final,
		Size:        meta.Size,
		SHA256:      meta.SHA256,
		ChunkSHA256: meta.ChunkSHA256,
		Data:        data,
	})
	if err != nil {
		t.Fatalf("marshal media chunk line: %v", err)
	}
	return append(raw, '\n')
}

// TestBackupIssue922MediaChunkBoundariesAndLegacyCompatibility verifies chunk
// splitting at 0/1/chunk-boundary sizes, bounded record lines (no double base64),
// logical file record counts, and decoding of legacy schema 0/1 media records.
func TestBackupIssue922MediaChunkBoundariesAndLegacyCompatibility(t *testing.T) {
	ring := testKeyring(t, 0x5a)
	sizes := []int{0, 1, mediaChunkBytes - 1, mediaChunkBytes, mediaChunkBytes + 1, 2 * mediaChunkBytes}
	pattern := issue922Pattern(2 * mediaChunkBytes)

	for _, n := range sizes {
		data := pattern[:n]
		files := []MediaFile{{Path: "dir/file.bin", Data: data, Mode: 0o640}}
		plainPayload := issue922EncodeMediaPayload(t, nil, files)
		encPayload := issue922EncodeMediaPayload(t, ring, files)

		wantChunks := issue922ChunkCount(n)
		if got := bytes.Count(plainPayload, []byte{'\n'}); got != wantChunks {
			t.Fatalf("size %d plain line count = %d, want %d", n, got, wantChunks)
		}
		if got := bytes.Count(encPayload, []byte{'\n'}); got != wantChunks {
			t.Fatalf("size %d encrypted line count = %d, want %d", n, got, wantChunks)
		}
		maxLine := 2 << 20
		if got := issue922MaxLineLen(plainPayload); got > maxLine {
			t.Fatalf("size %d plain max line = %d, want <= %d", n, got, maxLine)
		}
		if got := issue922MaxLineLen(encPayload); got > maxLine {
			t.Fatalf("size %d encrypted max line = %d, want <= %d", n, got, maxLine)
		}
		// Encrypted media chunks carry one base64 (outer ciphertext) layer only;
		// double-base64 legacy layout would add ~33% of the whole payload.
		if len(encPayload) > len(plainPayload)+wantChunks*(64<<10) {
			t.Fatalf("size %d encrypted payload %d unexpectedly larger than plaintext %d (double base64?)",
				n, len(encPayload), len(plainPayload))
		}

		for _, tc := range []struct {
			name    string
			payload []byte
			keyring *envelope.Keyring
		}{
			{"plaintext", plainPayload, nil},
			{"encrypted", encPayload, ring},
		} {
			archiveRaw := issue922MediaArchive(t, tc.payload, 1, tc.keyring)
			report, err := VerifyReader(bytes.NewReader(archiveRaw), VerifyOptions{Keyring: tc.keyring, MaxLineBytes: 2 << 20})
			if err != nil {
				t.Fatalf("size %d %s VerifyReader: %v", n, tc.name, err)
			}
			if len(report.Components) != 1 || report.Components[0].Records != 1 {
				t.Fatalf("size %d %s report = %+v, want 1 logical media record", n, tc.name, report)
			}
			decoded, err := DecodeReader(bytes.NewReader(archiveRaw), VerifyOptions{Keyring: tc.keyring, MaxLineBytes: 2 << 20})
			if err != nil {
				t.Fatalf("size %d %s DecodeReader: %v", n, tc.name, err)
			}
			if len(decoded.Components) != 1 || len(decoded.Components[0].MediaFiles) != 1 {
				t.Fatalf("size %d %s decoded = %+v", n, tc.name, decoded)
			}
			got := decoded.Components[0].MediaFiles[0]
			if got.Path != "dir/file.bin" || got.Mode != 0o640 || got.Data == nil || !bytes.Equal(got.Data, data) {
				t.Fatalf("size %d %s round trip = path=%q mode=%o len=%d", n, tc.name, got.Path, got.Mode, len(got.Data))
			}
		}
	}

	// Legacy plaintext schema 0 and encrypted schema 1 media records remain readable.
	legacyPlain, err := jsonx.Marshal(mediaLine{Schema: 0, Path: "legacy/plain.bin", Data: []byte("legacy-plain"), Mode: 0o640})
	if err != nil {
		t.Fatal(err)
	}
	legacyPlainPayload := append(legacyPlain, '\n')
	legacyArchive := issue922MediaArchive(t, legacyPlainPayload, 1, nil)
	decoded, err := DecodeReader(bytes.NewReader(legacyArchive), VerifyOptions{})
	if err != nil || len(decoded.Components) != 1 || len(decoded.Components[0].MediaFiles) != 1 {
		t.Fatalf("legacy plaintext media decode = %+v / %v", decoded, err)
	}
	if got := decoded.Components[0].MediaFiles[0]; got.Path != "legacy/plain.bin" || string(got.Data) != "legacy-plain" || got.Mode != 0o640 {
		t.Fatalf("legacy plaintext media = %+v", got)
	}

	scope := MediaScope("")
	coreRaw, err := jsonx.Marshal(mediaCore{Path: "legacy/sealed.bin", Data: []byte("legacy-sealed"), Mode: 0o644})
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := ring.Seal(scope, coreRaw)
	if err != nil {
		t.Fatal(err)
	}
	legacySealedLine, err := jsonx.Marshal(sealedLine{Schema: 1, Sealed: base64.StdEncoding.EncodeToString(sealed)})
	if err != nil {
		t.Fatal(err)
	}
	legacySealedArchive := issue922MediaArchive(t, append(legacySealedLine, '\n'), 1, ring)
	decoded, err = DecodeReader(bytes.NewReader(legacySealedArchive), VerifyOptions{Keyring: ring})
	if err != nil || len(decoded.Components) != 1 || len(decoded.Components[0].MediaFiles) != 1 {
		t.Fatalf("legacy encrypted media decode = %+v / %v", decoded, err)
	}
	if got := decoded.Components[0].MediaFiles[0]; got.Path != "legacy/sealed.bin" || string(got.Data) != "legacy-sealed" || got.Mode != 0o644 {
		t.Fatalf("legacy encrypted media = %+v", got)
	}
}

// TestBackupIssue922LargeMedia48MiBPlaintextAndEncryptedRoundTrip is the #922
// reproduction regression: a 48 MiB media file previously produced >64 MiB
// base64 records (and ~16/9x encrypted records), failing Verify/Decode with
// ErrRecordTooLarge.
func TestBackupIssue922LargeMedia48MiBPlaintextAndEncryptedRoundTrip(t *testing.T) {
	ctx := context.Background()
	const rawSize = 48 << 20
	mediaDir := t.TempDir()
	srcPath := filepath.Join(mediaDir, "ab", "cd", "hash")
	if err := os.MkdirAll(filepath.Dir(srcPath), 0o700); err != nil {
		t.Fatal(err)
	}
	pattern := issue922Pattern(1 << 20)
	expectedHash := sha256.New()
	f, err := os.OpenFile(srcPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o640)
	if err != nil {
		t.Fatal(err)
	}
	for range rawSize / len(pattern) {
		if _, err := f.Write(pattern); err != nil {
			_ = f.Close()
			t.Fatal(err)
		}
		_, _ = expectedHash.Write(pattern)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	wantHash := hex.EncodeToString(expectedHash.Sum(nil))

	sources, err := CollectMediaSources(mediaDir)
	if err != nil {
		t.Fatalf("CollectMediaSources: %v", err)
	}
	if len(sources) != 1 || sources[0].Path != "ab/cd/hash" || sources[0].Size != rawSize {
		t.Fatalf("sources = %+v", sources)
	}

	ring := testKeyring(t, 0x66)
	var plainArchiveSize int64
	for _, tc := range []struct {
		name string
		ring *envelope.Keyring
	}{
		{"plaintext", nil},
		{"encrypted", ring},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			archivePath := filepath.Join(dir, "backup.rbk")
			scope := MediaScope("")
			comp := Component{
				ID:      "node/media",
				Name:    "media",
				Kind:    KindMedia,
				Format:  MediaPayloadFormat,
				Records: len(sources),
			}
			if tc.ring != nil {
				comp.Encryption = EncryptionMetadata(scope, tc.ring)
			}
			man := testManifest(nil, comp)
			if err := WriteFileAtomic(archivePath, man, []ArchiveEntry{{
				Component: comp,
				Encode: func(w io.Writer) error {
					return EncodeMediaSources(ctx, w, scope, tc.ring, mediaDir, sources)
				},
			}}); err != nil {
				t.Fatalf("WriteFileAtomic: %v", err)
			}
			info, err := os.Stat(archivePath)
			if err != nil {
				t.Fatal(err)
			}
			// 48 MiB raw -> ~64 MiB single-base64; double-base64 would be ~85 MiB.
			if info.Size() > rawSize*3/2 {
				t.Fatalf("archive size = %d, want <= %d (double base64?)", info.Size(), rawSize*3/2)
			}
			if tc.ring == nil {
				plainArchiveSize = info.Size()
			} else if plainArchiveSize > 0 && info.Size() > plainArchiveSize+(1<<20) {
				t.Fatalf("encrypted archive size = %d, plaintext = %d (double base64?)", info.Size(), plainArchiveSize)
			}
			opts := VerifyOptions{Keyring: tc.ring, MaxLineBytes: 2 << 20}
			report, err := VerifyFile(archivePath, opts)
			if err != nil {
				t.Fatalf("VerifyFile: %v", err)
			}
			if len(report.Components) != 1 || report.Components[0].Records != 1 || report.Encrypted != (tc.ring != nil) {
				t.Fatalf("VerifyFile report = %+v", report)
			}
			decoded, err := DecodeFile(archivePath, opts)
			if err != nil {
				t.Fatalf("DecodeFile: %v", err)
			}
			if len(decoded.Components) != 1 || len(decoded.Components[0].MediaFiles) != 1 {
				t.Fatalf("decoded components = %d", len(decoded.Components))
			}
			file := decoded.Components[0].MediaFiles[0]
			if file.Path != "ab/cd/hash" || len(file.Data) != rawSize || issue922HashHex(file.Data) != wantHash {
				t.Fatalf("decoded media path=%q size=%d hash=%s want=%s", file.Path, len(file.Data), issue922HashHex(file.Data), wantHash)
			}
			target := filepath.Join(dir, "media")
			if err := RestoreMediaDir(target, decoded.Components[0].MediaFiles, false); err != nil {
				t.Fatalf("RestoreMediaDir: %v", err)
			}
			restored, err := os.Open(filepath.Join(target, "ab", "cd", "hash"))
			if err != nil {
				t.Fatalf("open restored media: %v", err)
			}
			h := sha256.New()
			n, copyErr := io.Copy(h, restored)
			closeErr := restored.Close()
			if err := errors.Join(copyErr, closeErr); err != nil {
				t.Fatalf("hash restored media: %v", err)
			}
			if n != rawSize || hex.EncodeToString(h.Sum(nil)) != wantHash {
				t.Fatalf("restored media size=%d hash=%s want=%s", n, hex.EncodeToString(h.Sum(nil)), wantHash)
			}
		})
	}
}

// TestBackupIssue922MediaChunkErrorsAndCancellation verifies typed errors for
// malformed/truncated chunk sequences, chunk/whole-file hash checks, line limits
// and canceled encoding.
func TestBackupIssue922MediaChunkErrorsAndCancellation(t *testing.T) {
	ring := testKeyring(t, 0x44)

	t.Run("missing-final-chunk", func(t *testing.T) {
		data := []byte("chunk-0")
		payload := issue922PlainChunkLine(t, mediaChunkMeta{
			Path: "a.bin", Mode: 0o600, Index: 0, Final: false, ChunkSHA256: issue922HashHex(data),
		}, data)
		archiveRaw := issue922MediaArchive(t, payload, 1, nil)
		if _, err := VerifyReader(bytes.NewReader(archiveRaw), VerifyOptions{}); !errors.Is(err, ErrTruncated) {
			t.Fatalf("missing final chunk error = %v, want ErrTruncated", err)
		}
	})

	t.Run("chunk-index-gap", func(t *testing.T) {
		data0 := []byte("a")
		data2 := []byte("c")
		payload := append(issue922PlainChunkLine(t, mediaChunkMeta{
			Path: "a.bin", Mode: 0o600, Index: 0, ChunkSHA256: issue922HashHex(data0),
		}, data0), issue922PlainChunkLine(t, mediaChunkMeta{
			Path: "a.bin", Mode: 0o600, Index: 2, Final: true, Size: 1, SHA256: issue922HashHex(data2), ChunkSHA256: issue922HashHex(data2),
		}, data2)...)
		archiveRaw := issue922MediaArchive(t, payload, 1, nil)
		if _, err := VerifyReader(bytes.NewReader(archiveRaw), VerifyOptions{}); !errors.Is(err, ErrCorrupt) {
			t.Fatalf("chunk index gap error = %v, want ErrCorrupt", err)
		}
	})

	t.Run("chunk-checksum-mismatch", func(t *testing.T) {
		data := []byte("abc")
		payload := issue922PlainChunkLine(t, mediaChunkMeta{
			Path: "a.bin", Mode: 0o600, Index: 0, Final: true, Size: 3,
			SHA256: issue922HashHex(data), ChunkSHA256: issue922HashHex([]byte("other")),
		}, data)
		archiveRaw := issue922MediaArchive(t, payload, 1, nil)
		if _, err := VerifyReader(bytes.NewReader(archiveRaw), VerifyOptions{}); !errors.Is(err, ErrChecksumMismatch) {
			t.Fatalf("chunk checksum error = %v, want ErrChecksumMismatch", err)
		}
	})

	t.Run("whole-file-checksum-mismatch", func(t *testing.T) {
		data := []byte("abc")
		payload := issue922PlainChunkLine(t, mediaChunkMeta{
			Path: "a.bin", Mode: 0o600, Index: 0, Final: true, Size: 3,
			SHA256: issue922HashHex([]byte("other")), ChunkSHA256: issue922HashHex(data),
		}, data)
		archiveRaw := issue922MediaArchive(t, payload, 1, nil)
		if _, err := VerifyReader(bytes.NewReader(archiveRaw), VerifyOptions{}); !errors.Is(err, ErrChecksumMismatch) {
			t.Fatalf("whole-file checksum error = %v, want ErrChecksumMismatch", err)
		}
	})

	t.Run("size-mismatch", func(t *testing.T) {
		data := []byte("abc")
		payload := issue922PlainChunkLine(t, mediaChunkMeta{
			Path: "a.bin", Mode: 0o600, Index: 0, Final: true, Size: 4,
			SHA256: issue922HashHex(data), ChunkSHA256: issue922HashHex(data),
		}, data)
		archiveRaw := issue922MediaArchive(t, payload, 1, nil)
		if _, err := VerifyReader(bytes.NewReader(archiveRaw), VerifyOptions{}); !errors.Is(err, ErrCorrupt) {
			t.Fatalf("size mismatch error = %v, want ErrCorrupt", err)
		}
	})

	t.Run("non-final-empty-chunk", func(t *testing.T) {
		payload := issue922PlainChunkLine(t, mediaChunkMeta{
			Path: "a.bin", Mode: 0o600, Index: 0, ChunkSHA256: issue922HashHex(nil),
		}, nil)
		archiveRaw := issue922MediaArchive(t, payload, 1, nil)
		if _, err := VerifyReader(bytes.NewReader(archiveRaw), VerifyOptions{}); !errors.Is(err, ErrCorrupt) {
			t.Fatalf("empty non-final chunk error = %v, want ErrCorrupt", err)
		}
	})

	t.Run("duplicate-media-path-across-legacy-and-chunks", func(t *testing.T) {
		legacy, err := jsonx.Marshal(mediaLine{Schema: 0, Path: "a.bin", Data: []byte("x"), Mode: 0o600})
		if err != nil {
			t.Fatal(err)
		}
		data := []byte("y")
		payload := append(append(legacy, '\n'), issue922PlainChunkLine(t, mediaChunkMeta{
			Path: "a.bin", Mode: 0o600, Index: 0, Final: true, Size: 1,
			SHA256: issue922HashHex(data), ChunkSHA256: issue922HashHex(data),
		}, data)...)
		archiveRaw := issue922MediaArchive(t, payload, 2, nil)
		if _, err := VerifyReader(bytes.NewReader(archiveRaw), VerifyOptions{}); !errors.Is(err, ErrCorrupt) {
			t.Fatalf("duplicate media path error = %v, want ErrCorrupt", err)
		}
	})

	t.Run("malformed-encrypted-chunk-frame", func(t *testing.T) {
		scope := MediaScope("")
		sealed, err := ring.Seal(scope, []byte("not-a-frame"))
		if err != nil {
			t.Fatal(err)
		}
		raw, err := jsonx.Marshal(sealedLine{Schema: mediaSchemaChunkSealed, Sealed: base64.StdEncoding.EncodeToString(sealed)})
		if err != nil {
			t.Fatal(err)
		}
		archiveRaw := issue922MediaArchive(t, append(raw, '\n'), 1, ring)
		if _, err := VerifyReader(bytes.NewReader(archiveRaw), VerifyOptions{Keyring: ring}); !errors.Is(err, ErrCorrupt) {
			t.Fatalf("malformed encrypted chunk frame error = %v, want ErrCorrupt", err)
		}
	})

	t.Run("chunk-line-limit", func(t *testing.T) {
		data := issue922Pattern(4096)
		payload := issue922PlainChunkLine(t, mediaChunkMeta{
			Path: "a.bin", Mode: 0o600, Index: 0, Final: true, Size: int64(len(data)),
			SHA256: issue922HashHex(data), ChunkSHA256: issue922HashHex(data),
		}, data)
		archiveRaw := issue922MediaArchive(t, payload, 1, nil)
		if _, err := VerifyReader(bytes.NewReader(archiveRaw), VerifyOptions{MaxLineBytes: 128}); !errors.Is(err, ErrRecordTooLarge) {
			t.Fatalf("over-limit chunk error = %v, want ErrRecordTooLarge", err)
		}
	})

	t.Run("canceled-media-encode-cleans-target", func(t *testing.T) {
		canceled, cancel := context.WithCancel(context.Background())
		cancel()
		if err := EncodeMediaFiles(canceled, io.Discard, MediaScope(""), nil, []MediaFile{{Path: "a.bin", Data: []byte("x")}}); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled EncodeMediaFiles = %v, want context.Canceled", err)
		}
		dir := t.TempDir()
		path := filepath.Join(dir, "canceled.rbk")
		comp := Component{ID: "node/media", Name: "media", Kind: KindMedia, Format: MediaPayloadFormat, Records: 1}
		err := WriteFileAtomic(path, testManifest(nil, comp), []ArchiveEntry{{
			Component: comp,
			Encode: func(w io.Writer) error {
				return EncodeMediaFiles(canceled, w, MediaScope(""), nil, []MediaFile{{Path: "a.bin", Data: []byte("x")}})
			},
		}})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled WriteFileAtomic = %v, want context.Canceled", err)
		}
		if _, statErr := os.Stat(path); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("canceled media archive was created: %v", statErr)
		}
		entries, err := os.ReadDir(dir)
		if err != nil || len(entries) != 0 {
			t.Fatalf("canceled media archive leaked files: %v / %v", entries, err)
		}
	})
}

// TestBackupIssue922MediaSourcesStreaming verifies the file-backed streaming
// collector/encoder produces the same bounded payload and handles empty files
// and error inputs without loading whole files.
func TestBackupIssue922MediaSourcesStreaming(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "dir"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "dir", "empty"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "b.bin"), []byte("streamed-bytes"), 0o640); err != nil {
		t.Fatal(err)
	}
	sources, err := CollectMediaSources(root)
	if err != nil {
		t.Fatalf("CollectMediaSources: %v", err)
	}
	if len(sources) != 2 || sources[0].Path != "b.bin" || sources[1].Path != "dir/empty" ||
		sources[1].Size != 0 || sources[0].Size != int64(len("streamed-bytes")) {
		t.Fatalf("sources = %+v", sources)
	}
	var streamed bytes.Buffer
	if err := EncodeMediaSources(ctx, &streamed, MediaScope(""), nil, root, sources); err != nil {
		t.Fatalf("EncodeMediaSources: %v", err)
	}
	modeByPath := map[string]uint32{}
	for _, src := range sources {
		modeByPath[src.Path] = normalizeMediaMode(src.Mode)
	}
	direct := issue922EncodeMediaPayload(t, nil, []MediaFile{
		{Path: "b.bin", Data: []byte("streamed-bytes"), Mode: modeByPath["b.bin"]},
		{Path: "dir/empty", Data: []byte{}, Mode: modeByPath["dir/empty"]},
	})
	if !bytes.Equal(streamed.Bytes(), direct) {
		t.Fatal("EncodeMediaSources output differs from EncodeMediaFiles for same files")
	}
	archiveRaw := issue922MediaArchive(t, streamed.Bytes(), len(sources), nil)
	decoded, err := DecodeReader(bytes.NewReader(archiveRaw), VerifyOptions{})
	if err != nil {
		t.Fatalf("DecodeReader: %v", err)
	}
	if len(decoded.Components) != 1 || len(decoded.Components[0].MediaFiles) != 2 {
		t.Fatalf("decoded = %+v", decoded)
	}
	gotByPath := map[string]MediaFile{}
	for _, file := range decoded.Components[0].MediaFiles {
		gotByPath[file.Path] = file
	}
	if got := gotByPath["b.bin"]; string(got.Data) != "streamed-bytes" || got.Mode != modeByPath["b.bin"] {
		t.Fatalf("streamed b.bin = %+v", got)
	}
	if got := gotByPath["dir/empty"]; got.Data == nil || len(got.Data) != 0 || got.Mode != modeByPath["dir/empty"] {
		t.Fatalf("streamed empty file = %+v", got)
	}

	if err := EncodeMediaSources(ctx, io.Discard, MediaScope(""), nil, root, []MediaSource{{Path: "b.bin"}, {Path: "b.bin"}}); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("duplicate source error = %v, want ErrCorrupt", err)
	}
	if err := EncodeMediaSources(ctx, io.Discard, MediaScope(""), nil, root, []MediaSource{{Path: "../escape"}}); !errors.Is(err, ErrUnsafePath) {
		t.Fatalf("unsafe source path error = %v, want ErrUnsafePath", err)
	}
	if err := EncodeMediaSources(ctx, io.Discard, MediaScope(""), nil, root, []MediaSource{{Path: "missing.bin"}}); err == nil {
		t.Fatal("missing media source accepted")
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := EncodeMediaSources(canceled, io.Discard, MediaScope(""), nil, root, sources); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled EncodeMediaSources = %v, want context.Canceled", err)
	}
}

// TestBackupIssue922StateSnapshotPreservesTTLAndDropsExpired verifies exporter
// TTL preservation, expired record omission, archive ExpiresAt round-trip and
// restore preserving remaining TTL.
func TestBackupIssue922StateSnapshotPreservesTTLAndDropsExpired(t *testing.T) {
	ctx := context.Background()
	account := testAccount
	ns := account + "/fsm"
	base := time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC)
	now := base
	src := state.NewMemoryWithClock(func() time.Time { return now })

	permanentValue := []byte(`{"schema_version":1,"value":"permanent"}`)
	ttlValue := []byte(`{"schema_version":1,"value":"ttl"}`)
	if err := src.Put(ctx, ns, "permanent", permanentValue); err != nil {
		t.Fatal(err)
	}
	if err := src.Put(ctx, ns, "ttl", ttlValue, state.WithTTL(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := src.Put(ctx, ns, "expired", []byte(`{"schema_version":1,"value":"dead"}`), state.WithTTL(time.Minute)); err != nil {
		t.Fatal(err)
	}
	// Advance the store clock past the short TTL; expired records must not be snapshotted.
	now = base.Add(30 * time.Minute)

	records, err := SnapshotState(ctx, src, []string{ns, ns})
	if err != nil {
		t.Fatalf("SnapshotState: %v", err)
	}
	if len(records) != 2 {
		t.Fatalf("SnapshotState records = %+v, want 2 live records (deduped namespace)", records)
	}
	byKey := map[string]StateRecord{}
	for _, rec := range records {
		byKey[rec.Key] = rec
	}
	if _, exists := byKey["expired"]; exists {
		t.Fatalf("expired record was snapshotted: %+v", byKey["expired"])
	}
	if rec := byKey["permanent"]; rec.ExpiresAt != nil || !bytes.Equal(rec.Value, permanentValue) {
		t.Fatalf("permanent record = %+v", rec)
	}
	wantExpiry := base.Add(time.Hour)
	if rec := byKey["ttl"]; rec.ExpiresAt == nil || !rec.ExpiresAt.Equal(wantExpiry) || !bytes.Equal(rec.Value, ttlValue) {
		t.Fatalf("ttl record = %+v, want ExpiresAt %v", rec, wantExpiry)
	}

	// Archive ExpiresAt metadata round-trips through state-jsonl/v1.
	var payload bytes.Buffer
	if err := EncodeStateRecords(ctx, &payload, AccountScope(account), nil, records); err != nil {
		t.Fatalf("EncodeStateRecords: %v", err)
	}
	comp := validComponent(account+"/fsm", "fsm", KindState, account, StatePayloadFormat, len(records), payload.Bytes())
	var archiveRaw bytes.Buffer
	if err := WriteArchive(&archiveRaw, testManifest([]string{account}, comp), []ArchiveEntry{{Component: comp, Data: payload.Bytes()}}); err != nil {
		t.Fatalf("WriteArchive: %v", err)
	}
	decoded, err := DecodeReader(bytes.NewReader(archiveRaw.Bytes()), VerifyOptions{})
	if err != nil || len(decoded.Components) != 1 || len(decoded.Components[0].StateRecords) != 2 {
		t.Fatalf("DecodeReader = %+v / %v", decoded, err)
	}
	decodedByKey := map[string]StateRecord{}
	for _, rec := range decoded.Components[0].StateRecords {
		decodedByKey[rec.Key] = rec
	}
	if rec := decodedByKey["ttl"]; rec.ExpiresAt == nil || !rec.ExpiresAt.Equal(wantExpiry) {
		t.Fatalf("decoded ttl = %+v, want ExpiresAt %v", rec, wantExpiry)
	}
	if _, exists := decodedByKey["expired"]; exists {
		t.Fatalf("decoded archive resurrected expired record: %+v", decodedByKey["expired"])
	}

	dst := state.NewMemory()
	if err := RestoreState(ctx, dst, decoded.Components[0].StateRecords); err != nil {
		t.Fatalf("RestoreState: %v", err)
	}
	for key, want := range map[string][]byte{"permanent": permanentValue, "ttl": ttlValue} {
		got, err := dst.Get(ctx, ns, key)
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("restored Get(%s) = (%q, %v), want %q", key, got, err, want)
		}
	}
	entries, err := dst.ExportNamespace(ctx, ns)
	if err != nil {
		t.Fatalf("target ExportNamespace: %v", err)
	}
	restoredTTL := false
	for _, entry := range entries {
		switch entry.Key {
		case "ttl":
			if entry.ExpiresAt == nil || !entry.ExpiresAt.After(time.Now().Add(24*time.Hour)) {
				t.Fatalf("restored ttl lost ExpiresAt claim: %+v", entry)
			}
			restoredTTL = true
		case "permanent":
			if entry.ExpiresAt != nil {
				t.Fatalf("restored permanent unexpectedly has TTL: %+v", entry)
			}
		}
	}
	if !restoredTTL {
		t.Fatalf("restored ttl missing from entries: %+v", entries)
	}
	// Repeated restore of the same archive remains stable.
	if err := RestoreState(ctx, dst, decoded.Components[0].StateRecords); err != nil {
		t.Fatalf("idempotent RestoreState: %v", err)
	}
	if got, err := dst.Get(ctx, ns, "ttl"); err != nil || !bytes.Equal(got, ttlValue) {
		t.Fatalf("idempotent Get(ttl) = (%q, %v)", got, err)
	}
}

// TestBackupIssue922RestoreStateRemainingTTLSkipsExpired verifies expired/past/
// exact-now records are not restored (and stale target keys are removed), while
// future records restore with a bounded remaining TTL.
func TestBackupIssue922RestoreStateRemainingTTLSkipsExpired(t *testing.T) {
	ctx := context.Background()
	ns := testAccount + "/fsm"
	dst := state.NewMemory()
	if err := dst.Put(ctx, ns, "stale", []byte(`{"schema_version":1,"value":"old"}`)); err != nil {
		t.Fatal(err)
	}
	captured := time.Now().UTC()
	past := captured.Add(-time.Hour)
	exact := captured
	future := captured.Add(time.Hour)
	futureValue := []byte(`{"schema_version":1,"value":"future"}`)
	records := []StateRecord{
		{Namespace: ns, Key: "future", Value: futureValue, ExpiresAt: &future},
		{Namespace: ns, Key: "stale", Value: []byte(`{"schema_version":1,"value":"dead"}`), ExpiresAt: &past},
		{Namespace: ns, Key: "exact", Value: []byte(`{"schema_version":1,"value":"now"}`), ExpiresAt: &exact},
		{Namespace: ns, Key: "permanent", Value: []byte(`{"schema_version":1,"value":"perm"}`)},
	}
	if err := RestoreState(ctx, dst, records); err != nil {
		t.Fatalf("RestoreState: %v", err)
	}
	for _, key := range []string{"stale", "exact"} {
		if got, err := dst.Get(ctx, ns, key); !errors.Is(err, state.ErrNotFound) {
			t.Fatalf("expired key %q = (%q, %v), want ErrNotFound", key, got, err)
		}
	}
	if got, err := dst.Get(ctx, ns, "future"); err != nil || !bytes.Equal(got, futureValue) {
		t.Fatalf("future key = (%q, %v)", got, err)
	}
	if got, err := dst.Get(ctx, ns, "permanent"); err != nil || string(got) != `{"schema_version":1,"value":"perm"}` {
		t.Fatalf("permanent key = (%q, %v)", got, err)
	}
	entries, err := dst.ExportNamespace(ctx, ns)
	if err != nil {
		t.Fatalf("ExportNamespace: %v", err)
	}
	for _, entry := range entries {
		switch entry.Key {
		case "future":
			now := time.Now().UTC()
			if entry.ExpiresAt == nil || !entry.ExpiresAt.After(now.Add(30*time.Minute)) || !entry.ExpiresAt.Before(now.Add(2*time.Hour)) {
				t.Fatalf("future remaining TTL = %+v, want within 30m..2h from now", entry.ExpiresAt)
			}
		case "permanent":
			if entry.ExpiresAt != nil {
				t.Fatalf("permanent entry has TTL: %+v", entry)
			}
		}
	}
	// Error paths: unsupported store, nil store, canceled context.
	var minimal issue922MinimalStore
	if _, err := SnapshotState(ctx, &minimal, []string{ns}); !errors.Is(err, state.ErrUnsupportedOperation) {
		t.Fatalf("SnapshotState minimal store = %v, want ErrUnsupportedOperation", err)
	}
	if _, err := SnapshotState(ctx, nil, []string{ns}); err == nil {
		t.Fatal("SnapshotState nil store accepted")
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := SnapshotState(canceled, dst, []string{ns}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled SnapshotState = %v, want context.Canceled", err)
	}
	if err := RestoreState(canceled, dst, []StateRecord{{Namespace: ns, Key: "x", Value: []byte("x")}}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled RestoreState = %v, want context.Canceled", err)
	}
}

type issue922MinimalStore struct{}

func (m *issue922MinimalStore) Get(context.Context, string, string) ([]byte, error) {
	return nil, state.ErrNotFound
}
func (m *issue922MinimalStore) Put(context.Context, string, string, []byte, ...state.Opt) error {
	return nil
}
func (m *issue922MinimalStore) CAS(context.Context, string, string, []byte, []byte) (bool, error) {
	return false, nil
}
func (m *issue922MinimalStore) Delete(context.Context, string, string) error { return nil }
func (m *issue922MinimalStore) List(context.Context, string, string, int) ([]state.KV, error) {
	return nil, nil
}

// TestBackupIssue922ReencryptChunkedMediaPreservesTTL verifies reencrypt works
// on multi-chunk media and TTL state without record-count drift or TTL loss.
func TestBackupIssue922ReencryptChunkedMediaPreservesTTL(t *testing.T) {
	ctx := context.Background()
	oldRing := testKeyring(t, 0x71)
	newRing, err := envelope.NewKeyring("k2",
		envelope.Key{ID: "k1", Material: bytes.Repeat([]byte{0x71}, 32)},
		envelope.Key{ID: "k2", Material: bytes.Repeat([]byte{0x72}, 32)},
	)
	if err != nil {
		t.Fatal(err)
	}
	mediaData := issue922Pattern(mediaChunkBytes + 123)
	expiry := time.Date(2099, 2, 3, 4, 5, 6, 0, time.UTC)
	records := []StateRecord{{
		Namespace: testAccount + "/fsm",
		Key:       "ttl",
		Value:     []byte(`{"schema_version":1,"value":"v"}`),
		ExpiresAt: &expiry,
	}}
	compState := Component{
		ID: testAccount + "/fsm", Name: "fsm", Kind: KindState, Account: testAccount,
		Format: StatePayloadFormat, Records: len(records),
		Encryption: EncryptionMetadata(AccountScope(testAccount), oldRing),
	}
	compMedia := Component{
		ID: "node/media", Name: "media", Kind: KindMedia,
		Format: MediaPayloadFormat, Records: 1,
		Encryption: EncryptionMetadata(MediaScope(""), oldRing),
	}
	path := filepath.Join(t.TempDir(), "backup.rbk")
	man := testManifest([]string{testAccount}, compState, compMedia)
	if err := WriteFileAtomic(path, man, []ArchiveEntry{
		{
			Component: compMedia,
			Encode: func(w io.Writer) error {
				return EncodeMediaFiles(ctx, w, MediaScope(""), oldRing, []MediaFile{{Path: "ab/cd/hash", Data: mediaData, Mode: 0o640}})
			},
		},
		{
			Component: compState,
			Encode: func(w io.Writer) error {
				return EncodeStateRecords(ctx, w, AccountScope(testAccount), oldRing, records)
			},
		},
	}); err != nil {
		t.Fatalf("WriteFileAtomic: %v", err)
	}
	report, err := ReencryptFile(ctx, path, newRing, ReencryptOptions{AllowLegacy: true})
	if err != nil {
		t.Fatalf("ReencryptFile: %v", err)
	}
	if report.Scanned != 2 || report.Migrated != 2 || report.Verified != 2 {
		t.Fatalf("reencrypt report = %+v, want scanned=2 migrated=2 verified=2", report)
	}
	decoded, err := DecodeFile(path, VerifyOptions{Keyring: newRing.ActiveOnly(), RejectPlaintext: true})
	if err != nil {
		t.Fatalf("DecodeFile active only: %v", err)
	}
	if len(decoded.Components) != 2 {
		t.Fatalf("components = %d", len(decoded.Components))
	}
	var gotMedia, gotState bool
	for _, dc := range decoded.Components {
		switch dc.Component.Kind {
		case KindMedia:
			gotMedia = true
			if dc.Component.Records != 1 || len(dc.MediaFiles) != 1 || !bytes.Equal(dc.MediaFiles[0].Data, mediaData) {
				t.Fatalf("reencrypted media component = %+v files=%d", dc.Component, len(dc.MediaFiles))
			}
		case KindState:
			gotState = true
			if len(dc.StateRecords) != 1 || dc.StateRecords[0].ExpiresAt == nil || !dc.StateRecords[0].ExpiresAt.Equal(expiry) {
				t.Fatalf("reencrypted state records = %+v", dc.StateRecords)
			}
		}
	}
	if !gotMedia || !gotState {
		t.Fatalf("missing reencrypted components: media=%t state=%t", gotMedia, gotState)
	}
	again, err := ReencryptFile(ctx, path, newRing, ReencryptOptions{AllowLegacy: true})
	if err != nil || again.Migrated != 0 || again.AlreadyActive != 2 || again.Verified != 2 {
		t.Fatalf("idempotent reencrypt = (%+v, %v)", again, err)
	}
}
