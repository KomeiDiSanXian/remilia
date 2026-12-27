package control

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/command"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

type fakeEngineAccounts713 struct {
	mu       sync.Mutex
	accounts map[string]*engine.Engine
}

func (f *fakeEngineAccounts713) engine(account identity.AccountRef) (*engine.Engine, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	eng, ok := f.accounts[account.Key()]
	if !ok {
		return nil, NotFoundf("account %s is not running on this node", account.Key())
	}
	return eng, nil
}

func (f *fakeEngineAccounts713) EngineCommands(ctx context.Context, account identity.AccountRef) ([]engine.CommandInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	eng, err := f.engine(account)
	if err != nil {
		return nil, err
	}
	return eng.Commands(), nil
}

func (f *fakeEngineAccounts713) EngineMatcherStats(ctx context.Context, account identity.AccountRef) (engine.MatcherStats, error) {
	if err := ctx.Err(); err != nil {
		return engine.MatcherStats{}, err
	}
	eng, err := f.engine(account)
	if err != nil {
		return engine.MatcherStats{}, err
	}
	return eng.MatcherStats(), nil
}

func (f *fakeEngineAccounts713) EngineMatcherGroups(ctx context.Context, account identity.AccountRef) ([]engine.MatcherGroupInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	eng, err := f.engine(account)
	if err != nil {
		return nil, err
	}
	return eng.MatcherGroups(), nil
}

func (f *fakeEngineAccounts713) SetEngineGroupEnabled(ctx context.Context, account identity.AccountRef, group string, enabled bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	eng, err := f.engine(account)
	if err != nil {
		return err
	}
	if enabled {
		return eng.EnableGroup(group)
	}
	return eng.DisableGroup(group)
}

func (f *fakeEngineAccounts713) SetEngineGlobalBlock(ctx context.Context, account identity.AccountRef, block bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	eng, err := f.engine(account)
	if err != nil {
		return err
	}
	eng.SetGlobalBlock(block)
	return nil
}

type engineControlFixture713 struct {
	fake   *fakeEngineAccounts713
	base   string
	mu     sync.Mutex
	audits []AuditEvent
}

func newEngineControlFixture713(t *testing.T) *engineControlFixture713 {
	t.Helper()
	engA := engine.New()
	engA.OnDefinition(event.KindGroupMessage, command.Definition{
		Name: "ping", Aliases: []string{"p"}, Category: "ops", Description: "ping check",
		Permissions: []string{"ops.use"},
	}).ID("plugin-a/ping").Group("plugin-a").Handle(func(*engine.Context) error { return nil })
	engA.OnDefinition(event.KindGroupMessage, command.Definition{
		Name: "status", Category: "zops",
	}).ID("plugin-b/status").Group("plugin-b").Block().Handle(func(*engine.Context) error { return nil })
	engB := engine.New()
	engB.OnCommand(event.KindGroupMessage, "other").ID("plugin-c/other").Group("plugin-c").Handle(func(*engine.Context) error { return nil })
	engEmpty := engine.New()

	fake := &fakeEngineAccounts713{accounts: map[string]*engine.Engine{
		"default/onebot/10001": engA,
		"default/onebot/20002": engB,
		"default/onebot/30003": engEmpty,
	}}
	fixture := &engineControlFixture713{fake: fake}
	cfg := writeTestConfig()
	cfg.Tokens = []TokenRule{
		{Name: "viewer", Token: testViewerToken, Role: RoleViewer},
		{Name: "operator", Token: testOperatorToken, Role: RoleOperator},
		{Name: "owner", Token: testOwnerToken, Role: RoleOwner},
	}
	cfg.Engine = fake
	cfg.Audit = func(event AuditEvent) {
		fixture.mu.Lock()
		fixture.audits = append(fixture.audits, event)
		fixture.mu.Unlock()
	}
	_, fixture.base = startServer(t, cfg)
	return fixture
}

func (f *engineControlFixture713) auditSnapshot() []AuditEvent {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]AuditEvent(nil), f.audits...)
}

func TestEngineControlEndpointsAndRBAC713(t *testing.T) {
	fixture := newEngineControlFixture713(t)
	base := fixture.base
	const accountA = "/api/v1/accounts/default/onebot/10001/engine"
	const accountB = "/api/v1/accounts/default/onebot/20002/engine"
	const emptyAccount = "/api/v1/accounts/default/onebot/30003/engine"

	// 未认证及只读/写角色矩阵。
	if status, _, _ := doRequest(t, http.MethodGet, base+accountA+"/commands", "", ""); status != http.StatusUnauthorized {
		t.Fatalf("unauthenticated GET commands = %d, want 401", status)
	}
	if status, _, _ := doRequest(t, http.MethodGet, base+accountA+"/commands", testViewerToken, ""); status != http.StatusOK {
		t.Fatalf("viewer GET commands = %d", status)
	}
	if status, _, _ := doRequest(t, http.MethodPost, base+accountA+"/matchers/groups/plugin-a/disable", testViewerToken, ""); status != http.StatusForbidden {
		t.Fatalf("viewer POST disable = %d, want 403", status)
	}
	if status, _, _ := doRequest(t, http.MethodGet, base+accountA+"/commands", testOperatorToken, ""); status != http.StatusOK {
		t.Fatalf("operator GET commands = %d", status)
	}

	// 命令元数据 + 分页 + category 过滤 + 隐藏值脱敏。
	status, _, body := doRequest(t, http.MethodGet, base+accountA+"/commands", testViewerToken, "")
	if status != http.StatusOK {
		t.Fatalf("GET commands = %d %s", status, body)
	}
	var commandsResp EngineCommandsResponse
	if err := jsonx.Unmarshal([]byte(body), &commandsResp); err != nil {
		t.Fatalf("decode commands: %v (%s)", err, body)
	}
	if commandsResp.Resource != "engine-commands" || commandsResp.Count != 2 || len(commandsResp.Commands) != 2 {
		t.Fatalf("commands response = %+v", commandsResp)
	}
	if commandsResp.Commands[0].Name != "ping" || commandsResp.Commands[0].Category != "ops" ||
		commandsResp.Commands[0].Group != "plugin-a" || len(commandsResp.Commands[0].Aliases) != 1 ||
		commandsResp.Commands[0].Aliases[0] != "p" {
		t.Fatalf("ping command metadata = %+v", commandsResp.Commands[0])
	}
	for _, secret := range []string{testViewerToken, testOperatorToken, testOwnerToken} {
		if strings.Contains(body, secret) {
			t.Fatalf("commands response leaked token %q", secret)
		}
	}

	status, _, body = doRequest(t, http.MethodGet, base+accountA+"/commands?limit=1", testViewerToken, "")
	if status != http.StatusOK {
		t.Fatalf("GET commands page1 = %d %s", status, body)
	}
	var page1 EngineCommandsResponse
	if err := jsonx.Unmarshal([]byte(body), &page1); err != nil {
		t.Fatalf("decode page1: %v", err)
	}
	if page1.Count != 1 || page1.NextCursor == "" {
		t.Fatalf("commands page1 = %+v", page1)
	}
	status, _, body = doRequest(t, http.MethodGet, base+accountA+"/commands?limit=1&cursor="+page1.NextCursor, testViewerToken, "")
	if status != http.StatusOK {
		t.Fatalf("GET commands page2 = %d %s", status, body)
	}
	var page2 EngineCommandsResponse
	if err := jsonx.Unmarshal([]byte(body), &page2); err != nil {
		t.Fatalf("decode page2: %v", err)
	}
	if page2.Count != 1 || page2.NextCursor != "" || page2.Commands[0].Name != "status" {
		t.Fatalf("commands page2 = %+v", page2)
	}
	status, _, body = doRequest(t, http.MethodGet, base+accountA+"/commands?category=ops", testViewerToken, "")
	if status != http.StatusOK {
		t.Fatalf("GET commands category = %d", status)
	}
	var categoryResp EngineCommandsResponse
	if err := jsonx.Unmarshal([]byte(body), &categoryResp); err != nil {
		t.Fatalf("decode category commands: %v", err)
	}
	if categoryResp.Count != 1 || categoryResp.Commands[0].Name != "ping" {
		t.Fatalf("category filtered commands = %+v", categoryResp)
	}
	if status, _, _ := doRequest(t, http.MethodGet, base+accountA+"/commands?unknown=1", testViewerToken, ""); status != http.StatusBadRequest {
		t.Fatalf("GET commands unknown query = %d, want 400", status)
	}

	// matcher 统计与分组列表。
	status, _, body = doRequest(t, http.MethodGet, base+accountA+"/matchers", testViewerToken, "")
	if status != http.StatusOK {
		t.Fatalf("GET matchers = %d %s", status, body)
	}
	var matchersResp EngineMatchersResponse
	if err := jsonx.Unmarshal([]byte(body), &matchersResp); err != nil {
		t.Fatalf("decode matchers: %v", err)
	}
	if matchersResp.Node != "node-a" || matchersResp.Account.Key() != "default/onebot/10001" ||
		matchersResp.Stats.Total != 2 || matchersResp.Stats.Active != 2 || matchersResp.Stats.Block != 1 ||
		matchersResp.Stats.GlobalBlock {
		t.Fatalf("matchers response = %+v", matchersResp)
	}
	status, _, body = doRequest(t, http.MethodGet, base+accountA+"/matchers/groups", testViewerToken, "")
	if status != http.StatusOK {
		t.Fatalf("GET groups = %d %s", status, body)
	}
	var groupsResp EngineGroupsResponse
	if err := jsonx.Unmarshal([]byte(body), &groupsResp); err != nil {
		t.Fatalf("decode groups: %v", err)
	}
	if groupsResp.Count != 2 || len(groupsResp.Groups) != 2 ||
		groupsResp.Groups[0].Name != "plugin-a" || groupsResp.Groups[1].Name != "plugin-b" ||
		!groupsResp.Groups[0].Enabled {
		t.Fatalf("groups response = %+v", groupsResp)
	}

	// 写端点：operator + Idempotency-Key + X-Request-Id + 审计。
	disableURL := base + accountA + "/matchers/groups/plugin-a/disable"
	headers := map[string]string{
		HeaderIdempotencyKey: "engine-disable-713",
		HeaderRequestID:      "req-engine-713",
	}
	result := do(t, requestSpec{Method: http.MethodPost, URL: disableURL, Token: testOperatorToken, Headers: headers})
	if result.Status != http.StatusOK {
		t.Fatalf("operator disable group = %d %s", result.Status, result.Body)
	}
	if got := result.Header.Get(HeaderRequestID); got != "req-engine-713" {
		t.Fatalf("request id = %q", got)
	}
	mutation := decodeMutation(t, result.Body)
	if mutation.Action != "engine.group.disable" || mutation.Engine == nil ||
		mutation.Engine.Group != "plugin-a" || mutation.Engine.GroupEnabled == nil || *mutation.Engine.GroupEnabled {
		t.Fatalf("disable response = %+v", mutation)
	}

	// 重放同 key/同请求返回缓存结果；同 key 不同路径冲突。
	replay := do(t, requestSpec{Method: http.MethodPost, URL: disableURL, Token: testOperatorToken, Headers: headers})
	if replay.Status != http.StatusOK || replay.Header.Get(HeaderIdempotent) != "true" {
		t.Fatalf("idempotent replay = %d header=%q %s", replay.Status, replay.Header.Get(HeaderIdempotent), replay.Body)
	}
	conflict := do(t, requestSpec{
		Method: http.MethodPost, URL: base + accountA + "/matchers/groups/plugin-b/disable",
		Token: testOperatorToken, Headers: headers,
	})
	if conflict.Status != http.StatusConflict {
		t.Fatalf("idempotency conflict = %d %s", conflict.Status, conflict.Body)
	}

	// 停用后命令/分组/统计反映状态，运行期作用到另一账号隔离。
	_, _, body = doRequest(t, http.MethodGet, base+accountA+"/commands", testViewerToken, "")
	var afterDisable EngineCommandsResponse
	if err := jsonx.Unmarshal([]byte(body), &afterDisable); err != nil {
		t.Fatalf("decode commands after disable: %v", err)
	}
	if afterDisable.Count != 1 || afterDisable.Commands[0].Name != "status" {
		t.Fatalf("commands after disable = %+v", afterDisable)
	}
	_, _, body = doRequest(t, http.MethodGet, base+accountA+"/matchers", testViewerToken, "")
	var statsAfter EngineMatchersResponse
	if err := jsonx.Unmarshal([]byte(body), &statsAfter); err != nil {
		t.Fatalf("decode matchers after disable: %v", err)
	}
	if statsAfter.Stats.Active != 1 || statsAfter.Stats.Total != 2 || statsAfter.Stats.DisabledGroups != 1 {
		t.Fatalf("stats after disable = %+v", statsAfter.Stats)
	}
	if status, _, body := doRequest(t, http.MethodGet, base+accountB+"/matchers/groups", testViewerToken, ""); status != http.StatusOK ||
		strings.Contains(body, `"enabled":false`) {
		t.Fatalf("account B groups affected: %d %s", status, body)
	}

	// 重新启用与全局 Block 切换（可回退）。
	result = do(t, requestSpec{
		Method: http.MethodPost, URL: base + accountA + "/matchers/groups/plugin-a/enable",
		Token: testOperatorToken, Headers: map[string]string{HeaderIdempotencyKey: "engine-enable-713"},
	})
	if result.Status != http.StatusOK {
		t.Fatalf("enable group = %d %s", result.Status, result.Body)
	}
	enableMutation := decodeMutation(t, result.Body)
	if enableMutation.Engine == nil || enableMutation.Engine.GroupEnabled == nil || !*enableMutation.Engine.GroupEnabled {
		t.Fatalf("enable response = %+v", enableMutation)
	}

	result = do(t, requestSpec{
		Method: http.MethodPost, URL: base + accountA + "/matchers/global/enable",
		Token: testOperatorToken, Headers: map[string]string{HeaderIdempotencyKey: "engine-global-enable-713"},
	})
	if result.Status != http.StatusOK {
		t.Fatalf("enable global block = %d %s", result.Status, result.Body)
	}
	globalOn := decodeMutation(t, result.Body)
	if globalOn.Engine == nil || globalOn.Engine.GlobalBlock == nil || !*globalOn.Engine.GlobalBlock {
		t.Fatalf("global enable response = %+v", globalOn)
	}
	_, _, body = doRequest(t, http.MethodGet, base+accountA+"/matchers", testViewerToken, "")
	statsAfter = EngineMatchersResponse{}
	if err := jsonx.Unmarshal([]byte(body), &statsAfter); err != nil {
		t.Fatalf("decode matchers global on: %v", err)
	}
	if !statsAfter.Stats.GlobalBlock {
		t.Fatalf("global block not reflected in stats: %+v", statsAfter.Stats)
	}
	result = do(t, requestSpec{
		Method: http.MethodPost, URL: base + accountA + "/matchers/global/disable",
		Token: testOperatorToken, Headers: map[string]string{HeaderIdempotencyKey: "engine-global-disable-713"},
	})
	if result.Status != http.StatusOK {
		t.Fatalf("disable global block = %d %s", result.Status, result.Body)
	}
	globalOff := decodeMutation(t, result.Body)
	if globalOff.Engine == nil || globalOff.Engine.GlobalBlock == nil || *globalOff.Engine.GlobalBlock {
		t.Fatalf("global disable response = %+v", globalOff)
	}

	// 未知账号 / 空 engine 显式结果。
	if status, _, body := doRequest(t, http.MethodGet, base+"/api/v1/accounts/default/onebot/99999/engine/commands", testViewerToken, ""); status != http.StatusNotFound ||
		!strings.Contains(body, "not_found") {
		t.Fatalf("unknown account = %d %s", status, body)
	}
	if status, _, body := doRequest(t, http.MethodGet, base+emptyAccount+"/commands", testViewerToken, ""); status != http.StatusOK ||
		!strings.Contains(body, `"commands":[]`) {
		t.Fatalf("empty engine commands = %d %s", status, body)
	}
	if status, _, body := doRequest(t, http.MethodGet, base+emptyAccount+"/matchers/groups", testViewerToken, ""); status != http.StatusOK ||
		!strings.Contains(body, `"groups":[]`) {
		t.Fatalf("empty engine groups = %d %s", status, body)
	}
	if status, _, body := doRequest(t, http.MethodPost, base+"/api/v1/accounts/default/onebot/99999/engine/matchers/global/enable", testOperatorToken, ""); status != http.StatusNotFound ||
		!strings.Contains(body, "not_found") {
		t.Fatalf("unknown account mutation = %d %s", status, body)
	}

	// 模拟账号 runtime 停止/重启：移除账号后返回 404，重新挂载全新 Engine 后状态恢复默认。
	fixture.fake.mu.Lock()
	delete(fixture.fake.accounts, "default/onebot/10001")
	fixture.fake.mu.Unlock()
	if status, _, _ := doRequest(t, http.MethodGet, base+accountA+"/matchers", testViewerToken, ""); status != http.StatusNotFound {
		t.Fatalf("stopped account matchers = %d, want 404", status)
	}
	restarted := engine.New()
	restarted.OnCommand(event.KindGroupMessage, "ping").ID("plugin-a/ping").Group("plugin-a").Handle(func(*engine.Context) error { return nil })
	fixture.fake.mu.Lock()
	fixture.fake.accounts["default/onebot/10001"] = restarted
	fixture.fake.mu.Unlock()
	status, _, body = doRequest(t, http.MethodGet, base+accountA+"/matchers", testViewerToken, "")
	if status != http.StatusOK {
		t.Fatalf("restarted account matchers = %d %s", status, body)
	}
	var restartedStats EngineMatchersResponse
	if err := jsonx.Unmarshal([]byte(body), &restartedStats); err != nil {
		t.Fatalf("decode restarted matchers: %v", err)
	}
	if restartedStats.Stats.GlobalBlock || restartedStats.Stats.DisabledGroups != 0 || restartedStats.Stats.Active != 1 {
		t.Fatalf("restarted engine stats = %+v, want default state", restartedStats.Stats)
	}

	// 审计记录存在且成功/拒绝可区分。
	var foundGroupDisable, foundGlobalEnable, foundDenied bool
	for _, audit := range fixture.auditSnapshot() {
		switch {
		case audit.Action == "engine.group.disable" && audit.Result == AuditResultSuccess && audit.RequestID == "req-engine-713":
			foundGroupDisable = true
		case audit.Action == "engine.global.enable" && audit.Result == AuditResultSuccess:
			foundGlobalEnable = true
		case audit.Action == "http.post" && audit.Result == AuditResultDenied:
			foundDenied = true
		}
	}
	if !foundGroupDisable || !foundGlobalEnable || !foundDenied {
		t.Fatalf("audit evidence missing: groupDisable=%v globalEnable=%v denied=%v logs=%+v",
			foundGroupDisable, foundGlobalEnable, foundDenied, fixture.auditSnapshot())
	}
}

func TestEngineControlEndpointsNotEnabled713(t *testing.T) {
	_, base := startServer(t, writeTestConfig())
	if status, _, _ := doRequest(t, http.MethodGet, base+"/api/v1/accounts/default/onebot/10001/engine/commands", "", ""); status != http.StatusNotFound {
		t.Fatalf("unconfigured engine GET = %d, want 404", status)
	}
	if status, _, _ := doRequest(t, http.MethodPost, base+"/api/v1/accounts/default/onebot/10001/engine/matchers/global/enable", "", ""); status != http.StatusNotFound {
		t.Fatalf("unconfigured engine POST = %d, want 404", status)
	}
}

func TestEngineControlContextCancellation713(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	fake := &fakeEngineAccounts713{accounts: map[string]*engine.Engine{"default/onebot/10001": engine.New()}}
	account := identity.AccountRef{Tenant: "default", Platform: "onebot", Account: "10001"}
	if _, err := fake.EngineCommands(ctx, account); err == nil || !strings.Contains(err.Error(), context.Canceled.Error()) {
		t.Fatalf("EngineCommands canceled = %v", err)
	}
	if err := fake.SetEngineGlobalBlock(ctx, account, true); err == nil || !strings.Contains(err.Error(), context.Canceled.Error()) {
		t.Fatalf("SetEngineGlobalBlock canceled = %v", err)
	}
}
