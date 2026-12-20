package main

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/KomeiDiSanXian/remilia/v2/internal/app"
	"github.com/KomeiDiSanXian/remilia/v2/state/encrypted"
)

type rekeyPluginScopeReport struct {
	Scope           string                 `json:"scope"`
	Store           string                 `json:"store,omitempty"`
	Skipped         string                 `json:"skipped,omitempty"`
	Scanned         int                    `json:"scanned"`
	Migrated        int                    `json:"migrated"`
	AlreadyActive   int                    `json:"already_active"`
	LegacyPlaintext int                    `json:"legacy_plaintext"`
	WouldMigrate    int                    `json:"would_migrate,omitempty"`
	Failed          int                    `json:"failed"`
	Verified        bool                   `json:"verified"`
	Namespaces      []rekeyNamespaceReport `json:"namespaces"`
	Error           string                 `json:"error,omitempty"`
}

func pluginScopeReencryptLocation(cfg *app.Config) string {
	backend := normalizeStateBackend(cfg.State.Backend)
	switch backend {
	case "file", "sqlite":
		return app.PluginScopeArtifactPath(cfg, app.PluginScopeStoreSpec{})
	case "redis":
		prefix := app.PluginScopeRedisPrefixOrDefault(app.PluginScopeStoreSpec{})
		return "prefix " + prefix
	default:
		return backend
	}
}

// reencryptPluginScope 扫描/迁移/校验 node/cluster 插件作用域状态（scope
// "plugin-state"，#677）。缺失 file/sqlite 工件与未启用 encrypt_state 均按成功
// no-op 报告，绝不创建缺失目录/文件。
func reencryptPluginScope(ctx context.Context, cfg *app.Config, opts stateReencryptOptions) (*rekeyPluginScopeReport, error) {
	report := &rekeyPluginScopeReport{
		Scope:      app.PluginScopeEncryptionScope,
		Store:      pluginScopeReencryptLocation(cfg),
		Namespaces: make([]rekeyNamespaceReport, 0),
	}
	if cfg == nil {
		report.Failed = 1
		report.Error = "config is nil"
		return report, errors.New("config is nil")
	}
	if !cfg.EncryptsState() {
		report.Skipped = "encrypt_state disabled"
		report.Verified = true
		return report, nil
	}
	backend := normalizeStateBackend(cfg.State.Backend)
	spec := app.PluginScopeStoreSpec{}
	switch backend {
	case "file", "sqlite":
		path := app.PluginScopeArtifactPath(cfg, spec)
		if path == "" {
			report.Skipped = "plugin-scope store not initialized"
			report.Verified = true
			return report, nil
		}
		exists, err := pluginScopeExists(cfg, spec)
		if err != nil {
			report.Failed = 1
			report.Error = redactWithConfig(cfg, err.Error())
			return report, err
		}
		if !exists {
			report.Skipped = "plugin-scope store not initialized"
			report.Verified = true
			return report, nil
		}
	case "memory":
		report.Skipped = "plugin-scope store not initialized"
		report.Verified = true
		return report, nil
	}
	store, closeStore, openErr := app.OpenPluginScopeStore(ctx, cfg, spec)
	if openErr != nil {
		wrapped := fmt.Errorf("open plugin-scope state: %w", openErr)
		report.Failed = 1
		report.Error = redactWithConfig(cfg, wrapped.Error())
		return report, wrapped
	}
	enc, ok := store.(*encrypted.Store)
	if !ok {
		_ = closeStore()
		wrapped := fmt.Errorf("plugin-scope state store %T is not wrapped with state/encrypted", store)
		report.Failed = 1
		report.Error = redactWithConfig(cfg, wrapped.Error())
		return report, wrapped
	}
	namespaces, listErr := enc.ListNamespaces(ctx)
	if listErr != nil {
		_ = closeStore()
		wrapped := fmt.Errorf("list plugin-scope namespaces: %w", listErr)
		report.Failed = 1
		report.Error = redactWithConfig(cfg, wrapped.Error())
		return report, wrapped
	}
	sort.Strings(namespaces)
	var errs []error
	failed := false
	for _, ns := range namespaces {
		if err := ctx.Err(); err != nil {
			errs = append(errs, err)
			failed = true
			break
		}
		nsReport := rekeyNamespaceReport{Namespace: ns}
		migrated, migErr := enc.MigrateNamespaceWithOptions(ctx, ns, encrypted.MigrateOptions{DryRun: opts.DryRun})
		nsReport.Scanned = migrated.Scanned
		nsReport.Migrated = migrated.Migrated
		nsReport.AlreadyActive = migrated.AlreadyActive
		nsReport.LegacyPlaintext = migrated.LegacyPlaintext
		nsReport.WouldMigrate = migrated.WouldMigrate
		if migErr != nil {
			nsReport.Failed = 1
			nsReport.Error = redactWithConfig(cfg, migErr.Error())
			failed = true
			errs = append(errs, fmt.Errorf("plugin-scope namespace %s: %w", ns, migErr))
		} else if !opts.DryRun {
			if _, verifyErr := enc.VerifyNamespace(ctx, ns); verifyErr != nil {
				nsReport.Failed = 1
				nsReport.Error = redactWithConfig(cfg, verifyErr.Error())
				failed = true
				errs = append(errs, fmt.Errorf("plugin-scope namespace %s verify: %w", ns, verifyErr))
			} else {
				nsReport.Verified = true
			}
		}
		report.Namespaces = append(report.Namespaces, nsReport)
		report.Scanned += nsReport.Scanned
		report.Migrated += nsReport.Migrated
		report.AlreadyActive += nsReport.AlreadyActive
		report.LegacyPlaintext += nsReport.LegacyPlaintext
		report.WouldMigrate += nsReport.WouldMigrate
		report.Failed += nsReport.Failed
	}
	if closeErr := closeStore(); closeErr != nil {
		failed = true
		report.Failed++
		if report.Error == "" {
			report.Error = redactWithConfig(cfg, closeErr.Error())
		}
		errs = append(errs, fmt.Errorf("close plugin-scope state: %w", closeErr))
	}
	if failed && report.Error == "" {
		report.Error = "one or more plugin-scope namespaces failed"
	}
	if failed || report.Failed > 0 {
		if report.Error == "" && len(errs) > 0 {
			report.Error = redactWithConfig(cfg, strings.Join(errStrings(errs), "; "))
		}
	}
	report.Verified = !opts.DryRun && !failed && report.Failed == 0
	return report, errors.Join(errs...)
}

func errStrings(errs []error) []string {
	out := make([]string, 0, len(errs))
	for _, err := range errs {
		if err != nil {
			out = append(out, err.Error())
		}
	}
	return out
}
