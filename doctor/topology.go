package doctor

import (
	"fmt"
	"slices"
	"strings"

	"github.com/KomeiDiSanXian/remilia/v2/internal/configcheck"
)

// topologyFindings 汇总 #646 的配置拓扑问题：
//   - 规范化后冲突的监听地址（总是 fail，不支持 unsafe 覆盖）；
//   - 重叠/嵌套的 per-account spool/outbox/state 目录（默认 fail，
//     ha.allow_unsafe_shared_dirs 显式放行但记录 opt-in）；
//   - ha.mode=node + file outbox（默认 fail，ha.outbox.allow_unsafe_file 显式放行）。
func (s *session) topologyFindings() (problems []string, collisions []any, optIns []string) {
	if s.cfg == nil {
		return nil, nil, nil
	}
	listeners := make([]configcheck.Listener, 0, len(s.cfg.Listeners))
	for _, listener := range s.cfg.Listeners {
		listeners = append(listeners, configcheck.Listener{
			Owner:   listener.Owner,
			Address: listener.Address,
		})
	}
	for _, col := range configcheck.FindListenCollisions(listeners) {
		problems = append(problems, fmt.Sprintf(
			"listen address collision: %s %q conflicts with %s %q on port %d",
			col.First.Owner, strings.TrimSpace(col.First.Address),
			col.Second.Owner, strings.TrimSpace(col.Second.Address), col.Port))
		collisions = append(collisions, map[string]any{
			"kind":     "listen",
			"allowed":  false,
			"port":     col.Port,
			"first":    map[string]any{"owner": col.First.Owner, "address": strings.TrimSpace(col.First.Address)},
			"second":   map[string]any{"owner": col.Second.Owner, "address": strings.TrimSpace(col.Second.Address)},
			"relation": "same_port",
		})
	}

	dirProblems, dirCollisions, dirAllowed := s.accountDirCollisionFindings()
	if dirAllowed && len(dirCollisions) > 0 {
		optIns = appendUnique(optIns, "ha.allow_unsafe_shared_dirs")
	}
	if !dirAllowed {
		problems = append(problems, dirProblems...)
	}
	collisions = append(collisions, dirCollisions...)

	if s.cfg.HAMode == "node" && s.cfg.Outbox.Backend == "file" {
		if s.cfg.AllowUnsafeFileOutbox {
			optIns = appendUnique(optIns, "ha.outbox.allow_unsafe_file")
		} else {
			problems = append(problems, "ha.mode node requires ha.outbox.backend: redis; file outbox loses pending effects on crash takeover (set ha.outbox.backend: redis, or explicitly accept data loss with ha.outbox.allow_unsafe_file: true)")
		}
	}
	return problems, collisions, optIns
}

func (s *session) accountDirCollisionFindings() (problems []string, collisions []any, allowed bool) {
	if s.cfg == nil {
		return nil, nil, false
	}
	allowed = s.cfg.AllowUnsafeSharedDirs
	var targets []configcheck.DirTarget
	for i, account := range s.cfg.Accounts {
		owner := fmt.Sprintf("account[%d] (%s)", i, account.Ref.Key())
		targets = append(targets,
			configcheck.NewDirTarget(owner, "spool_dir", account.SpoolDir),
			configcheck.NewDirTarget(owner, "outbox_dir", account.OutboxDir),
			configcheck.NewDirTarget(owner, "state_dir", account.StateDir),
		)
	}
	for _, col := range configcheck.FindDirCollisions(targets) {
		relation := "is the same directory as"
		if col.Relation != "same" {
			relation = "overlaps (one path is nested inside the other)"
		}
		message := fmt.Sprintf(
			"directory collision: %s %s \"%s\" %s %s %s \"%s\"",
			col.First.Owner, col.First.Field, col.First.Path,
			relation,
			col.Second.Owner, col.Second.Field, col.Second.Path)
		if !allowed {
			problems = append(problems, message)
		}
		collisions = append(collisions, map[string]any{
			"kind":     "directory",
			"allowed":  allowed,
			"relation": col.Relation,
			"first": map[string]any{
				"owner": col.First.Owner, "field": col.First.Field, "path": col.First.Path,
			},
			"second": map[string]any{
				"owner": col.Second.Owner, "field": col.Second.Field, "path": col.Second.Path,
			},
		})
	}
	return problems, collisions, allowed
}

func appendUnique(values []string, value string) []string {
	if slices.Contains(values, value) {
		return values
	}
	return append(values, value)
}
