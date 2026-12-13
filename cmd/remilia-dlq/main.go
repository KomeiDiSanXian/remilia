// Command remilia-dlq lists and requeues Redis outbox dead letters.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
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

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "remilia-dlq:", err)
		os.Exit(1)
	}
}

func run() error {
	var (
		redisURL = flag.String("redis", "", "Redis URL (redis://user:pass@host:port/db)")
		addr     = flag.String("addr", "127.0.0.1:6379", "Redis address when --redis is empty")
		username = flag.String("username", "", "Redis username")
		password = flag.String("password", "", "Redis password")
		db       = flag.Int("db", 0, "Redis DB")
		account  = flag.String("account", "", "tenant/platform/account (required)")
		list     = flag.Bool("list", false, "list dead letters")
		from     = flag.String("from", "", "list after this stream ID")
		limit    = flag.Int64("limit", 50, "max entries")
		requeue  = flag.String("requeue", "", "requeue this stream ID")
		// egress DLQ（#237）：设置 --egress-dir 后进入文件模式，忽略 Redis 参数。
		egressDir          = flag.String("egress-dir", "", "egress DLQ directory (enables egress mode)")
		egressSubscription = flag.String("egress-subscription", "", "egress subscription name")
		egressList         = flag.Bool("egress-list", false, "list egress dead letters")
		egressRequeue      = flag.String("egress-requeue", "", "requeue this egress delivery id")
	)
	flag.Parse()
	if *egressDir != "" {
		return runEgressDLQ(*egressDir, *egressSubscription, *egressList, *egressRequeue)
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

	client, err := newClient(*redisURL, *addr, *username, *password, *db)
	if err != nil {
		return err
	}
	defer func() { _ = client.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	box, err := redisoutbox.Open(ctx, redisoutbox.Config{
		Account: ref,
		Client:  client,
		Send:    func(context.Context, effect.Effect) error { return errors.New("admin-only outbox") },
	})
	if err != nil {
		return err
	}
	defer func() { _ = box.Close(context.Background()) }()

	if *requeue != "" {
		e, err := box.Requeue(ctx, *requeue)
		if err != nil {
			return err
		}
		raw, _ := jsonx.Marshal(e)
		fmt.Printf("requeued %s: %s\n", *requeue, raw)
		return nil
	}

	letters, err := box.DeadLetters(ctx, *from, *limit)
	if err != nil {
		return err
	}
	raw, err := jsonx.Marshal(letters)
	if err != nil {
		return err
	}
	fmt.Println(string(raw))
	return nil
}

// runEgressDLQ 处理文件型 egress 死信（#237）。
//
// requeue 只把记录移入 <subscription>.requeue.jsonl 并打印信封；运行中的
// 进程不会热加载，重新入队发生在下一次 dispatcher 启动时（见 EGRESS.md）。
func runEgressDLQ(dir, subscription string, list bool, requeue string) error {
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
		fmt.Printf("requeued %s: %s\n", requeue, raw)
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
	fmt.Println(string(raw))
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
