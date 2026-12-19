package control

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/runtime"
)

type ops430State struct {
	mu          sync.Mutex
	resumeCalls int
	drainCalls  int
	rebalCalls  int
	reloadCalls int
	audits      []AuditEvent
	resumeErr   error
	drainErr    error
	rebalErr    error
	reloadErr   error
	rebalDry    []bool
	resumeGate  chan struct{}
	resumeStart chan struct{}
	resumeOnce  sync.Once
}

func (s *ops430State) install(cfg *Config) {
	cfg.Resume = func(_ context.Context, account identity.AccountRef) (runtime.ResumeResult, error) {
		s.mu.Lock()
		s.resumeCalls++
		gate, start := s.resumeGate, s.resumeStart
		err := s.resumeErr
		s.mu.Unlock()
		if start != nil {
			s.resumeOnce.Do(func() { close(start) })
		}
		if gate != nil {
			<-gate
		}
		if err != nil {
			return runtime.ResumeResult{Account: account}, err
		}
		return runtime.ResumeResult{
			Account: account, Phase: runtime.DrainPhaseRunning, Owned: true, Epoch: 8, Allowed: true, Resumed: true,
		}, nil
	}
	cfg.DrainAll = func(_ context.Context) ([]runtime.DrainResult, error) {
		s.mu.Lock()
		s.drainCalls++
		err := s.drainErr
		s.mu.Unlock()
		results := []runtime.DrainResult{{
			Account: identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"},
			Phase:   runtime.DrainPhaseStopped, Epoch: 3, NextEpoch: 4,
		}}
		return results, err
	}
	cfg.PlacementRebalance = func(_ context.Context, dryRun bool) (runtime.PlacementRebalanceResult, error) {
		s.mu.Lock()
		s.rebalCalls++
		s.rebalDry = append(s.rebalDry, dryRun)
		err := s.rebalErr
		s.mu.Unlock()
		return runtime.PlacementRebalanceResult{
			SchemaVersion: 1, DryRun: dryRun, Evaluated: 1,
			Actions: []runtime.PlacementAction{{
				Account: identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"},
				Action:  "drain", Reason: "capacity", Samples: 3, Executed: !dryRun, Result: "planned",
				Error: readTestSecret,
			}},
		}, err
	}
	cfg.PlacementReload = func(_ context.Context) (runtime.PlacementPolicy, error) {
		s.mu.Lock()
		s.reloadCalls++
		err := s.reloadErr
		s.mu.Unlock()
		if err != nil {
			return runtime.PlacementPolicy{}, err
		}
		return runtime.PlacementPolicy{
			Capacity:   2,
			NodeLabels: map[string]string{"zone": "edge-a", "note": readTestSecret},
		}, nil
	}
	cfg.Audit = func(event AuditEvent) {
		s.mu.Lock()
		s.audits = append(s.audits, event)
		s.mu.Unlock()
	}
}

func (s *ops430State) snapshot() (resume, drain, rebal, reload int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.resumeCalls, s.drainCalls, s.rebalCalls, s.reloadCalls
}

func (s *ops430State) auditSnapshot() []AuditEvent {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]AuditEvent(nil), s.audits...)
}

func ops430Server(t *testing.T, state *ops430State) (*Server, string, Config) {
	t.Helper()
	cfg := Config{
		Node: "node-a", Addr: "127.0.0.1:0", Now: func() time.Time { return fixedReadNow },
		Tokens: []TokenRule{
			{Name: "viewer", Token: "viewer-ops-token", Role: RoleViewer},
			{Name: "operator", Token: "operator-ops-token", Role: RoleOperator},
			{Name: "owner", Token: "owner-ops-token", Role: RoleOwner},
		},
		Secrets:  []string{readTestSecret},
		Accounts: func() []runtime.AccountStatus { return nil },
	}
	state.install(&cfg)
	srv, base := startServer(t, cfg)
	return srv, base, cfg
}

func TestResumeDrainAllAndPlacementRBACMatrix(t *testing.T) {
	state := &ops430State{}
	_, base, _ := ops430Server(t, state)
	viewer, operator, owner := "viewer-ops-token", "operator-ops-token", "owner-ops-token"
	mutations := []struct {
		name     string
		path     string
		viewer   int
		operator int
		owner    int
	}{
		{"resume", "/api/v1/accounts/t/p/a/resume", http.StatusForbidden, http.StatusOK, http.StatusOK},
		{"drain-all", "/api/v1/accounts/drain-all", http.StatusForbidden, http.StatusOK, http.StatusOK},
		{"placement rebalance", "/api/v1/placement/rebalance", http.StatusForbidden, http.StatusOK, http.StatusOK},
		{"placement reload", "/api/v1/placement/reload", http.StatusForbidden, http.StatusForbidden, http.StatusOK},
	}
	for _, tt := range mutations {
		t.Run(tt.name, func(t *testing.T) {
			beforeResume, beforeDrain, beforeRebal, beforeReload := state.snapshot()
			if got := do(t, requestSpec{Method: http.MethodPost, URL: base + tt.path}); got.Status != http.StatusUnauthorized {
				t.Fatalf("unauthenticated = %d", got.Status)
			}
			if got := do(t, requestSpec{Method: http.MethodPost, URL: base + tt.path, Token: "wrong"}); got.Status != http.StatusUnauthorized {
				t.Fatalf("wrong token = %d", got.Status)
			}
			if got := do(t, requestSpec{Method: http.MethodPost, URL: base + tt.path, Token: viewer}); got.Status != tt.viewer {
				t.Fatalf("viewer = %d, want %d: %s", got.Status, tt.viewer, got.Body)
			}
			// viewer 拒绝必须发生在回调之前：确认回调计数未变。
			afterViewerResume, afterViewerDrain, afterViewerRebal, afterViewerReload := state.snapshot()
			if afterViewerResume != beforeResume || afterViewerDrain != beforeDrain ||
				afterViewerRebal != beforeRebal || afterViewerReload != beforeReload {
				t.Fatalf("viewer invoked mutation callback for %s", tt.name)
			}
			if got := do(t, requestSpec{Method: http.MethodPost, URL: base + tt.path, Token: operator}); got.Status != tt.operator {
				t.Fatalf("operator = %d, want %d: %s", got.Status, tt.operator, got.Body)
			}
			if got := do(t, requestSpec{Method: http.MethodPost, URL: base + tt.path, Token: owner}); got.Status != tt.owner {
				t.Fatalf("owner = %d, want %d: %s", got.Status, tt.owner, got.Body)
			}
		})
	}
	audits := state.auditSnapshot()
	var deniedResume, deniedReload bool
	for _, event := range audits {
		if event.Result == AuditResultDenied && event.Role == RoleViewer && event.Target == "/api/v1/accounts/t/p/a/resume" {
			deniedResume = true
		}
		if event.Action == "placement.reload" && event.Result == AuditResultDenied && event.Role == RoleOperator {
			deniedReload = true
		}
	}
	if !deniedResume || !deniedReload {
		t.Fatalf("audit missing denied records: resume=%t reload=%t (%+v)", deniedResume, deniedReload, audits)
	}
}

func TestResumeDrainAllIdempotencyAuditAndErrors(t *testing.T) {
	state := &ops430State{}
	_, base, _ := ops430Server(t, state)
	operator := "operator-ops-token"

	// 幂等重放：同一 key 重放首次状态/响应体且不重复执行。
	resumeURL := base + "/api/v1/accounts/t/p/a/resume"
	first := do(t, requestSpec{
		Method: http.MethodPost, URL: resumeURL, Token: operator,
		Headers: map[string]string{HeaderIdempotencyKey: "resume-key-1"},
	})
	if first.Status != http.StatusOK || first.Header.Get(HeaderIdempotent) != "" {
		t.Fatalf("first resume = %d headers=%v %s", first.Status, first.Header, first.Body)
	}
	var firstResp ResumeResponse
	if err := jsonx.Unmarshal(first.Body, &firstResp); err != nil {
		t.Fatalf("decode resume: %v", err)
	}
	if !firstResp.Result.Resumed || !firstResp.Result.Owned || firstResp.Result.Epoch != 8 {
		t.Fatalf("resume result = %+v", firstResp)
	}
	replay := do(t, requestSpec{
		Method: http.MethodPost, URL: resumeURL, Token: operator,
		Headers: map[string]string{HeaderIdempotencyKey: "resume-key-1"},
	})
	if replay.Status != http.StatusOK || replay.Header.Get(HeaderIdempotent) != "true" || string(replay.Body) != string(first.Body) {
		t.Fatalf("replay = %d headers=%v body=%s", replay.Status, replay.Header, replay.Body)
	}
	if resume, _, _, _ := state.snapshot(); resume != 1 {
		t.Fatalf("resume callback calls = %d, want 1", resume)
	}
	// 同一 key 用于不同请求 -> 409 idempotency_conflict。
	conflict := do(t, requestSpec{
		Method: http.MethodPost, URL: base + "/api/v1/accounts/drain-all", Token: operator,
		Headers: map[string]string{HeaderIdempotencyKey: "resume-key-1"},
	})
	if conflict.Status != http.StatusConflict || decodeError(t, conflict.Body).Code != "idempotency_conflict" {
		t.Fatalf("idempotency conflict = %d %s", conflict.Status, conflict.Body)
	}

	// drain-all 幂等与审计。
	drainFirst := do(t, requestSpec{
		Method: http.MethodPost, URL: base + "/api/v1/accounts/drain-all", Token: operator,
		Headers: map[string]string{HeaderIdempotencyKey: "drain-all-key-1"},
	})
	if drainFirst.Status != http.StatusOK {
		t.Fatalf("drain-all = %d %s", drainFirst.Status, drainFirst.Body)
	}
	var drainResp DrainAllResponse
	if err := jsonx.Unmarshal(drainFirst.Body, &drainResp); err != nil || drainResp.Count != 1 || len(drainResp.Results) != 1 {
		t.Fatalf("drain-all resp = %+v err=%v", drainResp, err)
	}
	drainReplay := do(t, requestSpec{
		Method: http.MethodPost, URL: base + "/api/v1/accounts/drain-all", Token: operator,
		Headers: map[string]string{HeaderIdempotencyKey: "drain-all-key-1"},
	})
	if drainReplay.Status != http.StatusOK || drainReplay.Header.Get(HeaderIdempotent) != "true" {
		t.Fatalf("drain-all replay = %d headers=%v", drainReplay.Status, drainReplay.Header)
	}
	if _, drain, _, _ := state.snapshot(); drain != 1 {
		t.Fatalf("drain-all callback calls = %d, want 1", drain)
	}

	// 错误映射与审计结果：未知账号/非法转换/放置拒绝/关闭/超时/内部错误。
	errorCases := []struct {
		name       string
		err        error
		status     int
		auditValue string
	}{
		{"unknown account", fmt.Errorf("%w: t/p/a", runtime.ErrUnknownAccount), http.StatusNotFound, "unknown_account"},
		{"invalid transition", fmt.Errorf("%w: running", runtime.ErrInvalidTransition), http.StatusConflict, "invalid_transition"},
		{"placement denied", fmt.Errorf("%w: capacity", runtime.ErrPlacementDenied), http.StatusConflict, "placement_denied"},
		{"closed", runtime.ErrClosed, http.StatusConflict, "closed"},
		{"timeout", context.DeadlineExceeded, http.StatusRequestTimeout, "timeout"},
		{"internal with secret", errors.New("boom " + readTestSecret), http.StatusInternalServerError, "error"},
	}
	for i, tc := range errorCases {
		t.Run(tc.name, func(t *testing.T) {
			state.mu.Lock()
			state.resumeErr = tc.err
			state.mu.Unlock()
			url := fmt.Sprintf("%s/api/v1/accounts/t/p/err%d/resume", base, i)
			got := do(t, requestSpec{Method: http.MethodPost, URL: url, Token: operator})
			if got.Status != tc.status {
				t.Fatalf("status = %d, want %d: %s", got.Status, tc.status, got.Body)
			}
			if strings.Contains(string(got.Body), readTestSecret) {
				t.Fatalf("error response leaked secret: %s", got.Body)
			}
			audits := state.auditSnapshot()
			found := false
			for _, event := range audits {
				if event.Action == "resume" && event.Account.Account == fmt.Sprintf("err%d", i) && event.Result == tc.auditValue {
					found = true
					if strings.Contains(event.Error, readTestSecret) {
						t.Fatalf("audit leaked secret: %+v", event)
					}
				}
			}
			if !found {
				t.Fatalf("missing audit result %q for %s", tc.auditValue, tc.name)
			}
		})
	}
	state.mu.Lock()
	state.resumeErr = nil
	state.mu.Unlock()

	// 非法账号 key 在回调前失败（400 invalid）。
	got := do(t, requestSpec{Method: http.MethodPost, URL: base + "/api/v1/accounts/%2F/p/a/resume", Token: operator})
	if got.Status != http.StatusBadRequest && got.Status != http.StatusNotFound && got.Status != http.StatusMovedPermanently {
		t.Fatalf("invalid account resume = %d %s", got.Status, got.Body)
	}

	// drain-all 部分失败返回错误与结果，且清理状态不影响其他请求。
	state.mu.Lock()
	state.drainErr = errors.New("drain incomplete")
	state.mu.Unlock()
	partial := do(t, requestSpec{
		Method: http.MethodPost, URL: base + "/api/v1/accounts/drain-all", Token: operator,
		Headers: map[string]string{HeaderIdempotencyKey: "drain-all-error-key"},
	})
	if partial.Status != http.StatusInternalServerError {
		t.Fatalf("partial drain-all = %d %s", partial.Status, partial.Body)
	}
	var partialResp DrainAllResponse
	if err := jsonx.Unmarshal(partial.Body, &partialResp); err != nil || partialResp.Count != 1 || partialResp.Error == "" {
		t.Fatalf("partial drain-all resp = %+v err=%v", partialResp, err)
	}
	state.mu.Lock()
	state.drainErr = nil
	state.mu.Unlock()
	okAfter := do(t, requestSpec{Method: http.MethodPost, URL: base + "/api/v1/accounts/t/p/a/resume", Token: operator})
	if okAfter.Status != http.StatusOK {
		t.Fatalf("resume after partial drain = %d %s", okAfter.Status, okAfter.Body)
	}

	// 审计记录包含动作/角色/幂等键且不包含 token 原文。
	audits := state.auditSnapshot()
	var resumeSuccess, replayed, drainAudit bool
	for _, event := range audits {
		for _, token := range []string{"viewer-ops-token", "operator-ops-token", "owner-ops-token"} {
			if strings.Contains(event.Actor+event.Error+event.Target, token) {
				t.Fatalf("audit leaked token: %+v", event)
			}
		}
		if event.Action == "resume" && event.Result == AuditResultSuccess && event.IdempotencyKey == "resume-key-1" && event.Role == RoleOperator {
			resumeSuccess = true
		}
		if event.Action == "resume" && event.Result == AuditResultReplayed && event.IdempotencyKey == "resume-key-1" {
			replayed = true
		}
		if event.Action == "drain_all" && event.Result == AuditResultSuccess && event.Role == RoleOperator {
			drainAudit = true
		}
	}
	if !resumeSuccess || !replayed || !drainAudit {
		t.Fatalf("audit records missing: success=%t replayed=%t drain=%t", resumeSuccess, replayed, drainAudit)
	}
}

func TestResumeConcurrentIdempotencySingleExecution(t *testing.T) {
	state := &ops430State{
		resumeGate:  make(chan struct{}),
		resumeStart: make(chan struct{}),
	}
	_, base, _ := ops430Server(t, state)
	operator := "operator-ops-token"
	const workers = 8
	var wg sync.WaitGroup
	statuses := make([]int, workers)
	replayed := make([]bool, workers)
	bodies := make([]string, workers)
	errs := make([]error, workers)
	url := base + "/api/v1/accounts/t/p/a/resume"
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			req, err := http.NewRequest(http.MethodPost, url, nil)
			if err != nil {
				errs[idx] = err
				return
			}
			req.Header.Set("Authorization", "Bearer "+operator)
			req.Header.Set(HeaderIdempotencyKey, "concurrent-resume-key")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				errs[idx] = err
				return
			}
			defer resp.Body.Close()
			raw, err := io.ReadAll(resp.Body)
			if err != nil {
				errs[idx] = err
				return
			}
			statuses[idx] = resp.StatusCode
			replayed[idx] = resp.Header.Get(HeaderIdempotent) == "true"
			bodies[idx] = string(raw)
		}(i)
	}
	// 等待第一个回调进入后释放 gate；其余请求在幂等键锁上等待并重放。
	<-state.resumeStart
	close(state.resumeGate)
	wg.Wait()
	for i := range workers {
		if errs[i] != nil {
			t.Fatalf("worker %d request error: %v", i, errs[i])
		}
		if statuses[i] != http.StatusOK {
			t.Fatalf("worker %d status = %d body=%s", i, statuses[i], bodies[i])
		}
		if bodies[i] != bodies[0] {
			t.Fatalf("worker %d body differs: %s vs %s", i, bodies[i], bodies[0])
		}
	}
	replayedCount := 0
	for i := range workers {
		if replayed[i] {
			replayedCount++
		}
	}
	if replayedCount != workers-1 {
		t.Fatalf("replayed count = %d, want %d", replayedCount, workers-1)
	}
	if resume, _, _, _ := state.snapshot(); resume != 1 {
		t.Fatalf("resume callback calls = %d, want 1", resume)
	}
}

func TestPlacementRebalanceAndReloadMutations(t *testing.T) {
	state := &ops430State{}
	_, base, _ := ops430Server(t, state)
	operator, owner := "operator-ops-token", "owner-ops-token"

	// rebalance 默认 dry_run=true；false 才执行；重复 dry-run 幂等。
	dry := do(t, requestSpec{Method: http.MethodPost, URL: base + "/api/v1/placement/rebalance", Token: operator})
	if dry.Status != http.StatusOK {
		t.Fatalf("rebalance dry = %d %s", dry.Status, dry.Body)
	}
	var dryResp PlacementRebalanceResponse
	if err := jsonx.Unmarshal(dry.Body, &dryResp); err != nil || !dryResp.DryRun || !dryResp.Result.DryRun || dryResp.Result.Actions[0].Executed {
		t.Fatalf("dry resp = %+v err=%v", dryResp, err)
	}
	if strings.Contains(string(dry.Body), readTestSecret) {
		t.Fatalf("rebalance response leaked secret: %s", dry.Body)
	}
	exec := do(t, requestSpec{Method: http.MethodPost, URL: base + "/api/v1/placement/rebalance?dry_run=false", Token: operator})
	if exec.Status != http.StatusOK {
		t.Fatalf("rebalance exec = %d %s", exec.Status, exec.Body)
	}
	var execResp PlacementRebalanceResponse
	if err := jsonx.Unmarshal(exec.Body, &execResp); err != nil || execResp.DryRun || execResp.Result.DryRun ||
		!execResp.Result.Actions[0].Executed {
		t.Fatalf("exec resp = %+v err=%v", execResp, err)
	}
	state.mu.Lock()
	gotDry := append([]bool(nil), state.rebalDry...)
	state.mu.Unlock()
	if len(gotDry) != 2 || !gotDry[0] || gotDry[1] {
		t.Fatalf("dryRun calls = %v, want [true false]", gotDry)
	}
	if got := do(t, requestSpec{Method: http.MethodPost, URL: base + "/api/v1/placement/rebalance?dry_run=maybe", Token: operator}); got.Status != http.StatusBadRequest {
		t.Fatalf("invalid dry_run = %d %s", got.Status, got.Body)
	}
	// placement reload owner-only，策略中的秘密值脱敏。
	reload := do(t, requestSpec{Method: http.MethodPost, URL: base + "/api/v1/placement/reload", Token: owner})
	if reload.Status != http.StatusOK {
		t.Fatalf("placement reload = %d %s", reload.Status, reload.Body)
	}
	var reloadResp PlacementReloadResponse
	if err := jsonx.Unmarshal(reload.Body, &reloadResp); err != nil || !reloadResp.Applied || reloadResp.Policy.Capacity != 2 {
		t.Fatalf("reload resp = %+v err=%v", reloadResp, err)
	}
	if strings.Contains(string(reload.Body), readTestSecret) {
		t.Fatalf("placement reload leaked secret: %s", reload.Body)
	}
	// reload 幂等重放。
	reloadReplay := do(t, requestSpec{
		Method: http.MethodPost, URL: base + "/api/v1/placement/reload", Token: owner,
		Headers: map[string]string{HeaderIdempotencyKey: "placement-reload-key"},
	})
	if reloadReplay.Status != http.StatusOK {
		t.Fatalf("placement reload keyed = %d %s", reloadReplay.Status, reloadReplay.Body)
	}
	reloadReplay2 := do(t, requestSpec{
		Method: http.MethodPost, URL: base + "/api/v1/placement/reload", Token: owner,
		Headers: map[string]string{HeaderIdempotencyKey: "placement-reload-key"},
	})
	if reloadReplay2.Status != http.StatusOK || reloadReplay2.Header.Get(HeaderIdempotent) != "true" {
		t.Fatalf("placement reload replay = %d headers=%v", reloadReplay2.Status, reloadReplay2.Header)
	}
	state.mu.Lock()
	reloadCalls := state.reloadCalls
	state.mu.Unlock()
	if reloadCalls != 2 {
		t.Fatalf("reload calls = %d, want 2 (one per unique key)", reloadCalls)
	}
	// 审计包含全部新动作。
	actions := make(map[string]bool)
	for _, event := range state.auditSnapshot() {
		actions[event.Action] = true
	}
	for _, want := range []string{"placement.rebalance", "placement.reload"} {
		if !actions[want] {
			t.Fatalf("audit missing action %q", want)
		}
	}
}
