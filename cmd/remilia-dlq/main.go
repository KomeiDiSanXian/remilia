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
	var parseErr *flagParseError
	if errors.As(err, &parseErr) {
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
		// egress DLQ（#237）：设置 --egress-dir 后进入文件模式，忽略 Redis 参数。
		egressDir          = fs.String("egress-dir", "", "egress DLQ directory (enables egress mode)")
		egressSubscription = fs.String("egress-subscription", "", "egress subscription name")
		egressList         = fs.Bool("egress-list", false, "list egress dead letters")
		egressRequeue      = fs.String("egress-requeue", "", "requeue this egress delivery id")
	)
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return err
		}
		return &flagParseError{err: err}
	}
	if *egressDir != "" {
		return runEgressDLQTo(stdout, *egressDir, *egressSubscription, *egressList, *egressRequeue)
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

// runEgressDLQ 处理文件型 egress 死信（#237），保留旧签名供既有调用/测试使用。
func runEgressDLQ(dir, subscription string, list bool, requeue string) error {
	return runEgressDLQTo(os.Stdout, dir, subscription, list, requeue)
}

// runEgressDLQTo 处理文件型 egress 死信并把结果写入显式输出。
//
// requeue 只把记录移入 <subscription>.requeue.jsonl 并打印信封；运行中的
// 进程不会热加载，重新入队发生在下一次 dispatcher 启动时（见 EGRESS.md）。
func runEgressDLQTo(w io.Writer, dir, subscription string, list bool, requeue string) error {
	if subscription == "" {
		return errors.New("--egress-subscription is required with --egress-dir")
	}
	if !list && requeue == "" {
		return errors.New("either --egress-list or --egress-requeue is required with --egress-dir")
	}
	store, err := egress.OpenDLQ(dir)
	if err != nil {
		return err
	}
	defer func() { _ = store.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if requeue != "" {
		env, err := store.Requeue(ctx, subscription, requeue)
		if err != nil {
			return err
		}
		raw, err := jsonx.Marshal(env)
		if err != nil {
			return err
		}
		fmt.Fprintf(w, "requeued %s: %s\n", requeue, raw)
		return nil
	}
	records, err := store.List(ctx, subscription)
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
