package pkgmgr

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

const (
	// JournalSchema 是事务日志 schema。
	JournalSchema    = 1
	journalPrepared  = "prepared"
	journalCommitted = "committed"
)

var errCrashSimulated = errors.New("plugin pkgmgr: simulated crash")

// RecoveryResult 描述一次启动恢复的结果。
type RecoveryResult struct {
	Recovered bool   `json:"recovered"`
	Action    string `json:"action,omitempty"`
	Operation string `json:"operation,omitempty"`
	Plugin    string `json:"plugin,omitempty"`
}

type fileOp struct {
	Path      string `json:"path"`
	Mode      uint32 `json:"mode"`
	OldExists bool   `json:"old_exists"`
	NewExists bool   `json:"new_exists"`
	OldFile   string `json:"old_file,omitempty"`
	NewFile   string `json:"new_file,omitempty"`
}

type journal struct {
	Schema    int      `json:"schema"`
	ID        string   `json:"id"`
	Operation string   `json:"operation"`
	Plugin    string   `json:"plugin,omitempty"`
	State     string   `json:"state"`
	StageDir  string   `json:"stage_dir"`
	Ops       []fileOp `json:"ops"`
}

// txn 收集一次变更的全部文件写入与删除，并在 journal 保护下原子提交。
type txn struct {
	stateDir  string
	id        string
	operation string
	plugin    string
	stageDir  string
	stageRel  string
	ops       []fileOp
	targets   map[string]struct{}
}

// txnHook 仅用于测试注入故障/崩溃点；生产环境为 nil。
type txnHook func(event string, index int, path string) error

func newTxn(stateDir, operation, plugin string) (*txn, error) {
	tmpRoot := filepath.Join(stateDir, "tmp")
	if err := os.MkdirAll(tmpRoot, 0o700); err != nil {
		return nil, fmt.Errorf("plugin pkgmgr: create state tmp dir: %w", err)
	}
	stageDir, err := os.MkdirTemp(tmpRoot, "txn-")
	if err != nil {
		return nil, fmt.Errorf("plugin pkgmgr: create transaction staging dir: %w", err)
	}
	id := filepath.Base(stageDir)
	rel, err := filepath.Rel(stateDir, stageDir)
	if err != nil || strings.HasPrefix(rel, "..") {
		_ = os.RemoveAll(stageDir)
		return nil, fmt.Errorf("plugin pkgmgr: invalid staging dir: %w", err)
	}
	return &txn{
		stateDir:  stateDir,
		id:        id,
		operation: operation,
		plugin:    plugin,
		stageDir:  stageDir,
		stageRel:  filepath.ToSlash(rel),
		ops:       make([]fileOp, 0, 8),
		targets:   make(map[string]struct{}, 8),
	}, nil
}

// cleanupStage 仅在 state_dir 中不存在 transaction.json 时删除本事务暂存目录。
// 未完成的 journal 仍引用 old-* 备份，提前删除暂存会让 Recover 无法恢复旧文件（#916）。
func (t *txn) cleanupStage() {
	if t == nil || t.stageDir == "" {
		return
	}
	if _, err := os.Stat(journalPath(t.stateDir)); err == nil {
		return
	} else if !errors.Is(err, os.ErrNotExist) {
		// 无法确认 journal 不存在时保守保留备份。
		return
	}
	_ = os.RemoveAll(t.stageDir)
}

func (t *txn) addTarget(path string) error {
	abs, err := filepath.Abs(path)
	if err != nil {
		return fmt.Errorf("plugin pkgmgr: resolve %s: %w", path, err)
	}
	abs = filepath.Clean(abs)
	key := abs
	if _, dup := t.targets[key]; dup {
		return fmt.Errorf("plugin pkgmgr: duplicate transaction target %s", abs)
	}
	t.targets[key] = struct{}{}
	return nil
}

// write 添加一次原子替换操作；mode 为 0 时保留已有权限，新文件使用 0600。
func (t *txn) write(path string, data []byte, mode os.FileMode) error {
	if err := t.addTarget(path); err != nil {
		return err
	}
	abs, _ := filepath.Abs(path)
	abs = filepath.Clean(abs)
	idx := len(t.ops)
	op := fileOp{Path: abs, NewExists: true}
	var oldData []byte
	info, err := os.Stat(abs)
	switch {
	case err == nil:
		if info.IsDir() {
			return fmt.Errorf("plugin pkgmgr: target %s is a directory", abs)
		}
		op.OldExists = true
		if mode == 0 {
			op.Mode = uint32(info.Mode().Perm())
		} else {
			op.Mode = uint32(mode.Perm())
		}
		oldData, err = os.ReadFile(abs)
		if err != nil {
			return fmt.Errorf("plugin pkgmgr: read existing %s: %w", abs, err)
		}
	case errors.Is(err, os.ErrNotExist):
		if mode == 0 {
			op.Mode = uint32(0o600)
		} else {
			op.Mode = uint32(mode.Perm())
		}
	default:
		return fmt.Errorf("plugin pkgmgr: stat %s: %w", abs, err)
	}
	if op.Mode == 0 {
		op.Mode = uint32(0o600)
	}
	if op.OldExists {
		oldName := fmt.Sprintf("old-%d", idx)
		if err := writeSyncedFile(filepath.Join(t.stageDir, oldName), oldData, 0o600); err != nil {
			return err
		}
		op.OldFile = oldName
	}
	newName := fmt.Sprintf("new-%d", idx)
	if err := writeSyncedFile(filepath.Join(t.stageDir, newName), data, 0o600); err != nil {
		return err
	}
	op.NewFile = newName
	t.ops = append(t.ops, op)
	return nil
}

// remove 添加一次删除操作；目标不存在时不做任何事。
func (t *txn) remove(path string) error {
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return fmt.Errorf("plugin pkgmgr: stat %s: %w", path, err)
	}
	if err := t.addTarget(path); err != nil {
		return err
	}
	abs, _ := filepath.Abs(path)
	abs = filepath.Clean(abs)
	idx := len(t.ops)
	info, err := os.Stat(abs)
	if err != nil {
		return fmt.Errorf("plugin pkgmgr: stat %s: %w", abs, err)
	}
	if info.IsDir() {
		return fmt.Errorf("plugin pkgmgr: target %s is a directory", abs)
	}
	oldData, err := os.ReadFile(abs)
	if err != nil {
		return fmt.Errorf("plugin pkgmgr: read existing %s: %w", abs, err)
	}
	oldName := fmt.Sprintf("old-%d", idx)
	if err := writeSyncedFile(filepath.Join(t.stageDir, oldName), oldData, 0o600); err != nil {
		return err
	}
	t.ops = append(t.ops, fileOp{
		Path:      abs,
		Mode:      uint32(info.Mode().Perm()),
		OldExists: true,
		NewExists: false,
		OldFile:   oldName,
	})
	return nil
}

func (t *txn) journalFor(state string) *journal {
	return &journal{
		Schema:    JournalSchema,
		ID:        t.id,
		Operation: t.operation,
		Plugin:    t.plugin,
		State:     state,
		StageDir:  t.stageRel,
		Ops:       append([]fileOp(nil), t.ops...),
	}
}

// commit 写入 journal 后按顺序替换/删除目标，全部成功后清理 journal。
//
// 任意错误都会从 journal 备份恢复旧文件；若恢复本身失败则保留 prepared journal
// 与全部 old-* 暂存备份，返回 ErrTransactionPending 交由下一次 Recover 重试。
// hook 返回 errCrashSimulated 模拟进程崩溃，同样保留 prepared journal。
func (t *txn) commit(ctx context.Context, hook txnHook) error {
	if err := ctx.Err(); err != nil {
		t.cleanupStage()
		return err
	}
	if len(t.ops) == 0 {
		t.cleanupStage()
		return nil
	}
	if err := os.MkdirAll(t.stateDir, 0o700); err != nil {
		t.cleanupStage()
		return fmt.Errorf("plugin pkgmgr: create state dir: %w", err)
	}
	j := t.journalFor(journalPrepared)
	if err := saveJournal(t.stateDir, j); err != nil {
		t.cleanupStage()
		return err
	}
	if hook != nil {
		if err := hook("prepared", -1, ""); err != nil {
			if errors.Is(err, errCrashSimulated) {
				return err
			}
			_ = restoreJournal(t.stateDir, j)
			_ = os.Remove(journalPath(t.stateDir))
			t.cleanupStage()
			return err
		}
	}
	rollback := func(cause error) error {
		restoreErr := restoreJournal(t.stateDir, j)
		if restoreErr != nil {
			return errors.Join(cause, ErrTransactionPending, fmt.Errorf("plugin pkgmgr: rollback failed (journal kept at %s): %w", journalPath(t.stateDir), restoreErr))
		}
		if err := os.Remove(journalPath(t.stateDir)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return errors.Join(cause, ErrTransactionPending, fmt.Errorf("plugin pkgmgr: remove rollback journal at %s: %w", journalPath(t.stateDir), err))
		}
		t.cleanupStage()
		return cause
	}
	for i, op := range t.ops {
		if err := ctx.Err(); err != nil {
			return rollback(err)
		}
		if hook != nil {
			if err := hook("before-op", i, op.Path); err != nil {
				if errors.Is(err, errCrashSimulated) {
					return err
				}
				return rollback(err)
			}
		}
		if err := applyOp(t.stateDir, t.stageDir, op); err != nil {
			return rollback(fmt.Errorf("plugin pkgmgr: commit %s: %w", op.Path, err))
		}
		if hook != nil {
			if err := hook("after-op", i, op.Path); err != nil {
				if errors.Is(err, errCrashSimulated) {
					return err
				}
				return rollback(err)
			}
		}
	}
	if hook != nil {
		if err := hook("before-mark-committed", len(t.ops), ""); err != nil {
			if errors.Is(err, errCrashSimulated) {
				return err
			}
			return rollback(err)
		}
	}
	committed := t.journalFor(journalCommitted)
	if err := saveJournal(t.stateDir, committed); err != nil {
		return rollback(fmt.Errorf("plugin pkgmgr: mark transaction committed: %w", err))
	}
	_ = os.Remove(journalPath(t.stateDir))
	t.cleanupStage()
	return nil
}

func saveJournal(stateDir string, j *journal) error {
	data, err := jsonx.MarshalIndent(j)
	if err != nil {
		return fmt.Errorf("plugin pkgmgr: encode transaction journal: %w", err)
	}
	data = append(data, '\n')
	if err := atomicWriteFile(journalPath(stateDir), data, 0o600); err != nil {
		return fmt.Errorf("plugin pkgmgr: write transaction journal: %w", err)
	}
	return nil
}

func loadJournal(stateDir string) (*journal, error) {
	data, err := os.ReadFile(journalPath(stateDir))
	if err != nil {
		return nil, err
	}
	var j journal
	if err := jsonx.Unmarshal(data, &j); err != nil {
		return nil, fmt.Errorf("plugin pkgmgr: decode transaction journal: %w", err)
	}
	if j.Schema != JournalSchema {
		return nil, fmt.Errorf("plugin pkgmgr: unsupported transaction journal schema %d", j.Schema)
	}
	if j.State != journalPrepared && j.State != journalCommitted {
		return nil, fmt.Errorf("plugin pkgmgr: invalid transaction journal state %q", j.State)
	}
	if err := validateStageRel(j.StageDir); err != nil {
		return nil, err
	}
	for _, op := range j.Ops {
		if op.Path == "" || !filepath.IsAbs(op.Path) {
			return nil, fmt.Errorf("plugin pkgmgr: invalid transaction target %q", op.Path)
		}
		if op.OldExists && (op.OldFile == "" || strings.ContainsAny(op.OldFile, `/\`)) {
			return nil, fmt.Errorf("plugin pkgmgr: invalid journal backup %q", op.OldFile)
		}
		if op.NewExists && (op.NewFile == "" || strings.ContainsAny(op.NewFile, `/\`)) {
			return nil, fmt.Errorf("plugin pkgmgr: invalid journal staged file %q", op.NewFile)
		}
	}
	return &j, nil
}

func validateStageRel(rel string) error {
	if rel == "" || strings.HasPrefix(rel, "/") || strings.Contains(rel, "\\") {
		return fmt.Errorf("plugin pkgmgr: invalid transaction staging dir %q", rel)
	}
	clean := filepath.ToSlash(filepath.Clean(filepath.FromSlash(rel)))
	if clean != rel || rel == "." || rel == ".." || strings.HasPrefix(rel, "../") {
		return fmt.Errorf("plugin pkgmgr: invalid transaction staging dir %q", rel)
	}
	return nil
}

func applyOp(stateDir, stageDir string, op fileOp) error {
	if op.NewExists {
		src := filepath.Join(stageDir, op.NewFile)
		return atomicCopyFile(op.Path, src, os.FileMode(op.Mode))
	}
	if err := os.Remove(op.Path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	syncParentDir(op.Path)
	return nil
}

func restoreJournal(stateDir string, j *journal) error {
	if j == nil {
		return errors.New("plugin pkgmgr: nil journal")
	}
	stageDir := filepath.Join(stateDir, filepath.FromSlash(j.StageDir))
	var errs []error
	for _, op := range slices.Backward(j.Ops) {

		if op.OldExists {
			src := filepath.Join(stageDir, op.OldFile)
			if err := atomicCopyFile(op.Path, src, os.FileMode(op.Mode)); err != nil {
				errs = append(errs, fmt.Errorf("restore %s: %w", op.Path, err))
			}
			continue
		}
		if err := os.Remove(op.Path); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, fmt.Errorf("remove %s: %w", op.Path, err))
		}
		syncParentDir(op.Path)
	}
	return errors.Join(errs...)
}

// Recover 在进程重启/下一次操作前确定性恢复未完成事务。
//
// prepared 状态一律回滚到事务前文件；committed 状态只清理暂存。没有 journal
// 时清理遗留的 tmp 暂存目录；不修改不存在的 state_dir。
func Recover(ctx context.Context, stateDir string) (RecoveryResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if stateDir == "" {
		return RecoveryResult{}, nil
	}
	if err := ctx.Err(); err != nil {
		return RecoveryResult{}, err
	}
	j, err := loadJournal(stateDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			cleanupOrphanStages(stateDir)
			return RecoveryResult{}, nil
		}
		return RecoveryResult{}, errors.Join(ErrTransactionPending, err)
	}
	result := RecoveryResult{Recovered: true, Operation: j.Operation, Plugin: j.Plugin}
	if j.State == journalCommitted {
		if err := os.Remove(journalPath(stateDir)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return result, fmt.Errorf("plugin pkgmgr: remove committed journal: %w", err)
		}
		_ = os.RemoveAll(filepath.Join(stateDir, filepath.FromSlash(j.StageDir)))
		result.Action = "cleanup"
		return result, nil
	}
	if err := restoreJournal(stateDir, j); err != nil {
		return result, errors.Join(ErrTransactionPending, fmt.Errorf("plugin pkgmgr: recover transaction %s: %w", j.ID, err))
	}
	if err := os.Remove(journalPath(stateDir)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return result, fmt.Errorf("plugin pkgmgr: remove recovered journal: %w", err)
	}
	_ = os.RemoveAll(filepath.Join(stateDir, filepath.FromSlash(j.StageDir)))
	result.Action = "rolled-back"
	return result, nil
}

func cleanupOrphanStages(stateDir string) {
	tmp := filepath.Join(stateDir, "tmp")
	entries, err := os.ReadDir(tmp)
	if err != nil {
		return
	}
	for _, entry := range entries {
		_ = os.RemoveAll(filepath.Join(tmp, entry.Name()))
	}
}

func writeSyncedFile(path string, data []byte, mode os.FileMode) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, mode)
	if err != nil {
		return fmt.Errorf("plugin pkgmgr: create staging file: %w", err)
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return fmt.Errorf("plugin pkgmgr: write staging file: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("plugin pkgmgr: sync staging file: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("plugin pkgmgr: close staging file: %w", err)
	}
	return nil
}

func atomicWriteFile(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if mode == 0 {
		mode = 0o600
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}
	if err := tmp.Chmod(mode); err != nil {
		cleanup()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	syncParentDir(path)
	return nil
}

func atomicCopyFile(dest, src string, mode os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	if mode == 0 {
		mode = 0o600
	}
	dir := filepath.Dir(dest)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(dest)+".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}
	if err := tmp.Chmod(mode); err != nil {
		cleanup()
		return err
	}
	if _, err := io.Copy(tmp, in); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, dest); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	syncParentDir(dest)
	return nil
}

func syncParentDir(path string) {
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return
	}
	_ = dir.Sync()
	_ = dir.Close()
}
