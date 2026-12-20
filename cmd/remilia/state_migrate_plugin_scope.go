package main

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/KomeiDiSanXian/remilia/v2/internal/app"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/state/filestore"
	"github.com/KomeiDiSanXian/remilia/v2/state/migrate"
)

type pluginScopeMigrateResult struct {
	Checked         bool
	SourceRecords   int
	Written         int
	AlreadyMigrated bool
	Verified        bool
	Checksum        string
}

func buildPluginScopeMigrateSpec(cfg *app.Config, backend, rootDir, addr, username, password, prefix string) app.PluginScopeStoreSpec {
	return app.PluginScopeStoreSpec{
		Backend:  backend,
		RootDir:  rootDir,
		Addr:     addr,
		Username: username,
		Password: password,
		Prefix:   prefix,
	}
}

// migratePluginScopeState 迁移 node/cluster 插件作用域基础存储（#677）。
//
// 与账号迁移共用同一 from/to 后端覆盖参数与原子 ReplaceScope 校验；file/sqlite
// 布局为 <root>/plugin-scope 与 <root>/plugin-scope.db，Redis 默认使用
// plugin-state: 前缀（可由 --from-plugin-prefix/--to-plugin-prefix 覆盖）。
// 源不存在且目标不存在/为空时是无操作成功；目标存在冲突或校验失败时 fail closed。
func migratePluginScopeState(ctx context.Context, cfg *app.Config, fromBackend, toBackend string, opts stateMigrateOptions, stdout io.Writer) (pluginScopeMigrateResult, error) {
	var result pluginScopeMigrateResult
	fromSpec := buildPluginScopeMigrateSpec(cfg, fromBackend, opts.FromDir, opts.FromAddr, opts.FromUsername, opts.FromPassword, opts.FromPluginPrefix)
	toSpec := buildPluginScopeMigrateSpec(cfg, toBackend, opts.ToDir, opts.ToAddr, opts.ToUsername, opts.ToPassword, opts.ToPluginPrefix)

	sourceExists, err := pluginScopeExists(cfg, fromSpec)
	if err != nil {
		return result, fmt.Errorf("inspect source plugin-scope store: %w", err)
	}
	destExists, err := pluginScopeExists(cfg, toSpec)
	if err != nil {
		return result, fmt.Errorf("inspect destination plugin-scope store: %w", err)
	}
	if !sourceExists && !destExists {
		return result, nil
	}

	var (
		srcStore state.Store
		closeSrc = func() error { return nil }
		dstStore state.Store
		closeDst = func() error { return nil }
	)
	if sourceExists {
		if fromBackend == "file" {
			path := app.PluginScopeArtifactPath(cfg, fromSpec)
			if err := filestore.RecoverDir(path); err != nil {
				return result, fmt.Errorf("recover source plugin-scope store: %w", err)
			}
		}
		srcStore, closeSrc, err = app.OpenPluginScopeStore(ctx, cfg, fromSpec)
		if err != nil {
			return result, fmt.Errorf("open source plugin-scope backend %s: %w", fromBackend, err)
		}
		defer func() { _ = closeSrc() }()
		srcEntries, snapErr := state.SnapshotAll(ctx, srcStore)
		if snapErr != nil {
			return result, fmt.Errorf("read source plugin-scope backend %s: %w", fromBackend, snapErr)
		}
		if err := validateMigrateSourceSchema(srcEntries); err != nil {
			return result, fmt.Errorf("validate source plugin-scope schema: %w", err)
		}
		if len(srcEntries) == 0 && !destExists {
			return result, nil
		}
	} else {
		// 源不存在但目标有遗留工件：使用空源运行迁移以报告目标冲突（不静默清空）。
		srcStore = state.NewMemory()
	}

	if opts.DryRun && !destExists {
		dstStore = state.NewMemory()
	} else if opts.DryRun && destExists && (toBackend == "file" || toBackend == "sqlite") {
		if toBackend == "file" {
			if path := app.PluginScopeArtifactPath(cfg, toSpec); path != "" {
				if err := filestore.RecoverDir(path); err != nil {
					return result, fmt.Errorf("recover destination plugin-scope store: %w", err)
				}
			}
		}
		dstStore, closeDst, err = app.OpenPluginScopeStore(ctx, cfg, toSpec)
		if err != nil {
			return result, fmt.Errorf("open destination plugin-scope backend %s: %w", toBackend, err)
		}
		defer func() { _ = closeDst() }()
	} else {
		if (toBackend == "file" || toBackend == "sqlite") && app.PluginScopeArtifactPath(cfg, toSpec) == "" {
			return result, fmt.Errorf("destination plugin-scope backend %s requires --to-dir or state.dir", toBackend)
		}
		if toBackend == "file" {
			if path := app.PluginScopeArtifactPath(cfg, toSpec); path != "" {
				if err := filestore.RecoverDir(path); err != nil {
					return result, fmt.Errorf("recover destination plugin-scope store: %w", err)
				}
			}
		}
		dstStore, closeDst, err = app.OpenPluginScopeStore(ctx, cfg, toSpec)
		if err != nil {
			if errors.Is(err, state.ErrNotFound) {
				return result, err
			}
			return result, fmt.Errorf("open destination plugin-scope backend %s: %w", toBackend, err)
		}
		defer func() { _ = closeDst() }()
	}

	runResult, runErr := migrate.Run(ctx, srcStore, dstStore, migrate.Options{DryRun: opts.DryRun})
	if runErr != nil {
		return result, fmt.Errorf("migrate plugin-scope: %w", runErr)
	}
	result.Checked = runResult.SourceRecords > 0 || runResult.DestinationRecordsBefore > 0
	result.SourceRecords = runResult.SourceRecords
	result.Written = runResult.RecordsWritten
	result.AlreadyMigrated = runResult.AlreadyMigrated
	result.Verified = runResult.Verified
	result.Checksum = runResult.Checksum
	if !result.Checked {
		return result, nil
	}
	if !runResult.Verified && !opts.DryRun {
		return result, fmt.Errorf("migrate plugin-scope: %w: destination verification did not pass", migrate.ErrVerification)
	}
	if opts.DryRun {
		fmt.Fprintf(stdout, "dry-run: plugin_scope source_records=%d dest_records_before=%d would_write=%d skipped=%d already_migrated=%t checksum=%s\n",
			runResult.SourceRecords, runResult.DestinationRecordsBefore, runResult.RecordsWritten, runResult.RecordsSkipped, runResult.AlreadyMigrated, runResult.Checksum)
	} else if runResult.AlreadyMigrated {
		fmt.Fprintf(stdout, "already-migrated plugin_scope records=%d verified=%t checksum=%s\n",
			runResult.SourceRecords, runResult.Verified, runResult.Checksum)
	} else {
		fmt.Fprintf(stdout, "migrated plugin_scope records=%d written=%d skipped=%d verified=%t checksum=%s\n",
			runResult.SourceRecords, runResult.RecordsWritten, runResult.RecordsSkipped, runResult.Verified, runResult.Checksum)
	}
	return result, nil
}
