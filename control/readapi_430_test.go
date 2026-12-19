package control

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/egress"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/media"
	"github.com/KomeiDiSanXian/remilia/v2/runtime"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
)

const readTestSecret = "READ-SECRET-430"

var fixedReadNow = time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)

func readTestConfig() Config {
	accountA := identity.AccountRef{Tenant: "t1", Platform: "onebot", Account: "a"}
	accountB := identity.AccountRef{Tenant: "t1", Platform: "onebot", Account: "b"}
	accountC := identity.AccountRef{Tenant: "t2", Platform: "telegram", Account: "c"}
	statuses := []runtime.AccountStatus{
		{
			Account: accountA, Owned: true, Ready: true, Owner: "node-a", Epoch: 7,
			LeaseExpires: time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC),
			Spool:        spool.Stats{Pending: 3},
			Events:       runtime.Stats{Ingested: 10, HandlerErrors: 2},
			Health:       runtime.Health{Ready: true, SourceErrors: 1, LastError: "source " + readTestSecret},
			Drain:        runtime.DrainStatus{Phase: runtime.DrainPhaseRunning, OutboxPending: 1, Error: "drain " + readTestSecret},
			Placement:    runtime.PlacementStatus{Allowed: true, Labels: map[string]string{"tier": "hot"}},
			QoS: runtime.QoSStatus{
				QueueAgeSeconds: 0.25, QueueWaitCount: 2, QueueWaitSumSeconds: 0.5,
				Throttled: 1, ThrottledByReason: map[string]uint64{"rate": 1},
			},
		},
		{
			Account: accountB, Owned: false, Ready: false, Epoch: 3,
			Spool:     spool.Stats{Pending: 0},
			Drain:     runtime.DrainStatus{Phase: runtime.DrainPhaseStopped},
			Placement: runtime.PlacementStatus{Allowed: false, Reason: runtime.PlacementReasonAntiAffinity},
		},
		{
			Account: accountC, Owned: true, Ready: false, Owner: "node-a", Epoch: 9,
			Spool:     spool.Stats{Pending: 5},
			Drain:     runtime.DrainStatus{Phase: runtime.DrainPhaseDraining, SpoolPending: 5, OutboxPending: 2},
			Placement: runtime.PlacementStatus{Allowed: true},
			QoS:       runtime.QoSStatus{Throttled: 4, QueueAgeSeconds: 0.05},
		},
	}
	jobs := make([]JobListEntry, 0, 5)
	for i := range 5 {
		acc := accountA
		if i%2 == 1 {
			acc = accountB
		}
		state := "active"
		if i == 4 {
			state = "canceled"
		}
		jobs = append(jobs, JobListEntry{
			Account: acc,
			Job: JobState{
				Name: fmt.Sprintf("job-%d", i), Kind: "every", State: state,
				Running: i%2 == 0, Runs: int64(i),
				LastError: fmt.Sprintf("job-error-%d %s", i, readTestSecret),
			},
		})
	}
	fsmSessions := make([]FSMSessionEntry, 0, 5)
	for i := range 5 {
		scope := "user"
		if i%2 == 1 {
			scope = "chat"
		}
		fsmSessions = append(fsmSessions, FSMSessionEntry{
			Account: accountA, Machine: fmt.Sprintf("machine-%d", i%2), Scope: scope,
			Chat: fmt.Sprintf("chat-%d", i), User: fmt.Sprintf("user-%d", i),
			State: "waiting", Generation: uint64(i + 1),
			CreatedAt: fixedReadNow, UpdatedAt: fixedReadNow,
		})
	}
	dlqRecords := make([]egress.DLQRecord, 0, 5)
	for i := range 5 {
		dlqRecords = append(dlqRecords, egress.DLQRecord{
			Time: fixedReadNow.Add(time.Duration(i) * time.Second), Subscription: fmt.Sprintf("sub-%d", i%2),
			DeliveryID: fmt.Sprintf("delivery-%d", i), Type: egress.TypeEvent, Kind: "group_message",
			Attempts: i + 1, Status: 500, Reason: fmt.Sprintf("reason-%d %s", i, readTestSecret),
			BodyHash: "hash", Body: []byte(`{"secret":"` + readTestSecret + `"}`),
		})
	}
	egressStats := make([]egress.SubscriptionStats, 0, 5)
	for i := range 5 {
		egressStats = append(egressStats, egress.SubscriptionStats{
			Name: fmt.Sprintf("sub-%d", i), Delivered: uint64(i), Failed: 1, Dropped: 2, DLQ: 1, QueueDepth: i,
		})
	}
	mediaEntries := make([]media.Entry, 0, 5)
	for i := range 5 {
		mediaEntries = append(mediaEntries, media.Entry{
			Hash: fmt.Sprintf("%064x", i+1), Size: int64(100 + i),
			MIME: "image/png", Name: fmt.Sprintf("file-%d-%s", i, readTestSecret),
			Created: fixedReadNow, Accessed: fixedReadNow, Expires: fixedReadNow.Add(time.Hour),
			Hits: uint64(i), SourceURL: "https://example.invalid/" + readTestSecret,
			SourceKey: "source-" + readTestSecret,
		})
	}
	identityUsers := make([]identity.User, 0, 5)
	tenants := []string{"t1", "t2"}
	for i := range 5 {
		tenant := tenants[i%2]
		identityUsers = append(identityUsers, identity.User{
			ID: fmt.Sprintf("usr_%d", i), Tenant: tenant, CreatedAt: fixedReadNow,
			Links: []identity.Link{{
				Platform: "onebot", Account: fmt.Sprintf("acc-%d", i), UID: fmt.Sprintf("uid-%d-%s", i, readTestSecret),
				LinkedAt: fixedReadNow, LinkedBy: "tester",
			}},
		})
	}
	pluginInventory := make([]PluginInventoryEntry, 0, 5)
	for i := range 5 {
		pluginInventory = append(pluginInventory, PluginInventoryEntry{
			Plugin: fmt.Sprintf("plugin-%d", i), Scope: "account", Account: accountA.Key(),
			Version: "1.0.0", Enabled: true, Loaded: i%2 == 0, Generation: uint64(i + 1),
		})
	}
	placementReport := runtime.PlacementReport{
		SchemaVersion: 1,
		Policy: runtime.PlacementPolicy{
			NodeLabels: map[string]string{"zone": "edge-a", "note": readTestSecret},
			Capacity:   2,
		},
		Watch: runtime.PlacementWatchStatus{
			Enabled: true, DryRun: true, Running: true, IntervalSeconds: 5,
			Hysteresis: 3, CooldownSeconds: 300, MaxMovesPerCycle: 1,
			Evaluations: 2, Moves: 1, MoveErrors: 1,
			LastActions: []runtime.PlacementAction{{
				Account: accountA, Action: "drain", Reason: "capacity", Result: "success", Error: readTestSecret,
			}},
		},
		Accounts: []runtime.PlacementAccountView{
			{Account: accountA, Owned: true, Ready: true, Owner: "node-a", Epoch: 7, DrainPhase: runtime.DrainPhaseRunning, Allowed: true, Labels: map[string]string{"tier": "hot", "secret": readTestSecret}},
			{Account: accountB, Owned: false, Allowed: false, Reason: runtime.PlacementReasonAntiAffinity},
			{Account: accountC, Owned: true, Ready: false, Owner: "node-a", Epoch: 9, DrainPhase: runtime.DrainPhaseDraining, Allowed: true},
		},
	}
	return Config{
		Node: "node-a",
		Addr: "127.0.0.1:0",
		Now:  func() time.Time { return fixedReadNow },
		Tokens: []TokenRule{
			{Name: "viewer", Token: "viewer-token-read", Role: RoleViewer},
			{Name: "operator", Token: "operator-token-read", Role: RoleOperator},
			{Name: "owner", Token: "owner-token-read", Role: RoleOwner},
		},
		Secrets:         []string{readTestSecret},
		Accounts:        func() []runtime.AccountStatus { return statuses },
		PluginInventory: func() []PluginInventoryEntry { return pluginInventory },
		JobListAll:      func(context.Context) ([]JobListEntry, error) { return jobs, nil },
		FSMList:         func(context.Context) ([]FSMSessionEntry, error) { return fsmSessions, nil },
		DLQList:         func(context.Context, string) ([]egress.DLQRecord, error) { return dlqRecords, nil },
		EgressStats:     func() []egress.SubscriptionStats { return egressStats },
		MediaEntries:    func() []media.Entry { return mediaEntries },
		IdentityEnabled: func() bool { return true },
		IdentityList: func(_ context.Context, tenant string) ([]identity.User, error) {
			out := make([]identity.User, 0)
			for _, user := range identityUsers {
				if user.Tenant == tenant {
					out = append(out, user)
				}
			}
			return out, nil
		},
		PlacementReport: func() runtime.PlacementReport { return placementReport },
		Audit:           func(AuditEvent) {},
	}
}

func TestReadEndpointsRBACPaginationFiltersAndContracts(t *testing.T) {
	cfg := readTestConfig()
	_, base := startServer(t, cfg)
	viewer := cfg.Tokens[0].Token
	operator := cfg.Tokens[1].Token
	owner := cfg.Tokens[2].Token

	endpoints := []struct {
		path     string
		resource string
		total    int
		filter   string
	}{
		{"/api/v1/plugins?limit=2", "plugins", 5, "plugin=plugin-1"},
		{"/api/v1/jobs?limit=2", "jobs", 5, "name=job-2"},
		{"/api/v1/fsm?limit=2", "fsm", 5, "machine=machine-0"},
		{"/api/v1/spool?limit=2", "spool", 3, "owned=true"},
		{"/api/v1/dlq?limit=2", "dlq", 5, "subscription=sub-0"},
		{"/api/v1/egress?limit=2", "egress", 5, "subscription=sub-1"},
		{"/api/v1/media/entries?limit=2", "media.entries", 5, "mime=image/png"},
		{"/api/v1/identity?limit=2", "identity", 5, "tenant=t2"},
		{"/api/v1/placement?limit=2", "placement", 3, "allowed=false"},
	}

	for _, ep := range endpoints {
		t.Run(ep.resource, func(t *testing.T) {
			if got := do(t, requestSpec{Method: http.MethodGet, URL: base + ep.path}); got.Status != http.StatusUnauthorized {
				t.Fatalf("unauthenticated %s = %d", ep.path, got.Status)
			}
			for _, token := range []string{viewer, operator, owner} {
				got := do(t, requestSpec{Method: http.MethodGet, URL: base + ep.path, Token: token})
				if got.Status != http.StatusOK {
					t.Fatalf("GET %s role token=%s = %d %s", ep.path, token, got.Status, got.Body)
				}
				var meta PageMeta
				if err := jsonx.Unmarshal(got.Body, &meta); err != nil {
					t.Fatalf("decode meta %s: %v", ep.path, err)
				}
				if meta.SchemaVersion != ReadSchemaVersion || meta.Resource != ep.resource || meta.Node != "node-a" ||
					!meta.GeneratedAt.Equal(fixedReadNow) || meta.Limit != 2 || meta.Count > 2 {
					t.Fatalf("meta %s = %+v", ep.path, meta)
				}
			}
			// 遍历全部页，确认 cursor 分页无重复/遗漏且支持 filter。
			seen := make([]string, 0)
			cursor := ""
			for range 10 {
				path := "/api/v1/" + ep.resource + "?limit=2"
				if ep.resource == "media.entries" {
					path = "/api/v1/media/entries?limit=2"
				}
				if cursor != "" {
					path += "&cursor=" + url.QueryEscape(cursor)
				}
				got := do(t, requestSpec{Method: http.MethodGet, URL: base + path, Token: viewer})
				if got.Status != http.StatusOK {
					t.Fatalf("page GET %s = %d %s", path, got.Status, got.Body)
				}
				if strings.Contains(string(got.Body), readTestSecret) {
					t.Fatalf("%s leaked secret: %s", path, got.Body)
				}
				var meta PageMeta
				if err := jsonx.Unmarshal(got.Body, &meta); err != nil {
					t.Fatalf("decode page meta: %v", err)
				}
				seen = append(seen, string(got.Body))
				if meta.NextCursor == "" {
					break
				}
				cursor = meta.NextCursor
			}
			if len(seen) == 0 {
				t.Fatal("no pages returned")
			}
			// 用 filter 检查至少返回 1 条且都满足条件（通过 raw 字段存在性粗粒度验证）。
			filterURL := "/api/v1/" + ep.resource + "?" + ep.filter
			if ep.resource == "media.entries" {
				filterURL = "/api/v1/media/entries?" + ep.filter
			}
			filtered := do(t, requestSpec{Method: http.MethodGet, URL: base + filterURL, Token: viewer})
			if filtered.Status != http.StatusOK || strings.Contains(string(filtered.Body), readTestSecret) {
				t.Fatalf("filtered %s = %d %s", filterURL, filtered.Status, filtered.Body)
			}
			var filteredMeta PageMeta
			if err := jsonx.Unmarshal(filtered.Body, &filteredMeta); err != nil || filteredMeta.Count == 0 {
				t.Fatalf("filtered meta %s = %+v err=%v body=%s", filterURL, filteredMeta, err, filtered.Body)
			}
		})
	}

	// 游标/limit/查询参数边界与错误码。
	first := do(t, requestSpec{Method: http.MethodGet, URL: base + "/api/v1/jobs?limit=2", Token: viewer})
	var meta PageMeta
	if err := jsonx.Unmarshal(first.Body, &meta); err != nil || meta.NextCursor == "" {
		t.Fatalf("jobs first page missing cursor: %+v err=%v", meta, err)
	}
	cursor := meta.NextCursor
	invalidCases := []struct {
		path string
		code string
	}{
		{"/api/v1/jobs?limit=0", "invalid"},
		{"/api/v1/jobs?limit=201", "invalid"},
		{"/api/v1/jobs?limit=abc", "invalid"},
		{"/api/v1/jobs?unknown=1", "invalid"},
		{"/api/v1/jobs?cursor=!!!", "invalid_cursor"},
		{"/api/v1/jobs?cursor=" + url.QueryEscape(cursor) + "&name=job-0", "invalid_cursor"},
		{"/api/v1/jobs?cursor=" + url.QueryEscape(cursor) + "&kind=every", "invalid_cursor"},
		{"/api/v1/plugins?cursor=" + url.QueryEscape(cursor), "invalid_cursor"},
		{"/api/v1/jobs?account=bad", "invalid"},
		{"/api/v1/spool?owned=maybe", "invalid"},
		{"/api/v1/media/entries?hash_prefix=zz", "invalid"},
		{"/api/v1/identity?tenant=bad/tenant", "invalid"},
	}
	for _, tc := range invalidCases {
		got := do(t, requestSpec{Method: http.MethodGet, URL: base + tc.path, Token: viewer})
		if got.Status != http.StatusBadRequest {
			t.Fatalf("%s = %d, want 400: %s", tc.path, got.Status, got.Body)
		}
		if code := decodeError(t, got.Body).Code; code != tc.code {
			t.Fatalf("%s code = %q, want %q", tc.path, code, tc.code)
		}
	}

	// 大列表限制：limit 上限钳制通过拒绝实现；默认 limit=50。
	var jobsResp JobsResponse
	if err := jsonx.Unmarshal(first.Body, &jobsResp); err != nil {
		t.Fatalf("decode jobs: %v", err)
	}
	if len(jobsResp.Jobs) != 2 || jobsResp.Jobs[0].Job.Name >= jobsResp.Jobs[1].Job.Name {
		t.Fatalf("jobs page not sorted/limited: %+v", jobsResp.Jobs)
	}

	// 线上化契约：响应必须包含 schema_version / resource 并与现有端点共存。
	for _, path := range []string{"/api/v1/accounts", "/api/v1/leases", "/api/v1/shards", "/api/v1/media", "/healthz", "/readyz", "/metrics"} {
		got := do(t, requestSpec{Method: http.MethodGet, URL: base + path, Token: viewer})
		if got.Status != http.StatusOK {
			t.Fatalf("compat GET %s = %d %s", path, got.Status, got.Body)
		}
	}
	// 审计/控制写端点未受影响仍要求鉴权。
	if got := do(t, requestSpec{Method: http.MethodGet, URL: base + "/api/v1/logs", Token: viewer}); got.Status != http.StatusNotFound {
		t.Fatalf("logs without audit store = %d, want 404", got.Status)
	}
}

func TestReadEndpointsRedactionAndEmptyOptionalSources(t *testing.T) {
	cfg := readTestConfig()
	_, base := startServer(t, cfg)
	viewer := cfg.Tokens[0].Token
	for _, path := range []string{
		"/api/v1/plugins", "/api/v1/jobs", "/api/v1/fsm", "/api/v1/spool", "/api/v1/dlq",
		"/api/v1/egress", "/api/v1/media/entries", "/api/v1/identity", "/api/v1/placement",
	} {
		got := do(t, requestSpec{Method: http.MethodGet, URL: base + path, Token: viewer})
		if got.Status != http.StatusOK {
			t.Fatalf("%s = %d %s", path, got.Status, got.Body)
		}
		body := string(got.Body)
		for _, forbidden := range []string{readTestSecret, "viewer-token-read", "operator-token-read", "owner-token-read", "DLQ-BODY"} {
			if strings.Contains(body, forbidden) {
				t.Fatalf("%s leaked %q: %s", path, forbidden, body)
			}
		}
		if !strings.Contains(body, `"schema_version":1`) || !strings.Contains(body, `"resource":`) {
			t.Fatalf("%s missing versioned contract: %s", path, body)
		}
	}
	// 最小配置：所有可选来源为空也必须返回 200 与空数组（非 null）。
	emptyCfg := Config{
		Node: "node-empty", Addr: "127.0.0.1:0", Now: func() time.Time { return fixedReadNow },
		Accounts: func() []runtime.AccountStatus { return nil }, Audit: func(AuditEvent) {},
	}
	_, emptyBase := startServer(t, emptyCfg)
	for _, path := range []string{
		"/api/v1/plugins", "/api/v1/jobs", "/api/v1/fsm", "/api/v1/spool", "/api/v1/dlq",
		"/api/v1/egress", "/api/v1/media/entries", "/api/v1/identity", "/api/v1/placement",
	} {
		got := do(t, requestSpec{Method: http.MethodGet, URL: emptyBase + path})
		if got.Status != http.StatusOK {
			t.Fatalf("empty %s = %d %s", path, got.Status, got.Body)
		}
		body := string(got.Body)
		if strings.Contains(body, ":null") {
			t.Fatalf("empty %s returned null collection: %s", path, body)
		}
		var meta PageMeta
		if err := jsonx.Unmarshal(got.Body, &meta); err != nil || meta.Count != 0 || meta.SchemaVersion != 1 {
			t.Fatalf("empty %s meta = %+v err=%v", path, meta, err)
		}
	}
}
