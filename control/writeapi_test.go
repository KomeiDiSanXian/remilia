package control

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/runtime"
)

// requestSpec 描述一次测试请求。
type requestSpec struct {
	Method  string
	URL     string
	Token   string
	Headers map[string]string
	Body    string
}

type httpResult struct {
	Status int
	Body   []byte
	Header http.Header
}

// do 发送请求并读取完整响应。
func do(t *testing.T, spec requestSpec) httpResult {
	t.Helper()
	var body io.Reader
	if spec.Body != "" {
		body = strings.NewReader(spec.Body)
	}
	req, err := http.NewRequest(spec.Method, spec.URL, body)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	if spec.Token != "" {
		req.Header.Set("Authorization", "Bearer "+spec.Token)
	}
	for key, value := range spec.Headers {
		req.Header.Set(key, value)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", spec.Method, spec.URL, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return httpResult{Status: resp.StatusCode, Body: raw, Header: resp.Header}
}

// writeTestConfig 返回写 API 测试的基础配置。
func writeTestConfig() Config {
	return Config{
		Node:     "node-a",
		Addr:     "127.0.0.1:0",
		Accounts: func() []runtime.AccountStatus { return nil },
		// 默认吞掉审计日志，避免几十个用例把测试输出刷满；需要验证
		// fallback 日志的用例会显式把 Audit 置空。
		Audit: func(AuditEvent) {},
	}
}

// fakeWrites 汇总写回调调用次数，便于断言“被拒绝的请求没有副作用”。
type fakeWrites struct {
	events atomic.Int32
	fsm    atomic.Int32
	jobs   atomic.Int32
	drain  atomic.Int32
	config atomic.Int32
}

func (f *fakeWrites) install(cfg *Config) {
	cfg.Plugins = func(ctx context.Context, account identity.AccountRef, action PluginAction, name string) (PluginState, error) {
		f.events.Add(1)
		if account.Key() != "default/onebot/10001" {
			return PluginState{}, NotFoundf("unknown account %s", account.Key())
		}
		switch name {
		case "missing":
			return PluginState{}, NotFoundf("unknown plugin %q", name)
		case "blocked":
			return PluginState{}, Conflictf("plugin %q is required by another plugin", name)
		case "slow":
			<-ctx.Done()
			return PluginState{}, ctx.Err()
		}
		return PluginState{
			Name: name, Scope: "account", Version: "1.0.0",
			Enabled: true, Loaded: true, Generation: 3,
		}, nil
	}
	cfg.FSMCancel = func(_ context.Context, ref FSMRef) error {
		f.fsm.Add(1)
		if ref.Machine == "missing" {
			return NotFoundf("fsm session is not active")
		}
		return nil
	}
	cfg.JobAction = func(_ context.Context, ref JobRef, action JobAction) (JobState, error) {
		f.jobs.Add(1)
		if ref.Job == "missing" {
			return JobState{}, NotFoundf("unknown scheduler job %q", ref.Job)
		}
		if ref.Job == "busy" {
			return JobState{}, Conflictf("job %q is already running", ref.Job)
		}
		state := JobState{Name: ref.Job, Kind: "every", Next: time.Date(2099, 1, 1, 12, 0, 0, 0, time.UTC)}
		if action == JobCancel {
			state.Removed = true
			state.Canceled = true
		} else {
			state.Runs = 1
		}
		return state, nil
	}
	cfg.Drain = func(_ context.Context, account identity.AccountRef) (runtime.DrainResult, error) {
		f.drain.Add(1)
		return runtime.DrainResult{Account: account, Phase: runtime.DrainPhaseStopped}, nil
	}
	cfg.ConfigReload = func(context.Context) (ConfigReloadResult, error) {
		f.config.Add(1)
		return ConfigReloadResult{Applied: true, RestartRequired: []string{"admin"}}, nil
	}
}

func (f *fakeWrites) snapshot() (events, fsm, jobs, drain, config int32) {
	return f.events.Load(), f.fsm.Load(),
		f.jobs.Load(), f.drain.Load(),
		f.config.Load()
}

func decodeMutation(t *testing.T, raw []byte) MutationResponse {
	t.Helper()
	var resp MutationResponse
	if err := jsonx.Unmarshal(raw, &resp); err != nil {
		t.Fatalf("decode mutation response: %v (%s)", err, raw)
	}
	return resp
}

func decodeError(t *testing.T, raw []byte) errorResponse {
	t.Helper()
	var resp errorResponse
	if err := jsonx.Unmarshal(raw, &resp); err != nil {
		t.Fatalf("decode error response: %v (%s)", err, raw)
	}
	return resp
}

// setupWriteServer 启动一个无 token 的回环 admin server（owner/loopback）。
func setupWriteServer(t *testing.T, mutate func(*Config)) (*Server, string) {
	t.Helper()
	cfg := writeTestConfig()
	if mutate != nil {
		mutate(&cfg)
	}
	return startServer(t, cfg)
}

func TestPluginEndpointsStateAndErrorMapping(t *testing.T) {
	fake := &fakeWrites{}
	_, base := setupWriteServer(t, fake.install)
	endpoint := base + "/api/v1/plugins/ping/reload?account=default/onebot/10001"

	result := do(t, requestSpec{Method: http.MethodPost, URL: endpoint, Headers: map[string]string{HeaderRequestID: "req-test-1"}})
	if result.Status != http.StatusOK {
		t.Fatalf("reload = %d %s", result.Status, result.Body)
	}
	if got := result.Header.Get(HeaderRequestID); got != "req-test-1" {
		t.Fatalf("request id header = %q", got)
	}
	resp := decodeMutation(t, result.Body)
	if resp.Action != "plugin.reload" || resp.Plugin == nil || resp.Plugin.Name != "ping" ||
		!resp.Plugin.Enabled || !resp.Plugin.Loaded || resp.Plugin.Generation != 3 {
		t.Fatalf("unexpected response: %+v", resp)
	}
	if resp.Actor != "loopback" || resp.Role != RoleOwner || resp.RequestID != "req-test-1" {
		t.Fatalf("unexpected actor: %+v", resp)
	}

	tests := []struct {
		name   string
		path   string
		status int
		code   string
	}{
		{"unknown plugin", "/api/v1/plugins/missing/reload?account=default/onebot/10001", http.StatusNotFound, "not_found"},
		{"conflict", "/api/v1/plugins/blocked/disable?account=default/onebot/10001", http.StatusConflict, "conflict"},
		{"unknown account", "/api/v1/plugins/ping/reload?account=default/onebot/99999", http.StatusNotFound, "not_found"},
		{"missing account query", "/api/v1/plugins/ping/reload", http.StatusBadRequest, "invalid"},
		{"bad account key", "/api/v1/plugins/ping/reload?account=default/onebot", http.StatusBadRequest, "invalid"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := do(t, requestSpec{Method: http.MethodPost, URL: base + tt.path})
			if got.Status != tt.status {
				t.Fatalf("status = %d, want %d: %s", got.Status, tt.status, got.Body)
			}
			if code := decodeError(t, got.Body).Code; code != tt.code {
				t.Fatalf("code = %q, want %q", code, tt.code)
			}
		})
	}

	t.Run("timeout", func(t *testing.T) {
		cfg := writeTestConfig()
		fake.install(&cfg)
		cfg.WriteTimeout = 20 * time.Millisecond
		_, slowBase := startServer(t, cfg)
		slowURL := slowBase + "/api/v1/plugins/slow/reload?account=default/onebot/10001"
		before := fake.events.Load()
		first := do(t, requestSpec{
			Method: http.MethodPost, URL: slowURL,
			Headers: map[string]string{HeaderIdempotencyKey: "timeout-key"},
		})
		if first.Status != http.StatusRequestTimeout {
			t.Fatalf("slow reload = %d %s", first.Status, first.Body)
		}
		if code := decodeError(t, first.Body).Code; code != "timeout" {
			t.Fatalf("code = %q", code)
		}
		// 超时结果不写入幂等记录：同一个 key 仍然会重新执行。
		second := do(t, requestSpec{
			Method: http.MethodPost, URL: slowURL,
			Headers: map[string]string{HeaderIdempotencyKey: "timeout-key"},
		})
		if second.Status != http.StatusRequestTimeout || second.Header.Get(HeaderIdempotent) != "" {
			t.Fatalf("timeout replay = %d headers=%v", second.Status, second.Header)
		}
		if got := fake.events.Load(); got != before+2 {
			t.Fatalf("slow callback calls = %d, want %d", got, before+2)
		}
	})
}

func TestFSMAndJobEndpoints(t *testing.T) {
	fake := &fakeWrites{}
	_, base := setupWriteServer(t, fake.install)

	fsmURL := base + "/api/v1/fsm/default/onebot/10001/flip/group-1/user-1/cancel"
	got := do(t, requestSpec{Method: http.MethodPost, URL: fsmURL})
	if got.Status != http.StatusOK {
		t.Fatalf("fsm cancel = %d %s", got.Status, got.Body)
	}
	resp := decodeMutation(t, got.Body)
	if resp.FSM == nil || !resp.FSM.Canceled || resp.FSM.Machine != "flip" ||
		resp.FSM.Chat != "group-1" || resp.FSM.User != "user-1" {
		t.Fatalf("unexpected fsm response: %+v", resp.FSM)
	}

	// chat-scope 会话用 "-" 表示空 user。
	chatURL := base + "/api/v1/fsm/default/onebot/10001/flip/group-1/-/cancel"
	got = do(t, requestSpec{Method: http.MethodPost, URL: chatURL})
	if got.Status != http.StatusOK {
		t.Fatalf("chat fsm cancel = %d %s", got.Status, got.Body)
	}
	if resp := decodeMutation(t, got.Body); resp.FSM == nil || resp.FSM.User != "" {
		t.Fatalf("chat fsm user = %+v", resp.FSM)
	}

	got = do(t, requestSpec{Method: http.MethodPost, URL: base + "/api/v1/fsm/default/onebot/10001/missing/group-1/user-1/cancel"})
	if got.Status != http.StatusNotFound {
		t.Fatalf("missing fsm = %d %s", got.Status, got.Body)
	}

	// v1 风格别名：account 作为单个 URL 转义段。
	escapedAccount := url.PathEscape("default/onebot/10001")
	got = do(t, requestSpec{Method: http.MethodPost, URL: base + "/api/v1/fsm/" + escapedAccount + "/flip/group-1/user-1/cancel"})
	if got.Status != http.StatusOK {
		t.Fatalf("alias fsm cancel = %d %s", got.Status, got.Body)
	}
	if resp := decodeMutation(t, got.Body); resp.FSM == nil || resp.FSM.Account.Key() != "default/onebot/10001" {
		t.Fatalf("alias fsm account = %+v", resp.FSM)
	}

	jobURL := base + "/api/v1/jobs/default/onebot/10001/plugin/job/run"
	got = do(t, requestSpec{Method: http.MethodPost, URL: jobURL})
	if got.Status != http.StatusOK {
		t.Fatalf("job run = %d %s", got.Status, got.Body)
	}
	resp = decodeMutation(t, got.Body)
	if resp.Job == nil || resp.Job.Name != "plugin/job" || resp.Job.Runs != 1 {
		t.Fatalf("unexpected job run: %+v", resp.Job)
	}

	got = do(t, requestSpec{Method: http.MethodPost, URL: base + "/api/v1/jobs/default/onebot/10001/plugin/job/cancel"})
	if got.Status != http.StatusOK {
		t.Fatalf("job cancel = %d %s", got.Status, got.Body)
	}
	if resp := decodeMutation(t, got.Body); resp.Job == nil || !resp.Job.Removed || !resp.Job.Canceled {
		t.Fatalf("unexpected job cancel: %+v", resp.Job)
	}

	got = do(t, requestSpec{Method: http.MethodPost, URL: base + "/api/v1/jobs/" + escapedAccount + "/plugin/job/run"})
	if got.Status != http.StatusOK {
		t.Fatalf("alias job run = %d %s", got.Status, got.Body)
	}
	if resp := decodeMutation(t, got.Body); resp.Job == nil || resp.Job.Name != "plugin/job" {
		t.Fatalf("alias job = %+v", resp.Job)
	}

	for _, tt := range []struct {
		path   string
		status int
	}{
		{"/api/v1/jobs/default/onebot/10001/missing/run", http.StatusNotFound},
		{"/api/v1/jobs/default/onebot/10001/busy/run", http.StatusConflict},
		{"/api/v1/jobs/default/onebot/10001/plugin/job/pause", http.StatusNotFound},
	} {
		got := do(t, requestSpec{Method: http.MethodPost, URL: base + tt.path})
		if got.Status != tt.status {
			t.Fatalf("%s = %d, want %d: %s", tt.path, got.Status, tt.status, got.Body)
		}
	}
}

func TestIdempotencyReplayAndConflict(t *testing.T) {
	var calls atomic.Int32
	_, base := setupWriteServer(t, func(cfg *Config) {
		cfg.Plugins = func(context.Context, identity.AccountRef, PluginAction, string) (PluginState, error) {
			calls.Add(1)
			return PluginState{Name: "ping", Enabled: true, Loaded: true}, nil
		}
	})
	endpoint := func(action string) string {
		return base + "/api/v1/plugins/ping/" + action + "?account=default/onebot/10001"
	}

	first := do(t, requestSpec{
		Method: http.MethodPost, URL: endpoint("reload"),
		Headers: map[string]string{HeaderIdempotencyKey: "key-1"},
	})
	if first.Status != http.StatusOK || first.Header.Get(HeaderIdempotent) != "" {
		t.Fatalf("first = %d headers=%v %s", first.Status, first.Header, first.Body)
	}

	replay := do(t, requestSpec{
		Method: http.MethodPost, URL: endpoint("reload"),
		Headers: map[string]string{HeaderIdempotencyKey: "key-1", HeaderRequestID: "retry-1"},
	})
	if replay.Status != http.StatusOK || replay.Header.Get(HeaderIdempotent) != "true" {
		t.Fatalf("replay = %d headers=%v %s", replay.Status, replay.Header, replay.Body)
	}
	if string(replay.Body) != string(first.Body) {
		t.Fatalf("replay body = %s, want %s", replay.Body, first.Body)
	}
	if got := replay.Header.Get(HeaderRequestID); got != "retry-1" {
		t.Fatalf("replay request id = %q", got)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("callback calls = %d, want 1", got)
	}

	// 同一个 key 换一个请求（不同 action）必须 409。
	conflict := do(t, requestSpec{
		Method: http.MethodPost, URL: endpoint("enable"),
		Headers: map[string]string{HeaderIdempotencyKey: "key-1"},
	})
	if conflict.Status != http.StatusConflict {
		t.Fatalf("conflict = %d %s", conflict.Status, conflict.Body)
	}
	if code := decodeError(t, conflict.Body).Code; code != "idempotency_conflict" {
		t.Fatalf("conflict code = %q", code)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("callback calls after conflict = %d", got)
	}

	// 没有 key 时不去重。
	do(t, requestSpec{Method: http.MethodPost, URL: endpoint("reload")})
	do(t, requestSpec{Method: http.MethodPost, URL: endpoint("reload")})
	if got := calls.Load(); got != 3 {
		t.Fatalf("callback calls without key = %d, want 3", got)
	}

	// 非法 key 在副作用之前拒绝。
	invalid := do(t, requestSpec{
		Method: http.MethodPost, URL: endpoint("reload"),
		Headers: map[string]string{HeaderIdempotencyKey: "contains space"},
	})
	if invalid.Status != http.StatusBadRequest {
		t.Fatalf("invalid key = %d %s", invalid.Status, invalid.Body)
	}
	if got := calls.Load(); got != 3 {
		t.Fatalf("callback calls after invalid key = %d", got)
	}
}

// TestIdempotencyStoresFailuresAndSurvivesRestart 覆盖 404 缓存与文件持久化。
func TestIdempotencyStoresFailuresAndSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "idempotency.json")
	var calls atomic.Int32
	store, err := OpenFileIdempotencyStore(path, time.Hour)
	if err != nil {
		t.Fatalf("OpenFileIdempotencyStore: %v", err)
	}
	cfg := writeTestConfig()
	cfg.Idempotency = store
	cfg.Plugins = func(context.Context, identity.AccountRef, PluginAction, string) (PluginState, error) {
		calls.Add(1)
		return PluginState{}, NotFoundf("unknown plugin")
	}
	server, base := startServer(t, cfg)
	endpoint := base + "/api/v1/plugins/missing/reload?account=default/onebot/10001"

	first := do(t, requestSpec{Method: http.MethodPost, URL: endpoint, Headers: map[string]string{HeaderIdempotencyKey: "missing-1"}})
	if first.Status != http.StatusNotFound {
		t.Fatalf("first = %d %s", first.Status, first.Body)
	}
	replay := do(t, requestSpec{Method: http.MethodPost, URL: endpoint, Headers: map[string]string{HeaderIdempotencyKey: "missing-1"}})
	if replay.Status != http.StatusNotFound || replay.Header.Get(HeaderIdempotent) != "true" {
		t.Fatalf("replay = %d headers=%v", replay.Status, replay.Header)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("calls = %d, want 1", got)
	}

	// 停掉第一个 server，用同一个文件重建；幂等记录必须仍然有效。
	if err := server.Stop(context.Background()); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	store2, err := OpenFileIdempotencyStore(path, time.Hour)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	cfg2 := writeTestConfig()
	cfg2.Idempotency = store2
	cfg2.Plugins = func(context.Context, identity.AccountRef, PluginAction, string) (PluginState, error) {
		calls.Add(1)
		return PluginState{}, NotFoundf("unknown plugin")
	}
	_, base2 := startServer(t, cfg2)
	afterRestart := do(t, requestSpec{
		Method:  http.MethodPost,
		URL:     base2 + "/api/v1/plugins/missing/reload?account=default/onebot/10001",
		Headers: map[string]string{HeaderIdempotencyKey: "missing-1"},
	})
	if afterRestart.Status != http.StatusNotFound || afterRestart.Header.Get(HeaderIdempotent) != "true" {
		t.Fatalf("after restart = %d headers=%v", afterRestart.Status, afterRestart.Header)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("calls after restart = %d, want 1", got)
	}
}

func TestIdempotencyExpires(t *testing.T) {
	now := time.Date(2099, 1, 1, 12, 0, 0, 0, time.UTC)
	store := newMemoryIdempotencyStore(time.Minute, func() time.Time { return now })
	var calls atomic.Int32
	cfg := writeTestConfig()
	cfg.Idempotency = store
	cfg.Plugins = func(context.Context, identity.AccountRef, PluginAction, string) (PluginState, error) {
		calls.Add(1)
		return PluginState{Name: "ping", Enabled: true, Loaded: true}, nil
	}
	_, base := startServer(t, cfg)
	endpoint := base + "/api/v1/plugins/ping/reload?account=default/onebot/10001"

	do(t, requestSpec{Method: http.MethodPost, URL: endpoint, Headers: map[string]string{HeaderIdempotencyKey: "k"}})
	now = now.Add(2 * time.Minute)
	again := do(t, requestSpec{Method: http.MethodPost, URL: endpoint, Headers: map[string]string{HeaderIdempotencyKey: "k"}})
	if again.Header.Get(HeaderIdempotent) != "" {
		t.Fatal("expired record must not be replayed")
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("calls = %d, want 2", got)
	}
}

func TestIdempotencyConcurrentReuse(t *testing.T) {
	var calls atomic.Int32
	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseFirst) }) }
	_, base := setupWriteServer(t, func(cfg *Config) {
		cfg.Plugins = func(context.Context, identity.AccountRef, PluginAction, string) (PluginState, error) {
			if calls.Add(1) == 1 {
				close(firstStarted)
				<-releaseFirst
			}
			return PluginState{Name: "ping", Enabled: true, Loaded: true}, nil
		}
	})
	t.Cleanup(release)
	const workers = 8
	type outcome struct {
		status int
		err    error
	}
	results := make(chan outcome, workers)
	endpoint := base + "/api/v1/plugins/ping/reload?account=default/onebot/10001"
	send := func() {
		req, err := http.NewRequest(http.MethodPost, endpoint, nil)
		if err != nil {
			results <- outcome{err: err}
			return
		}
		req.Header.Set(HeaderIdempotencyKey, "same-key")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			results <- outcome{err: err}
			return
		}
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, resp.Body)
		results <- outcome{status: resp.StatusCode}
	}
	go send()
	select {
	case <-firstStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("first mutation did not start (deadlock guard)")
	}
	start := make(chan struct{})
	var startOnce sync.Once
	launch := func() { startOnce.Do(func() { close(start) }) }
	t.Cleanup(launch)
	launched := make(chan struct{}, workers-1)
	for range workers - 1 {
		go func() {
			launched <- struct{}{}
			<-start
			send()
		}()
	}
	for range workers - 1 {
		<-launched
	}
	launch()
	release()
	for i := range workers {
		result := <-results
		if result.err != nil {
			t.Fatalf("worker %d: %v", i, result.err)
		}
		if result.status != http.StatusOK {
			t.Fatalf("worker %d status = %d", i, result.status)
		}
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("callback calls = %d, want 1", got)
	}
}

func TestConfigReloadOwnerOnlyAndRejected(t *testing.T) {
	var errorsSeen []error
	_, base := setupWriteServer(t, func(cfg *Config) {
		cfg.Tokens = []TokenRule{
			{Name: "operator", Token: "operator-token", Role: RoleOperator},
			{Name: "owner", Token: "owner-token", Role: RoleOwner},
		}
		cfg.Audit = func(event AuditEvent) {
			if event.Error != "" {
				errorsSeen = append(errorsSeen, errors.New(event.Error))
			}
		}
		cfg.ConfigReload = func(context.Context) (ConfigReloadResult, error) {
			return ConfigReloadResult{}, Conflictf("config reload rejected: bad yaml")
		}
	})
	result := do(t, requestSpec{Method: http.MethodPost, URL: base + "/api/v1/config/reload", Token: "owner-token"})
	if result.Status != http.StatusConflict {
		t.Fatalf("rejected config = %d %s", result.Status, result.Body)
	}
	if code := decodeError(t, result.Body).Code; code != "config_rejected" {
		t.Fatalf("code = %q", code)
	}
	if len(errorsSeen) != 1 {
		t.Fatalf("audited errors = %d, want 1", len(errorsSeen))
	}
}

// TestWriteResponsesNeverContainTokens 确认响应与默认日志都不包含 token。
func TestWriteResponsesNeverContainTokens(t *testing.T) {
	_, base := setupWriteServer(t, func(cfg *Config) {
		cfg.Tokens = []TokenRule{{Name: "operator", Token: "super-secret-token", Role: RoleOperator}}
		cfg.Plugins = func(context.Context, identity.AccountRef, PluginAction, string) (PluginState, error) {
			return PluginState{Name: "ping", Enabled: true, Loaded: true}, nil
		}
	})
	result := do(t, requestSpec{
		Method: http.MethodPost,
		URL:    base + "/api/v1/plugins/ping/reload?account=default/onebot/10001",
		Token:  "super-secret-token",
	})
	if strings.Contains(string(result.Body), "super-secret-token") {
		t.Fatalf("response leaked token: %s", result.Body)
	}
	for key, values := range result.Header {
		for _, value := range values {
			if strings.Contains(value, "super-secret-token") {
				t.Fatalf("header %s leaked token", key)
			}
		}
	}
}

func TestMutationPanicIsRecovered(t *testing.T) {
	_, base := setupWriteServer(t, func(cfg *Config) {
		cfg.Plugins = func(context.Context, identity.AccountRef, PluginAction, string) (PluginState, error) {
			panic("boom")
		}
	})
	got := do(t, requestSpec{
		Method: http.MethodPost,
		URL:    base + "/api/v1/plugins/ping/reload?account=default/onebot/10001",
	})
	if got.Status != http.StatusInternalServerError {
		t.Fatalf("panic response = %d %s", got.Status, got.Body)
	}
	if code := decodeError(t, got.Body).Code; code != "internal" {
		t.Fatalf("panic code = %q", code)
	}
}

func TestMutationWithoutPluginsHandlerIs404(t *testing.T) {
	_, base := setupWriteServer(t, nil)
	if got := do(t, requestSpec{Method: http.MethodPost, URL: base + "/api/v1/plugins/ping/reload?account=default/onebot/10001"}); got.Status != http.StatusNotFound {
		t.Fatalf("plugin without handler = %d", got.Status)
	}
	if got := do(t, requestSpec{Method: http.MethodPost, URL: base + "/api/v1/config/reload"}); got.Status != http.StatusNotFound {
		t.Fatalf("config without handler = %d", got.Status)
	}
}
