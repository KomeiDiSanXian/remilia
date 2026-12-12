package chaos

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/effect/redisoutbox"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
)

type tcpProxy struct {
	listener net.Listener
	target   string
	blocked  atomic.Bool

	mu    sync.Mutex
	conns map[net.Conn]struct{}
}

func startProxy(t *testing.T, target string) *tcpProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("proxy listen: %v", err)
	}
	p := &tcpProxy{listener: ln, target: target, conns: make(map[net.Conn]struct{})}
	go p.acceptLoop()
	t.Cleanup(p.Close)
	return p
}

func (p *tcpProxy) Addr() string { return p.listener.Addr().String() }

func (p *tcpProxy) acceptLoop() {
	for {
		conn, err := p.listener.Accept()
		if err != nil {
			return
		}
		if p.blocked.Load() {
			_ = conn.Close()
			continue
		}
		go p.handle(conn)
	}
}

func (p *tcpProxy) handle(client net.Conn) {
	upstream, err := net.DialTimeout("tcp", p.target, time.Second)
	if err != nil {
		_ = client.Close()
		return
	}
	p.track(client)
	p.track(upstream)
	defer func() {
		_ = client.Close()
		_ = upstream.Close()
		p.untrack(client)
		p.untrack(upstream)
	}()
	go func() { _, _ = io.Copy(upstream, client); _ = upstream.Close() }()
	_, _ = io.Copy(client, upstream)
}

func (p *tcpProxy) track(c net.Conn) {
	p.mu.Lock()
	p.conns[c] = struct{}{}
	p.mu.Unlock()
}

func (p *tcpProxy) untrack(c net.Conn) {
	p.mu.Lock()
	delete(p.conns, c)
	p.mu.Unlock()
}

// Block simulates a network partition: new connections are rejected and all
// existing connections are closed.
func (p *tcpProxy) Block() {
	p.blocked.Store(true)
	p.mu.Lock()
	for c := range p.conns {
		_ = c.Close()
	}
	p.mu.Unlock()
}

func (p *tcpProxy) Unblock() { p.blocked.Store(false) }

func (p *tcpProxy) Close() {
	p.blocked.Store(true)
	_ = p.listener.Close()
	p.mu.Lock()
	for c := range p.conns {
		_ = c.Close()
	}
	p.mu.Unlock()
}

func TestOutboxSurvivesTCPPartition(t *testing.T) {
	raw := os.Getenv("REDIS_URL")
	if raw == "" {
		t.Skip("REDIS_URL not set; skipping TCP partition test")
	}
	opt, err := redis.ParseURL(raw)
	if err != nil {
		t.Fatalf("ParseURL: %v", err)
	}
	target := opt.Addr
	proxy := startProxy(t, target)

	client := redis.NewClient(&redis.Options{
		Addr:         proxy.Addr(),
		MaxRetries:   -1,
		DialTimeout:  300 * time.Millisecond,
		ReadTimeout:  300 * time.Millisecond,
		WriteTimeout: 300 * time.Millisecond,
	})
	defer client.Close()

	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: fmt.Sprintf("tcppart-%d", time.Now().UnixNano())}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		keys, _ := client.Keys(cleanup, "{a:"+account.Key()+"}:*").Result()
		if len(keys) > 0 {
			_ = client.Del(cleanup, keys...).Err()
		}
	}()

	var calls atomic.Int32
	o, err := redisoutbox.Open(context.Background(), redisoutbox.Config{
		Account:       account,
		Client:        client,
		InstanceID:    "node-tcp",
		PollInterval:  20 * time.Millisecond,
		RetryDelay:    20 * time.Millisecond,
		MaxRetryDelay: 40 * time.Millisecond,
		Send: func(context.Context, effect.Effect) error {
			if calls.Add(1) == 1 {
				proxy.Block()
				return errors.New("platform unavailable during partition")
			}
			return nil
		},
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	o.SetEpoch(1)
	if err := o.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := o.Enqueue(context.Background(), effect.Effect{
		ID:       "tcp-1",
		DedupKey: "effect:tcp-1",
		ShardKey: effect.MakeShardKey(account, "chat"),
		Epoch:    1,
		Action:   effect.ActionSend,
		Chat:     event.Chat{ID: "chat"},
	}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && calls.Load() == 0 {
		time.Sleep(5 * time.Millisecond)
	}
	if calls.Load() == 0 {
		t.Fatal("first send did not run")
	}
	time.Sleep(300 * time.Millisecond)
	proxy.Unblock()

	for time.Now().Before(deadline) && o.Stats().Committed == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	if got := o.Stats(); got.Committed != 1 {
		t.Fatalf("effect lost across TCP partition: %+v calls=%d", got, calls.Load())
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := o.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
}
