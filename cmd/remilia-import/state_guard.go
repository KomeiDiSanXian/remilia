package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/app"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

const (
	importStateBackendFile   = "file"
	importStateBackendSQLite = "sqlite"
)

// normalizeImportStateBackend 校验 -state-backend 并返回规范化名称。
func normalizeImportStateBackend(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", importStateBackendFile:
		return importStateBackendFile, nil
	case importStateBackendSQLite:
		return importStateBackendSQLite, nil
	default:
		return "", fmt.Errorf("unsupported state backend %q (want file or sqlite)", strings.TrimSpace(raw))
	}
}

// runtimeStateTarget 描述 v2 运行时读取该账号 state 时使用的后端与目录。
type runtimeStateTarget struct {
	Backend string
	Dir     string
}

// resolveRuntimeStateTarget 从 v2 配置解析指定账号的运行时 state 后端与目录（#647）。
//
// 与 internal/app.OpenStateStore 的路径规则保持一致：file 使用账号 state_dir；
// sqlite 在配置了全局 state.dir 时使用 <state.dir>/<tenant>/<platform>/<account>/，
// 否则使用账号 state_dir。memory/redis 不属于 remilia-import 支持的本地后端，
// 直接拒绝而不是让导入结果落在运行时永远读不到的位置。
func resolveRuntimeStateTarget(cfg *app.Config, ref identity.AccountRef) (runtimeStateTarget, error) {
	if cfg == nil {
		return runtimeStateTarget{}, errors.New("config is nil")
	}
	backend := strings.ToLower(strings.TrimSpace(cfg.State.Backend))
	if backend == "" {
		backend = "memory"
	}
	switch backend {
	case importStateBackendFile, importStateBackendSQLite:
	case "redis":
		return runtimeStateTarget{}, fmt.Errorf("config state.backend is %q, but remilia-import only supports local file or sqlite state; migrate Redis state with remilia backup/restore (docs/04-operations/BACKUP.md) instead of importing into a directory v2 will not read", backend)
	case "memory":
		return runtimeStateTarget{}, errors.New("config state.backend is \"memory\", which does not persist imported state; configure state.backend: file or sqlite before importing")
	default:
		return runtimeStateTarget{}, fmt.Errorf("config state.backend %q is not supported by remilia-import (want file or sqlite)", backend)
	}
	var account *app.AccountConfig
	for i := range cfg.Accounts {
		if cfg.Accounts[i].AccountRef() == ref {
			account = &cfg.Accounts[i]
			break
		}
	}
	if account == nil {
		return runtimeStateTarget{}, fmt.Errorf("account %s is not configured in config accounts[]", ref.Key())
	}
	dir := strings.TrimSpace(account.StateDir)
	if backend == importStateBackendSQLite {
		if root := strings.TrimSpace(cfg.State.Dir); root != "" {
			dir = filepath.Join(root, ref.Tenant, ref.Platform, ref.Account)
		}
	}
	if dir == "" {
		return runtimeStateTarget{}, fmt.Errorf("config has no state directory for account %s (set accounts[].state_dir or state.dir)", ref.Key())
	}
	return runtimeStateTarget{Backend: backend, Dir: filepath.Clean(dir)}, nil
}

// sameStateDir 比较两个 state 目录是否指向同一位置（不要求目录已存在）。
func sameStateDir(a, b string) bool {
	absA, errA := filepath.Abs(a)
	if errA != nil {
		absA = filepath.Clean(a)
	}
	absB, errB := filepath.Abs(b)
	if errB != nil {
		absB = filepath.Clean(b)
	}
	if runtime.GOOS == "windows" {
		return strings.EqualFold(absA, absB)
	}
	return absA == absB
}

// guardStateDirBackend 在写入/读取前拒绝明显的后端-目录冲突（#647）：
// file 后端不得写入已有 state.db 的目录，sqlite 后端不得读取/混入已有
// file-state JSON 快照的目录。只读检查，不创建/修改任何文件。
func guardStateDirBackend(dir, backend string) error {
	info, err := os.Stat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect state dir %s: %w", dir, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("state dir %s is not a directory", dir)
	}
	switch backend {
	case importStateBackendFile:
		for _, name := range []string{"state.db", "state.db-wal", "state.db-shm"} {
			path := filepath.Join(dir, name)
			if _, statErr := os.Stat(path); statErr == nil {
				return fmt.Errorf("state backend mismatch: target state dir %s contains SQLite file %q; runtime state.backend=sqlite reads state.db and would ignore file-state JSON; pass -state-backend sqlite (or -config <v2 config>), or use a separate state dir for file state", dir, name)
			} else if !errors.Is(statErr, os.ErrNotExist) {
				return fmt.Errorf("inspect state dir %s: %w", path, statErr)
			}
		}
	case importStateBackendSQLite:
		entries, err := os.ReadDir(dir)
		if err != nil {
			return fmt.Errorf("inspect state dir %s: %w", dir, err)
		}
		for _, entry := range entries {
			if entry.IsDir() || strings.HasPrefix(entry.Name(), ".") || !strings.HasSuffix(entry.Name(), ".json") {
				continue
			}
			path := filepath.Join(dir, entry.Name())
			raw, readErr := os.ReadFile(path)
			if readErr != nil {
				return fmt.Errorf("inspect state dir %s: %w", path, readErr)
			}
			var probe struct {
				Namespace string                      `json:"namespace"`
				Entries   map[string]jsonx.RawMessage `json:"entries"`
			}
			if jsonx.Unmarshal(raw, &probe) != nil {
				continue
			}
			if probe.Namespace != "" && probe.Entries != nil {
				return fmt.Errorf("state backend mismatch: target state dir %s contains file-state snapshot %q (namespace %q); runtime state.backend=sqlite reads state.db and would ignore those files; pass -state-backend file (or -config <v2 config>), or use a fresh state dir for sqlite state", dir, entry.Name(), probe.Namespace)
			}
		}
	}
	return nil
}
