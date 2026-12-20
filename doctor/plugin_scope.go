package doctor

import (
	"context"
	"fmt"
	"strings"
)

// PluginScopeConfig 投影 node/cluster 插件作用域状态存储诊断（#677）。
//
// 仅在存在插件作用域工件或配置了 Redis 后端时由调用方启用，避免没有该状态
// 的既有部署改变 doctor 检查数量；Inspect 只读且不包含密钥材料。
type PluginScopeConfig struct {
	Enabled bool
	Inspect func(ctx context.Context) PluginScopeStatus
}

// PluginScopeStatus 是插件作用域状态存储的只读诊断投影。
type PluginScopeStatus struct {
	Backend                 string
	Location                string
	Present                 bool
	Records                 int
	Namespaces              []string
	Encrypted               bool
	ActiveKeyID             string
	KeyIDs                  []string
	ActiveKeyRecords        int
	OldKeyRecords           int
	UnknownKeyRecords       int
	PlaintextRecords        int
	IncompatibleRecords     int
	InvalidNamespaceRecords int
	Leftover                bool
	LeftoverPaths           []string
	AllowLegacyPlaintext    bool
	Error                   string
}

func (s PluginScopeStatus) details() map[string]any {
	out := map[string]any{
		"backend":                   s.Backend,
		"location":                  s.Location,
		"present":                   s.Present,
		"records":                   s.Records,
		"encrypted":                 s.Encrypted,
		"active_key_records":        s.ActiveKeyRecords,
		"old_key_records":           s.OldKeyRecords,
		"unknown_key_records":       s.UnknownKeyRecords,
		"plaintext_records":         s.PlaintextRecords,
		"incompatible_records":      s.IncompatibleRecords,
		"invalid_namespace_records": s.InvalidNamespaceRecords,
		"leftover":                  s.Leftover,
	}
	if len(s.Namespaces) > 0 {
		out["namespaces"] = append([]string(nil), s.Namespaces...)
	}
	if s.ActiveKeyID != "" {
		out["active_key_id"] = s.ActiveKeyID
	}
	if len(s.KeyIDs) > 0 {
		out["key_ids"] = append([]string(nil), s.KeyIDs...)
	}
	if len(s.LeftoverPaths) > 0 {
		out["leftover_paths"] = append([]string(nil), s.LeftoverPaths...)
	}
	return out
}

func (s *session) checkPluginScopeState(ctx context.Context) Check {
	psc := s.cfg.PluginScope
	status := PluginScopeStatus{}
	if psc != nil && psc.Inspect != nil {
		status = psc.Inspect(ctx)
	}
	details := status.details()
	if status.Error != "" {
		check := failCheck("plugin-scope state inspection failed: %s", status.Error)
		check.Hint = "verify state.backend/state.dir and plugin-scope store permissions; doctor only reads the store"
		check.Details = details
		return check
	}
	if status.IncompatibleRecords > 0 {
		check := failCheck("plugin-scope state has %d incompatible/corrupt encrypted record(s)", status.IncompatibleRecords)
		check.Hint = "keep the key that encrypted these records or repair/restore plugin-scope state; do not remove keys until verified"
		check.Details = details
		return check
	}
	if status.OldKeyRecords > 0 || status.UnknownKeyRecords > 0 {
		check := failCheck("plugin-scope state has %d old-key and %d unknown-key record(s); run remilia state reencrypt --config <path> --dry-run then apply",
			status.OldKeyRecords, status.UnknownKeyRecords)
		check.Hint = "run remilia state reencrypt --config <path> --offline (it migrates Scope plugin-state records), then remove the old key"
		check.Details = details
		return check
	}
	if status.InvalidNamespaceRecords > 0 {
		check := failCheck("plugin-scope state has %d record(s) outside @node/<id>/ or @cluster/ namespaces", status.InvalidNamespaceRecords)
		check.Hint = "inspect leftover plugin-scope data; only @node/<id>/... and @cluster/... records belong in the plugin-scope store"
		check.Details = details
		return check
	}
	if status.Leftover {
		check := failCheck("leftover plugin-scope state artifact(s) detected: %s", strings.Join(status.LeftoverPaths, ", "))
		check.Hint = "after verifying migration with remilia state migrate, remove the old backend plugin-scope artifact; backup/restore covers it with --include-plugin-scope"
		check.Details = details
		return check
	}
	if status.PlaintextRecords > 0 {
		if status.AllowLegacyPlaintext {
			check := passCheck("plugin-scope state has %d legacy plaintext record(s) (allowed by allow_legacy_plaintext); run remilia state reencrypt --offline to migrate",
				status.PlaintextRecords)
			check.Hint = "remilia state reencrypt migrates legacy plaintext plugin-scope records to the active key"
			check.Details = details
			return check
		}
		check := failCheck("plugin-scope state has %d plaintext record(s) while allow_legacy_plaintext is false", status.PlaintextRecords)
		check.Hint = "run remilia state reencrypt --config <path> --offline to encrypt plugin-scope records with the active key"
		check.Details = details
		return check
	}
	if !status.Present {
		check := skipCheck("plugin-scope state is empty or not initialized")
		check.Details = details
		return check
	}
	check := passCheck("plugin-scope state ok: %d record(s) across %d namespace(s)", status.Records, len(status.Namespaces))
	if status.Encrypted {
		check.Message += fmt.Sprintf(" (active_key_records=%d)", status.ActiveKeyRecords)
	}
	check.Details = details
	return check
}
