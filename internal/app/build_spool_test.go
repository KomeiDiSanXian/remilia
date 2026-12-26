package app

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// spoolRedisServer 是最小 RESP 服务端，用来验证 spool 是否带上 Redis 凭据（#305）。
//
// 服务端要求认证：HELLO 一律返回错误，让 go-redis 回退 RESP2 并改用 AUTH；
// 未认证的 PING 返回 NOAUTH，与 requirepass/ACL 部署一致。
type spoolRedisServer struct {
	ln       net.Listener
	user     string
	password string

	mu       sync.Mutex
	authUser string
	authPass string
	authSeen bool
	kv       map[string]string
}

func newSpoolRedisServer(t *testing.T, user, password string) *spoolRedisServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	s := &spoolRedisServer{ln: ln, user: user, password: password, kv: make(map[string]string)}
	go s.serve()
	t.Cleanup(func() { _ = ln.Close() })
	return s
}

func (s *spoolRedisServer) keys() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.kv))
	for k := range s.kv {
		out = append(out, k)
	}
	return out
}

func (s *spoolRedisServer) addr() string { return s.ln.Addr().String() }

func (s *spoolRedisServer) serve() {
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return
		}
		go s.handle(conn)
	}
}

func (s *spoolRedisServer) handle(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	reader := bufio.NewReader(conn)
	authed := false
	for {
		args, err := readRESPCommand(reader)
		if err != nil {
			return
		}
		switch strings.ToUpper(args[0]) {
		case "HELLO":
			_, _ = io.WriteString(conn, "-ERR unknown command 'HELLO'\r\n")
		case "AUTH":
			user, password := "", ""
			switch len(args) {
			case 2:
				password = args[1]
			case 3:
				user, password = args[1], args[2]
			}
			s.recordAuth(user, password)
			if user == s.user && password == s.password {
				authed = true
				_, _ = io.WriteString(conn, "+OK\r\n")
				continue
			}
			_, _ = io.WriteString(conn, "-WRONGPASS invalid username-password pair or user is disabled.\r\n")
		case "PING":
			// 配置为空凭据时模拟无 requirepass 的 Redis，允许未认证 PING；
			// 否则与真实 requirepass/ACL 部署一致返回 NOAUTH。
			if !authed && (s.user != "" || s.password != "") {
				_, _ = io.WriteString(conn, "-NOAUTH Authentication required.\r\n")
				continue
			}
			_, _ = io.WriteString(conn, "+PONG\r\n")
		case "SET":
			if len(args) < 3 {
				_, _ = io.WriteString(conn, "-ERR wrong number of arguments for 'set' command\r\n")
				continue
			}
			key, value := args[1], args[2]
			nx := false
			for _, opt := range args[3:] {
				switch strings.ToUpper(opt) {
				case "NX":
					nx = true
				}
			}
			s.mu.Lock()
			_, exists := s.kv[key]
			if nx && exists {
				s.mu.Unlock()
				_, _ = io.WriteString(conn, "$-1\r\n")
				continue
			}
			s.kv[key] = value
			s.mu.Unlock()
			_, _ = io.WriteString(conn, "+OK\r\n")
		case "GET":
			key := ""
			if len(args) > 1 {
				key = args[1]
			}
			s.mu.Lock()
			value, ok := s.kv[key]
			s.mu.Unlock()
			if !ok {
				_, _ = io.WriteString(conn, "$-1\r\n")
				continue
			}
			_, _ = io.WriteString(conn, fmt.Sprintf("$%d\r\n%s\r\n", len(value), value))
		case "EXISTS":
			s.mu.Lock()
			var count int
			for _, key := range args[1:] {
				if _, ok := s.kv[key]; ok {
					count++
				}
			}
			s.mu.Unlock()
			_, _ = io.WriteString(conn, fmt.Sprintf(":%d\r\n", count))
		case "DEL":
			s.mu.Lock()
			var count int
			for _, key := range args[1:] {
				if _, ok := s.kv[key]; ok {
					delete(s.kv, key)
					count++
				}
			}
			s.mu.Unlock()
			_, _ = io.WriteString(conn, fmt.Sprintf(":%d\r\n", count))
		default:
			_, _ = io.WriteString(conn, "+OK\r\n")
		}
	}
}

func (s *spoolRedisServer) recordAuth(user, password string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.authUser, s.authPass, s.authSeen = user, password, true
}

func (s *spoolRedisServer) credentials() (user, password string, seen bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.authUser, s.authPass, s.authSeen
}

func readRESPCommand(reader *bufio.Reader) ([]string, error) {
	header, err := reader.ReadString('\n')
	if err != nil {
		return nil, err
	}
	header = strings.TrimSuffix(strings.TrimSuffix(header, "\n"), "\r")
	if !strings.HasPrefix(header, "*") {
		return nil, fmt.Errorf("unexpected RESP header %q", header)
	}
	count, err := strconv.Atoi(header[1:])
	if err != nil || count <= 0 {
		return nil, fmt.Errorf("invalid RESP array length %q", header)
	}
	args := make([]string, 0, count)
	for range count {
		line, err := reader.ReadString('\n')
		if err != nil {
			return nil, err
		}
		line = strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r")
		if !strings.HasPrefix(line, "$") {
			return nil, fmt.Errorf("unexpected RESP bulk header %q", line)
		}
		size, err := strconv.Atoi(line[1:])
		if err != nil || size < 0 {
			return nil, fmt.Errorf("invalid RESP bulk length %q", line)
		}
		buf := make([]byte, size+2)
		if _, err := io.ReadFull(reader, buf); err != nil {
			return nil, err
		}
		args = append(args, string(buf[:size]))
	}
	return args, nil
}

// TestBuildSpoolPropagatesRedisCredentials 回归 #305：BuildSpool 必须把
// 解析后的 Redis 凭据传给 redisstream.Open。默认继承 ha.lease；显式
// ha.spool.username/password 优先，且不会与 lease 凭据混用。
func TestBuildSpoolPropagatesRedisCredentials(t *testing.T) {
	cases := []struct {
		name      string
		spoolUser string
		spoolPass string
		wantUser  string
		wantPass  string
	}{
		{
			name:     "falls back to lease credentials",
			wantUser: "lease-user",
			wantPass: "lease-pass",
		},
		{
			name:      "explicit spool credentials win",
			spoolUser: "spool-user",
			spoolPass: "spool-pass",
			wantUser:  "spool-user",
			wantPass:  "spool-pass",
		},
		{
			name:      "explicit password does not mix lease username",
			spoolPass: "default-user-pass",
			wantPass:  "default-user-pass",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := newSpoolRedisServer(t, tc.wantUser, tc.wantPass)
			cfg := &Config{HA: HAConfig{
				Lease: LeaseConfig{
					Backend:  "redis",
					Addr:     srv.addr(),
					Username: "lease-user",
					Password: "lease-pass",
				},
				Spool: SpoolConfig{
					Backend:  "redis",
					Addr:     srv.addr(),
					Username: tc.spoolUser,
					Password: tc.spoolPass,
				},
			}}
			ac := AccountConfig{Tenant: "default", Platform: "terminal", Account: "local"}
			sp, closeSpool, err := BuildSpool(context.Background(), cfg, ac)
			if err != nil {
				t.Fatalf("BuildSpool: %v", err)
			}
			t.Cleanup(func() { _ = closeSpool() })
			if sp == nil {
				t.Fatal("BuildSpool returned nil spool")
			}
			user, password, seen := srv.credentials()
			if !seen {
				t.Fatalf("spool did not authenticate (want %q/%q)", tc.wantUser, tc.wantPass)
			}
			if user != tc.wantUser || password != tc.wantPass {
				t.Fatalf("spool credentials = %q/%q, want %q/%q", user, password, tc.wantUser, tc.wantPass)
			}
		})
	}
}

// TestOpenHistorianPropagatesRedisCredentials 覆盖只读回放路径（#305）：
// remilia-replay 读取 Redis Streams 时必须与运行期 spool 使用同一份凭据。
func TestOpenHistorianPropagatesRedisCredentials(t *testing.T) {
	srv := newSpoolRedisServer(t, "lease-user", "lease-pass")
	cfg := &Config{HA: HAConfig{
		Lease: LeaseConfig{Backend: "redis", Addr: srv.addr(), Username: "lease-user", Password: "lease-pass"},
		Spool: SpoolConfig{Backend: "redis", Addr: srv.addr()},
	}}
	ac := AccountConfig{Tenant: "default", Platform: "terminal", Account: "local"}
	historian, closeHistory, err := OpenHistorian(context.Background(), cfg, ac)
	if err != nil {
		t.Fatalf("OpenHistorian: %v", err)
	}
	t.Cleanup(func() { _ = closeHistory() })
	if historian == nil {
		t.Fatal("OpenHistorian returned nil historian")
	}
	user, password, seen := srv.credentials()
	if !seen || user != "lease-user" || password != "lease-pass" {
		t.Fatalf("historian credentials = %q/%q seen=%t, want lease-user/lease-pass", user, password, seen)
	}
}

// TestParseConfigSpoolRedisCredentials 确认新字段能通过严格 YAML 解码，
// 且 --check 与启动读取的是同一份配置（#305/#536）。
func TestParseConfigSpoolRedisCredentials(t *testing.T) {
	body := `
version: 1
ha:
  mode: node
  lease:
    backend: etcd
    endpoints: ["etcd.internal:2379"]
    username: lease-user
    password: lease-pass
  spool:
    backend: redis
    addr: redis.internal:6379
    username: spool-user
    password: spool-pass
  outbox:
    backend: redis
state:
  backend: redis
  addr: redis.internal:6379
accounts:
  - tenant: t
    platform: onebot
    account: "1"
    onebot: {mode: reverse, listen: "127.0.0.1:18080"}
`
	cfg, err := ParseConfig([]byte(body))
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	if user, password := cfg.SpoolRedisCredentials(); user != "spool-user" || password != "spool-pass" {
		t.Fatalf("SpoolRedisCredentials = %q/%q, want spool-user/spool-pass", user, password)
	}

	// #536：node 模式 etcd/k8s 租约凭据只用于租约服务，绝不能作为共享
	// Redis 的 fallback 凭据发送给 spool/state/outbox/dedup/sent/identity。
	noSpoolCreds := strings.Replace(body, "    username: spool-user\n    password: spool-pass\n", "", 1)
	cfg, err = ParseConfig([]byte(noSpoolCreds))
	if err != nil {
		t.Fatalf("ParseConfig etcd without spool creds: %v", err)
	}
	if user, password := cfg.RedisCredentials(); user != "" || password != "" {
		t.Fatalf("etcd lease credentials leaked to shared Redis: %q/%q, want empty", user, password)
	}

	k8sBody := strings.Replace(body, `backend: etcd
    endpoints: ["etcd.internal:2379"]`, `backend: k8s`, 1)
	cfg, err = ParseConfig([]byte(k8sBody))
	if err != nil {
		t.Fatalf("ParseConfig k8s: %v", err)
	}
	if user, password := cfg.RedisCredentials(); user != "spool-user" || password != "spool-pass" {
		t.Fatalf("k8s explicit spool credentials = %q/%q, want spool-user/spool-pass", user, password)
	}
	cfg, err = ParseConfig([]byte(strings.Replace(k8sBody, "    username: spool-user\n    password: spool-pass\n", "", 1)))
	if err != nil {
		t.Fatalf("ParseConfig k8s without spool creds: %v", err)
	}
	if user, password := cfg.RedisCredentials(); user != "" || password != "" {
		t.Fatalf("k8s lease credentials leaked to shared Redis: %q/%q, want empty", user, password)
	}

	// 仅当 lease 后端本身是 redis 时才沿用 ha.lease 凭据（同一 Redis 服务）。
	redisLease := `
version: 1
ha:
  mode: node
  profile: standard
  lease:
    backend: redis
    addr: redis.internal:6379
    username: lease-user
    password: lease-pass
    allow_unsafe_redis: true
  spool:
    backend: redis
    addr: redis.internal:6379
  outbox:
    backend: redis
state:
  backend: redis
  addr: redis.internal:6379
accounts:
  - tenant: t
    platform: onebot
    account: "1"
    onebot: {mode: reverse, listen: "127.0.0.1:18080"}
`
	cfg, err = ParseConfig([]byte(redisLease))
	if err != nil {
		t.Fatalf("ParseConfig redis lease: %v", err)
	}
	if user, password := cfg.RedisCredentials(); user != "lease-user" || password != "lease-pass" {
		t.Fatalf("redis lease fallback credentials = %q/%q, want lease-user/lease-pass", user, password)
	}
}
