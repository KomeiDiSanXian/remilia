package backup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/secret/envelope"
)

// MediaSource 是媒体文件的流式来源元数据（不含文件内容）。
//
// 备份创建应使用 CollectMediaSources + EncodeMediaSources，按块读取文件，
// 避免像 CollectMediaFiles 那样把整个媒体文件载入内存（#922）。
type MediaSource struct {
	Path string
	Mode uint32
	Size int64
}

// CollectMediaSources 扫描本地媒体缓存目录，返回排序后的文件元数据，不读取内容。
func CollectMediaSources(root string) ([]MediaSource, error) {
	root = strings.TrimSpace(root)
	if root == "" {
		return nil, nil
	}
	info, err := os.Stat(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("backup: stat media dir: %w", err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("backup: media path %s is not a directory", root)
	}
	var sources []MediaSource
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if path == root {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: media dir contains symlink %s", ErrUnsafePath, path)
		}
		if d.IsDir() {
			return nil
		}
		if !d.Type().IsRegular() {
			return fmt.Errorf("backup: media dir contains unsupported file type at %s", path)
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		slash := filepath.ToSlash(rel)
		if err := ValidateRelativePath(slash); err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		mode := uint32(info.Mode().Perm())
		if mode == 0 {
			mode = 0o600
		}
		sources = append(sources, MediaSource{Path: slash, Mode: mode, Size: info.Size()})
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("backup: collect media files: %w", err)
	}
	sort.Slice(sources, func(i, j int) bool { return sources[i].Path < sources[j].Path })
	return sources, nil
}

// CollectMediaFiles 扫描本地媒体缓存目录，返回排序后的文件快照（路径为 slash 相对路径）。
//
// 该函数会把所有文件内容读入内存，仅保留用于小规模校验/兼容调用方；备份创建
// 路径应使用 CollectMediaSources/EncodeMediaSources 流式处理大文件（#922）。
func CollectMediaFiles(root string) ([]MediaFile, error) {
	root = strings.TrimSpace(root)
	sources, err := CollectMediaSources(root)
	if err != nil {
		return nil, err
	}
	if len(sources) == 0 {
		return nil, nil
	}
	files := make([]MediaFile, 0, len(sources))
	for _, src := range sources {
		full, err := mediaSourcePath(root, src.Path)
		if err != nil {
			return nil, err
		}
		data, err := os.ReadFile(full)
		if err != nil {
			return nil, fmt.Errorf("backup: collect media files: %w", err)
		}
		files = append(files, MediaFile{Path: src.Path, Data: data, Mode: src.Mode})
	}
	return files, nil
}

// EncodeMediaSources 按块流式读取 root 下的媒体源并编码为 media-jsonl/v1 payload。
//
// 读取、哈希与编码都按媒体块大小有界，不把整个文件加载进内存；输出格式与
// EncodeMediaFiles 相同，组件 Records 仍表示逻辑媒体文件数（#922）。
func EncodeMediaSources(ctx context.Context, w io.Writer, scope string, keyring *envelope.Keyring, root string, sources []MediaSource) error {
	if w == nil {
		return errors.New("backup: writer is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if keyring != nil && strings.TrimSpace(scope) == "" {
		return fmt.Errorf("%w: backup scope is required", envelope.ErrScopeMismatch)
	}
	root = strings.TrimSpace(root)
	if root == "" && len(sources) > 0 {
		return errors.New("backup: media root is required")
	}
	items := make([]MediaSource, 0, len(sources))
	seen := make(map[string]struct{}, len(sources))
	for _, src := range sources {
		if err := ValidateRelativePath(src.Path); err != nil {
			return err
		}
		if _, dup := seen[src.Path]; dup {
			return fmt.Errorf("%w: duplicate media path %q", ErrCorrupt, src.Path)
		}
		seen[src.Path] = struct{}{}
		items = append(items, MediaSource{Path: src.Path, Mode: normalizeMediaMode(src.Mode), Size: src.Size})
	}
	sort.Slice(items, func(i, j int) bool { return items[i].Path < items[j].Path })
	var workspace []byte
	if len(items) > 0 {
		workspace = make([]byte, mediaChunkBytes)
	}
	for i, src := range items {
		if err := ctx.Err(); err != nil {
			return err
		}
		full, err := mediaSourcePath(root, src.Path)
		if err != nil {
			return err
		}
		file, err := os.Open(full)
		if err != nil {
			return fmt.Errorf("backup: encode media source %d: %w", i, err)
		}
		info, statErr := file.Stat()
		if statErr == nil && !info.Mode().IsRegular() {
			statErr = fmt.Errorf("%w: media source %q is not a regular file", ErrUnsafePath, src.Path)
		}
		if statErr != nil {
			_ = file.Close()
			return fmt.Errorf("backup: encode media source %d: %w", i, statErr)
		}
		encodeErr := encodeMediaStream(ctx, w, scope, keyring, src.Path, src.Mode, file, workspace)
		closeErr := file.Close()
		if err := errors.Join(encodeErr, closeErr); err != nil {
			return fmt.Errorf("backup: encode media source %d: %w", i, err)
		}
	}
	return nil
}

func mediaSourcePath(root, rel string) (string, error) {
	if err := ValidateRelativePath(rel); err != nil {
		return "", err
	}
	if strings.TrimSpace(root) == "" {
		return "", errors.New("backup: media root is required")
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return "", err
	}
	full := filepath.Join(absRoot, filepath.FromSlash(rel))
	if err := ensureWithin(absRoot, full); err != nil {
		return "", err
	}
	return full, nil
}

// MediaDirEmpty 报告媒体目标目录是否为空（不存在视为空）。
func MediaDirEmpty(dir string) (bool, error) {
	info, err := os.Stat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if !info.IsDir() {
		return false, fmt.Errorf("backup: media target %s is not a directory", dir)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false, err
	}
	return len(entries) == 0, nil
}

type mediaJournal struct {
	Phase     string `json:"phase"`
	Target    string `json:"target"`
	Stage     string `json:"stage"`
	Old       string `json:"old"`
	HadTarget bool   `json:"had_target"`
}

// RestoreMediaDir 把媒体文件恢复到目标目录。
//
// 默认要求目标为空；overwrite=true 时先在同目录 staging 写入并校验，再通过
// journal + rename 原子替换旧目录，失败/中断保留旧目录且下次调用自动恢复遗留 journal。
func RestoreMediaDir(targetDir string, files []MediaFile, overwrite bool) error {
	return restoreMediaDirWithRename(targetDir, files, overwrite, os.Rename)
}

func restoreMediaDirWithRename(targetDir string, files []MediaFile, overwrite bool, rename func(string, string) error) error {
	targetDir = strings.TrimSpace(targetDir)
	if targetDir == "" {
		return errors.New("backup: media target dir is required")
	}
	if rename == nil {
		rename = os.Rename
	}
	absTarget, err := filepath.Abs(filepath.Clean(targetDir))
	if err != nil {
		return err
	}
	if err := recoverMediaJournal(absTarget, rename); err != nil {
		return err
	}
	items := make([]MediaFile, 0, len(files))
	seen := make(map[string]struct{}, len(files))
	for _, file := range files {
		if err := ValidateRelativePath(file.Path); err != nil {
			return err
		}
		if _, dup := seen[file.Path]; dup {
			return fmt.Errorf("%w: duplicate media path %q", ErrCorrupt, file.Path)
		}
		seen[file.Path] = struct{}{}
		mode := file.Mode & 0o777
		if mode == 0 {
			mode = 0o600
		}
		items = append(items, MediaFile{Path: file.Path, Data: file.Data, Mode: mode})
	}
	sort.Slice(items, func(i, j int) bool { return items[i].Path < items[j].Path })
	parent := filepath.Dir(absTarget)
	base := filepath.Base(absTarget)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return fmt.Errorf("backup: create media parent: %w", err)
	}
	hadTarget := false
	if info, err := os.Stat(absTarget); err == nil {
		if !info.IsDir() {
			return fmt.Errorf("backup: media target %s is not a directory", absTarget)
		}
		nonEmpty, err := MediaDirEmpty(absTarget)
		if err != nil {
			return err
		}
		if !nonEmpty && !overwrite {
			return fmt.Errorf("%w: media target %s contains existing files (use --overwrite to replace)", ErrTargetNotEmpty, absTarget)
		}
		hadTarget = true
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	stageDir, err := os.MkdirTemp(parent, "."+base+".restore-stage-")
	if err != nil {
		return fmt.Errorf("backup: create media staging dir: %w", err)
	}
	activated := false
	defer func() {
		if !activated {
			_ = os.RemoveAll(stageDir)
		}
	}()
	for _, file := range items {
		dest := filepath.Join(stageDir, filepath.FromSlash(file.Path))
		if err := ensureWithin(stageDir, dest); err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
			return fmt.Errorf("backup: create media subdir: %w", err)
		}
		if err := writeFileSync(dest, file.Data, os.FileMode(file.Mode)); err != nil {
			return fmt.Errorf("backup: stage media file %q: %w", file.Path, err)
		}
	}
	id := strings.TrimPrefix(filepath.Base(stageDir), "."+base+".restore-stage-")
	oldDir := filepath.Join(parent, "."+base+".restore-old-"+id)
	journalPath := mediaJournalPath(absTarget)
	js := mediaJournal{Phase: replacePhasePrepared, Target: absTarget, Stage: stageDir, Old: oldDir, HadTarget: hadTarget}
	cleanup := func() {
		_ = os.RemoveAll(stageDir)
		_ = os.Remove(journalPath)
	}
	writeJournal := func() error {
		raw, err := jsonx.Marshal(js)
		if err != nil {
			return err
		}
		return writeReplaceFileAtomic(journalPath, raw)
	}
	if err := writeJournal(); err != nil {
		cleanup()
		return fmt.Errorf("backup: write media journal: %w", err)
	}
	if hadTarget {
		if err := rename(absTarget, oldDir); err != nil {
			cleanup()
			return fmt.Errorf("backup: move old media target: %w", err)
		}
		js.Phase = replacePhaseOldMoved
		if err := writeJournal(); err != nil {
			_ = rename(oldDir, absTarget)
			cleanup()
			return fmt.Errorf("backup: update media journal: %w", err)
		}
	}
	if err := rename(stageDir, absTarget); err != nil {
		var rbErr error
		if hadTarget {
			rbErr = rename(oldDir, absTarget)
		}
		if rbErr != nil {
			return fmt.Errorf("backup: activate media target: %w (rollback: %v)", err, rbErr)
		}
		cleanup()
		return fmt.Errorf("backup: activate media target: %w", err)
	}
	activated = true
	js.Phase = replacePhaseActivated
	if err := writeJournal(); err != nil {
		return fmt.Errorf("backup: record media activation: %w", err)
	}
	if hadTarget {
		if err := os.RemoveAll(oldDir); err != nil {
			return fmt.Errorf("backup: remove old media target: %w", err)
		}
	}
	if err := os.Remove(journalPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("backup: remove media journal: %w", err)
	}
	syncDirParent(parent)
	return nil
}

func recoverMediaJournal(absTarget string, rename func(string, string) error) error {
	journalPath := mediaJournalPath(absTarget)
	raw, err := os.ReadFile(journalPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("backup: read media journal: %w", err)
	}
	var js mediaJournal
	if err := jsonx.Unmarshal(raw, &js); err != nil {
		return fmt.Errorf("backup: decode media journal: %w", err)
	}
	target := js.Target
	if target == "" {
		target = absTarget
	}
	cleanup := func() error {
		if err := os.Remove(journalPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		syncDirParent(filepath.Dir(journalPath))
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
			return cleanup()
		}
		if stageExists {
			_ = os.RemoveAll(js.Stage)
		}
		if js.HadTarget && !targetExists && oldExists {
			if err := rename(js.Old, target); err != nil {
				return fmt.Errorf("backup: recover media prepared rollback: %w", err)
			}
		}
		return cleanup()
	case replacePhaseOldMoved:
		switch {
		case targetExists && oldExists && !stageExists:
			_ = os.RemoveAll(js.Old)
			return cleanup()
		case !targetExists && oldExists:
			if err := rename(js.Old, target); err != nil {
				return fmt.Errorf("backup: recover media old target: %w", err)
			}
			if stageExists {
				_ = os.RemoveAll(js.Stage)
			}
			return cleanup()
		case targetExists && oldExists && stageExists:
			return fmt.Errorf("backup: ambiguous media restore journal at %s", journalPath)
		case !targetExists && !oldExists && stageExists:
			_ = os.RemoveAll(js.Stage)
			return cleanup()
		case targetExists && !oldExists && !stageExists:
			return cleanup()
		default:
			return fmt.Errorf("backup: inconsistent media restore journal at %s", journalPath)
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
		return fmt.Errorf("backup: unknown media restore journal phase %q", js.Phase)
	}
}

func mediaJournalPath(absTarget string) string {
	return filepath.Join(filepath.Dir(absTarget), "."+filepath.Base(absTarget)+".remilia-media-restore.json")
}

func ensureWithin(root, target string) error {
	rel, err := filepath.Rel(root, target)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return fmt.Errorf("%w: path escapes target directory", ErrUnsafePath)
	}
	return nil
}

func writeFileSync(path string, data []byte, mode os.FileMode) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

func syncDirParent(dir string) {
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
}

const (
	replacePhasePrepared  = "prepared"
	replacePhaseOldMoved  = "old_moved"
	replacePhaseActivated = "activated"
)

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
	syncDirParent(dir)
	return nil
}
