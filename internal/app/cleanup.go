package app

import (
	"errors"
	"fmt"
	"slices"
	"sync"
)

// cleanupEntry 是清理栈上的一个资源释放步骤。
type cleanupEntry struct {
	name      string
	fn        func() error
	transient bool
}

// cleanupStack 按 LIFO 顺序释放构建过程中已创建的资源。#626
//
// Push 的资源在失败时由 Unwind 逆序释放；Transfer 用于成功构建后把所有权
// 转交给 Runtime.OnStop（同样只执行一次、逆序、合并全部错误）。
// PushTransient 用于只应在部分构建失败时清理、成功时由其他组件拥有的资源
// （例如 connector sources 会作为 Runtime Sources 关闭）。
type cleanupStack struct {
	entries []cleanupEntry
}

// Push 追加一个持久清理步骤（失败与成功转交都会执行）。
func (s *cleanupStack) Push(name string, fn func() error) {
	if s == nil || fn == nil {
		return
	}
	s.entries = append(s.entries, cleanupEntry{name: name, fn: fn})
}

// PushTransient 追加一个仅在构建失败时执行的清理步骤。
func (s *cleanupStack) PushTransient(name string, fn func() error) {
	if s == nil || fn == nil {
		return
	}
	s.entries = append(s.entries, cleanupEntry{name: name, fn: fn, transient: true})
}

func runCleanupEntries(entries []cleanupEntry) error {
	var errs []error
	for _, entrie := range slices.Backward(entries) {
		if entrie.fn == nil {
			continue
		}
		if err := entrie.fn(); err != nil {
			if entrie.name != "" {
				errs = append(errs, fmt.Errorf("cleanup %s: %w", entrie.name, err))
			} else {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

// Unwind 逆序执行所有清理步骤（包括 transient）并清空栈。
func (s *cleanupStack) Unwind() error {
	if s == nil || len(s.entries) == 0 {
		return nil
	}
	entries := s.entries
	s.entries = nil
	return runCleanupEntries(entries)
}

// Transfer 返回成功路径的清理函数：只执行持久条目，且只执行一次。
func (s *cleanupStack) Transfer() func() error {
	if s == nil {
		return func() error { return nil }
	}
	kept := make([]cleanupEntry, 0, len(s.entries))
	for _, entry := range s.entries {
		if !entry.transient {
			kept = append(kept, entry)
		}
	}
	s.entries = nil
	var (
		once sync.Once
		err  error
	)
	return func() error {
		once.Do(func() {
			err = runCleanupEntries(kept)
		})
		return err
	}
}
