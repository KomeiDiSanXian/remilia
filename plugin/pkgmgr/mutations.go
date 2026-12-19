package pkgmgr

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	core "github.com/KomeiDiSanXian/remilia/v2/plugin/core"
	"github.com/KomeiDiSanXian/remilia/v2/plugin/trust"
)

// Remove 原子移除已安装插件：删除活动制品/配置条目/lockfile 条目并保留
// 可回滚快照。失败不改变任何既有文件。
func (m *Manager) Remove(ctx context.Context, name string) (ChangeResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	name = strings.TrimSpace(name)
	var result ChangeResult
	var opErr error
	err := m.withMutationLock(ctx, func() error {
		if err := validatePluginName(name); err != nil {
			return fmt.Errorf("%w: %v", ErrInvalidConfig, err)
		}
		state, err := LoadState(m.stateDir())
		if err != nil {
			return err
		}
		rec, ok := state.activeRecord(name)
		if !ok || rec.Data == nil {
			return fmt.Errorf("%w: %s", ErrNotInstalled, name)
		}
		rawConfig, err := m.readConfigRaw()
		if err != nil {
			return err
		}
		entries, err := parseExternalPlugins(rawConfig)
		if err != nil {
			return err
		}
		var cfgEntry ExternalPlugin
		cfgPresent := false
		for _, ep := range entries {
			if strings.TrimSpace(ep.Name) == name {
				cfgEntry = ep
				cfgPresent = true
				break
			}
		}
		lockPath, err := m.lockfilePath()
		if err != nil {
			return err
		}
		lock, err := m.loadLockOrNew()
		if err != nil {
			return err
		}
		lockEntry, lockPresent := lock.Entry(name)

		snapID := state.nextSnapshot()
		snap := Snapshot{
			ID:                 snapID,
			Operation:          "remove",
			At:                 formatTime(m.now()),
			Previous:           cloneRecordData(rec.Data),
			StateSchemaVersion: rec.Data.StateSchemaVersion,
		}
		if cfgPresent {
			ce := cfgEntry
			snap.ConfigEntry = &ce
			snap.ConfigPresent = true
		}
		if lockPresent {
			le := lockEntry
			snap.LockEntry = &le
			snap.LockPresent = true
		}
		var artifactData, manifestData []byte
		artifactPath := filepath.FromSlash(rec.Data.ArtifactPath)
		if data, readErr := os.ReadFile(artifactPath); readErr == nil {
			artifactData = data
			snap.ArtifactPresent = true
			snap.ArtifactBackup = backupRelPath(name, snapID, ".wasm")
		} else if !errors.Is(readErr, os.ErrNotExist) {
			return fmt.Errorf("plugin pkgmgr: read installed artifact %s: %w", rec.Data.ArtifactPath, readErr)
		}
		manifestPath := filepath.FromSlash(rec.Data.ManifestPath)
		if data, readErr := os.ReadFile(manifestPath); readErr == nil {
			manifestData = data
			snap.ManifestPresent = true
			snap.ManifestBackup = backupRelPath(name, snapID, ".manifest.json")
		} else if !errors.Is(readErr, os.ErrNotExist) {
			return fmt.Errorf("plugin pkgmgr: read installed manifest %s: %w", rec.Data.ManifestPath, readErr)
		}

		history := append([]Snapshot{snap}, rec.History...)
		capped, pruned := capHistory(history, maxHistorySnapshots)
		newState := cloneState(state)
		newState.setRecord(Record{Name: name, Removed: true, History: capped})
		stateBytes, err := MarshalState(newState)
		if err != nil {
			return err
		}
		var newConfigBytes []byte
		if cfgPresent {
			newConfigBytes, err = editExternalPlugins(rawConfig, name, nil)
			if err != nil {
				return err
			}
			if err := m.validateConfigBytes(newConfigBytes); err != nil {
				return fmt.Errorf("%w: updated config rejected: %v", ErrInvalidConfig, err)
			}
		}
		var lockBytes []byte
		if lockPresent {
			removeLockEntry(lock, name)
			lockBytes, err = trust.MarshalLockfile(lock)
			if err != nil {
				return fmt.Errorf("plugin pkgmgr: marshal lockfile: %w", err)
			}
		}

		t, err := newTxn(m.stateDir(), "remove", name)
		if err != nil {
			return err
		}
		cleanupTxn := true
		defer func() {
			if cleanupTxn {
				t.cleanupStage()
			}
		}()
		if snap.ArtifactPresent {
			if err := t.write(backupAbsPath(m.stateDir(), snap.ArtifactBackup), artifactData, 0o600); err != nil {
				return err
			}
		}
		if snap.ManifestPresent {
			if err := t.write(backupAbsPath(m.stateDir(), snap.ManifestBackup), manifestData, 0o600); err != nil {
				return err
			}
		}
		for _, rel := range pruned {
			if err := t.remove(backupAbsPath(m.stateDir(), rel)); err != nil {
				return err
			}
		}
		if err := t.remove(artifactPath); err != nil {
			return err
		}
		if err := t.remove(manifestPath); err != nil {
			return err
		}
		if cfgPresent {
			if err := t.write(m.configPath, newConfigBytes, 0); err != nil {
				return err
			}
		}
		if lockPresent {
			if err := t.write(lockPath, lockBytes, lockFileMode(lockPath)); err != nil {
				return err
			}
		}
		if err := t.write(statePath(m.stateDir()), stateBytes, 0o600); err != nil {
			return err
		}
		if err := t.commit(ctx, m.txnHook); err != nil {
			if errors.Is(err, errCrashSimulated) {
				cleanupTxn = false
			}
			return err
		}
		cleanupTxn = false
		result = ChangeResult{
			Operation:      "remove",
			Plugin:         name,
			Status:         "removed",
			Changed:        true,
			FromVersion:    rec.Data.Version,
			Source:         rec.Data.Source,
			Registry:       rec.Data.Registry,
			ArtifactPath:   rec.Data.ArtifactPath,
			ManifestPath:   rec.Data.ManifestPath,
			ManifestSHA256: rec.Data.ManifestSHA256,
			ArtifactSHA256: rec.Data.ArtifactSHA256,
			KeyID:          rec.Data.KeyID,
			Constraint:     rec.Data.Constraint,
		}
		return nil
	})
	if err == nil {
		err = opErr
	}
	if err != nil {
		if !errors.Is(err, errCrashSimulated) {
			_ = m.appendAudit(AuditRecord{Operation: "remove", Plugin: name, Result: "error", Error: m.redact(err.Error())})
		}
		return result, err
	}
	if auditErr := m.appendAudit(AuditRecord{
		Operation: "remove", Plugin: name, Version: result.FromVersion, Source: result.Source,
		Registry: result.Registry, KeyID: result.KeyID, Result: "ok",
		ArtifactSHA256: result.ArtifactSHA256, ManifestSHA256: result.ManifestSHA256,
	}); auditErr != nil {
		return result, auditErr
	}
	return result, nil
}

// validateRollbackSnapshot 校验待恢复快照的元数据、备份哈希与信任策略。
//
// 回滚只应激活与快照记录完全一致且当前仍能通过 verify 的旧状态；缺失或
// 损坏的备份在提交事务前拒绝，现有状态不变。
func (m *Manager) validateRollbackSnapshot(name string, snap *Snapshot, artifactData, manifestData []byte) error {
	if snap == nil {
		return fmt.Errorf("%w: nil snapshot", ErrNoRollback)
	}
	if snap.Previous == nil {
		if snap.ArtifactPresent || snap.ManifestPresent || snap.ConfigPresent {
			return fmt.Errorf("%w: corrupt snapshot for %q (payload present without previous record)", ErrNoRollback, name)
		}
		if snap.LockPresent {
			if snap.LockEntry == nil || snap.LockEntry.Name != name {
				return fmt.Errorf("%w: corrupt snapshot lock entry for %q", ErrNoRollback, name)
			}
			temp := trust.NewLockfile()
			if err := temp.Set(*snap.LockEntry); err != nil {
				return fmt.Errorf("%w: corrupt snapshot lock entry for %q: %v", ErrNoRollback, name, err)
			}
		} else if snap.LockEntry != nil {
			return fmt.Errorf("%w: corrupt snapshot for %q (lock entry present without flag)", ErrNoRollback, name)
		}
		return nil
	}
	prev := snap.Previous
	if err := prev.validate(); err != nil {
		return fmt.Errorf("%w: corrupt snapshot metadata for %q: %v", ErrNoRollback, name, err)
	}
	if prev.Source != trust.SourceWASM {
		return fmt.Errorf("%w: corrupt snapshot source %q for %q", ErrNoRollback, prev.Source, name)
	}
	if !snap.ArtifactPresent || !snap.ManifestPresent || snap.ArtifactBackup == "" || snap.ManifestBackup == "" {
		return fmt.Errorf("%w: snapshot artifact/manifest backups missing for %q", ErrNoRollback, name)
	}
	if !snap.ConfigPresent || snap.ConfigEntry == nil {
		return fmt.Errorf("%w: snapshot config entry missing for %q", ErrNoRollback, name)
	}
	if !snap.LockPresent || snap.LockEntry == nil {
		return fmt.Errorf("%w: snapshot lock entry missing for %q", ErrNoRollback, name)
	}
	cfgEntry := snap.ConfigEntry.Normalize()
	if cfgEntry.Name != name || !pathsEqual(cfgEntry.Path, prev.ArtifactPath) || cfgEntry.Version != prev.Version {
		return fmt.Errorf("%w: snapshot config entry does not match metadata for %q", ErrNoRollback, name)
	}
	scope := prev.Scope
	if scope == "" {
		scope = string(core.ScopeAccount)
	}
	if cfgEntry.Scope != scope {
		return fmt.Errorf("%w: snapshot config scope %s differs from metadata scope %s for %q", ErrNoRollback, cfgEntry.Scope, scope, name)
	}
	expectedLock := trust.Entry{
		Name:           name,
		Version:        prev.Version,
		Source:         trust.SourceWASM,
		ManifestSHA256: prev.ManifestSHA256,
		ArtifactSHA256: prev.ArtifactSHA256,
		KeyID:          prev.KeyID,
		Signature:      prev.Signature,
	}
	if !lockEntriesEqual(*snap.LockEntry, expectedLock) {
		return fmt.Errorf("%w: snapshot lock entry does not match metadata for %q", ErrNoRollback, name)
	}
	if got := trust.HashBytes(artifactData); got != prev.ArtifactSHA256 {
		return fmt.Errorf("%w: rollback artifact backup checksum mismatch for %q: want %s got %s",
			ErrIntegrity, name, prev.ArtifactSHA256, got)
	}
	manifest, err := parseRegistryManifest(manifestData, name, prev.Version)
	if err != nil {
		return fmt.Errorf("%w: rollback manifest backup for %q: %v", ErrIntegrity, name, err)
	}
	if string(manifest.Scope) != scope {
		return fmt.Errorf("%w: rollback manifest scope %s differs from metadata scope %s for %q",
			ErrIntegrity, manifest.Scope, scope, name)
	}
	if len(cfgEntry.Capabilities) != len(manifest.Capabilities) {
		return fmt.Errorf("%w: rollback snapshot capabilities do not match manifest for %q", ErrIntegrity, name)
	}
	for i, capability := range manifest.Capabilities {
		if strings.TrimSpace(cfgEntry.Capabilities[i]) != string(capability) {
			return fmt.Errorf("%w: rollback snapshot capability %q differs from manifest for %q",
				ErrIntegrity, strings.TrimSpace(cfgEntry.Capabilities[i]), name)
		}
	}
	manifestHash, err := trust.HashManifest(manifest)
	if err != nil {
		return fmt.Errorf("%w: rollback manifest backup hash for %q: %v", ErrIntegrity, name, err)
	}
	if manifestHash != prev.ManifestSHA256 {
		return fmt.Errorf("%w: rollback manifest backup hash mismatch for %q: want %s got %s",
			ErrIntegrity, name, prev.ManifestSHA256, manifestHash)
	}
	tempLock := trust.NewLockfile()
	if err := tempLock.Set(expectedLock); err != nil {
		return fmt.Errorf("%w: invalid snapshot lock entry for %q: %v", ErrNoRollback, name, err)
	}
	policy, err := m.policyForLock(tempLock)
	if err != nil {
		return err
	}
	if err := policy.VerifyDescriptor(trust.Descriptor{
		Name: name, Version: prev.Version, Source: trust.SourceWASM,
	}, manifest, artifactData); err != nil {
		return fmt.Errorf("%w: rollback snapshot trust verification failed for %q: %v", ErrIntegrity, name, err)
	}
	return nil
}

// Rollback 恢复上一次 install/update/remove 前的制品、manifest、lockfile、
// 配置条目与元数据；恢复后的状态可通过离线 verify。
func (m *Manager) Rollback(ctx context.Context, name string) (ChangeResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	name = strings.TrimSpace(name)
	var result ChangeResult
	var opErr error
	err := m.withMutationLock(ctx, func() error {
		if err := validatePluginName(name); err != nil {
			return fmt.Errorf("%w: %v", ErrInvalidConfig, err)
		}
		state, err := LoadState(m.stateDir())
		if err != nil {
			return err
		}
		_, rec := state.findRecord(name)
		if rec == nil {
			return fmt.Errorf("%w: %s", ErrNotInstalled, name)
		}
		if len(rec.History) == 0 {
			return fmt.Errorf("%w: %s", ErrNoRollback, name)
		}
		snap := rec.History[0]
		remaining := append([]Snapshot(nil), rec.History[1:]...)
		currentActive := !rec.Removed && rec.Data != nil
		currentSchema := 0
		if currentActive {
			currentSchema = rec.Data.StateSchemaVersion
		} else {
			currentSchema = snap.StateSchemaVersion
		}
		targetSchema := 0
		if snap.Previous != nil {
			targetSchema = snap.Previous.StateSchemaVersion
		} else {
			targetSchema = snap.StateSchemaVersion
		}
		if currentSchema > targetSchema {
			// 新版本可能已经写入/迁移了更高 schema 的运行时状态；回滚到旧
			// 二进制/旧格式前显式拒绝，避免旧版本误读/覆盖新状态。
			return fmt.Errorf("%w: plugin %q runtime state schema current=%d rollback_target=%d",
				ErrRuntimeStateIncompatible, name, currentSchema, targetSchema)
		}

		rawConfig, err := m.readConfigRaw()
		if err != nil {
			return err
		}
		entries, err := parseExternalPlugins(rawConfig)
		if err != nil {
			return err
		}
		cfgPresent := false
		for _, ep := range entries {
			if strings.TrimSpace(ep.Name) == name {
				cfgPresent = true
				break
			}
		}
		lockPath, err := m.lockfilePath()
		if err != nil {
			return err
		}
		lock, err := m.loadLockOrNew()
		if err != nil {
			return err
		}
		_, lockPresent := lock.Entry(name)

		var restoredArtifact, restoredManifest []byte
		if snap.Previous != nil {
			if snap.ArtifactPresent {
				data, err := os.ReadFile(backupAbsPath(m.stateDir(), snap.ArtifactBackup))
				if err != nil {
					return fmt.Errorf("%w: plugin %q artifact backup %s: %v", ErrNoRollback, name, snap.ArtifactBackup, err)
				}
				restoredArtifact = data
			}
			if snap.ManifestPresent {
				data, err := os.ReadFile(backupAbsPath(m.stateDir(), snap.ManifestBackup))
				if err != nil {
					return fmt.Errorf("%w: plugin %q manifest backup %s: %v", ErrNoRollback, name, snap.ManifestBackup, err)
				}
				restoredManifest = data
			}
		}
		// 在进入事务前验证快照自身的哈希/签名/元数据一致性，避免损坏或被
		// 篡改的备份被激活；验证失败时当前已安装状态保持不变。
		if err := m.validateRollbackSnapshot(name, &snap, restoredArtifact, restoredManifest); err != nil {
			return err
		}

		// 配置变更。
		var newConfigBytes []byte
		configChanged := false
		if snap.ConfigPresent && snap.ConfigEntry != nil {
			entry := *snap.ConfigEntry
			newConfigBytes, err = editExternalPlugins(rawConfig, name, &entry)
			if err != nil {
				return err
			}
			if err := m.validateConfigBytes(newConfigBytes); err != nil {
				return fmt.Errorf("%w: rolled-back config rejected: %v", ErrInvalidConfig, err)
			}
			configChanged = true
		} else if cfgPresent {
			newConfigBytes, err = editExternalPlugins(rawConfig, name, nil)
			if err != nil {
				return err
			}
			if err := m.validateConfigBytes(newConfigBytes); err != nil {
				return fmt.Errorf("%w: rolled-back config rejected: %v", ErrInvalidConfig, err)
			}
			configChanged = true
		} else if snap.ConfigPresent && snap.ConfigEntry == nil {
			return fmt.Errorf("%w: corrupt snapshot config entry (present without data)", ErrNoRollback)
		}
		if configChanged && bytes.Equal(newConfigBytes, rawConfig) {
			configChanged = false
		}

		// lockfile 变更。
		var lockBytes []byte
		lockChanged := false
		wantLockEntry := snap.LockPresent && snap.LockEntry != nil
		if wantLockEntry {
			if err := lock.Set(*snap.LockEntry); err != nil {
				return fmt.Errorf("%w: invalid snapshot lockfile entry: %v", ErrNoRollback, err)
			}
			lockBytes, err = trust.MarshalLockfile(lock)
			if err != nil {
				return err
			}
			lockChanged = true
		} else if lockPresent {
			removeLockEntry(lock, name)
			lockBytes, err = trust.MarshalLockfile(lock)
			if err != nil {
				return err
			}
			lockChanged = true
		} else if snap.LockPresent {
			return fmt.Errorf("%w: corrupt snapshot lock entry (present without data)", ErrNoRollback)
		}

		// 重建 state 与清理不再引用的备份。
		var newState *State
		var cleanupRel []string
		if snap.Previous != nil {
			restoredData := cloneRecordData(snap.Previous)
			kept, pruned := capHistory(remaining, maxHistorySnapshots)
			cleanupRel = append(cleanupRel, pruned...)
			newState = cloneState(state)
			newState.setRecord(Record{Name: name, Data: restoredData, History: kept})
		} else {
			newState = cloneState(state)
			newState.deleteRecord(name)
			// remaining snapshots are no longer attached to any record.
			for _, s := range remaining {
				cleanupRel = append(cleanupRel, snapshotBackups(s)...)
			}
		}
		stateBytes, err := MarshalState(newState)
		if err != nil {
			return err
		}

		t, err := newTxn(m.stateDir(), "rollback", name)
		if err != nil {
			return err
		}
		cleanupTxn := true
		defer func() {
			if cleanupTxn {
				t.cleanupStage()
			}
		}()
		// 弹出快照自身的备份在恢复后不再需要。
		for _, rel := range []string{snap.ArtifactBackup, snap.ManifestBackup} {
			if rel != "" {
				if err := t.remove(backupAbsPath(m.stateDir(), rel)); err != nil {
					return err
				}
			}
		}
		if snap.Previous != nil {
			restored := snap.Previous
			restoredArtifactPath := filepath.FromSlash(restored.ArtifactPath)
			restoredManifestPath := filepath.FromSlash(restored.ManifestPath)
			if snap.ArtifactPresent {
				if err := t.write(restoredArtifactPath, restoredArtifact, 0o644); err != nil {
					return err
				}
			} else if err := t.remove(restoredArtifactPath); err != nil {
				return err
			}
			if snap.ManifestPresent {
				if err := t.write(restoredManifestPath, restoredManifest, 0o644); err != nil {
					return err
				}
			} else if err := t.remove(restoredManifestPath); err != nil {
				return err
			}
			if currentActive && rec.Data != nil {
				if !pathsEqual(rec.Data.ArtifactPath, restored.ArtifactPath) {
					if err := t.remove(filepath.FromSlash(rec.Data.ArtifactPath)); err != nil {
						return err
					}
				}
				if !pathsEqual(rec.Data.ManifestPath, restored.ManifestPath) {
					if err := t.remove(filepath.FromSlash(rec.Data.ManifestPath)); err != nil {
						return err
					}
				}
			}
		} else if currentActive && rec.Data != nil {
			if err := t.remove(filepath.FromSlash(rec.Data.ArtifactPath)); err != nil {
				return err
			}
			if err := t.remove(filepath.FromSlash(rec.Data.ManifestPath)); err != nil {
				return err
			}
		}
		for _, rel := range cleanupRel {
			if rel == snap.ArtifactBackup || rel == snap.ManifestBackup {
				continue
			}
			if err := t.remove(backupAbsPath(m.stateDir(), rel)); err != nil {
				return err
			}
		}
		if configChanged {
			if err := t.write(m.configPath, newConfigBytes, 0); err != nil {
				return err
			}
		}
		if lockChanged {
			if err := t.write(lockPath, lockBytes, lockFileMode(lockPath)); err != nil {
				return err
			}
		}
		if err := t.write(statePath(m.stateDir()), stateBytes, 0o600); err != nil {
			return err
		}
		if err := t.commit(ctx, m.txnHook); err != nil {
			if errors.Is(err, errCrashSimulated) {
				cleanupTxn = false
			}
			return err
		}
		cleanupTxn = false

		fromVersion := ""
		if currentActive && rec.Data != nil {
			fromVersion = rec.Data.Version
		}
		result = ChangeResult{
			Operation:   "rollback",
			Plugin:      name,
			Status:      "rolled-back",
			Changed:     true,
			FromVersion: fromVersion,
		}
		if snap.Previous != nil {
			result.Version = snap.Previous.Version
			result.Source = snap.Previous.Source
			result.Registry = snap.Previous.Registry
			result.ArtifactPath = snap.Previous.ArtifactPath
			result.ManifestPath = snap.Previous.ManifestPath
			result.ManifestSHA256 = snap.Previous.ManifestSHA256
			result.ArtifactSHA256 = snap.Previous.ArtifactSHA256
			result.KeyID = snap.Previous.KeyID
			result.Constraint = snap.Previous.Constraint
		}
		return nil
	})
	if err == nil {
		err = opErr
	}
	if err != nil {
		if !errors.Is(err, errCrashSimulated) {
			_ = m.appendAudit(AuditRecord{Operation: "rollback", Plugin: name, Result: "error", Error: m.redact(err.Error())})
		}
		return result, err
	}
	if auditErr := m.appendAudit(AuditRecord{
		Operation: "rollback", Plugin: name, Version: result.Version, Source: result.Source,
		Registry: result.Registry, KeyID: result.KeyID, Result: "ok",
		ArtifactSHA256: result.ArtifactSHA256, ManifestSHA256: result.ManifestSHA256,
		RestoredVersion: result.Version,
	}); auditErr != nil {
		return result, auditErr
	}
	return result, nil
}
