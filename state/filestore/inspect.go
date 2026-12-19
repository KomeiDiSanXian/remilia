package filestore

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

// Info 是 filestore 目录的只读健康快照。
type Info struct {
	Exists         bool     `json:"exists"`
	SnapshotFiles  int      `json:"snapshot_files"`
	Namespaces     int      `json:"namespaces"`
	Entries        int      `json:"entries"`
	ExpiredEntries int      `json:"expired_entries"`
	CorruptFiles   int      `json:"corrupt_files"`
	JournalPresent bool     `json:"journal_present"`
	JournalValid   bool     `json:"journal_valid"`
	JournalPhase   string   `json:"journal_phase,omitempty"`
	StageDirs      int      `json:"stage_dirs"`
	OldDirs        int      `json:"old_dirs"`
	TempFiles      int      `json:"temp_files"`
	JournalTemps   int      `json:"journal_temps"`
	NeedsRepair    bool     `json:"needs_repair"`
	Warnings       []string `json:"warnings,omitempty"`
}

// RepairResult 是 filestore 修复前后的快照与执行动作。
type RepairResult struct {
	Changed bool     `json:"changed"`
	Actions []string `json:"actions"`
	Before  Info     `json:"before"`
	After   Info     `json:"after"`
}

// Inspect 只读检查目录快照、ReplaceScope journal、staging/old 目录与临时文件。
//
// 不调用 RecoverDir、不创建目录、不删除/重命名任何文件；所有计数均不读取或
// 输出状态值内容。
func Inspect(dir string) (Info, error) {
	info := Info{}
	if strings.TrimSpace(dir) == "" {
		return info, errors.New("filestore: dir is required")
	}
	st, err := os.Stat(dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return info, fmt.Errorf("filestore: inspect stat: %w", err)
	}
	exists := err == nil
	if exists && !st.IsDir() {
		return info, fmt.Errorf("filestore: inspect %s is not a directory", dir)
	}
	info.Exists = exists
	if exists {
		entries, readErr := os.ReadDir(dir)
		if readErr != nil {
			return info, fmt.Errorf("filestore: inspect dir: %w", readErr)
		}
		now := time.Now()
		namespaces := make(map[string]struct{})
		for _, entry := range entries {
			name := entry.Name()
			if entry.IsDir() {
				continue
			}
			if strings.HasPrefix(name, ".state-") && strings.HasSuffix(name, ".tmp") {
				info.TempFiles++
				continue
			}
			if strings.HasPrefix(name, ".") || !strings.HasSuffix(name, ".json") {
				continue
			}
			info.SnapshotFiles++
			path := filepath.Join(dir, name)
			raw, readErr := os.ReadFile(path)
			if readErr != nil {
				info.CorruptFiles++
				info.Warnings = append(info.Warnings, fmt.Sprintf("snapshot %s unreadable", name))
				continue
			}
			var data fileData
			if unmarshalErr := jsonx.Unmarshal(raw, &data); unmarshalErr != nil {
				info.CorruptFiles++
				info.Warnings = append(info.Warnings, fmt.Sprintf("snapshot %s corrupt JSON", name))
				continue
			}
			if data.Namespace == "" {
				info.CorruptFiles++
				info.Warnings = append(info.Warnings, fmt.Sprintf("snapshot %s has empty namespace", name))
				continue
			}
			namespaces[data.Namespace] = struct{}{}
			for _, item := range data.Entries {
				info.Entries++
				if item.ExpiresAt != nil && !now.Before(*item.ExpiresAt) {
					info.ExpiredEntries++
				}
			}
		}
		info.Namespaces = len(namespaces)
	}

	journalPath := replaceJournalPath(dir)
	if data, readErr := os.ReadFile(journalPath); readErr == nil {
		info.JournalPresent = true
		var js replaceJournal
		if unmarshalErr := jsonx.Unmarshal(data, &js); unmarshalErr != nil {
			info.JournalValid = false
			info.Warnings = append(info.Warnings, "replace journal is corrupt JSON")
		} else {
			info.JournalValid = true
			info.JournalPhase = js.Phase
		}
	} else if !errors.Is(readErr, os.ErrNotExist) {
		return info, fmt.Errorf("filestore: inspect journal: %w", readErr)
	}

	parent, base, err := replacePaths(dir)
	if err != nil {
		return info, err
	}
	stagePrefix := "." + base + ".stage-"
	oldPrefix := "." + base + ".old-"
	if parentEntries, readErr := os.ReadDir(parent); readErr == nil {
		for _, entry := range parentEntries {
			name := entry.Name()
			switch {
			case entry.IsDir() && strings.HasPrefix(name, stagePrefix):
				info.StageDirs++
			case entry.IsDir() && strings.HasPrefix(name, oldPrefix):
				info.OldDirs++
			case !entry.IsDir() && strings.HasPrefix(name, ".remilia-journal-") && strings.HasSuffix(name, ".tmp"):
				info.JournalTemps++
			}
		}
	} else if !errors.Is(readErr, os.ErrNotExist) {
		return info, fmt.Errorf("filestore: inspect parent dir: %w", readErr)
	}
	info.NeedsRepair = info.JournalPresent || info.StageDirs > 0 || info.OldDirs > 0 || info.TempFiles > 0 || info.JournalTemps > 0
	return info, nil
}

// Repair 执行文档化的安全恢复：按 journal 回滚/提交 ReplaceScope、清理遗留
// staging/old 目录与临时文件，并验证目录可正常打开和无损坏快照。
//
// 只应在没有活跃 owner（离线或持有账号租约）时调用；损坏的 snapshot 文件
// 不会被覆盖或删除，直接返回错误。
func Repair(dir string) (RepairResult, error) {
	result := RepairResult{Actions: make([]string, 0)}
	before, err := Inspect(dir)
	if err != nil {
		return result, err
	}
	result.Before = before
	if !before.Exists && !before.NeedsRepair && !before.JournalPresent {
		result.After = before
		return result, nil
	}
	if before.CorruptFiles > 0 {
		return result, fmt.Errorf("filestore: refusing repair: %d corrupt snapshot file(s)", before.CorruptFiles)
	}
	if before.JournalPresent {
		if err := recoverReplaceJournal(dir); err != nil {
			return result, err
		}
		result.Actions = append(result.Actions, "recover_replace_journal")
		result.Changed = true
	}
	if entries, readErr := os.ReadDir(dir); readErr == nil {
		for _, entry := range entries {
			name := entry.Name()
			if entry.IsDir() {
				continue
			}
			if strings.HasPrefix(name, ".state-") && strings.HasSuffix(name, ".tmp") {
				if err := os.Remove(filepath.Join(dir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
					return result, err
				}
				result.Actions = append(result.Actions, "remove_temp_file")
				result.Changed = true
			}
		}
	} else if !errors.Is(readErr, os.ErrNotExist) {
		return result, fmt.Errorf("filestore: repair read dir: %w", readErr)
	}
	parent, base, err := replacePaths(dir)
	if err != nil {
		return result, err
	}
	stagePrefix := "." + base + ".stage-"
	oldPrefix := "." + base + ".old-"
	parentEntries, err := os.ReadDir(parent)
	if err != nil {
		return result, fmt.Errorf("filestore: repair read parent: %w", err)
	}
	for _, entry := range parentEntries {
		name := entry.Name()
		path := filepath.Join(parent, name)
		switch {
		case entry.IsDir() && (strings.HasPrefix(name, stagePrefix) || strings.HasPrefix(name, oldPrefix)):
			if err := os.RemoveAll(path); err != nil {
				return result, err
			}
			result.Actions = append(result.Actions, "remove_orphan_stage")
			result.Changed = true
		case !entry.IsDir() && strings.HasPrefix(name, ".remilia-journal-") && strings.HasSuffix(name, ".tmp"):
			if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
				return result, err
			}
			result.Actions = append(result.Actions, "remove_journal_temp")
			result.Changed = true
		}
	}
	// 验证恢复后的目录可正常打开且无损坏快照。
	after, err := Inspect(dir)
	if err != nil {
		return result, err
	}
	result.After = after
	if after.CorruptFiles > 0 || after.JournalPresent || after.StageDirs > 0 || after.OldDirs > 0 || after.TempFiles > 0 || after.JournalTemps > 0 {
		return result, fmt.Errorf("filestore: repair verification failed")
	}
	if after.Exists {
		store, openErr := Open(Config{Dir: dir})
		if openErr != nil {
			return result, openErr
		}
		if _, listErr := store.ListNamespaces(context.Background()); listErr != nil {
			return result, listErr
		}
	}
	if !result.Changed {
		result.After = after
	}
	return result, nil
}
