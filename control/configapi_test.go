package control

import (
	"bytes"
	"context"
	"errors"
	"maps"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

func TestConfigReadRequiresOwnerRedactsAndAudits(t *testing.T) {
	const secret = "CONFIG-READ-SECRET-555"
	var (
		calls  atomic.Int32
		mu     sync.Mutex
		audits []AuditEvent
	)
	cfg := writeTestConfig()
	cfg.Tokens = []TokenRule{
		{Name: "viewer", Token: "viewer-token", Role: RoleViewer},
		{Name: "operator", Token: "operator-token", Role: RoleOperator},
		{Name: "owner", Token: "owner-token", Role: RoleOwner},
	}
	cfg.Secrets = []string{secret}
	cfg.Audit = func(e AuditEvent) { mu.Lock(); audits = append(audits, e); mu.Unlock() }
	cfg.ConfigRead = func(ctx context.Context) (ConfigReadResult, error) {
		if err := ctx.Err(); err != nil {
			return ConfigReadResult{}, err
		}
		calls.Add(1)
		return ConfigReadResult{
			Node:                   "node-a",
			Revision:               strings.Repeat("a", 64),
			ConfigYAML:             "logging:\n  level: debug\ntoken: " + secret + "\n",
			SecretRefs:             []ConfigSecretRef{{Path: "accounts[0].onebot.token", Provider: "file", Name: "tok", Version: "v1", Resolved: true}},
			AppliedSections:        []string{"logging"},
			AppliedPlugins:         []string{"workflow"},
			RestartRequired:        []string{"accounts"},
			RestartRequiredPlugins: []string{},
			BackupAvailable:        true,
			BackupRevision:         strings.Repeat("b", 64),
			Status: ReloadStatus{
				Enabled: true, LastAttempt: time.Date(2026, 12, 19, 1, 0, 0, 0, time.UTC),
				AppliedSections: []string{"logging"}, AppliedPlugins: []string{"workflow"},
			},
		}, nil
	}
	_, base := startServer(t, cfg)
	for _, tc := range []struct {
		name, token string
		status      int
	}{
		{"viewer", "viewer-token", http.StatusForbidden},
		{"operator", "operator-token", http.StatusForbidden},
		{"unknown", "bad-token", http.StatusUnauthorized},
		{"missing", "", http.StatusUnauthorized},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := do(t, requestSpec{Method: http.MethodGet, URL: base + "/api/v1/config", Token: tc.token})
			if got.Status != tc.status {
				t.Fatalf("status = %d, want %d: %s", got.Status, tc.status, got.Body)
			}
		})
	}
	if calls.Load() != 0 {
		t.Fatalf("denied reads invoked ConfigRead %d times", calls.Load())
	}
	got := do(t, requestSpec{
		Method: http.MethodGet, URL: base + "/api/v1/config", Token: "owner-token",
		Headers: map[string]string{HeaderRequestID: "req-read-555"},
	})
	if got.Status != http.StatusOK {
		t.Fatalf("owner GET config = %d %s", got.Status, got.Body)
	}
	if bytes.Contains(got.Body, []byte(secret)) {
		t.Fatalf("read response leaked secret even after server middleware: %s", got.Body)
	}
	if got.Header.Get("ETag") != `"`+strings.Repeat("a", 64)+`"` ||
		got.Header.Get("Cache-Control") != "no-store" ||
		got.Header.Get(HeaderRequestID) != "req-read-555" {
		t.Fatalf("GET headers = %v", got.Header)
	}
	var resp ConfigReadResult
	if err := jsonx.Unmarshal(got.Body, &resp); err != nil {
		t.Fatalf("decode ConfigReadResult: %v (%s)", err, got.Body)
	}
	if resp.Revision != strings.Repeat("a", 64) || !resp.BackupAvailable ||
		len(resp.SecretRefs) != 1 || resp.SecretRefs[0].Provider != "file" || resp.SecretRefs[0].Name != "tok" ||
		resp.SecretRefs[0].Version != "v1" || !resp.SecretRefs[0].Resolved ||
		len(resp.AppliedSections) != 1 || resp.AppliedSections[0] != "logging" ||
		len(resp.AppliedPlugins) != 1 || resp.AppliedPlugins[0] != "workflow" ||
		len(resp.RestartRequired) != 1 || resp.RestartRequired[0] != "accounts" ||
		resp.Status.AppliedPlugins[0] != "workflow" || !strings.Contains(resp.ConfigYAML, "[redacted]") {
		t.Fatalf("ConfigReadResult = %+v", resp)
	}
	if calls.Load() != 1 {
		t.Fatalf("ConfigRead calls = %d, want 1", calls.Load())
	}
	mu.Lock()
	defer mu.Unlock()
	var denied, success bool
	for _, event := range audits {
		if event.Action == "config.read" && event.Result == AuditResultDenied && event.Role == RoleOperator {
			denied = true
		}
		if event.Action == "config.read" && event.Result == AuditResultSuccess && event.Actor == "owner" {
			success = true
		}
	}
	if !denied || !success {
		t.Fatalf("config.read audit missing: denied=%t success=%t events=%+v", denied, success, audits)
	}
}

func TestConfigValidateRBACValidationIdempotencyAndAudit(t *testing.T) {
	const secret = "VALIDATE-SECRET-555"
	const revision = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	var (
		calls    atomic.Int32
		mu       sync.Mutex
		seenRaw  string
		seenIf   string
		audits   []AuditEvent
		validate = func(_ context.Context, raw []byte, ifMatch string) (ConfigValidateResult, error) {
			calls.Add(1)
			mu.Lock()
			seenRaw = string(raw)
			seenIf = ifMatch
			mu.Unlock()
			body := string(raw)
			switch {
			case strings.Contains(body, "stale"):
				return ConfigValidateResult{Revision: revision}, RevisionConflictf("expected old revision")
			case strings.Contains(body, "internal"):
				return ConfigValidateResult{}, Internalf("validate io failure with " + secret)
			case strings.Contains(body, "bad"):
				return ConfigValidateResult{}, Conflictf("config rejected: token " + secret)
			default:
				return ConfigValidateResult{
					Valid:                  true,
					Revision:               revision,
					ChangedSections:        []string{"logging", "plugins"},
					AppliedSections:        []string{"logging", "plugins"},
					AppliedPlugins:         []string{"workflow"},
					RestartRequired:        []string{"accounts"},
					RestartRequiredPlugins: []string{"restartonly"},
					RestartDiagnostics:     []string{"accounts: changed"},
					Changes: []ConfigChange{
						{Path: "logging.level", Previous: "info", Current: "debug"},
						{Path: "accounts[0].onebot.token", Previous: "[redacted]", Current: "[redacted]", Redacted: true},
					},
				}, nil
			}
		}
	)
	cfg := writeTestConfig()
	cfg.Tokens = []TokenRule{
		{Name: "viewer", Token: "viewer-token", Role: RoleViewer},
		{Name: "operator", Token: "operator-token", Role: RoleOperator},
		{Name: "owner", Token: "owner-token", Role: RoleOwner},
	}
	cfg.Secrets = []string{secret}
	cfg.Audit = func(e AuditEvent) { mu.Lock(); audits = append(audits, e); mu.Unlock() }
	cfg.ConfigValidate = validate
	_, base := startServer(t, cfg)

	for _, tc := range []struct {
		name, token string
		status      int
	}{
		{"viewer", "viewer-token", http.StatusForbidden},
		{"operator", "operator-token", http.StatusForbidden},
		{"unknown", "bad-token", http.StatusUnauthorized},
		{"missing", "", http.StatusUnauthorized},
	} {
		got := do(t, requestSpec{Method: http.MethodPost, URL: base + "/api/v1/config/validate", Token: tc.token, Body: "candidate"})
		if got.Status != tc.status {
			t.Fatalf("%s validate status = %d, want %d", tc.name, got.Status, tc.status)
		}
	}
	if calls.Load() != 0 {
		t.Fatalf("denied validate invoked callback %d times", calls.Load())
	}

	got := do(t, requestSpec{
		Method: http.MethodPost, URL: base + "/api/v1/config/validate", Token: "owner-token",
		Headers: map[string]string{
			HeaderIdempotencyKey: "validate-key-1",
			HeaderIfMatch:        `"` + revision + `"`,
			HeaderRequestID:      "req-validate-1",
		},
		Body: "logging:\n  level: debug\n",
	})
	if got.Status != http.StatusOK {
		t.Fatalf("validate status = %d %s", got.Status, got.Body)
	}
	var resp MutationResponse
	if err := jsonx.Unmarshal(got.Body, &resp); err != nil {
		t.Fatalf("decode validate: %v (%s)", err, got.Body)
	}
	if resp.Action != "config.validate" || resp.Target != "config" || resp.Actor != "owner" || resp.Role != RoleOwner ||
		resp.RequestID != "req-validate-1" || resp.ConfigValidate == nil || !resp.ConfigValidate.Valid ||
		resp.ConfigValidate.Revision != revision ||
		len(resp.ConfigValidate.AppliedPlugins) != 1 || resp.ConfigValidate.AppliedPlugins[0] != "workflow" ||
		len(resp.ConfigValidate.RestartRequiredPlugins) != 1 || resp.ConfigValidate.RestartRequiredPlugins[0] != "restartonly" ||
		len(resp.ConfigValidate.Changes) != 2 {
		t.Fatalf("validate response = %+v", resp)
	}
	if got.Header.Get("ETag") != `"`+revision+`"` {
		t.Fatalf("validate ETag = %q", got.Header.Get("ETag"))
	}
	mu.Lock()
	gotRaw, gotIf := seenRaw, seenIf
	mu.Unlock()
	if gotRaw != "logging:\n  level: debug\n" || gotIf != revision {
		t.Fatalf("callback saw raw=%q ifMatch=%q", gotRaw, gotIf)
	}
	firstBody := append([]byte(nil), got.Body...)
	replay := do(t, requestSpec{
		Method: http.MethodPost, URL: base + "/api/v1/config/validate", Token: "owner-token",
		Headers: map[string]string{
			HeaderIdempotencyKey: "validate-key-1",
			HeaderIfMatch:        `"` + revision + `"`,
			HeaderRequestID:      "req-validate-2",
		},
		Body: "logging:\n  level: debug\n",
	})
	if replay.Status != http.StatusOK || replay.Header.Get(HeaderIdempotent) != "true" ||
		!bytes.Equal(replay.Body, firstBody) || calls.Load() != 1 {
		t.Fatalf("validate replay = %d hdr=%v calls=%d body=%s", replay.Status, replay.Header, calls.Load(), replay.Body)
	}
	conflict := do(t, requestSpec{
		Method: http.MethodPost, URL: base + "/api/v1/config/validate", Token: "owner-token",
		Headers: map[string]string{HeaderIdempotencyKey: "validate-key-1"},
		Body:    "different",
	})
	if conflict.Status != http.StatusConflict || !strings.Contains(string(conflict.Body), "idempotency_conflict") || calls.Load() != 1 {
		t.Fatalf("idempotency conflict = %d %s calls=%d", conflict.Status, conflict.Body, calls.Load())
	}

	for _, tc := range []struct {
		name   string
		body   string
		header map[string]string
		status int
		code   string
	}{
		{"invalid config redacted", "bad", nil, http.StatusBadRequest, "config_invalid"},
		{"revision conflict", "stale", nil, http.StatusConflict, "revision_conflict"},
		{"internal redacted", "internal", nil, http.StatusInternalServerError, "internal"},
		{"empty body", "", nil, http.StatusBadRequest, "invalid"},
		{"weak if-match", "ok", map[string]string{HeaderIfMatch: `W/"` + revision + `"`}, http.StatusBadRequest, "invalid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			headers := map[string]string{}
			maps.Copy(headers, tc.header)
			got := do(t, requestSpec{Method: http.MethodPost, URL: base + "/api/v1/config/validate", Token: "owner-token", Headers: headers, Body: tc.body})
			if got.Status != tc.status {
				t.Fatalf("status = %d, want %d: %s", got.Status, tc.status, got.Body)
			}
			if bytes.Contains(got.Body, []byte(secret)) {
				t.Fatalf("response leaked secret: %s", got.Body)
			}
			if code := decodeError(t, got.Body).Code; code != tc.code {
				t.Fatalf("code = %q, want %q body=%s", code, tc.code, got.Body)
			}
		})
	}
	// body 上限在回调前拒绝。
	big := strings.Repeat("x", maxConfigWriteBody+1)
	got = do(t, requestSpec{Method: http.MethodPost, URL: base + "/api/v1/config/validate", Token: "owner-token", Body: big})
	if got.Status != http.StatusRequestEntityTooLarge || calls.Load() != 4 {
		t.Fatalf("oversize validate = %d calls=%d", got.Status, calls.Load())
	}
	// wildcard If-Match 归一化透传。
	got = do(t, requestSpec{
		Method: http.MethodPost, URL: base + "/api/v1/config/validate", Token: "owner-token",
		Headers: map[string]string{HeaderIfMatch: "*"}, Body: "candidate",
	})
	if got.Status != http.StatusOK {
		t.Fatalf("wildcard validate = %d %s", got.Status, got.Body)
	}
	mu.Lock()
	defer mu.Unlock()
	if seenIf != "*" {
		t.Fatalf("wildcard ifMatch seen = %q", seenIf)
	}
	var successAudit, invalidAudit bool
	for _, event := range audits {
		if event.Action == "config.validate" && event.Result == AuditResultSuccess && event.Config != nil &&
			event.Config.Persisted == false && len(event.Config.AppliedPlugins) == 1 &&
			event.Config.AppliedPlugins[0] == "workflow" && !strings.Contains(strings.Join(event.Config.RestartDiagnostics, ","), secret) {
			successAudit = true
		}
		if event.Action == "config.validate" && event.Result == AuditResultFailure && !strings.Contains(event.Error, secret) {
			invalidAudit = true
		}
	}
	if !successAudit || !invalidAudit {
		t.Fatalf("validate audits missing: success=%t invalid=%t events=%+v", successAudit, invalidAudit, audits)
	}
}

func TestConfigRollbackRBACSuccessIdempotencyAuditAndErrors(t *testing.T) {
	const secret = "ROLLBACK-SECRET-555"
	const (
		revNow   = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		revNew   = "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
		notFound = "1111111111111111111111111111111111111111111111111111111111111111"
		badBak   = "2222222222222222222222222222222222222222222222222222222222222222"
		conflict = "3333333333333333333333333333333333333333333333333333333333333333"
		internal = "4444444444444444444444444444444444444444444444444444444444444444"
		timeout  = "5555555555555555555555555555555555555555555555555555555555555555"
	)
	var (
		calls  atomic.Int32
		seenIf atomic.Value
		mu     sync.Mutex
		audits []AuditEvent
	)
	cfg := writeTestConfig()
	cfg.Tokens = []TokenRule{
		{Name: "viewer", Token: "viewer-token", Role: RoleViewer},
		{Name: "operator", Token: "operator-token", Role: RoleOperator},
		{Name: "owner", Token: "owner-token", Role: RoleOwner},
	}
	cfg.Secrets = []string{secret}
	cfg.Audit = func(e AuditEvent) { mu.Lock(); audits = append(audits, e); mu.Unlock() }
	cfg.ConfigRollback = func(ctx context.Context, ifMatch string) (ConfigRollbackResult, error) {
		calls.Add(1)
		seenIf.Store(ifMatch)
		switch ifMatch {
		case notFound:
			return ConfigRollbackResult{}, NotFoundf("config backup not found")
		case badBak:
			return ConfigRollbackResult{}, Conflictf("config backup rejected: " + secret)
		case conflict:
			return ConfigRollbackResult{}, RevisionConflictf("expected revision mismatch")
		case internal:
			return ConfigRollbackResult{}, Internalf("rollback io failure " + secret)
		case timeout:
			return ConfigRollbackResult{}, context.DeadlineExceeded
		}
		if err := ctx.Err(); err != nil {
			return ConfigRollbackResult{}, err
		}
		result := ConfigRollbackResult{
			Persisted:              true,
			Applied:                true,
			Revision:               revNew,
			ChangedSections:        []string{"logging", "plugins"},
			AppliedSections:        []string{"logging", "plugins"},
			AppliedPlugins:         []string{"workflow"},
			RestartRequired:        []string{"accounts"},
			RestartRequiredPlugins: []string{"restartonly"},
			RestartDiagnostics:     []string{"accounts: changed " + secret},
			Changes:                []ConfigChange{{Path: "logging.level", Previous: "debug", Current: "info"}},
			Status:                 ReloadStatus{AppliedPlugins: []string{"workflow"}},
			PreviousRevision:       revNow,
		}
		return result, nil
	}
	_, base := startServer(t, cfg)
	for _, tc := range []struct {
		name, token string
		status      int
	}{
		{"viewer", "viewer-token", http.StatusForbidden},
		{"operator", "operator-token", http.StatusForbidden},
		{"unknown", "bad-token", http.StatusUnauthorized},
		{"missing", "", http.StatusUnauthorized},
	} {
		got := do(t, requestSpec{Method: http.MethodPost, URL: base + "/api/v1/config/rollback", Token: tc.token})
		if got.Status != tc.status {
			t.Fatalf("%s rollback status = %d, want %d", tc.name, got.Status, tc.status)
		}
	}
	if calls.Load() != 0 {
		t.Fatalf("denied rollback invoked callback %d times", calls.Load())
	}

	got := do(t, requestSpec{
		Method: http.MethodPost, URL: base + "/api/v1/config/rollback", Token: "owner-token",
		Headers: map[string]string{
			HeaderIdempotencyKey: "rollback-key-1",
			HeaderIfMatch:        revNow,
			HeaderRequestID:      "req-rollback-1",
		},
	})
	if got.Status != http.StatusOK {
		t.Fatalf("rollback status = %d %s", got.Status, got.Body)
	}
	if bytes.Contains(got.Body, []byte(secret)) {
		t.Fatalf("rollback response leaked secret: %s", got.Body)
	}
	if got.Header.Get("ETag") != `"`+revNew+`"` {
		t.Fatalf("rollback ETag = %q", got.Header.Get("ETag"))
	}
	var resp MutationResponse
	if err := jsonx.Unmarshal(got.Body, &resp); err != nil {
		t.Fatalf("decode rollback: %v (%s)", err, got.Body)
	}
	if resp.Action != "config.rollback" || resp.ConfigRollback == nil || !resp.ConfigRollback.Persisted ||
		!resp.ConfigRollback.Applied || resp.ConfigRollback.Revision != revNew ||
		resp.ConfigRollback.PreviousRevision != revNow ||
		len(resp.ConfigRollback.AppliedPlugins) != 1 || resp.ConfigRollback.AppliedPlugins[0] != "workflow" ||
		len(resp.ConfigRollback.RestartRequiredPlugins) != 1 || resp.ConfigRollback.RestartRequiredPlugins[0] != "restartonly" {
		t.Fatalf("rollback response = %+v", resp)
	}
	if seenIf.Load() != revNow {
		t.Fatalf("rollback saw If-Match = %v", seenIf.Load())
	}
	firstBody := append([]byte(nil), got.Body...)
	replay := do(t, requestSpec{
		Method: http.MethodPost, URL: base + "/api/v1/config/rollback", Token: "owner-token",
		Headers: map[string]string{
			HeaderIdempotencyKey: "rollback-key-1",
			HeaderIfMatch:        revNow,
		},
	})
	if replay.Status != http.StatusOK || replay.Header.Get(HeaderIdempotent) != "true" ||
		!bytes.Equal(replay.Body, firstBody) || calls.Load() != 1 {
		t.Fatalf("rollback replay = %d hdr=%v calls=%d", replay.Status, replay.Header, calls.Load())
	}

	for _, tc := range []struct {
		name    string
		ifMatch string
		status  int
		code    string
	}{
		{"missing backup", notFound, http.StatusNotFound, "not_found"},
		{"invalid backup redacted", badBak, http.StatusConflict, "config_rejected"},
		{"stale revision", conflict, http.StatusConflict, "revision_conflict"},
		{"internal redacted", internal, http.StatusInternalServerError, "internal"},
		{"timeout", timeout, http.StatusRequestTimeout, "timeout"},
		{"weak if-match", `W/"` + revNow + `"`, http.StatusBadRequest, "invalid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := do(t, requestSpec{
				Method: http.MethodPost, URL: base + "/api/v1/config/rollback", Token: "owner-token",
				Headers: map[string]string{HeaderIfMatch: tc.ifMatch},
			})
			if got.Status != tc.status {
				t.Fatalf("status = %d, want %d body=%s", got.Status, tc.status, got.Body)
			}
			if bytes.Contains(got.Body, []byte(secret)) {
				t.Fatalf("error leaked secret: %s", got.Body)
			}
			if code := decodeError(t, got.Body).Code; code != tc.code {
				t.Fatalf("code = %q, want %q body=%s", code, tc.code, got.Body)
			}
		})
	}
	mu.Lock()
	defer mu.Unlock()
	var successAudit, notFoundAudit bool
	for _, event := range audits {
		if event.Action == "config.rollback" && event.Result == AuditResultSuccess &&
			event.Config != nil && event.Config.RolledBack && event.Config.Persisted && event.Config.Applied &&
			!strings.Contains(strings.Join(event.Config.RestartDiagnostics, ","), secret) {
			successAudit = true
		}
		if event.Action == "config.rollback" && event.Result == AuditResultFailure &&
			strings.Contains(event.Error, "backup not found") {
			notFoundAudit = true
		}
	}
	if !successAudit || !notFoundAudit {
		t.Fatalf("rollback audits missing: success=%t notfound=%t events=%+v", successAudit, notFoundAudit, audits)
	}
}

func TestConfigWriteConditionalIfMatchAndIdempotencyFingerprint(t *testing.T) {
	const rev = "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"
	var (
		oldCalls, condCalls atomic.Int32
		seenIf              atomic.Value
	)
	cfg := writeTestConfig()
	cfg.Tokens = []TokenRule{{Name: "owner", Token: "owner-token", Role: RoleOwner}}
	cfg.ConfigWrite = func(context.Context, []byte) (ConfigWriteResult, error) {
		oldCalls.Add(1)
		return ConfigWriteResult{Persisted: true, Applied: true, Revision: rev}, nil
	}
	cfg.ConfigWriteConditional = func(_ context.Context, raw []byte, ifMatch string) (ConfigWriteResult, error) {
		condCalls.Add(1)
		seenIf.Store(ifMatch)
		if string(raw) == "stale" {
			return ConfigWriteResult{}, RevisionConflictf("expected revision %s", ifMatch)
		}
		return ConfigWriteResult{
			Persisted: true, Applied: true, Revision: rev,
			AppliedPlugins: []string{"workflow"},
		}, nil
	}
	_, base := startServer(t, cfg)

	got := do(t, requestSpec{
		Method: http.MethodPut, URL: base + "/api/v1/config", Token: "owner-token",
		Headers: map[string]string{HeaderIfMatch: `"` + rev + `"`, HeaderIdempotencyKey: "cond-key"},
		Body:    "ok",
	})
	if got.Status != http.StatusOK || got.Header.Get("ETag") != `"`+rev+`"` ||
		condCalls.Load() != 1 || oldCalls.Load() != 0 || seenIf.Load() != rev {
		t.Fatalf("conditional write = %d hdr=%v calls=%d/%d seen=%v body=%s",
			got.Status, got.Header, condCalls.Load(), oldCalls.Load(), seenIf.Load(), got.Body)
	}
	// 同一幂等键但 If-Match 不同必须视为不同请求。
	conflict := do(t, requestSpec{
		Method: http.MethodPut, URL: base + "/api/v1/config", Token: "owner-token",
		Headers: map[string]string{HeaderIfMatch: strings.Repeat("e", 64), HeaderIdempotencyKey: "cond-key"},
		Body:    "ok",
	})
	if conflict.Status != http.StatusConflict || !strings.Contains(string(conflict.Body), "idempotency_conflict") || condCalls.Load() != 1 {
		t.Fatalf("conditional fingerprint conflict = %d %s calls=%d", conflict.Status, conflict.Body, condCalls.Load())
	}
	stale := do(t, requestSpec{
		Method: http.MethodPut, URL: base + "/api/v1/config", Token: "owner-token",
		Headers: map[string]string{HeaderIfMatch: rev},
		Body:    "stale",
	})
	if stale.Status != http.StatusConflict || decodeError(t, stale.Body).Code != "revision_conflict" {
		t.Fatalf("stale conditional write = %d %s", stale.Status, stale.Body)
	}
	invalid := do(t, requestSpec{
		Method: http.MethodPut, URL: base + "/api/v1/config", Token: "owner-token",
		Headers: map[string]string{HeaderIfMatch: "not-a-revision"}, Body: "ok",
	})
	if invalid.Status != http.StatusBadRequest || decodeError(t, invalid.Body).Code != "invalid" {
		t.Fatalf("invalid If-Match = %d %s", invalid.Status, invalid.Body)
	}
	// 未配置 conditional 回调时带 If-Match 明确拒绝，不降级成无条件写。
	cfg2 := writeTestConfig()
	cfg2.Tokens = []TokenRule{{Name: "owner", Token: "owner-token", Role: RoleOwner}}
	cfg2.ConfigWrite = func(context.Context, []byte) (ConfigWriteResult, error) {
		oldCalls.Add(1)
		return ConfigWriteResult{}, errors.New("should not be called")
	}
	_, base2 := startServer(t, cfg2)
	unsupported := do(t, requestSpec{
		Method: http.MethodPut, URL: base2 + "/api/v1/config", Token: "owner-token",
		Headers: map[string]string{HeaderIfMatch: rev}, Body: "ok",
	})
	if unsupported.Status != http.StatusBadRequest || decodeError(t, unsupported.Body).Code != "invalid" ||
		oldCalls.Load() != 0 {
		t.Fatalf("unsupported conditional = %d %s calls=%d", unsupported.Status, unsupported.Body, oldCalls.Load())
	}
}
