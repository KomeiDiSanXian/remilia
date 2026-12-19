package doctor

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/gofrs/flock"

	"github.com/KomeiDiSanXian/remilia/v2/effect/fileoutbox"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/spool/wal"
	"github.com/KomeiDiSanXian/remilia/v2/state/filestore"
	"github.com/KomeiDiSanXian/remilia/v2/state/sqlitestore"
)

func mediaBackendLabel(backend string) string {
	if strings.TrimSpace(backend) == "" {
		return "local"
	}
	return strings.ToLower(strings.TrimSpace(backend))
}

const (
	// clockSkewThreshold 是允许的本机与 Redis 时钟偏差。
	clockSkewThreshold = 5 * time.Second
	// k8sServiceAccountDir 是 in-cluster ServiceAccount 挂载点。
	k8sServiceAccountDir = "/var/run/secrets/kubernetes.io/serviceaccount"
	// doctorNamespace 是只读探测使用的命名空间，不接触生产 key。
	doctorNamespace = "doctor"
)

// checkConfig 校验配置加载结果、严格字段与环境变量展开。
func (s *session) checkConfig(context.Context) Check {
	if s.in.ConfigErr != nil {
		check := failCheck("config is invalid: %v", s.in.ConfigErr)
		check.Hint = "fix the YAML or values; run remilia --config=<path> --check for the same strict validation"
		return check
	}
	if s.cfg == nil {
		return unknownCheck("no config was provided")
	}
	if s.accountsErr != nil {
		check := failCheck("%v", s.accountsErr)
		check.Hint = "use tenant/platform/account exactly as written in the config"
		return check
	}

	details := map[string]any{
		"path":     s.configPath(),
		"accounts": len(s.cfg.Accounts),
		"backends": map[string]any{
			"state":  s.cfg.State.Backend,
			"lease":  s.cfg.Lease.Backend,
			"spool":  s.cfg.Spool.Backend,
			"outbox": s.cfg.Outbox.Backend,
			"media":  mediaBackendLabel(s.cfg.Media.Backend),
		},
		// #629：node/cluster 插件状态使用保留前缀，不在账号备份范围内；需要
		// 持久化后端（file/sqlite/redis）并由运维单独备份共享状态后端。
		"plugin_state_scope":   "node=/@node/<node-id> cluster=/@cluster (outside account backups)",
		"plugin_state_backend": s.cfg.State.Backend,
	}
	refs, missing, err := scanEnvRefs(s.configPath())
	if err != nil {
		details["env_scan_error"] = err.Error()
	} else if len(refs) > 0 {
		details["env_expanded"] = refs
	}
	if len(missing) > 0 {
		details["env_missing"] = missing
		check := failCheck("config references unset environment variables: %s", strings.Join(missing, ", "))
		check.Hint = "export the variables before starting (values are never printed) or remove the references"
		check.Details = details
		return check
	}
	problems, collisions, optIns := s.topologyFindings()
	if len(collisions) > 0 {
		details["topology_collisions"] = collisions
	}
	if len(optIns) > 0 {
		details["unsafe_opt_ins"] = optIns
	}
	if len(problems) > 0 {
		message := problems[0]
		if len(problems) > 1 {
			message = fmt.Sprintf("%s (and %d more topology issue(s); see details)", message, len(problems)-1)
		}
		check := failCheck("%s", message)
		check.Hint = "use distinct listener host:port values and distinct/non-nested per-account spool_dir/outbox_dir/state_dir; ha.mode node also requires ha.outbox.backend redis unless the explicit unsafe opt-ins are documented and accepted"
		check.Details = details
		return check
	}
	check := passCheck("config parsed with strict fields (%d accounts)", len(s.cfg.Accounts))
	if len(refs) > 0 {
		check.Message = fmt.Sprintf("config parsed with strict fields (%d accounts; %d env vars expanded)", len(s.cfg.Accounts), len(refs))
	}
	if s.cfg.QoSQuotaMemory {
		details["qos_quota_persistence"] = "process-local (state.backend=memory): resets on drain/resume/restart; use file/sqlite/redis for persistent quotas"
		check.Hint = "set state.backend=file/sqlite/redis to persist QoS daily_used/token bucket across drain/resume/restart/failover"
	}
	if len(s.cfg.Warnings) > 0 {
		if len(s.cfg.Warnings) == 1 {
			check.Message += "; deprecation warning: " + s.cfg.Warnings[0]
		} else {
			check.Message += fmt.Sprintf("; %d deprecation warnings: %s", len(s.cfg.Warnings), strings.Join(s.cfg.Warnings, " | "))
		}
		details["deprecation_warnings"] = append([]string(nil), s.cfg.Warnings...)
	}
	if len(optIns) > 0 {
		check.Message += fmt.Sprintf("; unsafe opt-in enabled: %s", strings.Join(optIns, ", "))
	}
	check.Details = details
	return check
}

// scanEnvRefs 返回配置文件中引用的环境变量名与缺失项；整行注释会被忽略。
func scanEnvRefs(path string) (refs, missing []string, err error) {
	if path == "" {
		return nil, nil, nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, err
	}
	seen := make(map[string]struct{})
	for line := range strings.SplitSeq(string(raw), "\n") {
		line = stripYAMLComment(line)
		if strings.TrimSpace(line) == "" {
			continue
		}
		for i := 0; i < len(line); i++ {
			if line[i] != '$' {
				continue
			}
			name, next := envNameAt(line, i)
			i = next
			if name == "" {
				continue
			}
			if _, ok := seen[name]; ok {
				continue
			}
			seen[name] = struct{}{}
			refs = append(refs, name)
			if _, ok := os.LookupEnv(name); !ok {
				missing = append(missing, name)
			}
		}
	}
	sort.Strings(refs)
	sort.Strings(missing)
	return refs, missing, nil
}

// envNameAt 解析 $NAME 或 ${NAME}，返回变量名与下一个扫描位置。
func envNameAt(line string, at int) (string, int) {
	i := at + 1
	if i >= len(line) {
		return "", at
	}
	if line[i] == '{' {
		end := strings.IndexByte(line[i+1:], '}')
		if end < 0 {
			return "", len(line)
		}
		name := line[i+1 : i+1+end]
		if !validEnvName(name) {
			return "", i + 1 + end
		}
		return name, i + 1 + end
	}
	start := i
	if !isEnvStart(line[i]) {
		return "", at
	}
	for i < len(line) && isEnvPart(line[i]) {
		i++
	}
	return line[start:i], i - 1
}

func validEnvName(name string) bool {
	if name == "" || !isEnvStart(name[0]) {
		return false
	}
	for i := 1; i < len(name); i++ {
		if !isEnvPart(name[i]) {
			return false
		}
	}
	return true
}

func isEnvStart(c byte) bool {
	return c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func isEnvPart(c byte) bool {
	return isEnvStart(c) || (c >= '0' && c <= '9')
}

// stripYAMLComment 去掉 YAML 行内注释；引号内的 # 保留。
func stripYAMLComment(line string) string {
	var quote byte
	for i := 0; i < len(line); i++ {
		switch line[i] {
		case '\'', '"':
			switch quote {
			case 0:
				quote = line[i]
			case line[i]:
				quote = 0
			}
		case '#':
			if quote == 0 && (i == 0 || line[i-1] == ' ' || line[i-1] == '\t') {
				return line[:i]
			}
		}
	}
	return line
}

type dirTarget struct {
	kind string
	path string
}

// checkDataDir 探测现有状态/spool/outbox/dlq/lease 目录是否可写。
//
// 只探测已存在的目录：缺失目录不会被创建，全部缺失时报告为未初始化
// （skip）；若父路径被文件占据或权限错误导致不可用，则报告失败（#354）。
func (s *session) checkDataDir(context.Context) Check {
	accounts, skip := s.accountScope()
	if skip != nil {
		return *skip
	}
	dirProblems, dirCollisions, _ := s.accountDirCollisionFindings()
	if len(dirProblems) > 0 {
		check := failCheck("%s", dirProblems[0])
		if len(dirProblems) > 1 {
			check.Message = fmt.Sprintf("%s (and %d more directory collision(s); see details)", dirProblems[0], len(dirProblems)-1)
		}
		check.Hint = "use distinct/non-nested per-account spool_dir/outbox_dir/state_dir, or explicitly accept corruption risk with ha.allow_unsafe_shared_dirs: true"
		check.Details = map[string]any{"collisions": dirCollisions}
		return check
	}
	targets := s.dataDirs(accounts)
	if len(targets) == 0 {
		if len(dirCollisions) > 0 {
			check := passCheck("no local data directories are probed; %d overlapping account director%s allowed by ha.allow_unsafe_shared_dirs", len(dirCollisions), pluralY(len(dirCollisions)))
			check.Details = map[string]any{"collisions": dirCollisions}
			return check
		}
		return skipCheck("no local data directories are used by the configured backends")
	}
	entries := make([]any, 0, len(targets))
	failed, missing := 0, 0
	for _, target := range targets {
		entry := map[string]any{"kind": target.kind, "path": target.path}
		if missingDirPath(target.path) {
			missing++
			entry["exists"] = false
			entry["initialized"] = false
			entries = append(entries, entry)
			continue
		}
		if err := probeWritableDir(target.path); err != nil {
			failed++
			entry["writable"] = false
			entry["error"] = err.Error()
		} else {
			entry["writable"] = true
		}
		entries = append(entries, entry)
	}
	details := map[string]any{"directories": entries, "not_initialized": missing}
	if len(dirCollisions) > 0 {
		details["collisions"] = dirCollisions
	}
	switch {
	case failed > 0:
		check := failCheck("%d of %d data directories are not writable", failed, len(targets))
		check.Hint = "check ownership/permissions and free disk space; doctor never creates missing directories"
		check.Details = details
		return check
	case missing == len(targets):
		check := skipCheck("data directories are not initialized for any target (first start)")
		check.Hint = "start the node once to create the directories, then re-run doctor"
		check.Details = details
		return check
	default:
		check := passCheck("all %d existing data directories are writable", len(targets)-missing)
		if missing > 0 {
			check.Message += fmt.Sprintf(" (%d not initialized)", missing)
		}
		if len(dirCollisions) > 0 {
			check.Message += fmt.Sprintf("; %d overlapping directory collision(s) allowed by ha.allow_unsafe_shared_dirs", len(dirCollisions))
		}
		check.Details = details
		return check
	}
}

func pluralY(n int) string {
	if n == 1 {
		return "y"
	}
	return "ies"
}

// missingDirPath 报告 path 是否只是尚未创建（父路径中没有被文件/权限阻塞）。
// 父路径是普通文件时按失败而不是“未初始化”处理。
func missingDirPath(path string) bool {
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		return false
	}
	dir := filepath.Dir(path)
	for {
		info, err := os.Stat(dir)
		switch {
		case err == nil:
			return info.IsDir()
		case !errors.Is(err, os.ErrNotExist):
			return false
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return true
		}
		dir = parent
	}
}

// dataDirs 返回当前后端实际使用的本地目录，路径与 buildRuntime/buildLease 一致。
func (s *session) dataDirs(accounts []Account) []dirTarget {
	var out []dirTarget
	if s.cfg.Lease.Backend == "file" {
		out = append(out, dirTarget{"lease", s.cfg.Lease.Dir})
	}
	for _, a := range accounts {
		switch s.cfg.State.Backend {
		case "file":
			out = append(out, dirTarget{"state", a.StateDir})
		case "sqlite":
			if a.StatePath != "" {
				out = append(out, dirTarget{"state", filepath.Dir(a.StatePath)})
			} else {
				out = append(out, dirTarget{"state", a.StateDir})
			}
		}
		if s.cfg.Spool.Backend == "wal" {
			out = append(out, dirTarget{"spool", a.SpoolDir})
		}
		if s.cfg.Outbox.Backend == "file" {
			out = append(out, dirTarget{"outbox", a.OutboxDir})
		}
		if a.DLQDir != "" {
			out = append(out, dirTarget{"dlq", a.DLQDir})
		}
	}
	seen := make(map[string]struct{}, len(out))
	deduped := make([]dirTarget, 0, len(out))
	for _, target := range out {
		if target.path == "" {
			continue
		}
		if _, ok := seen[target.path]; ok {
			continue
		}
		seen[target.path] = struct{}{}
		deduped = append(deduped, target)
	}
	return deduped
}

// probeWritableDir 在已存在的目录中写入、同步、删除一个临时文件。
//
// 不调用 os.MkdirAll：缺失路径直接返回错误，保持 doctor 只读（#354）。
// 临时探针文件只用于验证现有目录可写，退出前会删除。
func probeWritableDir(dir string) error {
	if dir == "" {
		return errors.New("directory is empty")
	}
	info, err := os.Stat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("directory %s does not exist (doctor is read-only and will not create it)", dir)
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("%s is not a directory", dir)
	}
	f, err := os.CreateTemp(dir, ".doctor-*")
	if err != nil {
		return err
	}
	name := f.Name()
	defer func() { _ = os.Remove(name) }()
	if _, err := f.Write([]byte("remilia doctor probe\n")); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// checkState 验证状态后端可用；file/sqlite 只 Open + List，不写入生产 key。
func (s *session) checkState(ctx context.Context) Check {
	accounts, skip := s.accountScope()
	if skip != nil {
		return *skip
	}
	backend := s.cfg.State.Backend
	switch backend {
	case "memory":
		return passCheck("state backend memory has no external dependency")
	case "file", "sqlite":
		return s.checkLocalState(ctx, accounts)
	case "redis":
		info, err := s.probe.Redis(ctx, RedisConfig{
			Addr:     s.cfg.State.Addr,
			Username: s.cfg.State.Username,
			Password: s.cfg.State.Password,
		})
		if err != nil {
			check := failCheck("state backend redis is unreachable: %v", err)
			check.Hint = "verify state.addr and Redis credentials; the address is redacted from errors if it contains secrets"
			return check
		}
		check := passCheck("state backend redis is reachable (version=%s cluster=%t)", dash(info.Version), info.ClusterEnabled)
		check.Details = map[string]any{"backend": "redis", "version": info.Version, "cluster": info.ClusterEnabled}
		return check
	default:
		return unknownCheck("state backend %q is not supported by doctor", backend)
	}
}

func (s *session) checkLocalState(ctx context.Context, accounts []Account) Check {
	if len(accounts) == 0 {
		return unknownCheck("no accounts configured")
	}
	backend := s.cfg.State.Backend
	entries := make([]any, 0, len(accounts))
	failed, missing, verified := 0, 0, 0
	for _, account := range accounts {
		key := account.Ref.Key()
		entry := map[string]any{"account": key}
		switch backend {
		case "file":
			entry["dir"] = account.StateDir
			if account.StateDir == "" {
				failed++
				entry["error"] = "state_dir is empty"
				entries = append(entries, entry)
				continue
			}
			if _, err := os.Stat(account.StateDir); errors.Is(err, os.ErrNotExist) {
				missing++
				entry["initialized"] = false
				entries = append(entries, entry)
				continue
			} else if err != nil {
				failed++
				entry["error"] = err.Error()
				entries = append(entries, entry)
				continue
			}
			store, err := filestore.Open(filestore.Config{Dir: account.StateDir})
			if err != nil {
				failed++
				entry["error"] = err.Error()
				entries = append(entries, entry)
				continue
			}
			if _, err := store.List(ctx, doctorNamespace, "", 1); err != nil {
				failed++
				entry["error"] = err.Error()
				entries = append(entries, entry)
				continue
			}
		case "sqlite":
			entry["path"] = account.StatePath
			if account.StatePath == "" {
				failed++
				entry["error"] = "state path is empty"
				entries = append(entries, entry)
				continue
			}
			if _, err := os.Stat(account.StatePath); errors.Is(err, os.ErrNotExist) {
				missing++
				entry["initialized"] = false
				entries = append(entries, entry)
				continue
			} else if err != nil {
				failed++
				entry["error"] = err.Error()
				entries = append(entries, entry)
				continue
			}
			store, err := sqlitestore.Open(sqlitestore.Config{Path: account.StatePath})
			if err != nil {
				failed++
				entry["error"] = err.Error()
				entries = append(entries, entry)
				continue
			}
			_, listErr := store.List(ctx, doctorNamespace, "", 1)
			closeErr := store.Close()
			if listErr != nil || closeErr != nil {
				failed++
				entry["error"] = errors.Join(listErr, closeErr).Error()
				entries = append(entries, entry)
				continue
			}
		}
		verified++
		entry["initialized"] = true
		entries = append(entries, entry)
	}
	details := map[string]any{"backend": backend, "accounts": entries, "not_initialized": missing}
	switch {
	case failed > 0:
		check := failCheck("state backend %s failed for %d of %d accounts", backend, failed, len(accounts))
		check.Hint = "fix the listed state paths; doctor only opened the store and listed a diagnostic namespace"
		check.Details = details
		return check
	case verified == 0:
		check := skipCheck("state backend %s is not initialized for any account (first start)", backend)
		check.Hint = "start the node once to create the store, then re-run doctor"
		check.Details = details
		return check
	default:
		check := passCheck("state backend %s opened read-only for %d of %d accounts", backend, verified, len(accounts))
		check.Details = details
		return check
	}
}

// checkLease 验证租约后端可用；file 后端只在诊断 key 上试锁。
func (s *session) checkLease(ctx context.Context) Check {
	if s.cfg == nil {
		return unknownCheck("config is unavailable; cannot resolve the lease backend")
	}
	backend := s.cfg.Lease.Backend
	switch backend {
	case "memory":
		return passCheck("lease backend memory is process-local")
	case "file":
		if s.cfg.Lease.Dir == "" {
			return failCheck("lease backend file requires lease.dir")
		}
		if err := probeWritableDir(s.cfg.Lease.Dir); err != nil {
			check := failCheck("lease dir is not writable: %v", err)
			check.Hint = "check directory ownership/permissions"
			check.Details = map[string]any{"dir": s.cfg.Lease.Dir}
			return check
		}
		if err := probeFileLock(s.cfg.Lease.Dir); err != nil {
			check := failCheck("lease dir is not lockable: %v", err)
			check.Hint = "file leases need a filesystem that supports exclusive locks; avoid network filesystems"
			check.Details = map[string]any{"dir": s.cfg.Lease.Dir}
			return check
		}
		check := passCheck("lease dir is writable and lockable")
		check.Details = map[string]any{"dir": s.cfg.Lease.Dir}
		return check
	case "redis":
		info, err := s.probe.Redis(ctx, RedisConfig{
			Addr:     s.cfg.Lease.Addr,
			Username: s.cfg.Lease.Username,
			Password: s.cfg.Lease.Password,
		})
		if err != nil {
			check := failCheck("lease backend redis is unreachable: %v", err)
			check.Hint = "verify ha.lease.addr and credentials"
			return check
		}
		check := passCheck("lease backend redis is reachable (version=%s cluster=%t)", dash(info.Version), info.ClusterEnabled)
		check.Details = map[string]any{"backend": "redis", "version": info.Version, "cluster": info.ClusterEnabled}
		return check
	case "etcd":
		err := s.probe.Etcd(ctx, EtcdConfig{
			Endpoints: s.cfg.Lease.Endpoints,
			Username:  s.cfg.Lease.Username,
			Password:  s.cfg.Lease.Password,
		})
		if err != nil {
			check := failCheck("lease backend etcd is unhealthy: %v", err)
			check.Hint = "verify ha.lease.endpoints and etcd credentials; doctor performs a read-only Get"
			return check
		}
		check := passCheck("lease backend etcd answered a read-only Get (%d endpoints)", len(s.cfg.Lease.Endpoints))
		check.Details = map[string]any{"backend": "etcd", "endpoints": s.cfg.Lease.Endpoints}
		return check
	case "k8s":
		return checkK8sLease()
	default:
		return unknownCheck("lease backend %q is not supported by doctor", backend)
	}
}

// checkK8sLease 只检测 in-cluster 运行标记，不创建/更新 Lease 对象。
func checkK8sLease() Check {
	host := os.Getenv("KUBERNETES_SERVICE_HOST")
	port := os.Getenv("KUBERNETES_SERVICE_PORT")
	if host == "" || port == "" {
		check := failCheck("not running in a Kubernetes pod (KUBERNETES_SERVICE_HOST/PORT unset)")
		check.Hint = "lease.backend k8s requires an in-cluster deployment with a ServiceAccount"
		return check
	}
	for _, name := range []string{"token", "ca.crt"} {
		if _, err := os.ReadFile(filepath.Join(k8sServiceAccountDir, name)); err != nil {
			check := failCheck("Kubernetes service account file %s is unreadable: %v", name, err)
			check.Hint = "mount the service account projected volume; doctor never contacts the API server"
			return check
		}
	}
	check := passCheck("in-cluster service account detected (api https://%s:%s)", host, port)
	check.Details = map[string]any{"api": "https://" + host + ":" + port}
	return check
}

// probeFileLock 在临时文件上试锁，验证目录支持独占文件锁。
func probeFileLock(dir string) error {
	f, err := os.CreateTemp(dir, ".doctor-*.lock")
	if err != nil {
		return err
	}
	path := f.Name()
	if err := f.Close(); err != nil {
		_ = os.Remove(path)
		return err
	}
	lock := flock.New(path)
	locked, err := lock.TryLock()
	if err != nil {
		_ = lock.Close()
		_ = os.Remove(path)
		return err
	}
	if !locked {
		_ = lock.Close()
		_ = os.Remove(path)
		return errors.New("diagnostic lock was already held")
	}
	unlockErr := lock.Unlock()
	closeErr := lock.Close()
	removeErr := os.Remove(path)
	return errors.Join(unlockErr, closeErr, removeErr)
}

// checkSpool 只读扫描 WAL 或 PING Redis spool。
func (s *session) checkSpool(ctx context.Context) Check {
	accounts, skip := s.accountScope()
	if skip != nil {
		return *skip
	}
	backend := s.cfg.Spool.Backend
	switch backend {
	case "wal":
		entries := make([]any, 0, len(accounts))
		var total, pending uint64
		var missing, failed, truncated int
		for _, account := range accounts {
			entry := map[string]any{"account": account.Ref.Key(), "dir": account.SpoolDir}
			info, err := wal.Inspect(account.SpoolDir)
			switch {
			case errors.Is(err, os.ErrNotExist):
				missing++
				entry["initialized"] = false
			case err != nil:
				failed++
				entry["error"] = err.Error()
			default:
				total += info.Records
				pending += info.Pending
				if info.Truncated {
					truncated++
				}
				entry["records"] = info.Records
				entry["pending"] = info.Pending
				entry["bytes"] = info.Bytes
				entry["truncated_tail"] = info.Truncated
			}
			entries = append(entries, entry)
		}
		details := map[string]any{
			"backend":         "wal",
			"accounts":        entries,
			"records":         total,
			"pending":         pending,
			"truncated_tails": truncated,
			"not_initialized": missing,
		}
		if failed > 0 {
			check := failCheck("wal spool is corrupt for %d of %d accounts", failed, len(accounts))
			check.Hint = "inspect the listed wal.log files; doctor scans frames read-only and never rewrites them"
			check.Details = details
			return check
		}
		if missing == len(accounts) && len(accounts) > 0 {
			check := skipCheck("wal spool is not initialized for any account (first start)")
			check.Hint = "start the node once to create wal.log, then re-run doctor"
			check.Details = details
			return check
		}
		check := passCheck("wal spool scanned read-only: %d records, %d pending", total, pending)
		if truncated > 0 {
			check.Message += fmt.Sprintf(" (%d truncated tails, normal while running)", truncated)
		}
		check.Details = details
		return check
	case "redis":
		info, err := s.probe.Redis(ctx, RedisConfig{
			Addr:     s.cfg.Spool.Addr,
			Username: s.cfg.Spool.Username,
			Password: s.cfg.Spool.Password,
		})
		if err != nil {
			return spoolRedisFailure(err)
		}
		check := passCheck("spool backend redis is reachable (version=%s cluster=%t)", dash(info.Version), info.ClusterEnabled)
		check.Details = map[string]any{"backend": "redis", "version": info.Version, "cluster": info.ClusterEnabled}
		return check
	default:
		return unknownCheck("spool backend %q is not supported by doctor", backend)
	}
}

// spoolRedisFailure 把 spool 的 Redis 探测失败区分为凭据错误与连接错误（#305）。
//
// NOAUTH/WRONGPASS/NOPERM 说明网络已经连通、Redis 拒绝了凭据或 ACL；
// 这类错误应提示检查 ha.spool 或继承的 ha.lease 凭据，而不是网络地址。
func spoolRedisFailure(err error) Check {
	details := map[string]any{"backend": "redis"}
	if redisCredentialError(err) {
		details["failure"] = "auth"
		check := failCheck("spool backend redis rejected the configured credentials: %v", err)
		check.Hint = "verify ha.spool.username/password (or the inherited ha.lease credentials); the spool uses ha.lease credentials when ha.spool credentials are unset (#305)"
		check.Details = details
		return check
	}
	details["failure"] = "connection"
	check := failCheck("spool backend redis is unreachable: %v", err)
	check.Hint = "verify ha.spool.addr and network reachability"
	check.Details = details
	return check
}

// redisCredentialError 判断 Redis 探测错误是否表示认证/ACL 拒绝（#305）。
func redisCredentialError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToUpper(err.Error())
	for _, marker := range []string{
		"NOAUTH",
		"WRONGPASS",
		"NOPERM",
		"AUTHENTICATION REQUIRED",
		"INVALID PASSWORD",
		"INVALID USERNAME-PASSWORD",
		"USER IS DISABLED",
		"NO PERMISSIONS",
	} {
		if strings.Contains(msg, marker) {
			return true
		}
	}
	return false
}

// checkOutbox 只读扫描文件 outbox 或 PING Redis outbox。
func (s *session) checkOutbox(ctx context.Context) Check {
	accounts, skip := s.accountScope()
	if skip != nil {
		return *skip
	}
	backend := s.cfg.Outbox.Backend
	switch backend {
	case "file":
		entries := make([]any, 0, len(accounts))
		var pending, effects uint64
		var missing, corrupt, failed, truncated int
		for _, account := range accounts {
			entry := map[string]any{"account": account.Ref.Key(), "dir": account.OutboxDir}
			info, err := fileoutbox.Inspect(account.OutboxDir)
			switch {
			case errors.Is(err, os.ErrNotExist):
				missing++
				entry["initialized"] = false
			case err != nil:
				failed++
				entry["error"] = err.Error()
			case info.Corrupted:
				corrupt++
				entry["corrupted"] = true
			default:
				pending += info.Pending
				effects += info.Effects
				if info.Truncated {
					truncated++
				}
				entry["effects"] = info.Effects
				entry["pending"] = info.Pending
				entry["bytes"] = info.Bytes
				entry["truncated_tail"] = info.Truncated
			}
			entries = append(entries, entry)
		}
		details := map[string]any{
			"backend":         "file",
			"accounts":        entries,
			"effects":         effects,
			"pending":         pending,
			"corrupted":       corrupt,
			"truncated_tails": truncated,
			"not_initialized": missing,
		}
		if corrupt > 0 || failed > 0 {
			check := failCheck("file outbox is corrupt for %d accounts", corrupt+failed)
			check.Hint = "inspect the listed outbox.log files; doctor scans frames read-only, while runtime Open may repair and drop damaged frames"
			check.Details = details
			return check
		}
		if missing == len(accounts) && len(accounts) > 0 {
			check := skipCheck("file outbox is not initialized for any account (first start)")
			check.Hint = "start the node once to create outbox.log, then re-run doctor"
			delete(details, "corrupted")
			check.Details = details
			return check
		}
		check := passCheck("file outbox scanned read-only: %d effects, %d pending", effects, pending)
		if truncated > 0 {
			check.Message += fmt.Sprintf(" (%d truncated tails, normal while running)", truncated)
		}
		check.Details = details
		return check
	case "redis":
		info, err := s.probe.Redis(ctx, RedisConfig{
			Addr:     s.cfg.Outbox.Addr,
			Username: s.cfg.Outbox.Username,
			Password: s.cfg.Outbox.Password,
		})
		if err != nil {
			check := failCheck("outbox backend redis is unreachable: %v", err)
			check.Hint = "verify ha.outbox.addr and credentials"
			return check
		}
		check := passCheck("outbox backend redis is reachable (version=%s cluster=%t)", dash(info.Version), info.ClusterEnabled)
		check.Details = map[string]any{"backend": "redis", "version": info.Version, "cluster": info.ClusterEnabled}
		return check
	default:
		return unknownCheck("outbox backend %q is not supported by doctor", backend)
	}
}

// checkAdmin 校验 admin 监听地址与 token 规则（与 control.New 的启动约束一致）。
func (s *session) checkAdmin(context.Context) Check {
	if s.cfg == nil {
		return unknownCheck("config is unavailable; cannot validate admin.listen")
	}
	listen := strings.TrimSpace(s.cfg.Admin.Listen)
	token := s.cfg.Admin.Token
	hasToken := token != "" || s.cfg.Admin.Tokens > 0
	if listen == "" {
		if hasToken {
			check := failCheck("admin.token/admin.tokens is set but admin.listen is empty")
			check.Hint = "set admin.listen or remove admin.token/admin.tokens"
			return check
		}
		return skipCheck("admin API is disabled (admin.listen is empty)")
	}
	host, port, err := net.SplitHostPort(listen)
	if err != nil || host == "" || port == "" {
		check := failCheck("admin.listen %q is not a valid host:port", listen)
		check.Hint = "use an address such as 127.0.0.1:8090"
		return check
	}
	loopback := isLoopbackHost(host)
	details := map[string]any{"listen": listen, "loopback": loopback, "token_set": hasToken, "token_rules": s.cfg.Admin.Tokens}
	if !hasToken && !loopback {
		check := failCheck("admin.listen %q is not loopback but admin.token/admin.tokens is empty", listen)
		check.Hint = "bind 127.0.0.1/localhost or set admin.token/admin.tokens; control.New rejects this at startup"
		check.Details = details
		return check
	}
	check := passCheck("admin listen/token rule is valid")
	if !hasToken {
		check.Message = "admin listen/token rule is valid (loopback without token)"
	}
	check.Details = details
	return check
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// checkPlugins 校验插件清单、依赖与被禁用的依赖。
func (s *session) checkPlugins(context.Context) Check {
	if s.in.RegistryErr != nil {
		check := failCheck("builtin plugin registry failed: %v", s.in.RegistryErr)
		check.Hint = "this is a build/config error; fix the plugin manifest before cutover"
		return check
	}
	if s.in.Registry == nil {
		return unknownCheck("no plugin registry was provided")
	}
	if s.cfg == nil {
		return unknownCheck("config is unavailable; cannot validate plugins.<name>")
	}
	known := s.in.Registry.Names()
	knownSet := make(map[string]struct{}, len(known))
	for _, name := range known {
		knownSet[name] = struct{}{}
	}

	configured := make([]string, 0, len(s.cfg.Plugins))
	for name := range s.cfg.Plugins {
		configured = append(configured, name)
	}
	sort.Strings(configured)

	disabled := make(map[string]bool)
	for name, raw := range s.cfg.Plugins {
		if enabled, ok := raw["enabled"].(bool); ok && !enabled {
			disabled[name] = true
		}
	}

	var problems []string
	for _, name := range configured {
		if _, ok := knownSet[name]; !ok {
			problems = append(problems, fmt.Sprintf("plugins.%s does not match any registered plugin", name))
		}
		if raw, ok := s.cfg.Plugins[name]["enabled"]; ok {
			if _, ok := raw.(bool); !ok {
				problems = append(problems, fmt.Sprintf("plugins.%s.enabled must be a boolean", name))
			}
		}
	}
	for _, name := range known {
		if disabled[name] {
			continue
		}
		manifest, ok := s.in.Registry.Manifest(name)
		if !ok {
			continue
		}
		required, optional, depErr := manifest.Dependencies()
		if depErr != nil {
			problems = append(problems, fmt.Sprintf("plugin %q has invalid dependency declaration: %v", name, depErr))
			continue
		}
		for _, dep := range required {
			depManifest, ok := s.in.Registry.Manifest(dep.Name)
			if !ok {
				if dep.String() == dep.Name {
					problems = append(problems, fmt.Sprintf("plugin %q depends on unknown plugin %q", name, dep.Name))
				} else {
					problems = append(problems, fmt.Sprintf("plugin %q depends on unknown plugin %q (dependency %q)", name, dep.Name, dep.String()))
				}
				continue
			}
			if !scopeAllows(manifest.Scope, depManifest.Scope) {
				problems = append(problems, fmt.Sprintf("plugin %q (%s) cannot depend on %q (%s)", name, manifest.Scope, dep.Name, depManifest.Scope))
				continue
			}
			if disabled[dep.Name] {
				problems = append(problems, fmt.Sprintf("plugin %q depends on %q which is disabled", name, dep.Name))
				continue
			}
			if err := dep.SatisfiedBy(depManifest.Version); err != nil {
				problems = append(problems, fmt.Sprintf("plugin %q dependency %q: %v", name, dep.String(), err))
			}
		}
		for _, dep := range optional {
			depManifest, ok := s.in.Registry.Manifest(dep.Name)
			if !ok {
				// 可选依赖缺失不阻塞启动（与 Host.Prepare/validateDeps 一致）。
				continue
			}
			if !scopeAllows(manifest.Scope, depManifest.Scope) {
				problems = append(problems, fmt.Sprintf("plugin %q (%s) cannot optionally depend on %q (%s)", name, manifest.Scope, dep.Name, depManifest.Scope))
				continue
			}
			if disabled[dep.Name] {
				continue
			}
			if err := dep.SatisfiedBy(depManifest.Version); err != nil {
				problems = append(problems, fmt.Sprintf("plugin %q optional dependency %q: %v", name, dep.String(), err))
			}
		}
	}
	if cycle := requiredDependencyCycle(s.in.Registry, known, disabled); len(cycle) > 0 {
		problems = append(problems, fmt.Sprintf("dependency cycle: %s", strings.Join(cycle, " -> ")))
	}

	// #361/#551：与 --check/启动一致，按插件声明的 ConfigSchema 校验配置；
	// 未声明 schema 的插件原样透传，不执行插件 Setup/IO。
	if err := s.in.Registry.ValidatePluginConfigs(s.cfg.Plugins); err != nil {
		problems = append(problems, err.Error())
	}

	details := map[string]any{
		"known":      known,
		"configured": configured,
		"disabled":   sortedKeys(disabled),
	}
	if len(problems) > 0 {
		check := failCheck("%d plugin configuration problem(s): %s", len(problems), strings.Join(problems, "; "))
		check.Hint = "known plugins: " + strings.Join(known, ", ")
		check.Details = details
		return check
	}
	check := passCheck("%d plugins registered; %d configured", len(known), len(configured))
	check.Details = details
	return check
}

// checkPluginInstallations 报告外部插件安装健康（只读，不执行 guest 代码）。
func (s *session) checkPluginInstallations(context.Context) Check {
	if s.cfg == nil {
		return unknownCheck("config is unavailable; cannot inspect plugin installations")
	}
	entries := s.cfg.PluginPackages
	if len(entries) == 0 {
		return skipCheck("no external plugin installations are configured")
	}
	rows := make([]any, 0, len(entries))
	var failed []string
	healthy, manual := 0, 0
	for _, entry := range entries {
		row := map[string]any{
			"name":    entry.Name,
			"status":  entry.Status,
			"managed": entry.Managed,
		}
		if entry.Version != "" {
			row["version"] = entry.Version
		}
		if entry.Source != "" {
			row["source"] = entry.Source
		}
		if entry.Path != "" {
			row["path"] = entry.Path
		}
		if entry.Message != "" {
			row["message"] = entry.Message
		}
		rows = append(rows, row)
		switch entry.Status {
		case "fail":
			failed = append(failed, fmt.Sprintf("%s: %s", entry.Name, entry.Message))
		case "manual":
			manual++
		default:
			healthy++
		}
	}
	details := map[string]any{
		"installations": rows,
		"healthy":       healthy,
		"manual":        manual,
		"failed":        len(failed),
	}
	if len(failed) > 0 {
		check := failCheck("%d plugin installation problem(s): %s", len(failed), strings.Join(failed, "; "))
		check.Hint = "run remilia plugin verify for details, then remilia plugin rollback or reinstall the plugin"
		check.Details = details
		return check
	}
	check := passCheck("%d external plugin installations are healthy (%d managed, %d manual)", len(entries), healthy, manual)
	check.Details = details
	return check
}

// requiredDependencyCycle 按 Host.orderNames 的必选依赖规则检测启用插件的环：
// 仅追踪已注册、未禁用且同 scope 的必选依赖边（可选依赖不构成硬环，#610）。
func requiredDependencyCycle(registry *plugin.Registry, names []string, disabled map[string]bool) []string {
	if registry == nil {
		return nil
	}
	state := make(map[string]uint8, len(names))
	stack := make([]string, 0, len(names))
	var visit func(string) []string
	visit = func(name string) []string {
		switch state[name] {
		case 2:
			return nil
		case 1:
			start := 0
			for i, item := range stack {
				if item == name {
					start = i
					break
				}
			}
			cycle := append([]string(nil), stack[start:]...)
			return append(cycle, name)
		}
		state[name] = 1
		stack = append(stack, name)
		if manifest, ok := registry.Manifest(name); ok {
			if required, _, err := manifest.Dependencies(); err == nil {
				for _, dep := range required {
					dm, ok := registry.Manifest(dep.Name)
					if !ok || disabled[dep.Name] || dm.Scope != manifest.Scope {
						continue
					}
					if cycle := visit(dep.Name); len(cycle) > 0 {
						return cycle
					}
				}
			}
		}
		stack = stack[:len(stack)-1]
		state[name] = 2
		return nil
	}
	for _, name := range names {
		if disabled[name] {
			continue
		}
		if cycle := visit(name); len(cycle) > 0 {
			return cycle
		}
	}
	return nil
}

// scopeAllows 与 plugin.Registry.validateDeps 的 scope 规则保持一致。
func scopeAllows(dependent, dependency plugin.Scope) bool {
	switch dependent {
	case plugin.ScopeAccount:
		return dependency == plugin.ScopeAccount || dependency == plugin.ScopeNode || dependency == plugin.ScopeCluster
	case plugin.ScopeNode:
		return dependency == plugin.ScopeNode || dependency == plugin.ScopeCluster
	case plugin.ScopeCluster:
		return dependency == plugin.ScopeCluster
	default:
		return false
	}
}

func sortedKeys(set map[string]bool) []string {
	out := make([]string, 0, len(set))
	for name := range set {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// checkClockSkew 用 Redis TIME 与本机时钟比较；未配置 Redis 时跳过。
func (s *session) checkClockSkew(ctx context.Context) Check {
	addr, cfg, ok := s.cfg.redisAddr()
	if !ok {
		return skipCheck("no Redis backend is configured; clock skew cannot be measured")
	}
	info, err := s.probe.Redis(ctx, cfg)
	if err != nil {
		check := unknownCheck("cannot read Redis TIME: %v", err)
		check.Hint = "fix the Redis backend check first; skew remains unknown"
		check.Details = map[string]any{"redis_addr": addr}
		return check
	}
	if info.ServerTime.IsZero() {
		check := unknownCheck("Redis TIME was not returned (INFO/COMMAND may be restricted)")
		check.Details = map[string]any{"redis_addr": addr}
		return check
	}
	offset := info.ServerTime.Sub(s.now())
	details := map[string]any{
		"redis_addr":   addr,
		"offset_ms":    offset.Milliseconds(),
		"threshold_ms": clockSkewThreshold.Milliseconds(),
	}
	if absDuration(offset) > clockSkewThreshold {
		check := failCheck("clock skew is %+d ms (threshold ±%d ms)", offset.Milliseconds(), clockSkewThreshold.Milliseconds())
		check.Hint = "synchronise clocks (chrony/ntp); lease expiry and fencing assume bounded skew"
		check.Details = details
		return check
	}
	check := passCheck("clock skew is %+d ms (within ±%d ms)", offset.Milliseconds(), clockSkewThreshold.Milliseconds())
	check.Details = details
	return check
}

func absDuration(d time.Duration) time.Duration {
	if d < 0 {
		return -d
	}
	return d
}

func dash(value string) string {
	if value == "" {
		return "unknown"
	}
	return value
}
