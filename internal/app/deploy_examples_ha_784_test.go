package app

import (
	"context"
	"io"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	clientv3 "go.etcd.io/etcd/client/v3"
	"gopkg.in/yaml.v3"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/testutil"
	"github.com/KomeiDiSanXian/remilia/v2/lease/etcdlease"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/runtime"
)

func loadHAExample784(t *testing.T, name string) *Config {
	t.Helper()
	path := filepath.Join("..", "..", "deploy", "v2", "ha", name+".yaml")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	var cfg Config
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		t.Fatalf("unmarshal %s: %v", path, err)
	}
	cfg.applyDefaults()
	return &cfg
}

func parseRedisURL784(t *testing.T, raw string) (addr, username, password string) {
	t.Helper()
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		t.Fatalf("parse REDIS_URL: %v", err)
	}
	addr = u.Host
	if u.User != nil {
		username = u.User.Username()
		password, _ = u.User.Password()
	}
	return addr, username, password
}

func parseEtcdEndpoints784(t *testing.T, raw string) []string {
	t.Helper()
	var endpoints []string
	for part := range strings.SplitSeq(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if strings.Contains(part, "://") {
			u, err := url.Parse(part)
			if err != nil || u.Host == "" {
				t.Fatalf("parse ETCD_ENDPOINTS entry %q: %v", part, err)
			}
			part = u.Host
		}
		endpoints = append(endpoints, part)
	}
	if len(endpoints) == 0 {
		t.Fatal("ETCD_ENDPOINTS is empty")
	}
	return endpoints
}

// 回归 #784：真实 deploy/v2/ha/node-a.yaml 与 node-b.yaml 的字段在接入
// Runtime/AccountManager + 真实 Redis/etcd 后必须能完成两节点竞争与接管。
// 本地未设置 REDIS_URL/ETCD_ENDPOINTS 时显式 skip；CI service job 执行。
func TestDeployHAExamplesRuntime784(t *testing.T) {
	cfgA := loadHAExample784(t, "node-a")
	cfgB := loadHAExample784(t, "node-b")
	// 先做示例字段契约断言，保证无服务环境下也能校验文件解析/共享字段。
	for name, cfg := range map[string]*Config{"node-a": cfgA, "node-b": cfgB} {
		if cfg.HA.Mode != "node" || cfg.HA.Profile != "strict" || cfg.HA.Lease.Backend != "etcd" {
			t.Fatalf("%s example ha = mode:%q profile:%q lease:%q, want node/strict/etcd",
				name, cfg.HA.Mode, cfg.HA.Profile, cfg.HA.Lease.Backend)
		}
		if cfg.State.Backend != "redis" || cfg.HA.Spool.Backend != "redis" || cfg.HA.Outbox.Backend != "redis" {
			t.Fatalf("%s example backends = state:%q spool:%q outbox:%q, want redis/redis/redis",
				name, cfg.State.Backend, cfg.HA.Spool.Backend, cfg.HA.Outbox.Backend)
		}
		if len(cfg.Accounts) != 1 || cfg.Accounts[0].Platform != "onebot" {
			t.Fatalf("%s example accounts = %+v, want single onebot account", name, cfg.Accounts)
		}
	}

	rawRedis := strings.TrimSpace(os.Getenv("REDIS_URL"))
	rawEtcd := strings.TrimSpace(os.Getenv("ETCD_ENDPOINTS"))
	if rawRedis == "" || rawEtcd == "" {
		t.Skip("REDIS_URL or ETCD_ENDPOINTS not set; HA example two-node integration skipped (CI service job runs it)")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	redisAddr, redisUser, redisPass := parseRedisURL784(t, rawRedis)
	etcdEndpoints := parseEtcdEndpoints784(t, rawEtcd)

	redisClient := redis.NewClient(&redis.Options{
		Addr:     redisAddr,
		Username: redisUser,
		Password: redisPass,
	})
	pingCtx, pingCancel := context.WithTimeout(ctx, 5*time.Second)
	if err := redisClient.Ping(pingCtx).Err(); err != nil {
		pingCancel()
		_ = redisClient.Close()
		t.Fatalf("Redis service unreachable at %s: %v", redisAddr, err)
	}
	pingCancel()

	etcdClient, err := clientv3.New(clientv3.Config{
		Endpoints:   etcdEndpoints,
		DialTimeout: 5 * time.Second,
	})
	if err != nil {
		_ = redisClient.Close()
		t.Fatalf("etcd client: %v", err)
	}
	etcdPingCtx, etcdPingCancel := context.WithTimeout(ctx, 5*time.Second)
	if _, err := etcdClient.Get(etcdPingCtx, "/ha784-ping"); err != nil {
		etcdPingCancel()
		_ = etcdClient.Close()
		_ = redisClient.Close()
		t.Fatalf("etcd service unreachable at %v: %v", etcdEndpoints, err)
	}
	etcdPingCancel()

	tenant := testutil.UniqueName(t, "ha784")
	etcdPrefix := testutil.UniqueName(t, "ha784-lease") + "/"
	root := t.TempDir()
	account := identity.AccountRef{Tenant: tenant, Platform: "onebot", Account: "10001"}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	configure := func(name string, cfg *Config) {
		cfg.HA.Lease.Endpoints = append([]string(nil), etcdEndpoints...)
		cfg.HA.Lease.Username = ""
		cfg.HA.Lease.Password = ""
		cfg.HA.Lease.Prefix = etcdPrefix
		cfg.State.Addr = redisAddr
		cfg.HA.Spool.Addr = redisAddr
		cfg.HA.Outbox.Addr = redisAddr
		cfg.HA.Spool.Username = redisUser
		cfg.HA.Spool.Password = redisPass
		nodeDir := filepath.Join(root, name)
		ac := &cfg.Accounts[0]
		ac.Tenant = tenant
		ac.Platform = "onebot"
		ac.Account = "10001"
		ac.OneBot.Listen = "127.0.0.1:0"
		ac.OneBot.Token = ""
		ac.SpoolDir = filepath.Join(nodeDir, "spool")
		ac.OutboxDir = filepath.Join(nodeDir, "outbox")
		ac.StateDir = filepath.Join(nodeDir, "state")
		cfg.State.Dir = filepath.Join(nodeDir, "state-root")
		cfg.DLQ.Dir = filepath.Join(nodeDir, "dlq")
		cfg.Admin.AuditPath = filepath.Join(nodeDir, "admin", "audit.jsonl")
		cfg.Admin.IdempotencyPath = filepath.Join(nodeDir, "admin", "idempotency.json")
		cfg.Media.Dir = filepath.Join(nodeDir, "media")
		cfg.Observability.CoreDump.Dir = filepath.Join(nodeDir, "coredump")
	}
	configure("node-a", cfgA)
	configure("node-b", cfgB)

	var mgrA, mgrB *runtime.AccountManager
	t.Cleanup(func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer stopCancel()
		if mgrB != nil {
			_ = mgrB.Stop(stopCtx)
		}
		if mgrA != nil {
			_ = mgrA.Stop(stopCtx)
		}
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanupCancel()
		_, _ = etcdClient.Delete(cleanupCtx, etcdPrefix, clientv3.WithPrefix())
		keys, _ := redisClient.Keys(cleanupCtx, "*"+tenant+"*").Result()
		if len(keys) > 0 {
			_ = redisClient.Del(cleanupCtx, keys...).Err()
		}
		_ = etcdClient.Close()
		_ = redisClient.Close()
	})

	assignerA, err := etcdlease.Open(ctx, etcdlease.Config{
		Client: etcdClient, Owner: cfgA.Node.ID, Prefix: etcdPrefix,
	})
	if err != nil {
		t.Fatalf("etcdlease A: %v", err)
	}
	assignerB, err := etcdlease.Open(ctx, etcdlease.Config{
		Client: etcdClient, Owner: cfgB.Node.ID, Prefix: etcdPrefix,
	})
	if err != nil {
		t.Fatalf("etcdlease B: %v", err)
	}

	buildManager := func(name string, cfg *Config, assigner *etcdlease.Assigner) *runtime.AccountManager {
		ttl, err := time.ParseDuration(cfg.HA.Lease.TTL)
		if err != nil {
			t.Fatalf("%s lease.ttl: %v", name, err)
		}
		renew, err := time.ParseDuration(cfg.HA.Lease.Renew)
		if err != nil {
			t.Fatalf("%s lease.renew: %v", name, err)
		}
		mgr, err := runtime.NewAccountManager(runtime.ManagerConfig{
			Leases:        assigner,
			LeaseTTL:      ttl,
			RenewInterval: renew,
			NewRuntime: func(identity.AccountRef) (*runtime.Runtime, error) {
				return BuildRuntimeWithOptions(ctx, cfg, cfg.Accounts[0], Deps{
					Registry: plugin.NewRegistry(),
					Logger:   logger,
				}, RuntimeOptions{Managed: true})
			},
		})
		if err != nil {
			t.Fatalf("%s NewAccountManager: %v", name, err)
		}
		return mgr
	}
	mgrA = buildManager("node-a", cfgA, assignerA)
	mgrB = buildManager("node-b", cfgB, assignerB)

	if err := mgrA.Start(ctx, []identity.AccountRef{account}); err != nil {
		t.Fatalf("Start node-a: %v", err)
	}
	statusA := mgrA.Status()
	if len(statusA) != 1 || !statusA[0].Owned {
		t.Fatalf("node-a status = %+v, want owned", statusA)
	}
	epochA := statusA[0].Epoch

	if err := mgrB.Start(ctx, []identity.AccountRef{account}); err != nil {
		t.Fatalf("Start node-b standby: %v", err)
	}
	if got := len(mgrB.Accounts()); got != 0 {
		t.Fatalf("node-b owns %d accounts while node-a holds lease, want 0", got)
	}

	stopCtx, stopCancel := context.WithTimeout(ctx, 15*time.Second)
	if err := mgrA.Stop(stopCtx); err != nil {
		stopCancel()
		t.Fatalf("Stop node-a: %v", err)
	}
	stopCancel()

	reconcileCtx, reconcileCancel := context.WithTimeout(ctx, 15*time.Second)
	if err := mgrB.Reconcile(reconcileCtx, []identity.AccountRef{account}); err != nil {
		reconcileCancel()
		t.Fatalf("Reconcile node-b after node-a stop: %v", err)
	}
	reconcileCancel()
	statusB := mgrB.Status()
	if len(statusB) != 1 || !statusB[0].Owned {
		t.Fatalf("node-b status after takeover = %+v, want owned", statusB)
	}
	if statusB[0].Epoch <= epochA {
		t.Fatalf("node-b takeover epoch = %d, want > node-a epoch %d", statusB[0].Epoch, epochA)
	}
}
