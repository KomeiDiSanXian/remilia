package pkgmgr

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestExtractZipValidManifestAndLimits(t *testing.T) {
	dir := t.TempDir()
	wasmBytes := minimalWasm("zip")
	manifestBytes := []byte(`{"name":"zip"}`)
	archive := writeZipArchive(t, map[string][]byte{
		"pkg/plugin.wasm":   wasmBytes,
		"pkg/manifest.json": manifestBytes,
		"pkg/README.md":     []byte("ignored"),
	})
	archivePath := filepath.Join(dir, "pkg.zip")
	writeTestFile(t, archivePath, archive)
	dest := filepath.Join(dir, "out.wasm")
	res, err := extractArtifact(archivePath, artifactZip, dest, extractLimits{MaxTotalBytes: 1 << 20, MaxFiles: 8, MaxManifest: 1024})
	if err != nil {
		t.Fatalf("extractArtifact: %v", err)
	}
	if res.WasmSHA256 != hashString(wasmBytes) || res.WasmSize != int64(len(wasmBytes)) {
		t.Fatalf("result = %+v", res)
	}
	assertBytesEqual(t, "manifest", res.ManifestBytes, manifestBytes)
	assertBytesEqual(t, "dest", readTestFile(t, dest), wasmBytes)
}

func TestExtractZipRejectsUnsafeEntriesAndLimits(t *testing.T) {
	wasmBytes := minimalWasm("zip-unsafe")
	validArchive := func(t *testing.T, files map[string][]byte) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), "pkg.zip")
		writeTestFile(t, path, writeZipArchive(t, files))
		return path
	}
	symlinkZip := func(t *testing.T) string {
		t.Helper()
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		hdr := &zip.FileHeader{Name: "plugin.wasm"}
		hdr.SetMode(os.ModeSymlink | 0o777)
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			t.Fatalf("CreateHeader: %v", err)
		}
		_, _ = w.Write([]byte("target"))
		if err := zw.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		path := filepath.Join(t.TempDir(), "symlink.zip")
		writeTestFile(t, path, buf.Bytes())
		return path
	}
	cases := []struct {
		name    string
		archive string
		limits  extractLimits
		want    string
	}{
		{
			name:    "traversal",
			archive: validArchive(t, map[string][]byte{"../evil.wasm": wasmBytes}),
			limits:  extractLimits{MaxTotalBytes: 1 << 20, MaxFiles: 8, MaxManifest: 1024},
			want:    "unsafe archive entry",
		},
		{
			name:    "absolute",
			archive: validArchive(t, map[string][]byte{"/abs/plugin.wasm": wasmBytes}),
			limits:  extractLimits{MaxTotalBytes: 1 << 20, MaxFiles: 8, MaxManifest: 1024},
			want:    "unsafe archive entry",
		},
		{
			name:    "backslash",
			archive: validArchive(t, map[string][]byte{`dir\plugin.wasm`: wasmBytes}),
			limits:  extractLimits{MaxTotalBytes: 1 << 20, MaxFiles: 8, MaxManifest: 1024},
			want:    "unsafe archive entry",
		},
		{
			name:    "drive path",
			archive: validArchive(t, map[string][]byte{"C:/plugin.wasm": wasmBytes}),
			limits:  extractLimits{MaxTotalBytes: 1 << 20, MaxFiles: 8, MaxManifest: 1024},
			want:    "unsafe archive entry",
		},
		{
			name:    "symlink",
			archive: symlinkZip(t),
			limits:  extractLimits{MaxTotalBytes: 1 << 20, MaxFiles: 8, MaxManifest: 1024},
			want:    "symlink entry",
		},
		{
			name:    "multiple wasm",
			archive: validArchive(t, map[string][]byte{"a.wasm": wasmBytes, "b.wasm": wasmBytes}),
			limits:  extractLimits{MaxTotalBytes: 1 << 20, MaxFiles: 8, MaxManifest: 1024},
			want:    "multiple .wasm",
		},
		{
			name:    "no wasm",
			archive: validArchive(t, map[string][]byte{"readme.txt": []byte("x")}),
			limits:  extractLimits{MaxTotalBytes: 1 << 20, MaxFiles: 8, MaxManifest: 1024},
			want:    "no .wasm",
		},
		{
			name:    "multiple manifests",
			archive: validArchive(t, map[string][]byte{"plugin.wasm": wasmBytes, "manifest.json": []byte("{}"), "x/manifest.json": []byte("{}")}),
			limits:  extractLimits{MaxTotalBytes: 1 << 20, MaxFiles: 8, MaxManifest: 1024},
			want:    "multiple manifest.json",
		},
		{
			name:    "too many files",
			archive: validArchive(t, map[string][]byte{"a.txt": []byte("a"), "b.txt": []byte("b"), "plugin.wasm": wasmBytes}),
			limits:  extractLimits{MaxTotalBytes: 1 << 20, MaxFiles: 2, MaxManifest: 1024},
			want:    "limit 2",
		},
		{
			name:    "total size limit",
			archive: validArchive(t, map[string][]byte{"plugin.wasm": wasmBytes}),
			limits:  extractLimits{MaxTotalBytes: 10, MaxFiles: 8, MaxManifest: 1024},
			want:    "expands beyond",
		},
		{
			name:    "manifest limit",
			archive: validArchive(t, map[string][]byte{"plugin.wasm": wasmBytes, "manifest.json": bytes.Repeat([]byte("x"), 32)}),
			limits:  extractLimits{MaxTotalBytes: 1 << 20, MaxFiles: 8, MaxManifest: 8},
			want:    "manifest entry exceeds",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dest := filepath.Join(t.TempDir(), "out.wasm")
			_, err := extractArtifact(tc.archive, artifactZip, dest, tc.limits)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("extractArtifact err = %v, want contains %q", err, tc.want)
			}
			if _, statErr := os.Stat(dest); !errorsIsNotExist(statErr) {
				t.Fatalf("failed extraction left dest %s: %v", dest, statErr)
			}
		})
	}
}

func errorsIsNotExist(err error) bool { return err != nil && os.IsNotExist(err) }

func TestExtractTarGzValidAndUnsafe(t *testing.T) {
	wasmBytes := minimalWasm("tar")
	manifest := []byte(`{"name":"tar"}`)
	valid := writeTarGzArchive(t, []tarTestEntry{
		{Name: "pkg/", Typeflag: tar.TypeDir, Mode: 0o755},
		{Name: "pkg/plugin.wasm", Typeflag: tar.TypeReg, Data: wasmBytes},
		{Name: "pkg/manifest.json", Typeflag: tar.TypeReg, Data: manifest},
		{Name: "pkg/LICENSE", Typeflag: tar.TypeReg, Data: []byte("ok")},
	})
	dir := t.TempDir()
	path := filepath.Join(dir, "pkg.tar.gz")
	writeTestFile(t, path, valid)
	dest := filepath.Join(dir, "out.wasm")
	res, err := extractArtifact(path, artifactTarGz, dest, extractLimits{MaxTotalBytes: 1 << 20, MaxFiles: 8, MaxManifest: 1024})
	if err != nil {
		t.Fatalf("extractArtifact: %v", err)
	}
	if res.WasmSHA256 != hashString(wasmBytes) || !bytes.Equal(res.ManifestBytes, manifest) {
		t.Fatalf("result = %+v", res)
	}
	assertBytesEqual(t, "dest", readTestFile(t, dest), wasmBytes)

	cases := []struct {
		name    string
		entries []tarTestEntry
		limits  extractLimits
		want    string
	}{
		{
			name:    "symlink",
			entries: []tarTestEntry{{Name: "plugin.wasm", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"}},
			limits:  extractLimits{MaxTotalBytes: 1 << 20, MaxFiles: 8, MaxManifest: 1024},
			want:    "unsupported type",
		},
		{
			name:    "hardlink",
			entries: []tarTestEntry{{Name: "plugin.wasm", Typeflag: tar.TypeLink, Linkname: "a"}},
			limits:  extractLimits{MaxTotalBytes: 1 << 20, MaxFiles: 8, MaxManifest: 1024},
			want:    "unsupported type",
		},
		{
			name:    "traversal",
			entries: []tarTestEntry{{Name: "../plugin.wasm", Typeflag: tar.TypeReg, Data: wasmBytes}},
			limits:  extractLimits{MaxTotalBytes: 1 << 20, MaxFiles: 8, MaxManifest: 1024},
			want:    "unsafe archive entry",
		},
		{
			name:    "absolute",
			entries: []tarTestEntry{{Name: "/plugin.wasm", Typeflag: tar.TypeReg, Data: wasmBytes}},
			limits:  extractLimits{MaxTotalBytes: 1 << 20, MaxFiles: 8, MaxManifest: 1024},
			want:    "unsafe archive entry",
		},
		{
			name:    "multiple wasm",
			entries: []tarTestEntry{{Name: "a.wasm", Typeflag: tar.TypeReg, Data: wasmBytes}, {Name: "b.wasm", Typeflag: tar.TypeReg, Data: wasmBytes}},
			limits:  extractLimits{MaxTotalBytes: 1 << 20, MaxFiles: 8, MaxManifest: 1024},
			want:    "multiple .wasm",
		},
		{
			name:    "no wasm",
			entries: []tarTestEntry{{Name: "readme.txt", Typeflag: tar.TypeReg, Data: []byte("x")}},
			limits:  extractLimits{MaxTotalBytes: 1 << 20, MaxFiles: 8, MaxManifest: 1024},
			want:    "no .wasm",
		},
		{
			name:    "too many entries",
			entries: []tarTestEntry{{Name: "a", Typeflag: tar.TypeReg, Data: []byte("a")}, {Name: "b", Typeflag: tar.TypeReg, Data: []byte("b")}, {Name: "plugin.wasm", Typeflag: tar.TypeReg, Data: wasmBytes}},
			limits:  extractLimits{MaxTotalBytes: 1 << 20, MaxFiles: 2, MaxManifest: 1024},
			want:    "more than 2 entries",
		},
		{
			name:    "total size limit",
			entries: []tarTestEntry{{Name: "plugin.wasm", Typeflag: tar.TypeReg, Data: wasmBytes}},
			limits:  extractLimits{MaxTotalBytes: 10, MaxFiles: 8, MaxManifest: 1024},
			want:    "expands beyond",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			archive := writeTarGzArchive(t, tc.entries)
			archivePath := filepath.Join(t.TempDir(), "bad.tar.gz")
			writeTestFile(t, archivePath, archive)
			dest := filepath.Join(t.TempDir(), "out.wasm")
			_, err := extractArtifact(archivePath, artifactTarGz, dest, tc.limits)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("extractArtifact err = %v, want contains %q", err, tc.want)
			}
			if _, statErr := os.Stat(dest); !errorsIsNotExist(statErr) {
				t.Fatalf("failed extraction left dest: %v", statErr)
			}
		})
	}
}

func TestExtractArtifactRejectsCorruptArchives(t *testing.T) {
	dir := t.TempDir()
	bad := filepath.Join(dir, "bad.zip")
	writeTestFile(t, bad, []byte("not a zip"))
	if _, err := extractArtifact(bad, artifactZip, filepath.Join(dir, "x.wasm"), extractLimits{MaxTotalBytes: 1024, MaxFiles: 2, MaxManifest: 1024}); err == nil {
		t.Fatal("corrupt zip accepted")
	}
	badTar := filepath.Join(dir, "bad.tar.gz")
	writeTestFile(t, badTar, []byte("not gzip"))
	if _, err := extractArtifact(badTar, artifactTarGz, filepath.Join(dir, "y.wasm"), extractLimits{MaxTotalBytes: 1024, MaxFiles: 2, MaxManifest: 1024}); err == nil {
		t.Fatal("corrupt tar.gz accepted")
	}
	if _, err := extractArtifact(bad, artifactWASM, filepath.Join(dir, "z.wasm"), extractLimits{MaxTotalBytes: 1024, MaxFiles: 2, MaxManifest: 1024}); err == nil {
		t.Fatal("non-archive format accepted")
	}
	if _, err := artifactKind("plugin.tar"); err == nil {
		t.Fatal("unsupported extension accepted")
	}
}

func hashString(data []byte) string {
	return hashBytesForTest(data)
}
