package main

import (
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/KomeiDiSanXian/remilia/v2/internal/app"
)

type pluginScopeStorageReport struct {
	bucketState
	Backend                 string   `json:"backend"`
	Location                string   `json:"location,omitempty"`
	Present                 bool     `json:"present"`
	Records                 int      `json:"records"`
	Namespaces              []string `json:"namespaces,omitempty"`
	Encrypted               bool     `json:"encrypted"`
	ActiveKeyID             string   `json:"active_key_id,omitempty"`
	KeyIDs                  []string `json:"key_ids,omitempty"`
	ActiveKeyRecords        int      `json:"active_key_records"`
	OldKeyRecords           int      `json:"old_key_records"`
	UnknownKeyRecords       int      `json:"unknown_key_records"`
	PlaintextRecords        int      `json:"plaintext_records"`
	IncompatibleRecords     int      `json:"incompatible_records"`
	InvalidNamespaceRecords int      `json:"invalid_namespace_records"`
	Leftover                bool     `json:"leftover"`
	LeftoverPaths           []string `json:"leftover_paths,omitempty"`
}

func inspectStoragePluginScope(ctx context.Context, cfg *app.Config) *pluginScopeStorageReport {
	res := app.InspectPluginScopeState(ctx, cfg, app.PluginScopeStoreSpec{})
	if !res.Present && !res.Leftover && res.Error == "" && !res.HasFindings() {
		return nil
	}
	report := &pluginScopeStorageReport{
		Backend:                 res.Backend,
		Location:                res.Location,
		Present:                 res.Present,
		Records:                 res.Records,
		Namespaces:              append([]string(nil), res.Namespaces...),
		Encrypted:               res.Encrypted,
		ActiveKeyID:             res.ActiveKeyID,
		KeyIDs:                  append([]string(nil), res.KeyIDs...),
		ActiveKeyRecords:        res.ActiveKeyRecords,
		OldKeyRecords:           res.OldKeyRecords,
		UnknownKeyRecords:       res.UnknownKeyRecords,
		PlaintextRecords:        res.PlaintextRecords,
		IncompatibleRecords:     res.IncompatibleRecords,
		InvalidNamespaceRecords: res.InvalidNamespaceRecords,
		Leftover:                res.Leftover,
		LeftoverPaths:           append([]string(nil), res.LeftoverPaths...),
	}
	switch {
	case res.Error != "" || res.IncompatibleRecords > 0:
		report.Status = "error"
		if res.Error != "" {
			report.Error = res.Error
		} else {
			report.Error = fmt.Sprintf("%d incompatible/corrupt encrypted plugin-scope record(s)", res.IncompatibleRecords)
		}
	case res.OldKeyRecords > 0 || res.UnknownKeyRecords > 0 || res.PlaintextRecords > 0 ||
		res.InvalidNamespaceRecords > 0 || res.Leftover:
		report.Status = "warning"
	default:
		report.Status = "healthy"
	}
	return report
}

func printPluginScopeStorageReport(w io.Writer, report *pluginScopeStorageReport) {
	if report == nil {
		return
	}
	fmt.Fprintf(w, "plugin_scope status=%s backend=%s location=%s records=%d namespaces=%d present=%t leftover=%t plaintext=%d old_key=%d unknown_key=%d incompatible=%d invalid_namespace=%d active_key=%d\n",
		report.Status, report.Backend, report.Location, report.Records, len(report.Namespaces),
		report.Present, report.Leftover, report.PlaintextRecords, report.OldKeyRecords,
		report.UnknownKeyRecords, report.IncompatibleRecords, report.InvalidNamespaceRecords,
		report.ActiveKeyRecords)
	if len(report.LeftoverPaths) > 0 {
		fmt.Fprintf(w, "  plugin_scope_leftover_paths=%s\n", strings.Join(report.LeftoverPaths, ","))
	}
	if report.Error != "" {
		fmt.Fprintf(w, "  plugin_scope error=%s\n", report.Error)
	}
}
