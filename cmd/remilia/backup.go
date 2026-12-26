package main

import (
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/KomeiDiSanXian/remilia/v2/backup"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

// runBackupCommand 执行 `remilia backup <create|verify|restore>`；返回进程退出码：
// 0 成功、1 运行/校验失败、2 用法错误。
func runBackupCommand(args []string, stdout, stderr io.Writer) int {
	return runBackupCommandContext(context.Background(), args, stdout, stderr)
}

func runBackupCommandContext(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		printBackupUsage(stderr)
		return 2
	}
	switch args[0] {
	case "create":
		return runBackupCreate(ctx, args[1:], stdout, stderr)
	case "verify":
		return runBackupVerify(ctx, args[1:], stdout, stderr)
	case "restore":
		return runBackupRestore(ctx, args[1:], stdout, stderr)
	case "-h", "--help", "help":
		printBackupUsage(stdout)
		return 0
	default:
		fmt.Fprintf(stderr, "backup: unknown subcommand %q\n", args[0])
		printBackupUsage(stderr)
		return 2
	}
}

func printBackupUsage(w io.Writer) {
	fmt.Fprintln(w, "usage:")
	fmt.Fprintln(w, "  remilia backup create --out <archive> [--config path] [--account tenant/platform/account] [--offline | --lease-protected] [--include-media] [--include-cache] [--include-plugin-scope]")
	fmt.Fprintln(w, "  remilia backup verify --archive <archive> [--config path] [--json]")
	fmt.Fprintln(w, "  remilia backup restore --archive <archive> [--config path] [--account tenant/platform/account] [--dry-run] [--overwrite] [--offline | --lease-protected] [--remap-node-scope] [--audit-path path]")
}

// classifyStateNamespace 把账号内逻辑 namespace 映射到稳定组件分类。
//
// 默认排除的可重建缓存命名为 rebuildable（namespace cache/rebuildable 前缀）；
// 媒体目录是节点级独立组件，不混入状态组件。
func classifyStateNamespace(ns string) (string, string) {
	switch {
	case ns == "fsm" || ns == "fsm-end" || strings.HasPrefix(ns, "fsm/"):
		return "fsm", backup.KindState
	case ns == "scheduler" || strings.HasPrefix(ns, "scheduler/") ||
		ns == "job" || strings.HasPrefix(ns, "job/") ||
		ns == "jobs" || strings.HasPrefix(ns, "jobs/"):
		// jobs 由 builtin/jobs 声明；保留 scheduler 组件名兼容既有归档。
		return "scheduler", backup.KindState
	case ns == "permission" || ns == "permission-import" || strings.HasPrefix(ns, "permission/"):
		return "permission", backup.KindState
	case ns == "acl" || strings.HasPrefix(ns, "acl/"):
		return "acl", backup.KindState
	case ns == "cache" || strings.HasPrefix(ns, "cache/") ||
		ns == "rebuildable" || strings.HasPrefix(ns, "rebuildable/"):
		return "rebuildable", backup.KindRebuildable
	case strings.HasPrefix(ns, "wasm/") || strings.HasPrefix(ns, "plugin/"):
		return "plugin-state", backup.KindState
	default:
		if decl, ok := plugin.BuiltinStateNamespaceInfo(ns); ok {
			if decl.Rebuildable {
				return "rebuildable", backup.KindRebuildable
			}
			return "plugin-state", backup.KindState
		}
		return "state", backup.KindState
	}
}

// stateNamespaceKnown 报告 namespace 是否由核心/内置插件显式声明。
// 未知 namespace 仍按默认 state 组件归档（不静默丢失），但会在 create 输出中告警。
func stateNamespaceKnown(ns string) bool {
	switch {
	case ns == "fsm" || ns == "fsm-end" || strings.HasPrefix(ns, "fsm/"):
		return true
	case ns == "scheduler" || strings.HasPrefix(ns, "scheduler/") ||
		ns == "job" || strings.HasPrefix(ns, "job/") ||
		ns == "jobs" || strings.HasPrefix(ns, "jobs/"):
		return true
	case ns == "permission" || ns == "permission-import" || strings.HasPrefix(ns, "permission/"),
		ns == "acl" || strings.HasPrefix(ns, "acl/"),
		ns == "cache" || strings.HasPrefix(ns, "cache/"),
		ns == "rebuildable" || strings.HasPrefix(ns, "rebuildable/"),
		strings.HasPrefix(ns, "wasm/"),
		strings.HasPrefix(ns, "plugin/"),
		strings.HasPrefix(ns, "connector:"):
		return true
	default:
		_, ok := plugin.BuiltinStateNamespaceInfo(ns)
		return ok
	}
}

func stateEntryFromBackup(rec backup.StateRecord) state.Entry {
	return rec.ToEntry()
}

func backupRecordFromState(entry state.Entry) backup.StateRecord {
	rec := backup.StateRecord{Namespace: entry.Namespace, Key: entry.Key, Value: state.CloneValue(entry.Value)}
	if entry.ExpiresAt != nil {
		t := entry.ExpiresAt.UTC()
		rec.ExpiresAt = &t
	}
	return rec
}
