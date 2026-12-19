package pkgmgr

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

// extractResult 是安全解包后的制品信息。
type extractResult struct {
	WasmSHA256    string
	WasmSize      int64
	ManifestBytes []byte
}

type extractLimits struct {
	MaxTotalBytes int64
	MaxFiles      int
	MaxManifest   int64
}

func defaultExtractLimits(cfg Config) extractLimits {
	limits := extractLimits{
		MaxTotalBytes: cfg.MaxExtractBytes,
		MaxFiles:      cfg.MaxExtractFiles,
		MaxManifest:   cfg.MaxIndexBytes,
	}
	if limits.MaxManifest <= 0 || limits.MaxManifest > 4<<20 {
		limits.MaxManifest = 1 << 20
	}
	return limits
}

// extractArtifact 把 zip/tar.gz 归档安全解包到 destWasm（只写出唯一 .wasm），
// 并返回其哈希与可选 manifest.json 内容。
//
// 拒绝绝对路径、`..`、反斜杠、符号链接/硬链接/设备文件、重复/多个 .wasm、
// 超出条目数与解压字节上限的归档。
func extractArtifact(archivePath string, format artifactFormat, destWasm string, limits extractLimits) (extractResult, error) {
	if limits.MaxFiles <= 0 {
		return extractResult{}, fmt.Errorf("%w: extract file limit must be > 0", ErrLimitExceeded)
	}
	switch format {
	case artifactZip:
		return extractZip(archivePath, destWasm, limits)
	case artifactTarGz:
		return extractTarGz(archivePath, destWasm, limits)
	default:
		return extractResult{}, fmt.Errorf("%w: not an archive", ErrUnsupportedArtifact)
	}
}

func checkArchiveEntryName(raw string, isDir bool) (string, error) {
	name := raw
	if isDir {
		name = strings.TrimSuffix(name, "/")
	}
	if name == "" || strings.HasPrefix(name, "/") || strings.Contains(name, "\\") || strings.ContainsRune(name, 0) {
		return "", fmt.Errorf("%w: unsafe archive entry %q", ErrUnsupportedArtifact, raw)
	}
	if len(name) >= 2 && name[1] == ':' {
		return "", fmt.Errorf("%w: unsafe archive entry %q", ErrUnsupportedArtifact, raw)
	}
	for seg := range strings.SplitSeq(name, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return "", fmt.Errorf("%w: unsafe archive entry %q", ErrUnsupportedArtifact, raw)
		}
	}
	return name, nil
}

func classifyArchiveEntry(name string, isDir bool) (kind string, err error) {
	if isDir {
		return "dir", nil
	}
	if name == "manifest.json" || strings.HasSuffix(name, "/manifest.json") {
		return "manifest", nil
	}
	if strings.HasSuffix(strings.ToLower(name), ".wasm") {
		return "wasm", nil
	}
	return "other", nil
}

func extractZip(archivePath, destWasm string, limits extractLimits) (extractResult, error) {
	zr, err := zip.OpenReader(archivePath)
	if err != nil {
		return extractResult{}, redactExtractErr(fmt.Errorf("%w: open zip: %v", ErrUnsupportedArtifact, err))
	}
	defer func() { _ = zr.Close() }()

	if len(zr.File) > limits.MaxFiles {
		return extractResult{}, fmt.Errorf("%w: archive has %d entries, limit %d", ErrLimitExceeded, len(zr.File), limits.MaxFiles)
	}
	var total uint64
	var wasmEntry *zip.File
	var manifestEntry *zip.File
	for _, f := range zr.File {
		isDir := strings.HasSuffix(f.Name, "/") || f.FileInfo().IsDir()
		name, err := checkArchiveEntryName(f.Name, isDir)
		if err != nil {
			return extractResult{}, err
		}
		if !isDir {
			mode := f.Mode()
			if mode&os.ModeSymlink != 0 {
				return extractResult{}, fmt.Errorf("%w: symlink entry %q denied", ErrUnsupportedArtifact, f.Name)
			}
			if mode != 0 && !mode.IsRegular() {
				return extractResult{}, fmt.Errorf("%w: non-regular entry %q denied", ErrUnsupportedArtifact, f.Name)
			}
		}
		if f.UncompressedSize64 > uint64(limits.MaxTotalBytes) || total > uint64(limits.MaxTotalBytes)-f.UncompressedSize64 {
			return extractResult{}, fmt.Errorf("%w: archive expands beyond %d bytes", ErrLimitExceeded, limits.MaxTotalBytes)
		}
		total += f.UncompressedSize64
		kind, err := classifyArchiveEntry(name, isDir)
		if err != nil {
			return extractResult{}, err
		}
		switch kind {
		case "wasm":
			if wasmEntry != nil {
				return extractResult{}, fmt.Errorf("%w: archive contains multiple .wasm entries", ErrUnsupportedArtifact)
			}
			wasmEntry = f
		case "manifest":
			if manifestEntry != nil {
				return extractResult{}, fmt.Errorf("%w: archive contains multiple manifest.json entries", ErrUnsupportedArtifact)
			}
			manifestEntry = f
		}
	}
	if wasmEntry == nil {
		return extractResult{}, fmt.Errorf("%w: archive contains no .wasm entry", ErrUnsupportedArtifact)
	}
	res := extractResult{}
	rc, err := wasmEntry.Open()
	if err != nil {
		return extractResult{}, redactExtractErr(fmt.Errorf("plugin pkgmgr: open wasm entry: %w", err))
	}
	sum, size, err := writeBoundedWasm(rc, destWasm, limits.MaxTotalBytes)
	_ = rc.Close()
	if err != nil {
		return extractResult{}, err
	}
	res.WasmSHA256, res.WasmSize = sum, size
	if manifestEntry != nil {
		data, err := readZipEntryLimited(manifestEntry, limits.MaxManifest)
		if err != nil {
			_ = os.Remove(destWasm)
			return extractResult{}, err
		}
		res.ManifestBytes = data
	}
	return res, nil
}

func readZipEntryLimited(f *zip.File, max int64) ([]byte, error) {
	rc, err := f.Open()
	if err != nil {
		return nil, fmt.Errorf("plugin pkgmgr: open manifest entry: %w", err)
	}
	defer rc.Close()
	data, err := io.ReadAll(io.LimitReader(rc, max+1))
	if err != nil {
		return nil, fmt.Errorf("plugin pkgmgr: read manifest entry: %w", err)
	}
	if int64(len(data)) > max {
		return nil, fmt.Errorf("%w: manifest entry exceeds %d bytes", ErrLimitExceeded, max)
	}
	return data, nil
}

func extractTarGz(archivePath, destWasm string, limits extractLimits) (extractResult, error) {
	file, err := os.Open(archivePath)
	if err != nil {
		return extractResult{}, redactExtractErr(fmt.Errorf("plugin pkgmgr: open archive: %w", err))
	}
	defer file.Close()
	gz, err := gzip.NewReader(file)
	if err != nil {
		return extractResult{}, redactExtractErr(fmt.Errorf("%w: open gzip: %v", ErrUnsupportedArtifact, err))
	}
	defer func() { _ = gz.Close() }()
	// gzip 压缩流可能解压出远大于下载大小的内容；给整个 tar 流加硬上限。
	stream := &boundedReader{r: gz, remaining: limits.MaxTotalBytes + 1<<20}
	tr := tar.NewReader(stream)

	files := 0
	var wasmHeader *tar.Header
	var manifestHeader *tar.Header
	var total int64
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			if errors.Is(err, ErrLimitExceeded) {
				return extractResult{}, err
			}
			return extractResult{}, redactExtractErr(fmt.Errorf("%w: read tar: %v", ErrUnsupportedArtifact, err))
		}
		files++
		if files > limits.MaxFiles {
			return extractResult{}, fmt.Errorf("%w: archive has more than %d entries", ErrLimitExceeded, limits.MaxFiles)
		}
		isDir := hdr.Typeflag == tar.TypeDir
		switch hdr.Typeflag {
		case tar.TypeReg, tar.TypeDir:
		default:
			return extractResult{}, fmt.Errorf("%w: archive entry %q has unsupported type %d", ErrUnsupportedArtifact, hdr.Name, hdr.Typeflag)
		}
		name, err := checkArchiveEntryName(hdr.Name, isDir)
		if err != nil {
			return extractResult{}, err
		}
		if hdr.Size < 0 || hdr.Size > limits.MaxTotalBytes || total > limits.MaxTotalBytes-hdr.Size {
			return extractResult{}, fmt.Errorf("%w: archive expands beyond %d bytes", ErrLimitExceeded, limits.MaxTotalBytes)
		}
		total += hdr.Size
		kind, err := classifyArchiveEntry(name, isDir)
		if err != nil {
			return extractResult{}, err
		}
		switch kind {
		case "wasm":
			if wasmHeader != nil {
				return extractResult{}, fmt.Errorf("%w: archive contains multiple .wasm entries", ErrUnsupportedArtifact)
			}
			hdrCopy := *hdr
			wasmHeader = &hdrCopy
		case "manifest":
			if manifestHeader != nil {
				return extractResult{}, fmt.Errorf("%w: archive contains multiple manifest.json entries", ErrUnsupportedArtifact)
			}
			hdrCopy := *hdr
			manifestHeader = &hdrCopy
		}
	}
	if wasmHeader == nil {
		return extractResult{}, fmt.Errorf("%w: archive contains no .wasm entry", ErrUnsupportedArtifact)
	}
	// 第二遍读取只处理 wasm 与 manifest，避免把其他条目写入磁盘。
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return extractResult{}, fmt.Errorf("plugin pkgmgr: rewind archive: %w", err)
	}
	gz2, err := gzip.NewReader(file)
	if err != nil {
		return extractResult{}, redactExtractErr(fmt.Errorf("%w: open gzip: %v", ErrUnsupportedArtifact, err))
	}
	defer func() { _ = gz2.Close() }()
	tr2 := tar.NewReader(&boundedReader{r: gz2, remaining: limits.MaxTotalBytes + 1<<20})
	var res extractResult
	foundWasm := false
	for {
		hdr, err := tr2.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			if errors.Is(err, ErrLimitExceeded) {
				return extractResult{}, err
			}
			return extractResult{}, redactExtractErr(fmt.Errorf("%w: read tar: %v", ErrUnsupportedArtifact, err))
		}
		if hdr.Typeflag == tar.TypeDir {
			continue
		}
		name, err := checkArchiveEntryName(hdr.Name, false)
		if err != nil {
			return extractResult{}, err
		}
		kind, _ := classifyArchiveEntry(name, false)
		switch kind {
		case "wasm":
			if foundWasm {
				return extractResult{}, fmt.Errorf("%w: archive contains multiple .wasm entries", ErrUnsupportedArtifact)
			}
			foundWasm = true
			sum, size, err := writeBoundedWasm(io.LimitReader(tr2, hdr.Size), destWasm, hdr.Size)
			if err != nil {
				return extractResult{}, err
			}
			res.WasmSHA256, res.WasmSize = sum, size
		case "manifest":
			data, err := io.ReadAll(io.LimitReader(tr2, limits.MaxManifest+1))
			if err != nil {
				return extractResult{}, fmt.Errorf("plugin pkgmgr: read manifest entry: %w", err)
			}
			if int64(len(data)) > limits.MaxManifest {
				_ = os.Remove(destWasm)
				return extractResult{}, fmt.Errorf("%w: manifest entry exceeds %d bytes", ErrLimitExceeded, limits.MaxManifest)
			}
			res.ManifestBytes = data
		}
	}
	if !foundWasm {
		return extractResult{}, fmt.Errorf("%w: archive contains no .wasm entry", ErrUnsupportedArtifact)
	}
	return res, nil
}

func writeBoundedWasm(r io.Reader, dest string, max int64) (string, int64, error) {
	f, err := os.OpenFile(dest, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return "", 0, fmt.Errorf("plugin pkgmgr: create staged wasm: %w", err)
	}
	ok := false
	defer func() {
		_ = f.Close()
		if !ok {
			_ = os.Remove(dest)
		}
	}()
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(r, max+1))
	if err != nil {
		if errors.Is(err, ErrLimitExceeded) {
			return "", 0, err
		}
		return "", 0, fmt.Errorf("plugin pkgmgr: extract wasm: %w", err)
	}
	if n > max {
		return "", 0, fmt.Errorf("%w: wasm entry exceeds %d bytes", ErrLimitExceeded, max)
	}
	if err := f.Sync(); err != nil {
		return "", 0, fmt.Errorf("plugin pkgmgr: sync staged wasm: %w", err)
	}
	if err := f.Close(); err != nil {
		return "", 0, fmt.Errorf("plugin pkgmgr: close staged wasm: %w", err)
	}
	ok = true
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

type boundedReader struct {
	r         io.Reader
	remaining int64
}

func (b *boundedReader) Read(p []byte) (int, error) {
	if b.remaining <= 0 {
		return 0, fmt.Errorf("%w: decompressed stream exceeds limit", ErrLimitExceeded)
	}
	if int64(len(p)) > b.remaining {
		p = p[:b.remaining]
	}
	n, err := b.r.Read(p)
	b.remaining -= int64(n)
	return n, err
}

func redactExtractErr(err error) error {
	if err == nil {
		return nil
	}
	return err
}
