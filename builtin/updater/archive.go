package updater

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// maxExtractedBytes 是单个解压条目的上限；当前二进制约 50MB，1GB 足够宽松。
const maxExtractedBytes = 1 << 30

// extractBinary 从 goreleaser 归档（tar.gz/zip）中解压出期望的二进制。
func extractBinary(archivePath, destDir, wantName string) (string, error) {
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return "", fmt.Errorf("创建解压目录失败: %w", err)
	}
	switch {
	case strings.HasSuffix(archivePath, ".tar.gz"), strings.HasSuffix(archivePath, ".tgz"):
		return extractTarGz(archivePath, destDir, wantName)
	case strings.HasSuffix(archivePath, ".zip"):
		return extractZip(archivePath, destDir, wantName)
	default:
		return "", fmt.Errorf("不支持的归档格式: %s", archivePath)
	}
}

func binaryMatches(name, wantName string) bool {
	return filepath.Base(name) == wantName
}

func extractTarGz(archivePath, destDir, wantName string) (string, error) {
	f, err := os.Open(archivePath)
	if err != nil {
		return "", fmt.Errorf("打开归档失败: %w", err)
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return "", fmt.Errorf("读取 gzip 失败: %w", err)
	}
	defer gz.Close()

	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", fmt.Errorf("读取 tar 失败: %w", err)
		}
		if hdr.Typeflag == tar.TypeSymlink || hdr.Typeflag == tar.TypeLink {
			continue
		}
		if !hdr.FileInfo().Mode().IsRegular() {
			continue
		}
		if !binaryMatches(hdr.Name, wantName) {
			continue
		}
		destPath, err := safeJoin(destDir, wantName)
		if err != nil {
			return "", err
		}
		if err := extractEntry(tr, destPath, hdr.Size); err != nil {
			return "", fmt.Errorf("解压二进制失败: %w", err)
		}
		return destPath, nil
	}
	return "", fmt.Errorf("归档中未找到二进制文件 %q", wantName)
}

func extractZip(archivePath, destDir, wantName string) (string, error) {
	zr, err := zip.OpenReader(archivePath)
	if err != nil {
		return "", fmt.Errorf("打开 zip 归档失败: %w", err)
	}
	defer zr.Close()
	for _, zf := range zr.File {
		if zf.FileInfo().IsDir() || zf.Mode()&os.ModeSymlink != 0 {
			continue
		}
		if !binaryMatches(zf.Name, wantName) {
			continue
		}
		destPath, err := safeJoin(destDir, wantName)
		if err != nil {
			return "", err
		}
		rc, err := zf.Open()
		if err != nil {
			return "", fmt.Errorf("读取 zip 条目失败: %w", err)
		}
		err = extractEntry(rc, destPath, int64(zf.UncompressedSize64))
		_ = rc.Close()
		if err != nil {
			return "", fmt.Errorf("解压二进制失败: %w", err)
		}
		return destPath, nil
	}
	return "", fmt.Errorf("归档中未找到二进制文件 %q", wantName)
}

func extractEntry(src io.Reader, destPath string, size int64) error {
	if size <= 0 {
		return errors.New("归档条目为空")
	}
	if size > maxExtractedBytes {
		return fmt.Errorf("归档条目过大（%d 字节）", size)
	}
	f, err := os.OpenFile(destPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		return err
	}
	n, err := io.Copy(f, io.LimitReader(src, maxExtractedBytes+1))
	closeErr := f.Close()
	if err != nil {
		_ = os.Remove(destPath)
		return err
	}
	if closeErr != nil {
		_ = os.Remove(destPath)
		return closeErr
	}
	if n > maxExtractedBytes {
		_ = os.Remove(destPath)
		return errors.New("归档条目过大")
	}
	if n == 0 {
		_ = os.Remove(destPath)
		return errors.New("归档条目为空")
	}
	return os.Chmod(destPath, 0o755)
}

func safeJoin(baseDir, name string) (string, error) {
	clean := filepath.Clean(filepath.Join(baseDir, name))
	if clean != baseDir && !strings.HasPrefix(clean, baseDir+string(filepath.Separator)) {
		return "", fmt.Errorf("归档条目路径越界: %s", name)
	}
	return clean, nil
}
