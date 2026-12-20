package main

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/control"
	"github.com/KomeiDiSanXian/remilia/v2/egress"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/runtime"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
)

type topPagedRecorder580 struct {
	mu      sync.Mutex
	queries map[string][]string
}

func newTopPagedRecorder580() *topPagedRecorder580 {
	return &topPagedRecorder580{queries: make(map[string][]string)}
}

func (r *topPagedRecorder580) add(path, rawQuery string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.queries[path] = append(r.queries[path], rawQuery)
}

func (r *topPagedRecorder580) list(path string) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.queries[path]...)
}

func writeTopJSON580(w http.ResponseWriter, value any) {
	raw, err := jsonx.Marshal(value)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"encode"}`))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(raw)
}

func writeTopBaseResource580(w http.ResponseWriter, path string) bool {
	switch path {
	case "/api/v1/accounts":
		writeTopJSON580(w, map[string]any{
			"node": "node-fault", "generated_at": topFixedTime,
			"accounts": []runtime.AccountStatus{},
		})
	case "/api/v1/spool":
		writeTopJSON580(w, control.SpoolResponse{
			Node: "node-fault", SchemaVersion: 1, Resource: "spool", Limit: control.MaxPageLimit,
			Accounts: []control.SpoolItem{},
		})
	case "/api/v1/placement":
		writeTopJSON580(w, control.PlacementResponse{
			Node: "node-fault", SchemaVersion: 1, Resource: "placement", Limit: control.MaxPageLimit,
			Accounts: []runtime.PlacementAccountView{},
		})
	case "/api/v1/egress":
		writeTopJSON580(w, control.EgressResponse{
			Node: "node-fault", SchemaVersion: 1, Resource: "egress", Limit: control.MaxPageLimit,
			Subscriptions: []egress.SubscriptionStats{},
		})
	case "/api/v1/dlq":
		writeTopJSON580(w, control.DLQResponse{
			Node: "node-fault", SchemaVersion: 1, Resource: "dlq", Limit: control.MaxPageLimit,
			Enabled: true, Records: []control.DLQItem{},
		})
	case "/api/v1/plugins":
		writeTopJSON580(w, control.PluginsResponse{
			Node: "node-fault", SchemaVersion: 1, Resource: "plugins", Limit: control.MaxPageLimit,
			Plugins: []control.PluginListEntry{},
		})
	default:
		return false
	}
	return true
}

func topPageWindow580(r *http.Request, total int) (start, end int, next string, err error) {
	q := r.URL.Query()
	limit := control.DefaultPageLimit
	if raw := q.Get("limit"); raw != "" {
		n, parseErr := strconv.Atoi(raw)
		if parseErr != nil || n <= 0 || n > control.MaxPageLimit {
			return 0, 0, "", fmt.Errorf("invalid limit %q", raw)
		}
		limit = n
	}
	if raw := q.Get("cursor"); raw != "" {
		n, parseErr := strconv.Atoi(raw)
		if parseErr != nil || n < 0 {
			return 0, 0, "", fmt.Errorf("invalid cursor %q", raw)
		}
		start = n
	}
	if start > total {
		return 0, 0, "", fmt.Errorf("cursor out of range")
	}
	end = min(start+limit, total)
	if end < total {
		next = strconv.Itoa(end)
	}
	return start, end, next, nil
}

func topTestAccount580(i int) identity.AccountRef {
	return identity.AccountRef{Tenant: "t", Platform: "p", Account: fmt.Sprintf("a%03d", i)}
}

// TestTopAggregatesPaginatedEndpointsBeyondPageLimit580 覆盖 #580：5 个分页端点均
// 超过 200 条时，top 必须跟随 next_cursor 并聚合全部条目、计数与跨页引用，且输出确定。
func TestTopAggregatesPaginatedEndpointsBeyondPageLimit580(t *testing.T) {
	const total = 250
	rec := newTopPagedRecorder580()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method", http.StatusMethodNotAllowed)
			return
		}
		rec.add(r.URL.Path, r.URL.RawQuery)
		if r.Header.Get("Authorization") != "Bearer viewer-token" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if r.URL.Path == "/api/v1/accounts" {
			statuses := make([]runtime.AccountStatus, 0, total)
			for i := range total {
				statuses = append(statuses, runtime.AccountStatus{
					Account: topTestAccount580(i),
					Owned:   i%2 == 0,
					Ready:   i%2 == 0,
					Epoch:   uint64(i + 1),
				})
			}
			writeTopJSON580(w, map[string]any{
				"node": "node-paged", "generated_at": topFixedTime, "accounts": statuses,
			})
			return
		}
		start, end, next, err := topPageWindow580(r, total)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			writeTopJSON580(w, map[string]string{"error": err.Error(), "code": "invalid_cursor"})
			return
		}
		switch r.URL.Path {
		case "/api/v1/spool":
			items := make([]control.SpoolItem, 0, end-start)
			for i := start; i < end; i++ {
				acct := topTestAccount580(i)
				items = append(items, control.SpoolItem{
					Account: acct, Owned: true, Ready: true, Epoch: uint64(i + 1),
					Spool: spool.Stats{Pending: 1}, OutboxPending: 1,
					QueueAgeSeconds: 0.5, QueueWaitAvgSeconds: 0.25,
					Drain:  runtime.DrainStatus{Phase: runtime.DrainPhaseRunning, OutboxPending: 1},
					Health: runtime.Health{Ready: true},
					QoS:    runtime.QoSStatus{QueueAgeSeconds: 0.5},
				})
			}
			writeTopJSON580(w, control.SpoolResponse{
				Node: "node-paged", SchemaVersion: 1, Resource: "spool", GeneratedAt: topFixedTime, Limit: control.MaxPageLimit, Count: len(items), NextCursor: next,
				Accounts: items,
			})
		case "/api/v1/placement":
			items := make([]runtime.PlacementAccountView, 0, end-start)
			for i := start; i < end; i++ {
				items = append(items, runtime.PlacementAccountView{
					Account: topTestAccount580(i),
					Owned:   i%2 == 0,
					Allowed: i%2 == 0,
					Reason:  fmt.Sprintf("reason-%03d", i),
				})
			}
			writeTopJSON580(w, control.PlacementResponse{
				Node: "node-paged", SchemaVersion: 1, Resource: "placement", GeneratedAt: topFixedTime, Limit: control.MaxPageLimit, Count: len(items), NextCursor: next,
				Watch: runtime.PlacementWatchStatus{
					Enabled: true, Running: true, Hysteresis: 2, Evaluations: 5, Moves: 1,
				},
				Accounts: items,
			})
		case "/api/v1/egress":
			items := make([]egress.SubscriptionStats, 0, end-start)
			for i := start; i < end; i++ {
				items = append(items, egress.SubscriptionStats{
					Name: fmt.Sprintf("sub-%03d", i), Delivered: 2, QueueDepth: 1, DLQ: 1,
				})
			}
			writeTopJSON580(w, control.EgressResponse{
				Node: "node-paged", SchemaVersion: 1, Resource: "egress", GeneratedAt: topFixedTime, Limit: control.MaxPageLimit, Count: len(items), NextCursor: next,
				Enabled: true, Subscriptions: items,
			})
		case "/api/v1/dlq":
			// 第二页故意重叠上一条记录，验证跨页去重后总数仍为 250。
			items := make([]control.DLQItem, 0, end-start+1)
			if start > 0 {
				i := start - 1
				items = append(items, control.DLQItem{
					Subscription: "audit", DeliveryID: fmt.Sprintf("d-%03d", i), Kind: "group_message",
					Attempts: 1, Reason: "boom", Time: topFixedTime.Add(time.Duration(i) * time.Second),
				})
			}
			for i := start; i < end; i++ {
				items = append(items, control.DLQItem{
					Subscription: "audit", DeliveryID: fmt.Sprintf("d-%03d", i), Kind: "group_message",
					Attempts: 1, Reason: "boom", Time: topFixedTime.Add(time.Duration(i) * time.Second),
				})
			}
			writeTopJSON580(w, control.DLQResponse{
				Node: "node-paged", SchemaVersion: 1, Resource: "dlq", GeneratedAt: topFixedTime, Limit: control.MaxPageLimit, Count: len(items), NextCursor: next,
				Enabled: true, Records: items,
			})
		case "/api/v1/plugins":
			// 第二页同样包含重叠条目，确保计数不受重复条目影响。
			strongStates := []string{"healthy", "degraded", "unhealthy", "unknown"}
			entry := func(i int) control.PluginListEntry {
				return control.PluginListEntry{
					Plugin: fmt.Sprintf("plugin-%03d", i), Scope: "account", Account: "a",
					State: strongStates[i%len(strongStates)],
				}
			}
			items := make([]control.PluginListEntry, 0, end-start+1)
			if start > 0 {
				items = append(items, entry(start-1))
			}
			for i := start; i < end; i++ {
				items = append(items, entry(i))
			}
			writeTopJSON580(w, control.PluginsResponse{
				Node: "node-paged", SchemaVersion: 1, Resource: "plugins", GeneratedAt: topFixedTime, Limit: control.MaxPageLimit, Count: len(items), NextCursor: next,
				Plugins: items,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	host := strings.TrimPrefix(srv.URL, "http://")
	run := func() (int, string, string) {
		var stdout, stderr bytes.Buffer
		code := runTopWithContext(context.Background(), []string{
			"--admin", host, "--token", "viewer-token", "--json",
		}, &stdout, &stderr)
		return code, stdout.String(), stderr.String()
	}
	code, out, errOut := run()
	if code != 0 || errOut != "" {
		t.Fatalf("top --json code=%d stderr=%q", code, errOut)
	}
	var snapshot topSnapshot
	if err := jsonx.Unmarshal([]byte(out), &snapshot); err != nil {
		t.Fatalf("decode snapshot: %v\n%s", err, out)
	}
	for _, path := range []string{
		"/api/v1/spool", "/api/v1/placement", "/api/v1/egress", "/api/v1/dlq", "/api/v1/plugins",
	} {
		queries := rec.list(path)
		if len(queries) != 2 {
			t.Fatalf("%s requests = %d (%v), want 2 pages", path, len(queries), queries)
		}
		if queries[0] != "limit=200" {
			t.Fatalf("%s first query = %q, want limit=200", path, queries[0])
		}
		if !strings.Contains(queries[1], "limit=200") || !strings.Contains(queries[1], "cursor=200") {
			t.Fatalf("%s second query = %q, want limit=200&cursor=200", path, queries[1])
		}
	}
	if len(snapshot.Unavailable) != 0 || len(snapshot.Truncated) != 0 || len(snapshot.Errors) != 0 {
		t.Fatalf("complete dataset reported problems: unavailable=%v truncated=%v errors=%+v",
			snapshot.Unavailable, snapshot.Truncated, snapshot.Errors)
	}
	if snapshot.Totals.Accounts != total || snapshot.Totals.Owned != total/2 || snapshot.Totals.Ready != total/2 {
		t.Fatalf("account totals = %+v", snapshot.Totals)
	}
	if snapshot.Totals.SpoolPending != total || snapshot.Totals.OutboxPending != total ||
		snapshot.Totals.HandlerErrors != 0 || snapshot.Totals.SourceErrors != 0 {
		t.Fatalf("queue totals = %+v", snapshot.Totals)
	}
	if len(snapshot.Accounts) != total || snapshot.Accounts[0].Account.Key() != "t/p/a000" ||
		snapshot.Accounts[total-1].Account.Key() != "t/p/a249" {
		t.Fatalf("accounts not complete/sorted: len=%d first=%v last=%v",
			len(snapshot.Accounts), snapshot.Accounts[0].Account, snapshot.Accounts[len(snapshot.Accounts)-1].Account)
	}
	last := snapshot.Accounts[total-1]
	if last.SpoolPending != 1 || last.OutboxPending != 1 || last.PlacementAllowed ||
		last.PlacementReason != "reason-249" {
		t.Fatalf("page-2 spool/placement not merged into last account: %+v", last)
	}
	if !snapshot.Placement.Enabled || !snapshot.Placement.Running || snapshot.Placement.Evaluations != 5 {
		t.Fatalf("placement watch = %+v", snapshot.Placement)
	}
	if len(snapshot.Egress) != total || snapshot.Egress[0].Name != "sub-000" ||
		snapshot.Egress[total-1].Name != "sub-249" ||
		snapshot.Totals.EgressQueueDepth != total || snapshot.Totals.EgressDLQ != total {
		t.Fatalf("egress incomplete: len=%d first=%+v last=%+v totals=%+v",
			len(snapshot.Egress), snapshot.Egress[0], snapshot.Egress[len(snapshot.Egress)-1], snapshot.Totals)
	}
	if len(snapshot.DLQ.Records) != total || snapshot.Totals.DLQRecords != total ||
		snapshot.DLQ.Records[0].DeliveryID != "d-000" ||
		snapshot.DLQ.Records[total-1].DeliveryID != "d-249" {
		t.Fatalf("dlq incomplete/duplicated: len=%d totals=%+v", len(snapshot.DLQ.Records), snapshot.Totals)
	}
	wantPlugins := topPlugins{Total: total, Healthy: 63, Degraded: 63, Unhealthy: 62, Unknown: 62}
	if snapshot.Plugins != wantPlugins {
		t.Fatalf("plugins = %+v, want %+v", snapshot.Plugins, wantPlugins)
	}
	code2, out2, errOut2 := run()
	if code2 != 0 || errOut2 != "" || out != out2 {
		t.Fatalf("top --json not deterministic: code2=%d stderr=%q", code2, errOut2)
	}
}

// TestTopPaginationFailureLoopCapAndCancel580 覆盖游标循环、页中 500、畸形游标、
// 安全上限与上下文取消：都返回明确 truncated/unavailable 与原因，不静默部分成功。
func TestTopPaginationFailureLoopCapAndCancel580(t *testing.T) {
	adminTarget := func(t *testing.T, targetPath string, handler func(w http.ResponseWriter, r *http.Request)) (string, *topPagedRecorder580) {
		t.Helper()
		rec := newTopPagedRecorder580()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rec.add(r.URL.Path, r.URL.RawQuery)
			if r.Method != http.MethodGet || r.Header.Get("Authorization") != "Bearer viewer-token" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			if r.URL.Path != targetPath {
				if writeTopBaseResource580(w, r.URL.Path) {
					return
				}
				http.NotFound(w, r)
				return
			}
			handler(w, r)
		}))
		t.Cleanup(srv.Close)
		return strings.TrimPrefix(srv.URL, "http://"), rec
	}
	runJSON := func(t *testing.T, ctx context.Context, host string) topSnapshot {
		t.Helper()
		var stdout, stderr bytes.Buffer
		code := runTopWithContext(ctx, []string{"--admin", host, "--token", "viewer-token", "--json"}, &stdout, &stderr)
		if code != 0 || stderr.Len() != 0 {
			t.Fatalf("top code=%d stderr=%q", code, stderr.String())
		}
		var snap topSnapshot
		if err := jsonx.Unmarshal(stdout.Bytes(), &snap); err != nil {
			t.Fatalf("decode snapshot: %v\n%s", err, stdout.String())
		}
		return snap
	}
	assertProblem := func(t *testing.T, snap topSnapshot, resource, status, reasonPart string) {
		t.Helper()
		if status == "truncated" && !slices.Contains(snap.Truncated, resource) {
			t.Fatalf("truncated = %v, want %s", snap.Truncated, resource)
		}
		if !slices.Contains(snap.Unavailable, resource) {
			t.Fatalf("unavailable = %v, want %s", snap.Unavailable, resource)
		}
		for _, problem := range snap.Errors {
			if problem.Resource == resource && problem.Status == status && strings.Contains(problem.Reason, reasonPart) {
				return
			}
		}
		t.Fatalf("errors = %+v, want %s/%s containing %q", snap.Errors, resource, status, reasonPart)
	}

	t.Run("cursor loop", func(t *testing.T) {
		host, rec := adminTarget(t, "/api/v1/plugins", func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/api/v1/plugins" {
				http.NotFound(w, r)
				return
			}
			page := 1
			if r.URL.Query().Get("cursor") != "" {
				page = 2
			}
			writeTopJSON580(w, control.PluginsResponse{
				Node: "node-fault", SchemaVersion: 1, Resource: "plugins", Limit: control.MaxPageLimit,
				Count: 1, NextCursor: "loop-cursor",
				Plugins: []control.PluginListEntry{{Plugin: fmt.Sprintf("p-%d", page), State: "healthy"}},
			})
		})
		snap := runJSON(t, context.Background(), host)
		assertProblem(t, snap, "plugins", "truncated", "cursor loop")
		if snap.Plugins.Total != 2 {
			t.Fatalf("partial plugin total = %d, want 2 before loop detected", snap.Plugins.Total)
		}
		if got := len(rec.list("/api/v1/plugins")); got != 2 {
			t.Fatalf("plugins requests = %d, want 2 (no third loop request)", got)
		}
		text := renderTopSnapshot(snap, 120)
		for _, want := range []string{"TRUNCATED plugins", "UNAVAILABLE plugins", "COLLECTION_ERROR plugins truncated: plugins: cursor loop"} {
			if !strings.Contains(text, want) {
				t.Fatalf("rendered text missing %q:\n%s", want, text)
			}
		}
	})

	t.Run("malformed cursor from server", func(t *testing.T) {
		host, rec := adminTarget(t, "/api/v1/egress", func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/api/v1/egress" {
				http.NotFound(w, r)
				return
			}
			if r.URL.Query().Get("cursor") == "" {
				writeTopJSON580(w, control.EgressResponse{
					Node: "node-fault", SchemaVersion: 1, Resource: "egress", Limit: control.MaxPageLimit,
					Count: 1, NextCursor: "malformed-cursor",
					Subscriptions: []egress.SubscriptionStats{{Name: "audit", QueueDepth: 1}},
				})
				return
			}
			w.WriteHeader(http.StatusBadRequest)
			writeTopJSON580(w, map[string]string{"error": "invalid cursor: malformed", "code": "invalid_cursor"})
		})
		snap := runJSON(t, context.Background(), host)
		assertProblem(t, snap, "egress", "truncated", "invalid cursor")
		if len(snap.Egress) != 1 || snap.Egress[0].Name != "audit" || snap.Totals.EgressQueueDepth != 1 {
			t.Fatalf("partial egress = %+v totals=%+v", snap.Egress, snap.Totals)
		}
		if got := len(rec.list("/api/v1/egress")); got != 2 {
			t.Fatalf("egress requests = %d, want 2", got)
		}
	})

	t.Run("mid-pagination failure then recovery", func(t *testing.T) {
		var failed atomic.Bool
		host, rec := adminTarget(t, "/api/v1/dlq", func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/api/v1/dlq" {
				http.NotFound(w, r)
				return
			}
			start, end, next, err := topPageWindow580(r, 250)
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if start >= 200 && !failed.Swap(true) {
				w.WriteHeader(http.StatusInternalServerError)
				writeTopJSON580(w, map[string]string{"error": "db unavailable", "code": "internal"})
				return
			}
			records := make([]control.DLQItem, 0, end-start)
			for i := start; i < end; i++ {
				records = append(records, control.DLQItem{
					Subscription: "audit", DeliveryID: fmt.Sprintf("d-%03d", i), Time: topFixedTime,
				})
			}
			writeTopJSON580(w, control.DLQResponse{
				Node: "node-fault", SchemaVersion: 1, Resource: "dlq", Limit: control.MaxPageLimit,
				Count: len(records), NextCursor: next,
				Enabled: true, Records: records,
			})
		})
		first := runJSON(t, context.Background(), host)
		assertProblem(t, first, "dlq", "truncated", "db unavailable")
		if len(first.DLQ.Records) != 200 || first.Totals.DLQRecords != 200 {
			t.Fatalf("first snapshot partial dlq = %d/%d, want 200", len(first.DLQ.Records), first.Totals.DLQRecords)
		}
		second := runJSON(t, context.Background(), host)
		if len(second.Unavailable) != 0 || len(second.Truncated) != 0 || len(second.Errors) != 0 {
			t.Fatalf("recovered snapshot still reports problems: %+v %+v %+v",
				second.Unavailable, second.Truncated, second.Errors)
		}
		if len(second.DLQ.Records) != 250 || second.Totals.DLQRecords != 250 {
			t.Fatalf("recovered dlq = %d/%d, want 250", len(second.DLQ.Records), second.Totals.DLQRecords)
		}
		if got := len(rec.list("/api/v1/dlq")); got != 4 {
			t.Fatalf("dlq requests = %d, want 4 across failed/retry snapshots", got)
		}
	})

	t.Run("safety cap", func(t *testing.T) {
		host, rec := adminTarget(t, "/api/v1/plugins", func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/api/v1/plugins" {
				http.NotFound(w, r)
				return
			}
			n := 0
			if raw := r.URL.Query().Get("cursor"); raw != "" {
				parsed, err := strconv.Atoi(strings.TrimPrefix(raw, "page-"))
				if err != nil {
					http.Error(w, "bad cursor", http.StatusBadRequest)
					return
				}
				n = parsed
			}
			writeTopJSON580(w, control.PluginsResponse{
				Node: "node-fault", SchemaVersion: 1, Resource: "plugins", Limit: control.MaxPageLimit,
				Count: 1, NextCursor: fmt.Sprintf("page-%d", n+1),
				Plugins: []control.PluginListEntry{{Plugin: fmt.Sprintf("p-%03d", n), State: "healthy"}},
			})
		})
		snap := runJSON(t, context.Background(), host)
		assertProblem(t, snap, "plugins", "truncated", "pagination safety cap")
		if snap.Plugins.Total != topMaxPaginationPages {
			t.Fatalf("cap partial plugins = %d, want %d", snap.Plugins.Total, topMaxPaginationPages)
		}
		if got := len(rec.list("/api/v1/plugins")); got != topMaxPaginationPages {
			t.Fatalf("cap requests = %d, want %d", got, topMaxPaginationPages)
		}
	})

	t.Run("context canceled mid-pagination", func(t *testing.T) {
		page2Started := make(chan struct{})
		var once sync.Once
		host, _ := adminTarget(t, "/api/v1/plugins", func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/api/v1/plugins" {
				http.NotFound(w, r)
				return
			}
			if r.URL.Query().Get("cursor") == "" {
				writeTopJSON580(w, control.PluginsResponse{
					Node: "node-fault", SchemaVersion: 1, Resource: "plugins", Limit: control.MaxPageLimit,
					Count: 1, NextCursor: "page-2",
					Plugins: []control.PluginListEntry{{Plugin: "p-1", State: "healthy"}},
				})
				return
			}
			once.Do(func() { close(page2Started) })
			<-r.Context().Done()
		})
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		type result struct {
			code   int
			stdout string
			stderr string
		}
		done := make(chan result, 1)
		go func() {
			var stdout, stderr bytes.Buffer
			code := runTopWithContext(ctx, []string{"--admin", host, "--token", "viewer-token", "--json"}, &stdout, &stderr)
			done <- result{code: code, stdout: stdout.String(), stderr: stderr.String()}
		}()
		select {
		case <-page2Started:
			cancel()
		case res := <-done:
			t.Fatalf("top completed without requesting page 2: code=%d stderr=%q stdout=%s", res.code, res.stderr, res.stdout)
		}
		res := <-done
		if res.code != 0 || res.stderr != "" {
			t.Fatalf("canceled top code=%d stderr=%q", res.code, res.stderr)
		}
		var snap topSnapshot
		if err := jsonx.Unmarshal([]byte(res.stdout), &snap); err != nil {
			t.Fatalf("decode canceled snapshot: %v (%s)", err, res.stdout)
		}
		assertProblem(t, snap, "plugins", "truncated", "context canceled")
		if snap.Plugins.Total != 1 {
			t.Fatalf("canceled snapshot partial plugins = %d, want 1", snap.Plugins.Total)
		}
	})
}

// TestTopAggregatesRealControlServerPagination580 集成验证真实 control 只读服务返回
// 超过 200 条分页数据时，top --json 聚合完整 totals/条目且无截断标记。
func TestTopAggregatesRealControlServerPagination580(t *testing.T) {
	const total = 230
	accounts := make([]runtime.AccountStatus, 0, total)
	for i := range total {
		accounts = append(accounts, runtime.AccountStatus{
			Account: topTestAccount580(i), Owned: true, Ready: true, Epoch: uint64(i + 1),
			Spool: spool.Stats{Pending: 2},
			Drain: runtime.DrainStatus{Phase: runtime.DrainPhaseRunning, OutboxPending: 1},
			Placement: runtime.PlacementStatus{
				Allowed: i%2 == 0, Reason: fmt.Sprintf("placement-%03d", i),
			},
		})
	}
	server, err := control.New(control.Config{
		Node: "node-real-paged", Addr: "127.0.0.1:0",
		Tokens:   []control.TokenRule{{Name: "viewer", Token: "viewer-token", Role: control.RoleViewer}},
		Now:      func() time.Time { return topFixedTime },
		Accounts: func() []runtime.AccountStatus { return accounts },
		Secrets:  nil,
		DLQList: func(context.Context, string) ([]egress.DLQRecord, error) {
			records := make([]egress.DLQRecord, 0, total)
			for i := range total {
				records = append(records, egress.DLQRecord{
					Time: topFixedTime, Subscription: "audit",
					DeliveryID: fmt.Sprintf("d-%03d", i), Kind: "group_message",
					Attempts: 1, Reason: "boom",
				})
			}
			return records, nil
		},
		EgressStats: func() []egress.SubscriptionStats {
			stats := make([]egress.SubscriptionStats, 0, total)
			for i := range total {
				stats = append(stats, egress.SubscriptionStats{
					Name: fmt.Sprintf("sub-%03d", i), QueueDepth: 1, DLQ: 1,
				})
			}
			return stats
		},
		PluginInventory: func() []control.PluginInventoryEntry {
			entries := make([]control.PluginInventoryEntry, 0, total)
			for i := range total {
				entries = append(entries, control.PluginInventoryEntry{
					Plugin: fmt.Sprintf("plugin-%03d", i), Scope: "account", Account: "a",
					Version: "1.0.0", Enabled: true, Loaded: true,
				})
			}
			return entries
		},
	})
	if err != nil {
		t.Fatalf("control.New: %v", err)
	}
	if err := server.Start(); err != nil {
		t.Fatalf("control.Start: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = server.Stop(ctx)
	})
	var stdout, stderr bytes.Buffer
	code := runTopWithContext(context.Background(), []string{
		"--admin", server.Addr(), "--token", "viewer-token", "--json",
	}, &stdout, &stderr)
	if code != 0 || stderr.Len() != 0 {
		t.Fatalf("top real control code=%d stderr=%q", code, stderr.String())
	}
	var snap topSnapshot
	if err := jsonx.Unmarshal(stdout.Bytes(), &snap); err != nil {
		t.Fatalf("decode real snapshot: %v\n%s", err, stdout.String())
	}
	if len(snap.Unavailable) != 0 || len(snap.Truncated) != 0 || len(snap.Errors) != 0 {
		t.Fatalf("real control snapshot reported problems: %v %v %+v",
			snap.Unavailable, snap.Truncated, snap.Errors)
	}
	if snap.Totals.Accounts != total || snap.Totals.Owned != total || snap.Totals.Ready != total ||
		snap.Totals.SpoolPending != total*2 || snap.Totals.OutboxPending != total ||
		snap.Totals.DLQRecords != total || snap.Totals.EgressQueueDepth != total ||
		snap.Totals.EgressDLQ != total || snap.Plugins.Total != total || snap.Plugins.Unknown != total {
		t.Fatalf("real control totals = %+v plugins=%+v", snap.Totals, snap.Plugins)
	}
	last := snap.Accounts[total-1]
	if last.Account.Key() != "t/p/a229" || last.PlacementAllowed ||
		last.PlacementReason != "placement-229" || last.SpoolPending != 2 {
		t.Fatalf("real control last account = %+v", last)
	}
}

// TestTopPaginationBoundaryExactlyLimit580 覆盖恰好 limit 条单页与 limit+1 条两页边界。
func TestTopPaginationBoundaryExactlyLimit580(t *testing.T) {
	for _, count := range []int{200, 201} {
		t.Run(fmt.Sprintf("count_%d", count), func(t *testing.T) {
			rec := newTopPagedRecorder580()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				rec.add(r.URL.Path, r.URL.RawQuery)
				if r.Method != http.MethodGet || r.Header.Get("Authorization") != "Bearer viewer-token" {
					http.Error(w, "unauthorized", http.StatusUnauthorized)
					return
				}
				if r.URL.Path != "/api/v1/plugins" {
					if writeTopBaseResource580(w, r.URL.Path) {
						return
					}
					http.NotFound(w, r)
					return
				}
				start, end, next, err := topPageWindow580(r, count)
				if err != nil {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				items := make([]control.PluginListEntry, 0, end-start)
				for i := start; i < end; i++ {
					items = append(items, control.PluginListEntry{
						Plugin: fmt.Sprintf("p-%03d", i), Scope: "account", Account: "a", State: "healthy",
					})
				}
				writeTopJSON580(w, control.PluginsResponse{
					Node: "node-boundary", SchemaVersion: 1, Resource: "plugins", Limit: control.MaxPageLimit,
					Count: len(items), NextCursor: next,
					Plugins: items,
				})
			}))
			t.Cleanup(srv.Close)
			snap, err := fetchTopSnapshot(context.Background(), srv.Client(), srv.URL, "viewer-token")
			if err != nil {
				t.Fatalf("fetchTopSnapshot: %v", err)
			}
			if snap.Plugins.Total != count || snap.Plugins.Healthy != count {
				t.Fatalf("plugins = %+v, want total/healthy %d", snap.Plugins, count)
			}
			if len(snap.Unavailable) != 0 || len(snap.Truncated) != 0 || len(snap.Errors) != 0 {
				t.Fatalf("unexpected problems: %+v %+v %+v", snap.Unavailable, snap.Truncated, snap.Errors)
			}
			wantRequests := 1
			if count > control.MaxPageLimit {
				wantRequests = 2
			}
			if got := len(rec.list("/api/v1/plugins")); got != wantRequests {
				t.Fatalf("plugins requests = %d, want %d", got, wantRequests)
			}
		})
	}
}
