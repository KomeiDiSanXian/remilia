package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/KomeiDiSanXian/remilia/v2/backup"
	"github.com/KomeiDiSanXian/remilia/v2/internal/app"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

func pluginScopeBackend(cfg *app.Config, spec app.PluginScopeStoreSpec) string {
	backend := strings.ToLower(strings.TrimSpace(spec.Backend))
	if backend == "" && cfg != nil {
		backend = strings.ToLower(strings.TrimSpace(cfg.State.Backend))
	}
	if backend == "" {
		backend = "memory"
	}
	return backend
}

// pluginScopeFileSQLiteExists 报告 file/sqlite 插件作用域工件是否存在，避免只读
// 路径（dry-run/backup snapshot）意外创建缺失目录或数据库文件。
func pluginScopeExists(cfg *app.Config, spec app.PluginScopeStoreSpec) (bool, error) {
	backend := pluginScopeBackend(cfg, spec)
	if backend != "file" && backend != "sqlite" {
		return true, nil
	}
	path := app.PluginScopeArtifactPath(cfg, spec)
	if path == "" {
		return false, nil
	}
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	return true, nil
}

// snapshotPluginScopeState 读取 node/cluster 插件作用域基础存储的全部记录
// （解密后的明文条目，保留 TTL），源不存在时返回空切片而不创建空工件。
func snapshotPluginScopeState(ctx context.Context, cfg *app.Config, spec app.PluginScopeStoreSpec) ([]state.Entry, error) {
	exists, err := pluginScopeExists(cfg, spec)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, nil
	}
	if pluginScopeBackend(cfg, spec) == "memory" {
		return nil, nil
	}
	store, closeStore, err := app.OpenPluginScopeStore(ctx, cfg, spec)
	if err != nil {
		return nil, err
	}
	entries, snapErr := state.SnapshotAll(ctx, store)
	closeErr := closeStore()
	if err := errors.Join(snapErr, closeErr); err != nil {
		return nil, err
	}
	return entries, nil
}

func buildRestorePluginScopePlan(archive *backup.Archive, include bool) ([]state.Entry, bool, error) {
	if archive == nil {
		return nil, false, fmt.Errorf("%w: archive is nil", backup.ErrCorrupt)
	}
	var entries []state.Entry
	have := false
	for _, dc := range archive.Components {
		comp := dc.Component
		if comp.Kind != backup.KindPluginScope {
			continue
		}
		if !include {
			continue
		}
		if have {
			return nil, false, fmt.Errorf("%w: archive contains more than one plugin-scope component", backup.ErrCorrupt)
		}
		have = true
		if comp.Account != "" {
			return nil, false, fmt.Errorf("%w: plugin-scope component %q must be node-scoped", backup.ErrScopeViolation, comp.ID)
		}
		for _, rec := range dc.StateRecords {
			if !backup.ValidPluginScopeNamespace(rec.Namespace) {
				return nil, false, fmt.Errorf("%w: plugin-scope record namespace %q is outside @node/<id>/ or @cluster/ scope",
					backup.ErrScopeViolation, rec.Namespace)
			}
			entries = append(entries, stateEntryFromBackup(rec))
		}
	}
	return entries, have, nil
}

// snapshotPluginScopeTarget 只读检查当前配置后端的目标 plugin-scope 存储；
// 缺失 file/sqlite 工件返回空切片且不创建目录/数据库。
func snapshotPluginScopeTarget(ctx context.Context, cfg *app.Config, backend string) ([]state.Entry, error) {
	spec := app.PluginScopeStoreSpec{}
	exists, err := pluginScopeExists(cfg, spec)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, nil
	}
	if backend == "memory" {
		return nil, nil
	}
	store, closeStore, err := app.OpenPluginScopeStore(ctx, cfg, spec)
	if err != nil {
		return nil, err
	}
	entries, snapErr := state.SnapshotAll(ctx, store)
	closeErr := closeStore()
	if err := errors.Join(snapErr, closeErr); err != nil {
		return nil, err
	}
	return entries, nil
}

func restorePluginScopeState(ctx context.Context, cfg *app.Config, entries []state.Entry, backend string) error {
	spec := app.PluginScopeStoreSpec{}
	store, closeStore, err := app.OpenPluginScopeStore(ctx, cfg, spec)
	if err != nil {
		return fmt.Errorf("open target plugin-scope store: %w", err)
	}
	replacer, ok := store.(state.Replacer)
	if !ok {
		_ = closeStore()
		return fmt.Errorf("%w: target plugin-scope store %T does not support atomic restore", state.ErrUnsupportedOperation, store)
	}
	replaceErr := replacer.ReplaceScope(ctx, "", entries)
	ephemeral := backend == "memory" ||
		((backend == "file" || backend == "sqlite") && app.PluginScopeArtifactPath(cfg, spec) == "")
	if ephemeral {
		var (
			actual  []state.Entry
			snapErr error
		)
		if replaceErr == nil {
			actual, snapErr = state.SnapshotAll(ctx, store)
		}
		closeErr := closeStore()
		if err := errors.Join(replaceErr, snapErr, closeErr); err != nil {
			return fmt.Errorf("restore plugin-scope: %w", err)
		}
		return verifyRestoredEntries("plugin-scope", entries, actual)
	}
	closeErr := closeStore()
	if err := errors.Join(replaceErr, closeErr); err != nil {
		return fmt.Errorf("restore plugin-scope: %w", err)
	}
	actual, err := snapshotPluginScopeTarget(ctx, cfg, backend)
	if err != nil {
		return fmt.Errorf("verify restored plugin-scope: %w", err)
	}
	return verifyRestoredEntries("plugin-scope", entries, actual)
}
