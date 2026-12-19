// Command remilia-dlq lists and requeues Redis outbox dead letters.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/effect/redisoutbox"
	"github.com/KomeiDiSanXian/remilia/v2/egress"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

// flagParseError 标记命令行参数解析失败，main 据此保持 flag.ExitOnError 的退出码 2。
type flagParseError struct {
	err error
}

func (e *flagParseError) Error() string { return e.err.Error() }
func (e *flagParseError) Unwrap() error { return e.err }

// dlqAdmin 抽象 Redis outbox 的只读管理操作，便于在无 Redis 环境下验证 CLI 行为。
type dlqAdmin interface {
	DeadLetters(ctx context.Context, from string, count int64) ([]redisoutbox.DeadLetter, error)
	Requeue(ctx context.Context, streamID string) (effect.Effect, error)
	Close(ctx context.Context) error
}

// dlqDeps 是 CLI 的外部依赖注入点；nil 字段使用真实 Redis 实现。
type dlqDeps struct {
	openAdmin func(ctx context.Context, ref identity.AccountRef, redisURL, addr, username, password string, db int) (dlqAdmin, error)
}

func main() {
	err := run(os.Args[1:], os.Stdout, os.Stderr)
	if err == nil || errors.Is(err, flag.ErrHelp) {
		return
	}
	if _, ok := errors.AsType[*flagParseError](err); ok {
		os.Exit(2)
	}
	fmt.Fprintln(os.Stderr, "remilia-dlq:", err)
	os.Exit(1)
}

// run 使用显式参数与输出运行 CLI，避免包级 flag 状态妨碍并行隔离测试。
func run(args []string, stdout, stderr io.Writer) error {
	return runWithDeps(args, stdout, stderr, dlqDeps{})
}

func runWithDeps(args []string, stdout, stderr io.Writer, deps dlqDeps) error {
	fs := flag.NewFlagSet("remilia-dlq", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var (
		redisURL = fs.String("redis", "", "Redis URL (redis://user:pass@host:port/db)")
		addr     = fs.String("addr", "127.0.0.1:6379", "Redis address when --redis is empty")
		username = fs.String("username", "", "Redis username")
		password = fs.String("password", "", "Redis password")
		db       = fs.Int("db", 0, "Redis DB")
		account  = fs.String("account", "", "tenant/platform/account (required)")
		list     = fs.Bool("list", false, "list dead letters")
		from     = fs.String("from", "", "list after this stream ID")
		limit    = fs.Int64("limit", 50, "max entries")
		requeue  = fs.String("requeue", "", "requeue this stream ID")
		// egress DLQ（#237/#648）：设置 --egress-dir 后进入文件模式，忽略 Redis 参数。
		egressDir              = fs.String("egress-dir", "", "egress DLQ directory (enables egress mode)")
		egressSubscription     = fs.String("egress-subscription", "", "egress subscription name")
		egressList             = fs.Bool("egress-list", false, "list egress dead letters")
		egressRequeue          = fs.String("egress-requeue", "", "requeue this egress delivery id")
		egressPrune            = fs.Bool("egress-prune", false, "atomically prune/rotate egress DLQ by retention limits")
		egressStats            = fs.Bool("egress-stats", false, "print streaming egress DLQ stats")
		egressLimit            = fs.Int("egress-limit", 0, "max records for --egress-list (0 = default 10000)")
		egressMaxBytes         = fs.Int64("egress-max-bytes", 0, "retention max bytes for --egress-prune (0 = default 256MiB; negative disables)")
		egressMaxRecords       = fs.Int("egress-max-records", 0, "retention max records for --egress-prune (0 = default 100000; negative disables)")
		egressMaxAge           = fs.String("egress-max-age", "", "retention max age for --egress-prune (default 720h; <=0 disables)")
		egressArchiveDir       = fs.String("egress-archive-dir", "", "optional archive dir for pruned egress records")
		egressMaxArchives      = fs.Int("egress-max-archives", 0, "max retained egress archive files (0 = default 3)")
		egressRetentionDisable = fs.Bool("egress-retention-disabled", false, "disable all retention limits for --egress-prune")
	)
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return err
		}
		return &flagParseError{err: err}
	}
	if *egressDir != "" {
		return runEgressDLQOptionsTo(stdout, egressOptions{
			Dir:          *egressDir,
			Subscription: *egressSubscription,
			List:         *egressList,
			Requeue:      *egressRequeue,
			Prune:        *egressPrune,
			Stats:        *egressStats,
			Limit:        *egressLimit,
			MaxBytes:     *egressMaxBytes,
			MaxRecords:   *egressMaxRecords,
			MaxAge:       *egressMaxAge,
			ArchiveDir:   *egressArchiveDir,
			MaxArchives:  *egressMaxArchives,
			Disabled:     *egressRetentionDisable,
		})
	}
	if *account == "" {
		return errors.New("--account is required")
	}
	ref, err := parseAccount(*account)
	if err != nil {
		return err
	}
	if !*list && *requeue == "" {
		return errors.New("either --list or --requeue is required")
	}

	openAdmin := deps.openAdmin
	if openAdmin == nil {
		openAdmin = openRedisAdmin
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	admin, err := openAdmin(ctx, ref, *redisURL, *addr, *username, *password, *db)
	if err != nil {
		return err
	}
	defer func() { _ = admin.Close(context.Background()) }()

	if *requeue != "" {
		e, err := admin.Requeue(ctx, *requeue)
		if err != nil {
			return err
		}
		raw, err := jsonx.Marshal(e)
		if err != nil {
			return err
		}
		fmt.Fprintf(stdout, "requeued %s: %s\n", *requeue, raw)
		return nil
	}

	letters, err := admin.DeadLetters(ctx, *from, *limit)
	if err != nil {
		return err
	}
	raw, err := jsonx.Marshal(letters)
	if err != nil {
		return err
	}
	fmt.Fprintln(stdout, string(raw))
	return nil
}

// redisAdmin 包装 Redis outbox 与自建 client，关闭时一并释放。
type redisAdmin struct {
	box    *redisoutbox.Outbox
	client *redis.Client
}

func (a *redisAdmin) DeadLetters(ctx context.Context, from string, count int64) ([]redisoutbox.DeadLetter, error) {
	return a.box.DeadLetters(ctx, from, count)
}

func (a *redisAdmin) Requeue(ctx context.Context, streamID string) (effect.Effect, error) {
	return a.box.Requeue(ctx, streamID)
}

func (a *redisAdmin) Close(ctx context.Context) error {
	return errors.Join(a.box.Close(ctx), a.client.Close())
}

// openRedisAdmin 建立真实 Redis 连接并打开 outbox 管理对象。
func openRedisAdmin(ctx context.Context, ref identity.AccountRef, redisURL, addr, username, password string, db int) (dlqAdmin, error) {
	client, err := newClient(redisURL, addr, username, password, db)
	if err != nil {
		return nil, err
	}
	box, err := redisoutbox.Open(ctx, redisoutbox.Config{
		Account: ref,
		Client:  client,
		Send:    func(context.Context, effect.Effect) error { return errors.New("admin-only outbox") },
	})
	if err != nil {
		_ = client.Close()
		return nil, err
	}
	return &redisAdmin{box: box, client: client}, nil
}

// egressOptions 是 egress 文件模式参数。
type egressOptions struct {
	Dir          string
	Subscription string
	List         bool
	Requeue      string
	Prune        bool
	Stats        bool
	Limit        int
	MaxBytes     int64
	MaxRecords   int
	MaxAge       string
	ArchiveDir   string
	MaxArchives  int
	Disabled     bool
}

func (o egressOptions) action() string {
	switch {
	case o.Prune:
		return "prune"
	case o.Stats:
		return "stats"
	case o.Requeue != "":
		return "requeue"
	case o.List:
		return "list"
	default:
		return ""
	}
}

func (o egressOptions) retentionPolicy() (egress.RetentionPolicy, error) {
	policy := egress.DefaultRetentionPolicy()
	if o.Disabled {
		return egress.RetentionPolicy{Disabled: true}, nil
	}
	if o.MaxBytes != 0 {
		policy.MaxBytes = o.MaxBytes
	}
	if o.MaxRecords != 0 {
		policy.MaxRecords = o.MaxRecords
	}
	if strings.TrimSpace(o.MaxAge) != "" {
		d, err := time.ParseDuration(strings.TrimSpace(o.MaxAge))
		if err != nil {
			return egress.RetentionPolicy{}, fmt.Errorf("invalid --egress-max-age %q: %w", o.MaxAge, err)
		}
		if d <= 0 {
			d = -1
		}
		policy.MaxAge = d
	}
	if strings.TrimSpace(o.ArchiveDir) != "" {
		policy.ArchiveDir = strings.TrimSpace(o.ArchiveDir)
	}
	if o.MaxArchives != 0 {
		policy.MaxArchives = o.MaxArchives
	}
	return policy, nil
}

type egressPruneReport struct {
	Subscription string                 `json:"subscription"`
	Before       egress.DLQStats        `json:"before"`
	After        egress.DLQStats        `json:"after"`
	Policy       egress.RetentionPolicy `json:"policy"`
}

// runEgressDLQ 处理文件型 egress 死信（#237），保留旧签名供既有调用/测试使用。
func runEgressDLQ(dir, subscription string, list bool, requeue string) error {
	return runEgressDLQTo(os.Stdout, dir, subscription, list, requeue)
}

// runEgressDLQTo 处理文件型 egress 死信并把结果写入显式输出（保留旧签名）。
func runEgressDLQTo(w io.Writer, dir, subscription string, list bool, requeue string) error {
	return runEgressDLQOptionsTo(w, egressOptions{Dir: dir, Subscription: subscription, List: list, Requeue: requeue})
}

// runEgressDLQOptionsTo 处理文件型 egress 死信列表/重投/裁剪/统计。
func runEgressDLQOptionsTo(w io.Writer, opts egressOptions) error {
	if opts.Subscription == "" {
		return errors.New("--egress-subscription is required with --egress-dir")
	}
	action := opts.action()
	if action == "" {
		return errors.New("either --egress-list or --egress-requeue is required with --egress-dir")
	}
	storeOpts := egress.DLQOptions{}
	if opts.Limit != 0 {
		if opts.Limit < 0 {
			return errors.New("--egress-limit must be >= 0")
		}
		storeOpts.MaxListRecords = opts.Limit
	}
	store, err := egress.OpenDLQWithOptions(opts.Dir, storeOpts)
	if err != nil {
		return err
	}
	defer func() { _ = store.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	switch action {
	case "requeue":
		env, err := store.Requeue(ctx, opts.Subscription, opts.Requeue)
		if err != nil {
			return err
		}
		raw, err := jsonx.Marshal(env)
		if err != nil {
			return err
		}
		fmt.Fprintf(w, "requeued %s: %s\n", opts.Requeue, raw)
		return nil
	case "stats":
		stats, err := store.Stats(opts.Subscription)
		if err != nil {
			return err
		}
		raw, err := jsonx.Marshal(stats)
		if err != nil {
			return err
		}
		fmt.Fprintln(w, string(raw))
		return nil
	case "prune":
		policy, err := opts.retentionPolicy()
		if err != nil {
			return err
		}
		before, err := store.Stats(opts.Subscription)
		if err != nil {
			return err
		}
		after, err := store.Prune(ctx, opts.Subscription, policy)
		if err != nil {
			return err
		}
		report := egressPruneReport{Subscription: opts.Subscription, Before: before, After: after, Policy: policy}
		raw, err := jsonx.Marshal(report)
		if err != nil {
			return err
		}
		fmt.Fprintln(w, string(raw))
		return nil
	default:
		records, err := store.ListLimit(ctx, opts.Subscription, opts.Limit)
		if err != nil {
			return err
		}
		raw, err := jsonx.Marshal(records)
		if err != nil {
			return err
		}
		fmt.Fprintln(w, string(raw))
		return nil
	}
}

func parseAccount(raw string) (identity.AccountRef, error) {
	parts := strings.Split(raw, "/")
	if len(parts) != 3 {
		return identity.AccountRef{}, errors.New("account must be tenant/platform/account")
	}
	ref := identity.AccountRef{Tenant: parts[0], Platform: parts[1], Account: parts[2]}
	if err := ref.Validate(); err != nil {
		return identity.AccountRef{}, err
	}
	return ref, nil
}

func newClient(url, addr, username, password string, db int) (*redis.Client, error) {
	if url != "" {
		opt, err := redis.ParseURL(url)
		if err != nil {
			return nil, err
		}
		return redis.NewClient(opt), nil
	}
	return redis.NewClient(&redis.Options{
		Addr:     addr,
		Username: username,
		Password: password,
		DB:       db,
	}), nil
}
