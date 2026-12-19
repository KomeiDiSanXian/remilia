package filestore

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

const (
	replacePhasePrepared  = "prepared"
	replacePhaseOldMoved  = "old_moved"
	replacePhaseActivated = "activated"
)

type replaceJournal struct {
	Phase     string `json:"phase"`
	Target    string `json:"target"`
	Stage     string `json:"stage"`
	Old       string `json:"old"`
	HadTarget bool   `json:"had_target"`
}

// Namespaces 实现 state.Exporter：扫描目录中的全部 namespace 快照文件。
func (s *Store) ListNamespaces(ctx context.Context) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.namespacesLocked(s.now())
}

func (s *Store) namespacesLocked(now time.Time) ([]string, error) {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return nil, fmt.Errorf("filestore: read dir: %w", err)
	}
	seen := make(map[string]struct{})
	out := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if strings.HasPrefix(name, ".") || !strings.HasSuffix(name, ".json") {
			continue
		}
		path := filepath.Join(s.dir, name)
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("filestore: read %s: %w", path, err)
		}
		var data fileData
		if err := jsonx.Unmarshal(raw, &data); err != nil {
			return nil, fmt.Errorf("filestore: decode %s: %w", path, err)
		}
		if data.Namespace == "" {
			return nil, fmt.Errorf("filestore: snapshot %s has empty namespace", path)
		}
		if _, dup := seen[data.Namespace]; dup {
			continue
		}
		live := false
		for _, e := range data.Entries {
			if !expired(e, now) {
				live = true
				break
			}
		}
		if !live {
			continue
		}
		seen[data.Namespace] = struct{}{}
		out = append(out, data.Namespace)
	}
	sort.Strings(out)
	return out, nil
}

// ExportNamespace 实现 state.Exporter。
func (s *Store) ExportNamespace(ctx context.Context, namespace string) ([]state.Entry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := state.ValidateNamespace(namespace); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	n, err := s.namespace(namespace)
	if err != nil {
		return nil, err
	}
	now := s.now()
	keys := make([]string, 0, len(n.entries))
	for key, e := range n.entries {
		if !expired(e, now) {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	out := make([]state.Entry, 0, len(keys))
	for _, key := range keys {
		e := n.entries[key]
		item := state.Entry{
			Namespace: namespace,
			Key:       key,
			Value:     state.CloneValue(e.Value),
		}
		if e.ExpiresAt != nil {
			t := e.ExpiresAt.UTC()
			item.ExpiresAt = &t
		}
		out = append(out, item)
	}
	return out, nil
}

// ReplaceScope 实现 state.Replacer：在临时 staging 目录构建完整快照，校验后通过
// journal + rename 原子切换到目标目录；中途失败会恢复旧目标，崩溃遗留由下一次
// Open/ReplaceScope 自动恢复。
func (s *Store) ReplaceScope(ctx context.Context, prefix string, entries []state.Entry) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if prefix != "" {
		return fmt.Errorf("%w: filestore ReplaceScope only supports whole-store replacement (got scope %q)", state.ErrUnsupportedOperation, prefix)
	}
	items, err := state.ValidateEntries(prefix, entries)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := recoverReplaceJournal(s.dir); err != nil {
		return err
	}
	parent, base, err := replacePaths(s.dir)
	if err != nil {
		return err
	}
	stageDir, err := os.MkdirTemp(parent, "."+base+".stage-")
	if err != nil {
		return fmt.Errorf("filestore: create staging dir: %w", err)
	}
	stageCleanup := true
	defer func() {
		if stageCleanup {
			_ = os.RemoveAll(stageDir)
		}
	}()
	if err := writeStagingStore(stageDir, s.sync, s.maxEntries, s.now, items); err != nil {
		return err
	}
	// staging 校验失败绝不激活。
	stageStore := &Store{dir: stageDir, sync: s.sync, maxEntries: s.maxEntries, namespaces: make(map[string]*namespace), now: s.now}
	if err := verifyStaging(stageStore, items, s.now()); err != nil {
		return err
	}
	stageCleanup = false // 由激活流程或错误清理负责
	cleanupStage := func() { _ = os.RemoveAll(stageDir) }

	id := strings.TrimPrefix(filepath.Base(stageDir), "."+base+".stage-")
	oldDir := filepath.Join(parent, "."+base+".old-"+id)
	journalPath := replaceJournalPath(s.dir)
	js := replaceJournal{
		Phase:  replacePhasePrepared,
		Target: s.dir,
		Stage:  stageDir,
		Old:    oldDir,
	}
	abort := func(cause error) error {
		cleanupStage()
		_ = os.Remove(journalPath)
		return cause
	}
	if err := s.replaceFault("replace.prepared"); err != nil {
		return abort(fmt.Errorf("filestore: replace prepared: %w", err))
	}
	hadTarget, err := pathExists(s.dir)
	if err != nil {
		return abort(fmt.Errorf("filestore: inspect target: %w", err))
	}
	js.HadTarget = hadTarget
	if err := writeReplaceJournal(journalPath, js); err != nil {
		return abort(fmt.Errorf("filestore: write journal: %w", err))
	}
	rename := s.replaceRename
	if rename == nil {
		rename = os.Rename
	}
	if hadTarget {
		if err := rename(s.dir, oldDir); err != nil {
			return abort(fmt.Errorf("filestore: move old target: %w", err))
		}
		js.Phase = replacePhaseOldMoved
		if err := writeReplaceJournal(journalPath, js); err != nil {
			rollbackRename(rename, oldDir, s.dir)
			return abort(fmt.Errorf("filestore: update journal: %w", err))
		}
		if err := s.replaceFault("replace.old_moved"); err != nil {
			if rbErr := rollbackRenameToError(rename, oldDir, s.dir); rbErr != nil {
				return fmt.Errorf("filestore: replace old_moved: %w (rollback: %v)", err, rbErr)
			}
			return abort(fmt.Errorf("filestore: replace old_moved: %w", err))
		}
	}
	if err := rename(stageDir, s.dir); err != nil {
		var rbErr error
		if hadTarget {
			rbErr = rollbackRenameToError(rename, oldDir, s.dir)
		}
		if rbErr != nil {
			return fmt.Errorf("filestore: activate staging: %w (rollback: %v)", err, rbErr)
		}
		return abort(fmt.Errorf("filestore: activate staging: %w", err))
	}
	// 目标目录已被替换；立即清空内存 namespace 缓存，后续 journal/清理步骤
	// 失败时 Get/List/Put 也必须读取并写入新激活的快照，不能回写旧缓存（#603）。
	s.namespaces = make(map[string]*namespace)
	js.Phase = replacePhaseActivated
	if err := writeReplaceJournal(journalPath, js); err != nil {
		// 新目标已经激活且完整；保留 journal 让下次恢复清理旧目录并提交。
		return fmt.Errorf("filestore: record activation: %w", err)
	}
	if err := s.replaceFault("replace.activated"); err != nil {
		// 新目标已经完整激活；返回错误但不回滚（调用方会观察到明确失败，
		// 下次恢复完成旧目录清理）。
		return fmt.Errorf("filestore: replace activated: %w", err)
	}
	if hadTarget {
		if err := os.RemoveAll(oldDir); err != nil {
			return fmt.Errorf("filestore: remove old target: %w", err)
		}
	}
	if err := os.Remove(journalPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("filestore: remove journal: %w", err)
	}
	syncDir(parent)
	if err := s.replaceFault("replace.committed"); err != nil {
		return fmt.Errorf("filestore: replace committed: %w", err)
	}
	return nil
}

func (s *Store) replaceFault(op string) error {
	if s.replaceHook == nil {
		return nil
	}
	return s.replaceHook(op)
}

func writeStagingStore(dir string, sync bool, maxEntries int, now func() time.Time, entries []state.Entry) error {
	stage := &Store{
		dir:        dir,
		sync:       sync,
		maxEntries: maxEntries,
		namespaces: make(map[string]*namespace),
		now:        now,
	}
	grouped := make(map[string][]state.Entry)
	for _, item := range entries {
		if item.Expired(now()) {
			continue
		}
		grouped[item.Namespace] = append(grouped[item.Namespace], item)
	}
	names := make([]string, 0, len(grouped))
	for ns := range grouped {
		names = append(names, ns)
	}
	sort.Strings(names)
	for _, ns := range names {
		items := grouped[ns]
		if maxEntries > 0 && len(items) > maxEntries {
			return fmt.Errorf("%w: namespace %q has %d entries (filestore Config.MaxEntries=%d)",
				ErrNamespaceFull, ns, len(items), maxEntries)
		}
		n, err := stage.namespace(ns)
		if err != nil {
			return err
		}
		for _, item := range items {
			e := entry{Value: state.CloneValue(item.Value)}
			if item.ExpiresAt != nil {
				t := item.ExpiresAt.UTC()
				e.ExpiresAt = &t
			}
			n.entries[item.Key] = e
		}
		n.dirty = true
		if err := stage.save(n); err != nil {
			return err
		}
	}
	return nil
}

func verifyStaging(stage *Store, expected []state.Entry, now time.Time) error {
	namespaces, err := stage.ListNamespaces(context.Background())
	if err != nil {
		return fmt.Errorf("filestore: verify staging: %w", err)
	}
	got := make(map[string]state.Entry)
	for _, ns := range namespaces {
		items, err := stage.ExportNamespace(context.Background(), ns)
		if err != nil {
			return fmt.Errorf("filestore: verify staging: %w", err)
		}
		for _, item := range items {
			got[item.Namespace+"\x00"+item.Key] = item
		}
	}
	want := make(map[string]state.Entry)
	for _, item := range expected {
		if item.Expired(now) {
			continue
		}
		want[item.Namespace+"\x00"+item.Key] = item
	}
	if len(got) != len(want) {
		return fmt.Errorf("filestore: staging verification count=%d want=%d", len(got), len(want))
	}
	for id, w := range want {
		g, ok := got[id]
		if !ok {
			return fmt.Errorf("filestore: staging missing entry %q", id)
		}
		if string(g.Value) != string(w.Value) {
			return fmt.Errorf("filestore: staging value mismatch for %q", id)
		}
	}
	return nil
}

// RecoverDir 在打开 store 之前恢复指定目录上遗留的 ReplaceScope journal。
//
// 用于 CLI 在目标目录暂时不存在时（旧目录在崩溃窗口中已被改名）也能先完成
// 回滚/提交，再执行目标非空检查，避免静默覆盖旧目标。
func RecoverDir(dir string) error {
	if strings.TrimSpace(dir) == "" {
		return nil
	}
	return recoverReplaceJournal(dir)
}

func recoverReplaceJournal(dir string) error {
	journalPath := replaceJournalPath(dir)
	raw, err := os.ReadFile(journalPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("filestore: read replace journal: %w", err)
	}
	var js replaceJournal
	if err := jsonx.Unmarshal(raw, &js); err != nil {
		return fmt.Errorf("filestore: decode replace journal: %w", err)
	}
	target := js.Target
	if target == "" {
		target = dir
	}
	cleanup := func() error {
		if err := os.Remove(journalPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("filestore: remove replace journal: %w", err)
		}
		syncDir(filepath.Dir(journalPath))
		return nil
	}
	targetExists, err := pathExists(target)
	if err != nil {
		return err
	}
	oldExists := false
	if js.Old != "" {
		oldExists, err = pathExists(js.Old)
		if err != nil {
			return err
		}
	}
	stageExists := false
	if js.Stage != "" {
		stageExists, err = pathExists(js.Stage)
		if err != nil {
			return err
		}
	}
	switch js.Phase {
	case replacePhasePrepared:
		if !js.HadTarget && targetExists && !stageExists && !oldExists {
			// 无旧目标，stage 已改名到 target，崩溃在写入 activated 前：提交。
			return cleanup()
		}
		// 尚未移动旧目标或 stage 尚未激活：回滚为旧目标。
		if stageExists {
			_ = os.RemoveAll(js.Stage)
		}
		if js.HadTarget && !targetExists && oldExists {
			if err := os.Rename(js.Old, target); err != nil {
				return fmt.Errorf("filestore: recover prepared rollback: %w", err)
			}
		}
		return cleanup()
	case replacePhaseOldMoved:
		switch {
		case targetExists && oldExists && !stageExists:
			// stage 已激活，仅剩清理旧目标。
			_ = os.RemoveAll(js.Old)
			return cleanup()
		case !targetExists && oldExists:
			// 崩溃在移动旧目标之后、stage 激活之前：恢复旧目标。
			if err := os.Rename(js.Old, target); err != nil {
				return fmt.Errorf("filestore: recover old target: %w", err)
			}
			if stageExists {
				_ = os.RemoveAll(js.Stage)
			}
			return cleanup()
		case targetExists && oldExists && stageExists:
			return fmt.Errorf("filestore: ambiguous replace journal at %s (target, old and stage all exist)", journalPath)
		case !targetExists && !oldExists && stageExists:
			_ = os.RemoveAll(js.Stage)
			return cleanup()
		case targetExists && !oldExists && !stageExists:
			return cleanup()
		default:
			return fmt.Errorf("filestore: inconsistent replace journal at %s", journalPath)
		}
	case replacePhaseActivated:
		if js.Old != "" && oldExists {
			_ = os.RemoveAll(js.Old)
		}
		if stageExists {
			_ = os.RemoveAll(js.Stage)
		}
		return cleanup()
	default:
		return fmt.Errorf("filestore: unknown replace journal phase %q", js.Phase)
	}
}

func writeReplaceJournal(path string, js replaceJournal) error {
	raw, err := jsonx.Marshal(js)
	if err != nil {
		return err
	}
	return writeReplaceFileAtomic(path, raw)
}

func replaceJournalPath(dir string) string {
	clean := filepath.Clean(dir)
	abs, err := filepath.Abs(clean)
	if err == nil {
		clean = abs
	}
	return filepath.Join(filepath.Dir(clean), "."+filepath.Base(clean)+".remilia-replace.json")
}

func replacePaths(dir string) (parent, base string, err error) {
	clean, err := filepath.Abs(filepath.Clean(dir))
	if err != nil {
		return "", "", err
	}
	return filepath.Dir(clean), filepath.Base(clean), nil
}

func pathExists(path string) (bool, error) {
	_, err := os.Stat(path)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return false, err
}

func rollbackRename(rename func(string, string) error, oldDir, target string) {
	_ = rollbackRenameToError(rename, oldDir, target)
}

func rollbackRenameToError(rename func(string, string) error, oldDir, target string) error {
	if err := rename(oldDir, target); err != nil {
		return fmt.Errorf("restore old target: %w", err)
	}
	return nil
}

func writeReplaceFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
	}
	f, err := os.CreateTemp(dir, ".remilia-journal-*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer func() { _ = os.Remove(tmp) }()
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	syncDir(dir)
	return nil
}

func syncDir(dir string) {
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
}

// 编译期接口断言。
var (
	_ state.Exporter = (*Store)(nil)
	_ state.Replacer = (*Store)(nil)
)
