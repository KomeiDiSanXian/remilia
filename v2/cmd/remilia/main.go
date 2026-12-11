// Command remilia is the v2 all-in-one entrypoint for a single OneBot account.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/builtin/permission"
	"github.com/KomeiDiSanXian/remilia/v2/builtin/ping"
	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/effect/fileoutbox"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/runtime"
	"github.com/KomeiDiSanXian/remilia/v2/spool/wal"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
	"github.com/KomeiDiSanXian/remilia/v2/transport/onebot"
)

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	var (
		tenant    = flag.String("tenant", "default", "tenant id")
		platform  = flag.String("platform", "onebot", "platform id")
		account   = flag.String("account", "", "account id (required)")
		listen    = flag.String("listen", "127.0.0.1:8080", "OneBot reverse WS listen address")
		path      = flag.String("path", "/", "OneBot reverse WS path")
		token     = flag.String("token", "", "OneBot reverse WS access token")
		spoolDir  = flag.String("spool-dir", "data/spool", "local WAL spool dir")
		outboxDir = flag.String("outbox-dir", "data/outbox", "local file outbox dir")
		workers   = flag.Int("workers", 16, "chat workers")
		queue     = flag.Int("queue", 64, "per-chat queue size")
	)
	flag.Parse()
	if *account == "" {
		return fmt.Errorf("--account is required")
	}
	accountRef := identity.AccountRef{Tenant: *tenant, Platform: *platform, Account: *account}
	if err := accountRef.Validate(); err != nil {
		return err
	}

	adapter, err := onebot.New(onebot.Config{
		Account:     accountRef,
		ListenAddr:  *listen,
		Path:        *path,
		AccessToken: *token,
		APITimeout:  10 * time.Second,
	})
	if err != nil {
		return fmt.Errorf("onebot: %w", err)
	}

	sp, err := wal.Open(*spoolDir)
	if err != nil {
		return fmt.Errorf("spool: %w", err)
	}
	defer sp.Close()

	outboxSend := func(ctx context.Context, e effect.Effect) error {
		cmd, err := adapter.Encode(e)
		if err != nil {
			return err
		}
		_, err = adapter.Send(ctx, cmd)
		return err
	}
	outbox, err := fileoutbox.Open(context.Background(), fileoutbox.Config{
		Dir:         *outboxDir,
		Workers:     8,
		QueueSize:   256,
		MaxAttempts: 3,
		RetryDelay:  200 * time.Millisecond,
		Send:        outboxSend,
		OnError: func(e effect.Effect, err error) {
			log.Printf("[outbox] effect %s failed: %v", e.DedupKey, err)
		},
		OnDeadLetter: func(e effect.Effect, err error) {
			log.Printf("[outbox] effect %s dead-lettered: %v", e.DedupKey, err)
		},
	})
	if err != nil {
		return fmt.Errorf("outbox: %w", err)
	}

	eng := engine.New()
	registry := plugin.NewRegistry()
	for _, factory := range []plugin.Factory{ping.New, permission.New} {
		if err := registry.Register(factory); err != nil {
			return fmt.Errorf("plugin register: %w", err)
		}
	}
	host, err := plugin.NewHost(plugin.HostConfig{
		Scope:    plugin.ScopeAccount,
		Account:  &accountRef,
		Registry: registry,
		Engine:   eng,
		State:    state.NewMemory(),
	})
	if err != nil {
		return fmt.Errorf("plugin host: %w", err)
	}
	if err := host.Start(context.Background()); err != nil {
		return fmt.Errorf("plugin start: %w", err)
	}
	defer func() { _ = host.Stop(context.Background()) }()

	replay := true
	rt, err := runtime.New(runtime.Config{
		Account:           accountRef,
		Sources:           []transport.Source{adapter},
		Codec:             adapter,
		Spool:             sp,
		Outbox:            outbox,
		Handler:           eng,
		Dedup:             state.NewMemoryDedup(),
		Epoch:             1,
		ChatWorkers:       *workers,
		ChatQueueSize:     *queue,
		DispatchQueueSize: 1024,
		ReplayOnStart:     &replay,
		CloseOutbox:       true,
		OnError: func(err error) {
			log.Printf("[runtime] %v", err)
		},
	})
	if err != nil {
		return err
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := rt.Start(ctx); err != nil {
		_ = outbox.Close(context.Background())
		return fmt.Errorf("runtime start: %w", err)
	}
	log.Printf("[remilia] v2 all-in-one running: account=%s listen=%s", accountRef.Key(), adapter.Addr())
	<-ctx.Done()

	stopCtx, stopCancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer stopCancel()
	if err := rt.Stop(stopCtx); err != nil {
		return fmt.Errorf("runtime stop: %w", err)
	}
	return nil
}
