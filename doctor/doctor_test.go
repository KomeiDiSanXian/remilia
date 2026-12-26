package doctor

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/effect/fileoutbox"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/spool/wal"
	"github.com/KomeiDiSanXian/remilia/v2/state/filestore"
	"github.com/KomeiDiSanXian/remilia/v2/state/sqlitestore"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func testRegistry(t *testing.T) *plugin.Registry {
	t.Helper()
	registry := plugin.NewRegistry()
	register := func(name string, deps ...string) {
		t.Helper()
		err := registry.Register(func() *plugin.Descriptor {
			return &plugin.Descriptor{Manifest: plugin.Manifest{
				APIVersion: "v2",
				Name:       name,
				Version:    "1.0.0",
				Scope:      plugin.ScopeAccount,
				Source:     plugin.SourceBuiltin,
				Isolation:  plugin.IsolationInProc,
				Deps:       deps,
			}}
		})
		if err != nil {
			t.Fatalf("Register(%s): %v", name, err)
		}
	}
	register("base")
	register("feature", "base")
	register("ping")
	return registry
}

func testAccount(t *testing.T, root string, ref identity.AccountRef) Account {
	t.Helper()
	dir := filepath.Join(root, ref.Tenant, ref.Platform, ref.Account)
	return Account{
		Ref:       ref,
		StateDir:  filepath.Join(dir, "state"),
		SpoolDir:  filepath.Join(dir, "spool"),
		OutboxDir: filepath.Join(dir, "outbox"),
	}
}

func baseInput(t *testing.T) Input {
	t.Helper()
	root := t.TempDir()
	account := testAccount(t, root, identity.AccountRef{Tenant: "default", Platform: "onebot", Account: "10001"})
	for _, dir := range []string{account.StateDir, account.SpoolDir, account.OutboxDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("MkdirAll(%s): %v", dir, err)
		}
	}
	return Input{
		Version: "test",
		Config: &Config{
			Node:   "node-a",
			State:  StateBackend{Backend: "memory"},
			Lease:  LeaseBackend{Backend: "memory"},
			Spool:  SpoolBackend{Backend: "wal"},
			Outbox: OutboxBackend{Backend: "file"},
			Admin:  AdminConfig{Listen: "127.0.0.1:8090"},
			Accounts: []Account{
				account,
			},
		},
		Registry: testRegistry(t),
	}
}

func findCheck(t *testing.T, report Report, name string) Check {
	t.Helper()
	for _, check := range report.Checks {
		if check.Name == name {
			return check
		}
	}
	t.Fatalf("check %q not found in report", name)
	return Check{}
}

func TestRunOfflineNoFailures(t *testing.T) {
	in := baseInput(t)
	report := Run(context.Background(), in)
	if report.Summary.Fail != 0 || report.Summary.Unknown != 0 {
		t.Fatalf("unexpected summary: %+v", report.Summary)
	}
	if len(report.Checks) != 12 {
		t.Fatalf("checks = %d, want 12", len(report.Checks))
	}
	for _, dir := range []string{in.Config.Accounts[0].SpoolDir, in.Config.Accounts[0].OutboxDir} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("ReadDir(%s): %v", dir, err)
		}
		if len(entries) != 0 {
			t.Fatalf("data-dir probe left files in %s: %v", dir, entries)
		}
	}
	if report.GeneratedAt.IsZero() || report.Node != "node-a" || report.Version != "test" {
		t.Fatalf("unexpected report header: %+v", report)
	}
	for name, want := range map[string]Status{
		"config":               StatusPass,
		"data-dir":             StatusPass,
		"state-backend":        StatusPass,
		"lease-backend":        StatusPass,
		"spool":                StatusSkip,
		"outbox":               StatusSkip,
		"media-backend":        StatusSkip,
		"admin":                StatusPass,
		"platform-credentials": StatusSkip,
		"plugins":              StatusPass,
		"plugin-installations": StatusSkip,
		"clock-skew":           StatusSkip,
	} {
		if got := findCheck(t, report, name).Status; got != want {
			t.Fatalf("check %s = %s, want %s", name, got, want)
		}
	}
}

func TestRunInitializedBackends(t *testing.T) {
	in := baseInput(t)
	account := in.Config.Accounts[0]
	ctx := context.Background()

	w, err := wal.Open(account.SpoolDir)
	if err != nil {
		t.Fatalf("wal.Open: %v", err)
	}
	if _, err := w.Append(ctx, transport.Delivery{Receipt: "r1", Raw: transport.RawEvent{Payload: []byte("x")}}); err != nil {
		t.Fatalf("wal.Append: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("wal.Close: %v", err)
	}

	outbox, err := fileoutbox.Open(ctx, fileoutbox.Config{
		Dir:  account.OutboxDir,
		Send: func(context.Context, effect.Effect) error { return nil },
	})
	if err != nil {
		t.Fatalf("fileoutbox.Open: %v", err)
	}
	if err := outbox.Close(ctx); err != nil {
		t.Fatalf("fileoutbox.Close: %v", err)
	}

	report := Run(ctx, in)
	if got := findCheck(t, report, "spool"); got.Status != StatusPass || !strings.Contains(got.Message, "1 records") {
		t.Fatalf("spool = %+v", got)
	}
	if got := findCheck(t, report, "outbox"); got.Status != StatusPass {
		t.Fatalf("outbox = %+v", got)
	}
}

func TestConfigCheckMissingEnv(t *testing.T) {
	const name = "REMILIA_DOCTOR_TEST_MISSING_ENV"
	t.Setenv(name, "")
	if err := os.Unsetenv(name); err != nil {
		t.Fatalf("Unsetenv: %v", err)
	}
	path := filepath.Join(t.TempDir(), "config.yaml")
	body := "admin:\n  token: \"${" + name + "}\"\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	in := baseInput(t)
	in.ConfigPath = path
	report := Run(context.Background(), in)
	check := findCheck(t, report, "config")
	if check.Status != StatusFail || !strings.Contains(check.Message, name) {
		t.Fatalf("config = %+v", check)
	}
	if _, ok := check.Details["env_missing"]; !ok {
		t.Fatalf("missing env details: %+v", check.Details)
	}
}

func TestConfigCheckIgnoresInlineCommentEnv(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	body := "admin:\n  token: \"\" # uses ${REMILIA_DOCTOR_INLINE_MISSING}\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	in := baseInput(t)
	in.ConfigPath = path
	check := findCheck(t, Run(context.Background(), in), "config")
	if check.Status != StatusPass {
		t.Fatalf("inline comment env should be ignored: %+v", check)
	}
}

func TestConfigCheckExpandedEnv(t *testing.T) {
	const name = "REMILIA_DOCTOR_TEST_SET_ENV"
	t.Setenv(name, "value")
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("admin:\n  token: \"${"+name+"}\"\n"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	in := baseInput(t)
	in.ConfigPath = path
	report := Run(context.Background(), in)
	check := findCheck(t, report, "config")
	if check.Status != StatusPass {
		t.Fatalf("config = %+v", check)
	}
	raw, _ := jsonx.Marshal(check.Details)
	if !strings.Contains(string(raw), name) || strings.Contains(string(raw), "value") {
		t.Fatalf("env names should be listed without values: %s", raw)
	}
}

func TestConfigErrorMarksOthersUnknown(t *testing.T) {
	in := Input{Version: "test", ConfigErr: errors.New("config: unsupported version 2"), Registry: testRegistry(t)}
	report := Run(context.Background(), in)
	if report.Summary.Fail != 1 {
		t.Fatalf("summary = %+v", report.Summary)
	}
	if check := findCheck(t, report, "config"); check.Status != StatusFail {
		t.Fatalf("config = %+v", check)
	}
	if check := findCheck(t, report, "data-dir"); check.Status != StatusUnknown {
		t.Fatalf("data-dir = %+v", check)
	}
	if check := findCheck(t, report, "clock-skew"); check.Status != StatusSkip {
		t.Fatalf("clock-skew = %+v", check)
	}
}

func TestDataDirNotWritable(t *testing.T) {
	in := baseInput(t)
	blocker := filepath.Join(t.TempDir(), "blocked")
	if err := os.WriteFile(blocker, []byte("not a directory"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	in.Config.Accounts[0].SpoolDir = filepath.Join(blocker, "spool")
	report := Run(context.Background(), in)
	check := findCheck(t, report, "data-dir")
	if check.Status != StatusFail || !strings.Contains(check.Message, "not writable") {
		t.Fatalf("data-dir = %+v", check)
	}
	if !strings.Contains(check.Hint, "permissions") {
		t.Fatalf("missing hint: %+v", check)
	}
}

func TestAdminRules(t *testing.T) {
	cases := []struct {
		name   string
		listen string
		tokens int
		want   Status
	}{
		{"disabled", "", 0, StatusSkip},
		{"named token without listen", "", 1, StatusFail},
		{"non-loopback without token", "0.0.0.0:8090", 0, StatusFail},
		{"non-loopback with named token", "0.0.0.0:8090", 1, StatusPass},
		{"loopback without token", "127.0.0.1:8090", 0, StatusPass},
		{"localhost without token", "localhost:8090", 0, StatusPass},
		{"invalid listen", "not-a-listen", 0, StatusFail},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := baseInput(t)
			in.Config.Admin = AdminConfig{Listen: tc.listen, Tokens: tc.tokens}
			check := findCheck(t, Run(context.Background(), in), "admin")
			if check.Status != tc.want {
				t.Fatalf("admin = %s (%s), want %s", check.Status, check.Message, tc.want)
			}
		})
	}
}

func TestLeaseFileBackend(t *testing.T) {
	in := baseInput(t)
	leaseDir := filepath.Join(t.TempDir(), "lease")
	if err := os.MkdirAll(leaseDir, 0o755); err != nil {
		t.Fatalf("MkdirAll(lease): %v", err)
	}
	in.Config.Lease = LeaseBackend{Backend: "file", Dir: leaseDir}
	check := findCheck(t, Run(context.Background(), in), "lease-backend")
	if check.Status != StatusPass {
		t.Fatalf("lease = %+v", check)
	}

	blocker := filepath.Join(t.TempDir(), "blocked")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	in.Config.Lease = LeaseBackend{Backend: "file", Dir: filepath.Join(blocker, "lease")}
	check = findCheck(t, Run(context.Background(), in), "lease-backend")
	if check.Status != StatusFail {
		t.Fatalf("lease blocked = %+v", check)
	}
}

type fakeProbe struct {
	redis     RedisInfo
	redisErr  error
	etcdErr   error
	redisCall int
}

func (f *fakeProbe) Redis(context.Context, RedisConfig) (RedisInfo, error) {
	f.redisCall++
	return f.redis, f.redisErr
}

func (f *fakeProbe) Etcd(context.Context, EtcdConfig) error { return f.etcdErr }

func TestClockSkew(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name   string
		offset time.Duration
		want   Status
	}{
		{"within threshold", 2 * time.Second, StatusPass},
		{"over threshold", 10 * time.Second, StatusFail},
		{"negative over threshold", -10 * time.Second, StatusFail},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := baseInput(t)
			in.Now = func() time.Time { return now }
			in.Config.State = StateBackend{Backend: "redis", Addr: "127.0.0.1:6379"}
			in.Probe = &fakeProbe{redis: RedisInfo{Version: "7.2", ServerTime: now.Add(tc.offset)}}
			check := findCheck(t, Run(context.Background(), in), "clock-skew")
			if check.Status != tc.want {
				t.Fatalf("clock-skew = %s (%s), want %s", check.Status, check.Message, tc.want)
			}
		})
	}
}

func TestClockSkewRedisUnreachable(t *testing.T) {
	in := baseInput(t)
	in.Config.State = StateBackend{Backend: "redis", Addr: "127.0.0.1:6379"}
	in.Probe = &fakeProbe{redisErr: errors.New("connection refused")}
	report := Run(context.Background(), in)
	if check := findCheck(t, report, "clock-skew"); check.Status != StatusUnknown {
		t.Fatalf("clock-skew = %+v", check)
	}
	if check := findCheck(t, report, "state-backend"); check.Status != StatusFail {
		t.Fatalf("state = %+v", check)
	}
}

func TestSpoolCorrupt(t *testing.T) {
	in := baseInput(t)
	dir := in.Config.Accounts[0].SpoolDir
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "wal.log"), []byte("garbage"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	check := findCheck(t, Run(context.Background(), in), "spool")
	if check.Status != StatusFail {
		t.Fatalf("spool = %+v", check)
	}
}

// TestSpoolRedisFailureClassification 回归 #305：doctor 必须区分
// “Redis 拒绝凭据”和“Redis 连不上”，否则 NOAUTH 会被误报成网络问题。
func TestSpoolRedisFailureClassification(t *testing.T) {
	cases := []struct {
		name        string
		err         error
		wantMessage string
		wantHint    string
		wantFailure string
	}{
		{
			name:        "noauth is an auth failure",
			err:         errors.New("redis ping: NOAUTH Authentication required."),
			wantMessage: "rejected the configured credentials",
			wantHint:    "ha.spool.username/password",
			wantFailure: "auth",
		},
		{
			name:        "wrongpass is an auth failure",
			err:         errors.New("redis ping: WRONGPASS invalid username-password pair or user is disabled."),
			wantMessage: "rejected the configured credentials",
			wantHint:    "ha.spool.username/password",
			wantFailure: "auth",
		},
		{
			name:        "connection refusal is a connection failure",
			err:         errors.New("redis ping: dial tcp 127.0.0.1:6379: connect: connection refused"),
			wantMessage: "unreachable",
			wantHint:    "ha.spool.addr",
			wantFailure: "connection",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := baseInput(t)
			in.Config.Spool = SpoolBackend{
				Backend:  "redis",
				Addr:     "127.0.0.1:6379",
				Username: "spool-user",
				Password: "spool-pass",
			}
			in.Probe = &fakeProbe{redisErr: tc.err}
			check := findCheck(t, Run(context.Background(), in), "spool")
			if check.Status != StatusFail {
				t.Fatalf("spool = %+v", check)
			}
			if !strings.Contains(check.Message, tc.wantMessage) {
				t.Fatalf("spool message = %q, want %q", check.Message, tc.wantMessage)
			}
			if !strings.Contains(check.Hint, tc.wantHint) {
				t.Fatalf("spool hint = %q, want %q", check.Hint, tc.wantHint)
			}
			if got := check.Details["failure"]; got != tc.wantFailure {
				t.Fatalf("spool failure detail = %v, want %s", got, tc.wantFailure)
			}
		})
	}
}

func TestOutboxCorrupt(t *testing.T) {
	in := baseInput(t)
	dir := in.Config.Accounts[0].OutboxDir
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "outbox.log"), []byte("garbage"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	check := findCheck(t, Run(context.Background(), in), "outbox")
	if check.Status != StatusFail {
		t.Fatalf("outbox = %+v", check)
	}
}

func TestPluginValidation(t *testing.T) {
	cases := []struct {
		name    string
		plugins map[string]map[string]any
		want    Status
		wantMsg string
	}{
		{"valid", map[string]map[string]any{"ping": {"enabled": true}}, StatusPass, ""},
		{"unknown", map[string]map[string]any{"nope": {"enabled": true}}, StatusFail, "does not match any"},
		{"disabled dependency", map[string]map[string]any{"base": {"enabled": false}}, StatusFail, "disabled"},
		{"bad enabled type", map[string]map[string]any{"ping": {"enabled": "yes"}}, StatusFail, "must be a boolean"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := baseInput(t)
			in.Config.Plugins = tc.plugins
			check := findCheck(t, Run(context.Background(), in), "plugins")
			if check.Status != tc.want {
				t.Fatalf("plugins = %s (%s), want %s", check.Status, check.Message, tc.want)
			}
			if tc.wantMsg != "" && !strings.Contains(check.Message, tc.wantMsg) {
				t.Fatalf("plugins message = %q, want substring %q", check.Message, tc.wantMsg)
			}
		})
	}
}

func TestAccountFilter(t *testing.T) {
	in := baseInput(t)
	in.Account = "default/onebot/10001"
	if check := findCheck(t, Run(context.Background(), in), "config"); check.Status != StatusPass {
		t.Fatalf("config = %+v", check)
	}
	in.Account = "missing/platform/account"
	check := findCheck(t, Run(context.Background(), in), "config")
	if check.Status != StatusFail || !strings.Contains(check.Message, "not found") {
		t.Fatalf("config = %+v", check)
	}
	if check := findCheck(t, Run(context.Background(), in), "data-dir"); check.Status != StatusSkip {
		t.Fatalf("data-dir = %+v", check)
	}
}

func TestOnlineCredentials(t *testing.T) {
	const (
		telegramToken = "123456:TELEGRAM_SECRET"
		discordToken  = "DISCORD_SECRET"
		qqSecret      = "QQ_SECRET"
		satoriToken   = "SATORI_SECRET"
		milkyToken    = "MILKY_SECRET"
	)
	mux := http.NewServeMux()
	mux.HandleFunc("/bot"+telegramToken+"/getMe", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"ok":true,"result":{"id":1,"is_bot":true,"username":"doctor_bot"}}`))
	})
	mux.HandleFunc("/users/@me", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bot "+discordToken {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`{"id":"42","username":"doctor"}`))
	})
	mux.HandleFunc("/app/getAppAccessToken", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"access_token":"issued","expires_in":"7200"}`))
	})
	mux.HandleFunc("/v1/events", func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "upgrade required", http.StatusBadRequest)
	})
	mux.HandleFunc("/api/get_login_info", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"status":"ok","retcode":0,"data":{"user_id":10001}}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	in := baseInput(t)
	in.Online = true
	in.HTTPClient = srv.Client()
	in.DiscordAPIBase = srv.URL
	root := t.TempDir()
	in.Config.Accounts = []Account{
		testAccount(t, root, identity.AccountRef{Tenant: "t", Platform: "telegram", Account: "1"}),
		testAccount(t, root, identity.AccountRef{Tenant: "t", Platform: "discord", Account: "2"}),
		testAccount(t, root, identity.AccountRef{Tenant: "t", Platform: "qq", Account: "3"}),
		testAccount(t, root, identity.AccountRef{Tenant: "t", Platform: "satori", Account: "4"}),
		testAccount(t, root, identity.AccountRef{Tenant: "t", Platform: "milky", Account: "5"}),
	}
	in.Config.Accounts[0].Telegram = TelegramCredential{Token: telegramToken, BaseURL: srv.URL}
	in.Config.Accounts[1].Discord = DiscordCredential{Token: discordToken}
	in.Config.Accounts[2].QQ = QQCredential{AppID: "app", AppSecret: qqSecret, TokenURL: srv.URL + "/app/getAppAccessToken"}
	in.Config.Accounts[3].Satori = SatoriCredential{ServerURL: srv.URL, Version: "v1", Token: satoriToken}
	in.Config.Accounts[4].Milky = MilkyCredential{BaseURL: srv.URL, AccessToken: milkyToken}

	report := Run(context.Background(), in)
	check := findCheck(t, report, "platform-credentials")
	if check.Status != StatusPass {
		t.Fatalf("credentials = %+v", check)
	}
	raw, err := jsonx.Marshal(report)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	for _, secret := range []string{telegramToken, discordToken, qqSecret, satoriToken, milkyToken} {
		if strings.Contains(string(raw), secret) {
			t.Fatalf("report leaked secret %q: %s", secret, raw)
		}
	}
}

func TestOnlineCredentialFailureRedaction(t *testing.T) {
	const token = "123456:SUPER_SECRET_TOKEN"
	mux := http.NewServeMux()
	mux.HandleFunc("/bot"+token+"/getMe", func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"ok":false,"error_code":401,"description":"Unauthorized `+token+`"}`, http.StatusUnauthorized)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	in := baseInput(t)
	in.Online = true
	in.HTTPClient = srv.Client()
	in.Config.Accounts[0].Ref.Platform = "telegram"
	in.Config.Accounts[0].Telegram = TelegramCredential{Token: token, BaseURL: srv.URL}
	report := Run(context.Background(), in)
	check := findCheck(t, report, "platform-credentials")
	if check.Status != StatusFail {
		t.Fatalf("credentials = %+v", check)
	}
	raw, err := jsonx.Marshal(report)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if strings.Contains(string(raw), token) {
		t.Fatalf("report leaked token: %s", raw)
	}
	if !strings.Contains(string(raw), Redacted) {
		t.Fatalf("report should contain a redaction marker: %s", raw)
	}
}

func TestOnlineTransportErrorRedaction(t *testing.T) {
	const token = "987654:TRANSPORT_SECRET"
	closed := httptest.NewServer(http.NotFoundHandler())
	baseURL := closed.URL
	closed.Close()

	in := baseInput(t)
	in.Online = true
	in.Config.Accounts[0].Ref.Platform = "telegram"
	in.Config.Accounts[0].Telegram = TelegramCredential{Token: token, BaseURL: baseURL}
	report := Run(context.Background(), in)
	check := findCheck(t, report, "platform-credentials")
	if check.Status != StatusFail {
		t.Fatalf("credentials = %+v", check)
	}
	raw, _ := jsonx.Marshal(report)
	if strings.Contains(string(raw), token) {
		t.Fatalf("transport error leaked token: %s", raw)
	}
}

// TestPerCheckTimeoutDoesNotAbortOthers 验证单项检查超时不会中断其余检查。
// #729：使用 synctest 虚拟时钟推进 20ms 单项超时，避免真实等待。
func TestPerCheckTimeoutDoesNotAbortOthers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		in := baseInput(t)
		in.Timeout = 20 * time.Millisecond
		in.Config.State = StateBackend{Backend: "redis", Addr: "127.0.0.1:6379"}
		in.Probe = blockingProbe{}
		report := Run(context.Background(), in)
		if len(report.Checks) != 12 {
			t.Fatalf("checks = %d", len(report.Checks))
		}
		if check := findCheck(t, report, "state-backend"); check.Status != StatusFail {
			t.Fatalf("state = %+v", check)
		}
		if check := findCheck(t, report, "config"); check.Status != StatusPass {
			t.Fatalf("config should still run: %+v", check)
		}
	})
}

func TestConfigErrorRedaction(t *testing.T) {
	const secret = "SUPER_SECRET_VALUE"
	path := filepath.Join(t.TempDir(), "config.yaml")
	body := "admin:\n  tokens:\n    - name: owner\n      token: " + secret + "\n      role: owner\nha:\n  lease:\n    ttl: " + secret + "\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	report := Run(context.Background(), Input{
		Version:    "test",
		ConfigPath: path,
		ConfigErr:  errors.New(`config: invalid duration "` + secret + `"`),
		Registry:   testRegistry(t),
	})
	check := findCheck(t, report, "config")
	if check.Status != StatusFail {
		t.Fatalf("config = %+v", check)
	}
	raw, err := jsonx.Marshal(report)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if strings.Contains(string(raw), secret) {
		t.Fatalf("config error leaked secret: %s", raw)
	}
	if !strings.Contains(string(raw), Redacted) {
		t.Fatalf("expected redaction marker: %s", raw)
	}
}

type blockingProbe struct{}

func (blockingProbe) Redis(ctx context.Context, _ RedisConfig) (RedisInfo, error) {
	<-ctx.Done()
	return RedisInfo{}, ctx.Err()
}

func (blockingProbe) Etcd(ctx context.Context, _ EtcdConfig) error {
	<-ctx.Done()
	return ctx.Err()
}

func TestPluginRegistryError(t *testing.T) {
	in := baseInput(t)
	in.Registry = nil
	in.RegistryErr = errors.New("plugin: duplicate \"ping\"")
	check := findCheck(t, Run(context.Background(), in), "plugins")
	if check.Status != StatusFail {
		t.Fatalf("plugins = %+v", check)
	}
}

func TestStateFileBackendReadOnly(t *testing.T) {
	in := baseInput(t)
	ctx := context.Background()
	dir := in.Config.Accounts[0].StateDir
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	store, err := filestore.Open(filestore.Config{Dir: dir})
	if err != nil {
		t.Fatalf("filestore.Open: %v", err)
	}
	if err := store.Put(ctx, "keep", "k", []byte("v")); err != nil {
		t.Fatalf("Put: %v", err)
	}
	before, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}

	in.Config.State = StateBackend{Backend: "file"}
	check := findCheck(t, Run(ctx, in), "state-backend")
	if check.Status != StatusPass {
		t.Fatalf("state = %+v", check)
	}
	after, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(after) != len(before) {
		t.Fatalf("doctor created state files: before=%d after=%d", len(before), len(after))
	}
	got, err := store.Get(ctx, "keep", "k")
	if err != nil || string(got) != "v" {
		t.Fatalf("production key changed: %q, %v", got, err)
	}
}

func TestStateSQLiteBackendReadOnly(t *testing.T) {
	in := baseInput(t)
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.db")
	store, err := sqlitestore.Open(sqlitestore.Config{Path: path})
	if err != nil {
		t.Fatalf("sqlitestore.Open: %v", err)
	}
	if err := store.Put(ctx, "keep", "k", []byte("v")); err != nil {
		t.Fatalf("Put: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	in.Config.State = StateBackend{Backend: "sqlite"}
	in.Config.Accounts[0].StatePath = path
	check := findCheck(t, Run(ctx, in), "state-backend")
	if check.Status != StatusPass {
		t.Fatalf("state = %+v", check)
	}
	reopened, err := sqlitestore.Open(sqlitestore.Config{Path: path})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = reopened.Close() }()
	got, err := reopened.Get(ctx, "keep", "k")
	if err != nil || string(got) != "v" {
		t.Fatalf("production key changed: %q, %v", got, err)
	}
}

// TestDoctorDoesNotCreateMissingStateDir 覆盖 #354：file 后端缺少 state_dir
// 时 doctor 不得创建目录/锁/SQLite 文件，state-backend 应报告未初始化而不是
// “opened read-only”。
func TestDoctorDoesNotCreateMissingStateDir(t *testing.T) {
	in := baseInput(t)
	root := t.TempDir()
	account := testAccount(t, root, identity.AccountRef{Tenant: "default", Platform: "onebot", Account: "10001"})
	in.Config.State = StateBackend{Backend: "file"}
	in.Config.Accounts = []Account{account}

	report := Run(context.Background(), in)
	for _, path := range []string{account.StateDir, account.SpoolDir, account.OutboxDir} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("doctor created missing path %s: %v", path, err)
		}
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatalf("ReadDir(root): %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("doctor must not create anything under missing root: %v", entries)
	}

	dataDir := findCheck(t, report, "data-dir")
	if dataDir.Status != StatusSkip || !strings.Contains(dataDir.Message, "not initialized") {
		t.Fatalf("missing data dirs = %+v, want skip not initialized", dataDir)
	}
	if got := dataDir.Details["not_initialized"]; got != 3 {
		t.Fatalf("data-dir not_initialized = %v, want 3 (details=%+v)", got, dataDir.Details)
	}
	state := findCheck(t, report, "state-backend")
	if state.Status != StatusSkip || !strings.Contains(state.Message, "not initialized") {
		t.Fatalf("state-backend = %+v, want skip not initialized", state)
	}
	if strings.Contains(state.Message, "opened read-only") {
		t.Fatalf("missing state dir must not be reported as opened read-only: %+v", state)
	}
	if got := state.Details["not_initialized"]; got != 1 {
		t.Fatalf("not_initialized = %v, want 1 (details=%+v)", got, state.Details)
	}
}

// TestDoctorExistingUnwritableDirFailsWithoutMutation 验证已存在的不可写目标
// （以文件占据目录位置模拟）会失败且不会修改现有路径。
func TestDoctorExistingUnwritableDirFailsWithoutMutation(t *testing.T) {
	in := baseInput(t)
	blocker := filepath.Join(t.TempDir(), "blocked")
	if err := os.WriteFile(blocker, []byte("keep"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if err := os.MkdirAll(in.Config.Accounts[0].StateDir, 0o700); err != nil {
		t.Fatalf("MkdirAll state: %v", err)
	}
	in.Config.State = StateBackend{Backend: "file"}
	in.Config.Accounts[0].SpoolDir = blocker
	report := Run(context.Background(), in)
	check := findCheck(t, report, "data-dir")
	if check.Status != StatusFail {
		t.Fatalf("data-dir = %+v, want fail", check)
	}
	raw, err := os.ReadFile(blocker)
	if err != nil || string(raw) != "keep" {
		t.Fatalf("existing path changed: %q %v", raw, err)
	}
}
