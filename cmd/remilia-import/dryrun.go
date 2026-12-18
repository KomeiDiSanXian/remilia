package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/state/sqlitestore"
)

// 导入差异决策的动作标签（#269）。dry-run 用 add/remove/skip/overwrite
// 逐项报告与现有 v2 state 相比会发生什么；permission/acl 采用非破坏性合并，
// 因此 remove 恒为 0。
const (
	decisionAdd       = "add"
	decisionRemove    = "remove"
	decisionSkip      = "skip"
	decisionOverwrite = "overwrite"
)

// 差异决策的原因标签，供 dry-run 报告与文档使用。
const (
	reasonMissingInV2        = "missing-in-v2"
	reasonAlreadyInV2        = "already-in-v2"
	reasonRevokedNotRestored = "revoked-in-v2-not-resurrected"
	reasonDeletedNotRestore  = "deleted-in-v2-not-resurrected"
	reasonPreservedV2Only    = "preserved-v2-only"
	reasonExistingMode       = "existing-v2-mode-preserved"
	reasonFirstImport        = "first-import"
	reasonV1NoACLMode        = "v1-has-no-acl-mode"
	reasonUnchanged          = "unchanged"
	reasonConflictKeepV2     = "conflict-keep-v2"
	reasonForceOverwrite     = "overwrite-with-force"
)

// importDecision 描述 dry-run 对单个导入条目做出的决定。
type importDecision struct {
	Action    string
	Namespace string
	Key       string
	Item      string
	Reason    string
	// Preserved 标记该 skip 决定是为了保留 v2-only 数据；
	// 它仍计入 skip，同时在汇总中单独计数。
	Preserved bool
}

// decisionSummary 是 dry-run 决策汇总计数。
type decisionSummary struct {
	Add       int
	Remove    int
	Skip      int
	Overwrite int
	Preserved int
}

func summarizeDecisions(decisions []importDecision) decisionSummary {
	var sum decisionSummary
	for _, d := range decisions {
		switch d.Action {
		case decisionAdd:
			sum.Add++
		case decisionRemove:
			sum.Remove++
		case decisionOverwrite:
			sum.Overwrite++
		case decisionSkip:
			sum.Skip++
		}
		if d.Preserved {
			sum.Preserved++
		}
	}
	return sum
}

// printDecisions 按稳定顺序输出 dry-run 的逐项决策与汇总计数。
func printDecisions(w io.Writer, decisions []importDecision) {
	for _, d := range decisions {
		fmt.Fprintf(w, "decision: %s namespace=%s key=%s", d.Action, d.Namespace, d.Key)
		if d.Item != "" {
			fmt.Fprintf(w, " item=%s", d.Item)
		}
		if d.Reason != "" {
			fmt.Fprintf(w, " reason=%s", d.Reason)
		}
		fmt.Fprintln(w)
	}
	sum := summarizeDecisions(decisions)
	fmt.Fprintf(w, "decisions: add=%d remove=%d skip=%d overwrite=%d preserved=%d\n",
		sum.Add, sum.Remove, sum.Skip, sum.Overwrite, sum.Preserved)
}

// importSnapshotNamespaces 是 importer 读写的全部插件 namespace。
var importSnapshotNamespaces = []string{
	permissionNamespace,
	importNamespace,
	aclNamespace,
	typeWelcome,
	typeCustomCommands,
	typeAutoresponder,
}

// snapshotStore 是只读的内存 state 视图，供 dry-run 读取现有 v2 state。
// 任何写入方法都会返回错误，保证 dry-run 不会产生副作用。
type snapshotStore struct {
	data map[string]map[string][]byte
}

func newSnapshotStore() *snapshotStore {
	return &snapshotStore{data: make(map[string]map[string][]byte)}
}

func (s *snapshotStore) putSnapshot(namespace, key string, value []byte) {
	if s.data[namespace] == nil {
		s.data[namespace] = make(map[string][]byte)
	}
	s.data[namespace][key] = state.CloneValue(value)
}

func (s *snapshotStore) Get(ctx context.Context, namespace, key string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	entries := s.data[namespace]
	if entries == nil {
		return nil, state.ErrNotFound
	}
	value, ok := entries[key]
	if !ok {
		return nil, state.ErrNotFound
	}
	return state.CloneValue(value), nil
}

func (s *snapshotStore) Put(context.Context, string, string, []byte, ...state.Opt) error {
	return errors.New("snapshotStore is read-only")
}

func (s *snapshotStore) CAS(context.Context, string, string, []byte, []byte) (bool, error) {
	return false, errors.New("snapshotStore is read-only")
}

func (s *snapshotStore) Delete(context.Context, string, string) error {
	return errors.New("snapshotStore is read-only")
}

func (s *snapshotStore) List(ctx context.Context, namespace, prefix string, limit int) ([]state.KV, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	entries := s.data[namespace]
	keys := make([]string, 0, len(entries))
	for key := range entries {
		if strings.HasPrefix(key, prefix) {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	if limit > 0 && len(keys) > limit {
		keys = keys[:limit]
	}
	out := make([]state.KV, 0, len(keys))
	for _, key := range keys {
		out = append(out, state.KV{Key: key, Value: state.CloneValue(entries[key])})
	}
	return out, nil
}

// fileSnapshotEntry / fileSnapshotNamespace 与 filestore 的 JSON 快照格式兼容。
type fileSnapshotEntry struct {
	Value     []byte     `json:"value"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
}

type fileSnapshotNamespace struct {
	Namespace string                       `json:"namespace"`
	Entries   map[string]fileSnapshotEntry `json:"entries"`
}

// loadStateSnapshot 在 dry-run 时只读加载现有 v2 state。
//
// file/sqlite 后端都只读取现有文件，不会创建目录、锁文件、SQLite 文件或
// 修改 state 内容；不存在的 state 视为空快照（首次导入场景）。
func loadStateSnapshot(ctx context.Context, backend, dir, accountKey string) (*snapshotStore, error) {
	switch backend {
	case "file":
		return loadFileStateSnapshot(dir, accountKey)
	case "sqlite":
		return loadSQLiteStateSnapshot(ctx, dir, accountKey)
	default:
		return nil, fmt.Errorf("unsupported state backend %q (want file or sqlite)", backend)
	}
}

func scopedRawNamespace(accountKey, namespace string) string {
	if accountKey == "" {
		return namespace
	}
	return accountKey + "/" + namespace
}

func loadFileStateSnapshot(dir, accountKey string) (*snapshotStore, error) {
	snap := newSnapshotStore()
	if dir == "" {
		return nil, errors.New("state dir is required")
	}
	info, err := os.Stat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return snap, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read v2 state dir %s: %w", dir, err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("v2 state dir %s is not a directory", dir)
	}
	now := time.Now()
	loaded := make(map[string]bool, len(importSnapshotNamespaces))
	for _, namespace := range importSnapshotNamespaces {
		rawNamespace := scopedRawNamespace(accountKey, namespace)
		sum := sha256.Sum256([]byte(rawNamespace))
		name := fmt.Sprintf("%x.json", sum[:16])
		path := filepath.Join(dir, name)
		raw, err := os.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("read v2 state %s: %w", path, err)
		}
		loaded[name] = true
		var data fileSnapshotNamespace
		if err := jsonx.Unmarshal(raw, &data); err != nil {
			return nil, fmt.Errorf("decode v2 state %s: %w", path, err)
		}
		if data.Namespace != "" && data.Namespace != rawNamespace {
			return nil, fmt.Errorf("v2 state %s namespace mismatch: got %q, want %q", path, data.Namespace, rawNamespace)
		}
		for key, entry := range data.Entries {
			if entry.ExpiresAt != nil && !entry.ExpiresAt.After(now) {
				continue
			}
			snap.putSnapshot(rawNamespace, key, entry.Value)
		}
	}
	// 其余 JSON 快照也必须可解析，避免把损坏的 state 目录误判为空/健康。
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("read v2 state dir %s: %w", dir, err)
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") || loaded[entry.Name()] {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("read v2 state %s: %w", path, err)
		}
		var data fileSnapshotNamespace
		if err := jsonx.Unmarshal(raw, &data); err != nil {
			return nil, fmt.Errorf("decode v2 state %s: %w", path, err)
		}
	}
	return snap, nil
}

func loadSQLiteStateSnapshot(ctx context.Context, dir, accountKey string) (*snapshotStore, error) {
	snap := newSnapshotStore()
	if dir == "" {
		return nil, errors.New("state dir is required")
	}
	path := filepath.Join(dir, "state.db")
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return snap, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read v2 sqlite state %s: %w", path, err)
	}
	if info.IsDir() {
		return nil, fmt.Errorf("v2 sqlite state %s is a directory", path)
	}
	if info.Size() == 0 {
		return nil, fmt.Errorf("v2 sqlite state %s is empty", path)
	}
	// 复制到临时目录再打开，避免 SQLite 在 dry-run 读取时在原 state 目录
	// 创建 -wal/-shm 文件或执行 checkpoint；同时保留未 checkpoint 的 WAL 内容。
	tmpDir, err := os.MkdirTemp("", "remilia-import-dryrun-*")
	if err != nil {
		return nil, fmt.Errorf("create dry-run snapshot dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()
	tmpPath := filepath.Join(tmpDir, "state.db")
	for _, suffix := range []string{"", "-wal", "-shm"} {
		raw, err := os.ReadFile(path + suffix)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("read v2 sqlite state %s: %w", path+suffix, err)
		}
		if err := os.WriteFile(tmpPath+suffix, raw, 0o600); err != nil {
			return nil, fmt.Errorf("write dry-run sqlite snapshot: %w", err)
		}
	}
	store, err := sqlitestore.Open(sqlitestore.Config{Path: tmpPath})
	if err != nil {
		return nil, fmt.Errorf("open v2 sqlite state %s read-only: %w", path, err)
	}
	defer func() { _ = store.Close() }()
	for _, namespace := range importSnapshotNamespaces {
		rawNamespace := scopedRawNamespace(accountKey, namespace)
		items, err := store.List(ctx, rawNamespace, "", 0)
		if err != nil {
			return nil, fmt.Errorf("read v2 sqlite state %s: %w", path, err)
		}
		for _, item := range items {
			snap.putSnapshot(rawNamespace, item.Key, item.Value)
		}
	}
	return snap, nil
}

// planLegacyDecisions 计算 legacy 写入计划相对现有 v2 state 的 dry-run 决策。
// 它只读取 scoped 快照，不写入任何值；冲突说明会追加到 report.Lines，
// 与真实写入路径的报告保持一致。
func planLegacyDecisions(ctx context.Context, scoped state.Store, reports []*legacyReport, force bool) ([]importDecision, error) {
	var decisions []importDecision
	for _, report := range reports {
		if report == nil {
			continue
		}
		planned := make(map[string]bool, len(report.Writes))
		conflicts := 0
		for _, write := range report.Writes {
			planned[write.Key] = true
			existing, err := scoped.Get(ctx, write.Namespace, write.Key)
			switch {
			case errors.Is(err, state.ErrNotFound):
				decisions = append(decisions, importDecision{
					Action: decisionAdd, Namespace: write.Namespace, Key: write.Key, Item: write.Record, Reason: reasonMissingInV2,
				})
			case err != nil:
				return nil, fmt.Errorf("read v2 state %s/%s: %w", write.Namespace, write.Key, err)
			case bytes.Equal(existing, write.Value):
				decisions = append(decisions, importDecision{
					Action: decisionSkip, Namespace: write.Namespace, Key: write.Key, Item: write.Record, Reason: reasonUnchanged,
				})
			case force:
				decisions = append(decisions, importDecision{
					Action: decisionOverwrite, Namespace: write.Namespace, Key: write.Key, Item: write.Record, Reason: reasonForceOverwrite,
				})
			default:
				conflicts++
				decisions = append(decisions, importDecision{
					Action: decisionSkip, Namespace: write.Namespace, Key: write.Key, Item: write.Record, Reason: reasonConflictKeepV2,
				})
				report.Lines = append(report.Lines, fmt.Sprintf(
					"conflict: %s/%s 已有不同的 v2 值（保留现有值；需要以 v1 为准时加 -force 覆盖）",
					write.Namespace, write.Key))
			}
		}
		report.Conflicts = conflicts
		if conflicts > 0 {
			report.Lines = append(report.Lines, fmt.Sprintf(
				"note: %d 个键与 v2 现有值冲突，默认保留 v2；需要以 v1 为准时重跑并加 -force", conflicts))
		}
		if !reportIsLegacyNamespace(report.Type) {
			continue
		}
		// 列出 v2 中已有但 v1 计划未提及的 key，明确它们会被保留且不会删除。
		items, err := scoped.List(ctx, report.Type, "", 0)
		if err != nil {
			return nil, fmt.Errorf("list v2 state %s: %w", report.Type, err)
		}
		for _, item := range items {
			if planned[item.Key] {
				continue
			}
			decisions = append(decisions, importDecision{
				Action: decisionSkip, Namespace: report.Type, Key: item.Key, Reason: reasonPreservedV2Only, Preserved: true,
			})
		}
	}
	return decisions, nil
}

func reportIsLegacyNamespace(name string) bool {
	switch name {
	case typeWelcome, typeCustomCommands, typeAutoresponder:
		return true
	default:
		return false
	}
}
