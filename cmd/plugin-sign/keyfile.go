package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// keyFileWriteOps 把原子写入依赖的文件操作集中起来，便于测试确定性注入失败（#581）。
type keyFileWriteOps struct {
	lstat      func(string) (os.FileInfo, error)
	createTemp func(string, string) (*os.File, error)
	rename     func(string, string) error
	link       func(string, string) error
	remove     func(string) error
}

func defaultKeyFileWriteOps() keyFileWriteOps {
	return keyFileWriteOps{
		lstat:      os.Lstat,
		createTemp: os.CreateTemp,
		rename:     os.Rename,
		link:       os.Link,
		remove:     os.Remove,
	}
}

func keyFileExistsError(path string) error {
	return fmt.Errorf("%s already exists; refusing to overwrite (use -force to overwrite)", path)
}

// writeKeyFileAtomic 以 0600 临时文件 + fsync + 原子发布写入密钥文件：
// 默认拒绝覆盖已存在路径；-force 通过原子替换覆盖且新文件仍为 0600。
// 任何失败都会清理临时文件并保持原文件不变；不覆盖模式下通过硬链接（必要时
// 回退到 O_CREATE|O_EXCL 占位 + rename）保证并发写入至多一个成功。
func writeKeyFileAtomic(path string, data []byte, force bool) error {
	return writeKeyFileAtomicWithOps(path, data, force, defaultKeyFileWriteOps())
}

func writeKeyFileAtomicWithOps(path string, data []byte, force bool, ops keyFileWriteOps) error {
	if path == "" {
		return errors.New("key path is required")
	}
	if !force {
		if _, err := ops.lstat(path); err == nil {
			return keyFileExistsError(path)
		} else if !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("stat %s: %w", path, err)
		}
	}
	dir := filepath.Dir(path)
	base := filepath.Base(path)
	temp, err := ops.createTemp(dir, "."+base+".tmp-*")
	if err != nil {
		return err
	}
	tempPath := temp.Name()
	published := false
	defer func() {
		if !published {
			_ = ops.remove(tempPath)
		}
	}()

	if err := temp.Chmod(0o600); err != nil {
		_ = temp.Close()
		return fmt.Errorf("chmod temp: %w", err)
	}
	if _, err := temp.Write(data); err != nil {
		_ = temp.Close()
		return fmt.Errorf("write temp: %w", err)
	}
	if err := temp.Sync(); err != nil {
		_ = temp.Close()
		return fmt.Errorf("sync temp: %w", err)
	}
	if err := temp.Close(); err != nil {
		return fmt.Errorf("close temp: %w", err)
	}

	if force {
		if err := ops.rename(tempPath, path); err != nil {
			return err
		}
		published = true
		return nil
	}

	if err := ops.link(tempPath, path); err == nil {
		if err := ops.remove(tempPath); err != nil {
			return fmt.Errorf("remove temp %s: %w", tempPath, err)
		}
		published = true
		return nil
	} else if errors.Is(err, fs.ErrExist) {
		return keyFileExistsError(path)
	}

	// 某些文件系统不支持硬链接：用 O_CREATE|O_EXCL 原子占用目标路径，再
	// rename 已完成并 fsync 的临时文件覆盖占位文件；失败时清理占位文件。
	placeholder, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		if errors.Is(err, fs.ErrExist) {
			return keyFileExistsError(path)
		}
		return fmt.Errorf("create %s: %w", path, err)
	}
	if err := placeholder.Chmod(0o600); err != nil {
		_ = placeholder.Close()
		_ = os.Remove(path)
		return fmt.Errorf("chmod %s: %w", path, err)
	}
	if err := placeholder.Close(); err != nil {
		_ = os.Remove(path)
		return fmt.Errorf("close %s: %w", path, err)
	}
	if err := ops.rename(tempPath, path); err != nil {
		_ = os.Remove(path)
		return err
	}
	published = true
	return nil
}
