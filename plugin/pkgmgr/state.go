package pkgmgr

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin/trust"
)

const (
	// StateSchema 是包管理器状态文件 schema。
	StateSchema = 1
	stateFile   = "state.json"
	journalFile = "transaction.json"
	auditFile   = "audit.jsonl"
)

// State 是包管理器的持久化元数据。
//
// 元数据、备份与事务日志都位于 state_dir；即使 state 丢失，已安装插件仍
// 可按手工 external_plugins + lockfile 工作流验证（向后兼容）。
type State struct {
	Schema         int      `json:"schema"`
	NextSnapshotID uint64   `json:"next_snapshot_id,omitempty"`
	Plugins        []Record `json:"plugins"`
}

// RecordData 是一个已安装插件的不可变状态快照数据。
type RecordData struct {
	Version        string   `json:"version"`
	Source         string   `json:"source,omitempty"`
	Registry       string   `json:"registry,omitempty"`
	ArtifactPath   string   `json:"artifact_path"`
	ManifestPath   string   `json:"manifest_path"`
	ManifestSHA256 string   `json:"manifest_sha256"`
	ArtifactSHA256 string   `json:"artifact_sha256"`
	KeyID          string   `json:"key_id,omitempty"`
	Signature      string   `json:"signature,omitempty"`
	Scope          string   `json:"scope,omitempty"`
	Events         []string `json:"events,omitempty"`
	Constraint     string   `json:"constraint,omitempty"`
	InstalledAt    string   `json:"installed_at,omitempty"`
	UpdatedAt      string   `json:"updated_at,omitempty"`
	// StateSchemaVersion 记录安装 manifest 声明的运行时状态 schema 版本（#649）。
	StateSchemaVersion int `json:"state_schema_version,omitempty"`
}

// Record 是一个插件的当前元数据与有界回滚历史。
type Record struct {
	Name    string      `json:"name"`
	Removed bool        `json:"removed,omitempty"`
	Data    *RecordData `json:"data,omitempty"`
	History []Snapshot  `json:"history,omitempty"`
}

// Snapshot 是执行一次变更前的状态，用于 rollback 或 crash recovery 之外的显式回滚。
type Snapshot struct {
	ID              uint64          `json:"id"`
	Operation       string          `json:"operation"`
	At              string          `json:"at,omitempty"`
	Previous        *RecordData     `json:"previous,omitempty"`
	ConfigEntry     *ExternalPlugin `json:"config_entry,omitempty"`
	ConfigPresent   bool            `json:"config_present,omitempty"`
	LockEntry       *trust.Entry    `json:"lock_entry,omitempty"`
	LockPresent     bool            `json:"lock_present,omitempty"`
	ArtifactBackup  string          `json:"artifact_backup,omitempty"`
	ArtifactPresent bool            `json:"artifact_present,omitempty"`
	ManifestBackup  string          `json:"manifest_backup,omitempty"`
	ManifestPresent bool            `json:"manifest_present,omitempty"`
	// StateSchemaVersion 是操作前活动记录的运行时状态 schema 版本（#649）。
	StateSchemaVersion int `json:"state_schema_version,omitempty"`
}

// statePath 返回状态文件路径。
func statePath(stateDir string) string { return filepath.Join(stateDir, stateFile) }

// journalPath 返回事务日志路径。
func journalPath(stateDir string) string { return filepath.Join(stateDir, journalFile) }

// auditPath 返回审计 JSONL 路径。
func auditPath(stateDir string) string { return filepath.Join(stateDir, auditFile) }

func backupRelPath(name string, id uint64, ext string) string {
	return "backups/" + name + "/" + strconv.FormatUint(id, 10) + ext
}

func backupAbsPath(stateDir, rel string) string {
	return filepath.Join(stateDir, filepath.FromSlash(rel))
}

func validateBackupRelPath(rel string) error {
	if rel == "" {
		return nil
	}
	if strings.HasPrefix(rel, "/") || strings.Contains(rel, "\\") {
		return fmt.Errorf("invalid backup path %q", rel)
	}
	for seg := range strings.SplitSeq(rel, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return fmt.Errorf("invalid backup path %q", rel)
		}
	}
	return nil
}

// LoadState 读取状态；文件不存在时返回空状态。
func LoadState(stateDir string) (*State, error) {
	data, err := os.ReadFile(statePath(stateDir))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return &State{Schema: StateSchema, Plugins: make([]Record, 0)}, nil
		}
		return nil, fmt.Errorf("plugin pkgmgr: read state %s: %w", statePath(stateDir), err)
	}
	state, err := ParseState(data)
	if err != nil {
		return nil, fmt.Errorf("plugin pkgmgr: state %s: %w", statePath(stateDir), err)
	}
	return state, nil
}

// ParseState 解析并校验状态字节。
func ParseState(data []byte) (*State, error) {
	if len(strings.TrimSpace(string(data))) == 0 {
		return nil, errors.New("empty state file")
	}
	var state State
	if err := jsonx.Unmarshal(data, &state); err != nil {
		return nil, fmt.Errorf("decode state: %v", err)
	}
	if state.Schema != StateSchema {
		if state.Schema == 0 {
			// 预发布 schema 0（缺失 schema 字段）在 v2.0 前移除兼容（#679）。
			return nil, fmt.Errorf("%w: missing state schema (pre-2.0 pkgmgr state is unsupported; want %d)", ErrInvalidConfig, StateSchema)
		}
		return nil, fmt.Errorf("%w: unsupported state schema %d (want %d)", ErrInvalidConfig, state.Schema, StateSchema)
	}
	seen := make(map[string]struct{}, len(state.Plugins))
	for i := range state.Plugins {
		rec := &state.Plugins[i]
		if err := validatePluginName(rec.Name); err != nil {
			return nil, fmt.Errorf("plugins[%d]: %v", i, err)
		}
		if _, dup := seen[rec.Name]; dup {
			return nil, fmt.Errorf("duplicate state record %q", rec.Name)
		}
		seen[rec.Name] = struct{}{}
		if !rec.Removed {
			if rec.Data == nil {
				return nil, fmt.Errorf("plugin %q: active record is missing data", rec.Name)
			}
			if err := rec.Data.validate(); err != nil {
				return nil, fmt.Errorf("plugin %q: %w", rec.Name, err)
			}
		}
		for j, snap := range rec.History {
			if snap.StateSchemaVersion < 0 {
				return nil, fmt.Errorf("plugin %q history[%d]: state_schema_version must be >= 0", rec.Name, j)
			}
			if snap.Previous != nil {
				if err := snap.Previous.validate(); err != nil {
					return nil, fmt.Errorf("plugin %q history[%d]: %w", rec.Name, j, err)
				}
			}
			for _, rel := range []string{snap.ArtifactBackup, snap.ManifestBackup} {
				if err := validateBackupRelPath(rel); err != nil {
					return nil, fmt.Errorf("plugin %q history[%d]: %w", rec.Name, j, err)
				}
			}
		}
	}
	return &state, nil
}

func (d *RecordData) validate() error {
	if d == nil {
		return errors.New("nil record data")
	}
	if strings.TrimSpace(d.Version) == "" {
		return errors.New("version is required")
	}
	if strings.TrimSpace(d.ArtifactPath) == "" || strings.TrimSpace(d.ManifestPath) == "" {
		return errors.New("artifact_path and manifest_path are required")
	}
	if err := validateHash(d.ManifestSHA256, "manifest_sha256"); err != nil {
		return err
	}
	if err := validateHash(d.ArtifactSHA256, "artifact_sha256"); err != nil {
		return err
	}
	if d.StateSchemaVersion < 0 {
		return errors.New("state_schema_version must be >= 0")
	}
	return nil
}

// MarshalState 返回确定性的缩进 JSON（带换行）。
func MarshalState(state *State) ([]byte, error) {
	if state == nil {
		return nil, errors.New("plugin pkgmgr: nil state")
	}
	normalized := State{Schema: StateSchema, NextSnapshotID: state.NextSnapshotID, Plugins: make([]Record, 0, len(state.Plugins))}
	for _, rec := range state.Plugins {
		copyRec := rec
		if rec.History == nil {
			copyRec.History = nil
		} else {
			copyRec.History = append([]Snapshot(nil), rec.History...)
		}
		normalized.Plugins = append(normalized.Plugins, copyRec)
	}
	sort.Slice(normalized.Plugins, func(i, j int) bool { return normalized.Plugins[i].Name < normalized.Plugins[j].Name })
	data, err := jsonx.MarshalIndent(normalized)
	if err != nil {
		return nil, fmt.Errorf("plugin pkgmgr: encode state: %w", err)
	}
	return append(data, '\n'), nil
}

func (s *State) findRecord(name string) (int, *Record) {
	if s == nil {
		return -1, nil
	}
	for i := range s.Plugins {
		if s.Plugins[i].Name == name {
			return i, &s.Plugins[i]
		}
	}
	return -1, nil
}

func (s *State) activeRecord(name string) (*Record, bool) {
	_, rec := s.findRecord(name)
	if rec == nil || rec.Removed || rec.Data == nil {
		return nil, false
	}
	return rec, true
}

func (s *State) setRecord(rec Record) {
	if idx, _ := s.findRecord(rec.Name); idx >= 0 {
		s.Plugins[idx] = rec
		return
	}
	s.Plugins = append(s.Plugins, rec)
}

func (s *State) deleteRecord(name string) {
	idx, _ := s.findRecord(name)
	if idx >= 0 {
		s.Plugins = append(s.Plugins[:idx], s.Plugins[idx+1:]...)
	}
}

func (s *State) nextSnapshot() uint64 {
	s.NextSnapshotID++
	if s.NextSnapshotID == 0 {
		s.NextSnapshotID = 1
	}
	return s.NextSnapshotID
}

// prunedBackups 返回被历史裁剪后不再引用的备份文件相对路径。
func prunedBackups(history []Snapshot) []string {
	var out []string
	for _, snap := range history {
		if snap.ArtifactBackup != "" {
			out = append(out, snap.ArtifactBackup)
		}
		if snap.ManifestBackup != "" {
			out = append(out, snap.ManifestBackup)
		}
	}
	return out
}

func capHistory(history []Snapshot, max int) (kept []Snapshot, pruned []string) {
	if max <= 0 {
		max = maxHistorySnapshots
	}
	if len(history) <= max {
		return history, nil
	}
	pruned = prunedBackups(history[max:])
	return history[:max], pruned
}

func snapshotBackups(snapshot Snapshot) []string {
	var out []string
	if snapshot.ArtifactBackup != "" {
		out = append(out, snapshot.ArtifactBackup)
	}
	if snapshot.ManifestBackup != "" {
		out = append(out, snapshot.ManifestBackup)
	}
	return out
}
