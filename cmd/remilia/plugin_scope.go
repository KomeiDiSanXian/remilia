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

// buildRestorePluginScopePlan 校验备份中的 node/cluster 插件作用域记录并生成恢复条目。
//
// #754：@node/<archive-id>/... 必须与目标 cfg.Node.ID 一致；不匹配时默认拒绝，
// 只有显式 remapNodeScope 才重写到目标 node 前缀（@cluster/ 不变）。多个不同
// archive node id 视为歧义并拒绝。
func buildRestorePluginScopePlan(archive *backup.Archive, include bool, targetNodeID string, remapNodeScope bool) ([]state.Entry, bool, error) {
	if archive == nil {
		return nil, false, fmt.Errorf("%w: archive is nil", backup.ErrCorrupt)
	}
	var entries []state.Entry
	have := false
	nodeIDs := map[string]struct{}{}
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
			if id, ok := pluginScopeNodeID(rec.Namespace); ok {
				nodeIDs[id] = struct{}{}
			}
			entries = append(entries, stateEntryFromBackup(rec))
		}
	}
	if !have || len(nodeIDs) == 0 {
		return entries, have, nil
	}
	if len(nodeIDs) > 1 {
		ids := make([]string, 0, len(nodeIDs))
		for id := range nodeIDs {
			ids = append(ids, id)
		}
		// map iteration order does not matter for rejection, but sort for deterministic test errors.
		for i := 0; i < len(ids); i++ {
			for j := i + 1; j < len(ids); j++ {
				if ids[j] < ids[i] {
					ids[i], ids[j] = ids[j], ids[i]
				}
			}
		}
		return nil, false, fmt.Errorf("%w: plugin-scope archive contains multiple node scopes %v; refusing ambiguous restore",
			backup.ErrScopeViolation, ids)
	}
	var archiveNodeID string
	for id := range nodeIDs {
		archiveNodeID = id
	}
	target := strings.TrimSpace(targetNodeID)
	if target == "" {
		return nil, false, fmt.Errorf("%w: config node.id is empty; cannot verify plugin-scope archive node %q",
			backup.ErrScopeViolation, archiveNodeID)
	}
	if archiveNodeID == target {
		return entries, true, nil
	}
	if !remapNodeScope {
		return nil, false, fmt.Errorf("%w: plugin-scope archive belongs to node %q but config node.id is %q; pass --remap-node-scope to rewrite @node/%s/ to @node/%s/",
			backup.ErrScopeViolation, archiveNodeID, target, archiveNodeID, target)
	}
	fromPrefix := "@node/" + archiveNodeID + "/"
	toPrefix := "@node/" + target + "/"
	for i := range entries {
		if after, ok := strings.CutPrefix(entries[i].Namespace, fromPrefix); ok {
			entries[i].Namespace = toPrefix + after
		}
	}
	return entries, true, nil
}

func pluginScopeNodeID(namespace string) (string, bool) {
	if !strings.HasPrefix(namespace, "@node/") {
		return "", false
	}
	rest := strings.TrimPrefix(namespace, "@node/")
	id, _, ok := strings.Cut(rest, "/")
	if !ok || id == "" || strings.Contains(id, "..") {
		return "", false
	}
	return id, true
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
