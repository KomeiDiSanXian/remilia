package media

// dirlock.go 协调同一进程内共享 media.dir 的 FileStore 与 UploadCache 临时文件
// 生命周期：原子写入（CreateTemp → fsync → rename）期间持有目录读锁，GC 清理
// 孤儿/临时文件期间持有目录写锁，避免 GC 删除正在提交的 .tmp-*、.index-* 或
// .uploads-* 临时文件（#907）。
//
// 读写锁使用 channel 唤醒等待者（而非 sync.Cond），使等待者在 testing/synctest
// bubble 中属于可被 synctest.Wait 识别的持久阻塞，便于确定性并发回归测试。

import (
	"path/filepath"
	"runtime"
	"strings"
	"sync"
)

type dirTempMutex struct {
	mu      sync.Mutex
	readers int
	writing bool
	waiters int
	waitCh  chan struct{}
}

func (m *dirTempMutex) waitLocked() <-chan struct{} {
	if m.waitCh == nil {
		m.waitCh = make(chan struct{})
	}
	return m.waitCh
}

func (m *dirTempMutex) notifyLocked() {
	if m.waitCh != nil {
		close(m.waitCh)
		m.waitCh = nil
	}
}

func (m *dirTempMutex) RLock() {
	m.mu.Lock()
	for m.writing || m.waiters > 0 {
		ch := m.waitLocked()
		m.mu.Unlock()
		<-ch
		m.mu.Lock()
	}
	m.readers++
	m.mu.Unlock()
}

func (m *dirTempMutex) RUnlock() {
	m.mu.Lock()
	m.readers--
	if m.readers == 0 {
		m.notifyLocked()
	}
	m.mu.Unlock()
}

func (m *dirTempMutex) Lock() {
	m.mu.Lock()
	m.waiters++
	for m.writing || m.readers > 0 {
		ch := m.waitLocked()
		m.mu.Unlock()
		<-ch
		m.mu.Lock()
	}
	m.waiters--
	m.writing = true
	m.mu.Unlock()
}

func (m *dirTempMutex) Unlock() {
	m.mu.Lock()
	m.writing = false
	m.notifyLocked()
	m.mu.Unlock()
}

type dirTempLock struct {
	mu   dirTempMutex
	refs int
}

var dirTempLockRegistry = struct {
	mu sync.Mutex
	m  map[string]*dirTempLock
}{m: make(map[string]*dirTempLock)}

func canonicalDirKey(dir string) string {
	key := filepath.Clean(dir)
	if abs, err := filepath.Abs(key); err == nil {
		key = filepath.Clean(abs)
	}
	if resolved, err := filepath.EvalSymlinks(key); err == nil {
		key = filepath.Clean(resolved)
	}
	if runtime.GOOS == "windows" {
		key = strings.ToLower(key)
	}
	return key
}

func acquireDirTempLock(dir string) (string, *dirTempMutex) {
	key := canonicalDirKey(dir)
	dirTempLockRegistry.mu.Lock()
	defer dirTempLockRegistry.mu.Unlock()
	entry := dirTempLockRegistry.m[key]
	if entry == nil {
		entry = &dirTempLock{}
		dirTempLockRegistry.m[key] = entry
	}
	entry.refs++
	return key, &entry.mu
}

func releaseDirTempLock(key string) {
	if key == "" {
		return
	}
	dirTempLockRegistry.mu.Lock()
	defer dirTempLockRegistry.mu.Unlock()
	entry := dirTempLockRegistry.m[key]
	if entry == nil {
		return
	}
	entry.refs--
	if entry.refs <= 0 {
		delete(dirTempLockRegistry.m, key)
	}
}

func lockTempRead(mu *dirTempMutex) func() {
	if mu == nil {
		return func() {}
	}
	mu.RLock()
	return mu.RUnlock
}

func lockTempWrite(mu *dirTempMutex) func() {
	if mu == nil {
		return func() {}
	}
	mu.Lock()
	return mu.Unlock
}
