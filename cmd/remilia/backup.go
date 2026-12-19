package main

import (
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/KomeiDiSanXian/remilia/v2/backup"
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
	fmt.Fprintln(w, "  remilia backup create --out <archive> [--config path] [--account tenant/platform/account] [--offline | --lease-protected] [--include-media] [--include-cache]")
	fmt.Fprintln(w, "  remilia backup verify --archive <archive> [--config path]")
	fmt.Fprintln(w, "  remilia backup restore --archive <archive> [--config path] [--account tenant/platform/account] [--dry-run] [--overwrite] [--offline | --lease-protected]")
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
		return "scheduler", backup.KindState
	case ns == "permission" || ns == "permission-import" || strings.HasPrefix(ns, "permission/"):
		return "permission", backup.KindState
	case ns == "acl" || strings.HasPrefix(ns, "acl/"):
		return "acl", backup.KindState
	case ns == "cache" || strings.HasPrefix(ns, "cache/") ||
		ns == "rebuildable" || strings.HasPrefix(ns, "rebuildable/"):
		return "rebuildable", backup.KindRebuildable
	case strings.HasPrefix(ns, "wasm/") || knownPluginStateNamespace(ns):
		return "plugin-state", backup.KindState
	default:
		return "state", backup.KindState
	}
}

func knownPluginStateNamespace(ns string) bool {
	base := ns
	if i := strings.IndexAny(base, "/:"); i >= 0 {
		base = base[:i]
	}
	switch base {
	case "welcome", "customcommands", "autoresponder", "keywordfilter", "broadcast",
		"antispam", "ratelimit", "remind", "stats", "subscription", "verifycode",
		"moderation", "updater", "pluginctrl", "interactions", "i18n", "identity",
		"connector", "ai", "ai.kb", "permission", "acl", "fsm", "scheduler":
		return true
	default:
		return false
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
