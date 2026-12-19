package main

// 回归 #555：对应修复/增强的确定性回归测试。

import (
	"bytes"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/control"
	"github.com/KomeiDiSanXian/remilia/v2/internal/app"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

const (
	manageLiteralToken   = "ACCOUNT-TOKEN-SENTINEL-555"
	manageCandidateToken = "NEW-TOKEN-SENTINEL-555"
	manageResolvedSecret = "RESOLVED-SECRET-555"
	manageRejectedSecret = "REJECTED-SECRET-555"
)

func configManageRaw(level, token, secretDir string) []byte {
	return []byte(fmt.Sprintf("logging:\n"+
		"  level: %s\n"+
		"  format: text\n"+
		"reload:\n"+
		"  enabled: false\n"+
		"  interval: 2s\n"+
		"accounts:\n"+
		"  - tenant: default\n"+
		"    platform: onebot\n"+
		"    account: \"10001\"\n"+
		"    onebot:\n"+
		"      listen: \"127.0.0.1:8080\"\n"+
		"      token: %s\n"+
		"secrets:\n"+
		"  providers:\n"+
		"    file:\n"+
		"      dir: %q\n"+
		"plugins:\n"+
		"  workflow:\n"+
		"    secrets:\n"+
		"      token: secret:file/token@v1\n", level, token, secretDir))
}

type configManageFixture struct {
	dir        string
	path       string
	secretDir  string
	auditPath  string
	idemPath   string
	initialRaw []byte
	reloader   *configReloader
	rec        *loggingRecorder
	audit      *control.FileAuditLog
	server     *control.Server
	base       string
	ownerToken string
	viewer     string
	operator   string
}

func newConfigManageFixture(t *testing.T) *configManageFixture {
	t.Helper()
	dir := t.TempDir()
	secretDir := filepath.Join(dir, "secrets")
	if err := os.MkdirAll(secretDir, 0o700); err != nil {
		t.Fatalf("MkdirAll secrets: %v", err)
	}
	if err := os.WriteFile(filepath.Join(secretDir, "token@v1"), []byte(manageResolvedSecret), 0o600); err != nil {
		t.Fatalf("WriteFile secret: %v", err)
	}
	path := filepath.Join(dir, "config.v2.yaml")
	initialRaw := configManageRaw("info", manageLiteralToken, secretDir)
	if err := os.WriteFile(path, initialRaw, 0o600); err != nil {
		t.Fatalf("WriteFile config: %v", err)
	}
	initialCfg, err := ParseConfig(initialRaw)
	if err != nil {
		t.Fatalf("ParseConfig initial: %v", err)
	}
	if initialCfg.Plugins["workflow"]["secrets"].(map[string]any)["token"] != manageResolvedSecret {
		t.Fatalf("secret ref not resolved in fixture: %#v", initialCfg.Plugins["workflow"])
	}
	rec := &loggingRecorder{}
	reloader := newConfigWriteReloader(t, path, initialCfg, func(opts *reloadOptions) {
		opts.Apply = rec.apply
	})
	auditPath := filepath.Join(dir, "audit.jsonl")
	audit, err := control.OpenFileAuditLog(auditPath)
	if err != nil {
		t.Fatalf("OpenFileAuditLog: %v", err)
	}
	t.Cleanup(func() { _ = audit.Close() })
	idemPath := filepath.Join(dir, "idempotency.json")
	idem, err := control.OpenFileIdempotencyStore(idemPath, time.Hour)
	if err != nil {
		t.Fatalf("OpenFileIdempotencyStore: %v", err)
	}
	f := &configManageFixture{
		dir: dir, path: path, secretDir: secretDir, auditPath: auditPath, idemPath: idemPath,
		initialRaw: initialRaw, reloader: reloader, rec: rec, audit: audit,
		ownerToken: "owner-token-555", viewer: "viewer-token-555", operator: "operator-token-555",
	}
	server, base := startConfigWriteControlServer(t, control.Config{
		Node: "node-555", Addr: "127.0.0.1:0",
		Tokens: []control.TokenRule{
			{Name: "viewer", Token: f.viewer, Role: control.RoleViewer},
			{Name: "operator", Token: f.operator, Role: control.RoleOperator},
			{Name: "owner", Token: f.ownerToken, Role: control.RoleOwner},
		},
		AuditStore:             audit,
		Idempotency:            idem,
		ConfigRead:             reloader.ReadConfig,
		ConfigValidate:         reloader.ValidateConfig,
		ConfigRollback:         reloader.RollbackConfig,
		ConfigWrite:            reloader.WriteConfig,
		ConfigWriteConditional: reloader.WriteConfigConditional,
		ConfigReload:           reloader.ReloadNow,
		Reload:                 reloader.Health,
	})
	f.server, f.base = server, base
	return f
}

func assertNoManageSecrets(t *testing.T, label string, raw []byte) {
	t.Helper()
	for _, secret := range []string{
		manageLiteralToken, manageCandidateToken, manageResolvedSecret, manageRejectedSecret,
		"secret:file/token@v1",
	} {
		if bytes.Contains(raw, []byte(secret)) {
			t.Fatalf("%s leaked %q:\n%s", label, secret, raw)
		}
	}
}

func TestConfigManagementAPIOwnerReadValidateWriteRollbackAndRecovery(t *testing.T) {
	f := newConfigManageFixture(t)
	var seenBodies [][]byte
	request := func(method, url, token, key string, headers map[string]string, body []byte) (int, []byte, http.Header) {
		t.Helper()
		status, raw, header := configManageRequest(t, method, url, token, key, headers, body)
		if len(raw) > 0 {
			seenBodies = append(seenBodies, append([]byte(nil), raw...))
			assertNoManageSecrets(t, method+" "+url, raw)
		}
		return status, raw, header
	}

	// RBAC: viewer/operator 不得读取/校验/回滚配置；未授权 401。
	for _, tc := range []struct {
		method, path, token string
		body                []byte
		want                int
	}{
		{http.MethodGet, "/api/v1/config", f.viewer, nil, http.StatusForbidden},
		{http.MethodGet, "/api/v1/config", f.operator, nil, http.StatusForbidden},
		{http.MethodGet, "/api/v1/config", "bad", nil, http.StatusUnauthorized},
		{http.MethodPost, "/api/v1/config/validate", f.operator, f.initialRaw, http.StatusForbidden},
		{http.MethodPost, "/api/v1/config/validate", f.viewer, f.initialRaw, http.StatusForbidden},
		{http.MethodPost, "/api/v1/config/rollback", f.operator, nil, http.StatusForbidden},
		{http.MethodPost, "/api/v1/config/rollback", f.viewer, nil, http.StatusForbidden},
	} {
		status, raw, _ := request(tc.method, f.base+tc.path, tc.token, "", nil, tc.body)
		if status != tc.want {
			t.Fatalf("%s %s token=%s status=%d want=%d body=%s", tc.method, tc.path, tc.token, status, tc.want, raw)
		}
	}
	if f.rec.count() != 0 {
		t.Fatalf("denied requests applied config %d times", f.rec.count())
	}

	// GET /api/v1/config：owner 查看脱敏快照、revision、secret-ref 元数据与状态。
	status, raw, header := request(http.MethodGet, f.base+"/api/v1/config", f.ownerToken, "", map[string]string{control.HeaderRequestID: "req-get-555"}, nil)
	if status != http.StatusOK {
		t.Fatalf("GET config = %d %s", status, raw)
	}
	initialRev := app.ConfigRevision(f.initialRaw)
	if header.Get("ETag") != `"`+initialRev+`"` || header.Get("Cache-Control") != "no-store" {
		t.Fatalf("GET config headers = %v", header)
	}
	var read control.ConfigReadResult
	if err := jsonx.Unmarshal(raw, &read); err != nil {
		t.Fatalf("decode ConfigReadResult: %v (%s)", err, raw)
	}
	if read.Revision != initialRev || read.ConfigYAML == "" || !strings.Contains(read.ConfigYAML, "level: info") ||
		!strings.Contains(read.ConfigYAML, "[redacted]") || read.ParseError != "" {
		t.Fatalf("ConfigReadResult = %+v", read)
	}
	if len(read.SecretRefs) != 1 || read.SecretRefs[0].Path != "plugins.workflow.secrets.token" ||
		read.SecretRefs[0].Provider != "file" || read.SecretRefs[0].Name != "token" ||
		read.SecretRefs[0].Version != "v1" || !read.SecretRefs[0].Resolved || !read.SecretRefs[0].Local {
		t.Fatalf("secret refs metadata = %+v", read.SecretRefs)
	}
	if read.BackupAvailable || len(read.AppliedSections) != 0 || len(read.RestartRequired) != 0 {
		t.Fatalf("initial read status = %+v", read)
	}

	// 校验有效候选：不写文件、不应用、不改变健康状态，差异脱敏。
	candidateRaw := configManageRaw("debug", manageCandidateToken, f.secretDir)
	status, raw, _ = request(http.MethodPost, f.base+"/api/v1/config/validate", f.ownerToken, "val-555",
		map[string]string{control.HeaderIfMatch: `"` + initialRev + `"`}, candidateRaw)
	if status != http.StatusOK {
		t.Fatalf("validate valid = %d %s", status, raw)
	}
	var valResp control.MutationResponse
	if err := jsonx.Unmarshal(raw, &valResp); err != nil {
		t.Fatalf("decode validate: %v (%s)", err, raw)
	}
	v := valResp.ConfigValidate
	if valResp.Action != "config.validate" || v == nil || !v.Valid || v.Revision != initialRev ||
		strings.Join(v.ChangedSections, ",") != "logging,accounts" ||
		strings.Join(v.AppliedSections, ",") != "logging" ||
		strings.Join(v.RestartRequired, ",") != "accounts" {
		t.Fatalf("validate payload = %+v", valResp)
	}
	byPath := map[string]control.ConfigChange{}
	for _, change := range v.Changes {
		byPath[change.Path] = change
	}
	if got := byPath["logging.level"]; got.Previous != "info" || got.Current != "debug" || got.Redacted {
		t.Fatalf("logging.level diff = %+v", got)
	}
	if got := byPath["accounts[0].onebot.token"]; !got.Redacted || got.Previous != "[redacted]" || got.Current != "[redacted]" {
		t.Fatalf("token diff not redacted: %+v", got)
	}
	assertConfigWriteFile(t, f.path, f.initialRaw)
	if _, err := os.Stat(f.path + ".bak"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("validate created backup: %v", err)
	}
	if f.rec.count() != 0 || f.reloader.CurrentConfig().Logging.Level != "info" {
		t.Fatalf("validate mutated runtime: apply=%d current=%+v", f.rec.count(), f.reloader.CurrentConfig().Logging)
	}
	validateBody := append([]byte(nil), raw...)
	status, replayRaw, replayHeader := request(http.MethodPost, f.base+"/api/v1/config/validate", f.ownerToken, "val-555",
		map[string]string{control.HeaderIfMatch: `"` + initialRev + `"`}, candidateRaw)
	if status != http.StatusOK || replayHeader.Get(control.HeaderIdempotent) != "true" || !bytes.Equal(replayRaw, validateBody) {
		t.Fatalf("validate replay = %d hdr=%v body=%s", status, replayHeader, replayRaw)
	}
	// 无效候选（含敏感值）返回 400 config_invalid 且不泄漏。
	invalidCandidate := []byte("logging:\n  level: verbose\naccounts:\n  - account: \"10001\"\n    onebot: {listen: \"127.0.0.1:8080\", token: " + manageRejectedSecret + "}\n")
	status, raw, _ = request(http.MethodPost, f.base+"/api/v1/config/validate", f.ownerToken, "", nil, invalidCandidate)
	if status != http.StatusBadRequest || decodeJSONErrorCode(t, raw) != "config_invalid" {
		t.Fatalf("invalid validate = %d %s", status, raw)
	}
	// 过期 If-Match 拒绝校验。
	status, raw, _ = request(http.MethodPost, f.base+"/api/v1/config/validate", f.ownerToken, "",
		map[string]string{control.HeaderIfMatch: strings.Repeat("0", 64)}, candidateRaw)
	if status != http.StatusConflict || decodeJSONErrorCode(t, raw) != "revision_conflict" {
		t.Fatalf("stale validate = %d %s", status, raw)
	}
	assertConfigWriteFile(t, f.path, f.initialRaw)

	// PUT /api/v1/config 带正确 If-Match/幂等键。
	status, raw, header = request(http.MethodPut, f.base+"/api/v1/config", f.ownerToken, "write-555",
		map[string]string{control.HeaderIfMatch: initialRev}, candidateRaw)
	if status != http.StatusOK {
		t.Fatalf("conditional write = %d %s", status, raw)
	}
	candidateRev := app.ConfigRevision(candidateRaw)
	if header.Get("ETag") != `"`+candidateRev+`"` {
		t.Fatalf("write ETag = %q, want %q", header.Get("ETag"), candidateRev)
	}
	var writeResp control.MutationResponse
	if err := jsonx.Unmarshal(raw, &writeResp); err != nil {
		t.Fatalf("decode write: %v (%s)", err, raw)
	}
	cw := writeResp.ConfigWrite
	if cw == nil || !cw.Persisted || !cw.Applied || cw.Revision != candidateRev ||
		strings.Join(cw.AppliedSections, ",") != "logging" ||
		strings.Join(cw.RestartRequired, ",") != "accounts" || len(cw.AppliedPlugins) != 0 ||
		len(cw.RestartRequiredPlugins) != 0 {
		t.Fatalf("write payload = %+v", cw)
	}
	assertConfigWriteFile(t, f.path, candidateRaw)
	assertConfigWriteFile(t, f.path+".bak", f.initialRaw)
	if f.rec.count() != 1 || f.reloader.CurrentConfig().Logging.Level != "debug" {
		t.Fatalf("write apply = %d current=%+v", f.rec.count(), f.reloader.CurrentConfig().Logging)
	}
	// 旧 revision 再写必须冲突且不变更文件/运行期。
	staleBody := configManageRaw("warn", "STALE-TOKEN-555", f.secretDir)
	status, raw, _ = request(http.MethodPut, f.base+"/api/v1/config", f.ownerToken, "",
		map[string]string{control.HeaderIfMatch: initialRev}, staleBody)
	if status != http.StatusConflict || decodeJSONErrorCode(t, raw) != "revision_conflict" {
		t.Fatalf("stale write = %d %s", status, raw)
	}
	assertConfigWriteFile(t, f.path, candidateRaw)

	// POST /api/v1/config/rollback：恢复 .bak、保留 .bad、报告分类并审计。
	status, raw, header = request(http.MethodPost, f.base+"/api/v1/config/rollback", f.ownerToken, "rollback-555",
		map[string]string{control.HeaderIfMatch: candidateRev}, nil)
	if status != http.StatusOK {
		t.Fatalf("rollback = %d %s", status, raw)
	}
	if header.Get("ETag") != `"`+initialRev+`"` {
		t.Fatalf("rollback ETag = %q", header.Get("ETag"))
	}
	var rbResp control.MutationResponse
	if err := jsonx.Unmarshal(raw, &rbResp); err != nil {
		t.Fatalf("decode rollback: %v (%s)", err, raw)
	}
	rb := rbResp.ConfigRollback
	if rb == nil || !rb.Persisted || !rb.Applied || rb.Revision != initialRev ||
		rb.PreviousRevision != candidateRev ||
		strings.Join(rb.AppliedSections, ",") != "logging" ||
		strings.Join(rb.RestartRequired, ",") != "accounts" {
		t.Fatalf("rollback payload = %+v", rb)
	}
	assertConfigWriteFile(t, f.path, f.initialRaw)
	assertConfigWriteFile(t, f.path+".bak", f.initialRaw)
	assertConfigWriteFile(t, f.path+".bad", candidateRaw)
	if f.rec.count() != 2 || f.reloader.CurrentConfig().Logging.Level != "info" {
		t.Fatalf("rollback apply = %d current=%+v", f.rec.count(), f.reloader.CurrentConfig().Logging)
	}
	assertNoConfigWriteTempFiles(t, f.dir)
	rollbackBody := append([]byte(nil), raw...)
	status, replayRaw, replayHeader = request(http.MethodPost, f.base+"/api/v1/config/rollback", f.ownerToken, "rollback-555",
		map[string]string{control.HeaderIfMatch: candidateRev}, nil)
	if status != http.StatusOK || replayHeader.Get(control.HeaderIdempotent) != "true" ||
		!bytes.Equal(replayRaw, rollbackBody) || f.rec.count() != 2 {
		t.Fatalf("rollback replay = %d hdr=%v apply=%d", status, replayHeader, f.rec.count())
	}
	// 重复回滚保持幂等，不把 .bad 中的坏配置换回来。
	status, raw, _ = request(http.MethodPost, f.base+"/api/v1/config/rollback", f.ownerToken, "", nil, nil)
	if status != http.StatusOK {
		t.Fatalf("repeat rollback = %d %s", status, raw)
	}
	assertConfigWriteFile(t, f.path, f.initialRaw)
	assertConfigWriteFile(t, f.path+".bad", candidateRaw)
	if f.rec.count() != 2 {
		t.Fatalf("repeat rollback applied logging again: %d", f.rec.count())
	}

	// 缺失备份：404 not_found，当前配置保持不变。
	if err := os.Remove(f.path + ".bak"); err != nil {
		t.Fatalf("Remove backup: %v", err)
	}
	status, raw, _ = request(http.MethodPost, f.base+"/api/v1/config/rollback", f.ownerToken, "", nil, nil)
	if status != http.StatusNotFound || decodeJSONErrorCode(t, raw) != "not_found" {
		t.Fatalf("missing backup rollback = %d %s", status, raw)
	}
	assertConfigWriteFile(t, f.path, f.initialRaw)

	// 重启恢复：从回滚后的持久化文件重新加载，得到旧配置与 secret-ref 元数据。
	reloadedCfg, err := LoadConfig(f.path)
	if err != nil {
		t.Fatalf("LoadConfig after rollback: %v", err)
	}
	if reloadedCfg.Logging.Level != "info" || len(reloadedCfg.SecretRefs()) != 1 ||
		reloadedCfg.SecretRefs()[0].Provider != "file" {
		t.Fatalf("reloaded config after rollback = %+v refs=%+v", reloadedCfg.Logging, reloadedCfg.SecretRefs())
	}

	// 审计包含读（拒绝/成功）、校验、写入、回滚事件且不含敏感值。
	auditRaw, err := os.ReadFile(f.auditPath)
	if err != nil {
		t.Fatalf("ReadFile audit: %v", err)
	}
	assertNoManageSecrets(t, "audit", auditRaw)
	for _, want := range []string{
		`"action":"config.read"`, `"result":"denied"`, `"action":"config.validate"`,
		`"action":"config.write"`, `"action":"config.rollback"`, `"rolled_back":true`,
	} {
		if !bytes.Contains(auditRaw, []byte(want)) {
			t.Fatalf("audit missing %s:\n%s", want, auditRaw)
		}
	}
	idemRaw, err := os.ReadFile(f.idemPath)
	if err != nil {
		t.Fatalf("ReadFile idempotency: %v", err)
	}
	assertNoManageSecrets(t, "idempotency store", idemRaw)
	for _, body := range seenBodies {
		assertNoManageSecrets(t, "response", body)
	}
}

func configManageRequest(t *testing.T, method, url, token, key string, headers map[string]string, body []byte) (int, []byte, http.Header) {
	t.Helper()
	status, raw, header, err := configManageDo(method, url, token, key, headers, body)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	return status, raw, header
}

func configManageDo(method, url, token, key string, headers map[string]string, body []byte) (int, []byte, http.Header, error) {
	req, err := http.NewRequest(method, url, bytes.NewReader(body))
	if err != nil {
		return 0, nil, nil, err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if key != "" {
		req.Header.Set(control.HeaderIdempotencyKey, key)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, nil, nil, err
	}
	defer resp.Body.Close()
	raw, err := readAll(resp)
	if err != nil {
		return 0, nil, nil, err
	}
	return resp.StatusCode, raw, resp.Header, nil
}

func readAll(resp *http.Response) ([]byte, error) {
	var buf bytes.Buffer
	_, err := buf.ReadFrom(resp.Body)
	return buf.Bytes(), err
}

func decodeJSONErrorCode(t *testing.T, raw []byte) string {
	t.Helper()
	var resp struct {
		Code string `json:"code"`
	}
	if err := jsonx.Unmarshal(raw, &resp); err != nil {
		t.Fatalf("decode error code: %v (%s)", err, raw)
	}
	return resp.Code
}

func TestConfigManagementRollbackCorruptBackupIOFailureAndConcurrentRequests(t *testing.T) {
	t.Run("corrupt backup rejected without changing current config", func(t *testing.T) {
		f := newConfigManageFixture(t)
		candidateRaw := configManageRaw("debug", manageCandidateToken, f.secretDir)
		status, raw, _ := configWriteRequest(t, http.MethodPut, f.base+"/api/v1/config", f.ownerToken, "", candidateRaw)
		if status != http.StatusOK {
			t.Fatalf("write candidate = %d %s", status, raw)
		}
		if err := os.WriteFile(f.path+".bak", []byte("logging:\n  level: verbose\n"), 0o600); err != nil {
			t.Fatalf("corrupt backup: %v", err)
		}
		status, raw, _ = configManageRequest(t, http.MethodPost, f.base+"/api/v1/config/rollback", f.ownerToken, "", nil, nil)
		if status != http.StatusConflict || decodeJSONErrorCode(t, raw) != "config_rejected" {
			t.Fatalf("corrupt backup rollback = %d %s", status, raw)
		}
		assertConfigWriteFile(t, f.path, candidateRaw)
		if _, err := os.Stat(f.path + ".bad"); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("rejected corrupt rollback created .bad: %v", err)
		}
		assertNoConfigWriteTempFiles(t, f.dir)
	})

	t.Run("rollback IO failure returns 500 internal redacted", func(t *testing.T) {
		f := newConfigManageFixture(t)
		candidateRaw := configManageRaw("debug", manageCandidateToken, f.secretDir)
		status, raw, _ := configWriteRequest(t, http.MethodPut, f.base+"/api/v1/config", f.ownerToken, "", candidateRaw)
		if status != http.StatusOK {
			t.Fatalf("write candidate = %d %s", status, raw)
		}
		originalOps := f.reloader.writeOps
		f.reloader.writeOps = &app.ConfigWriteOps{
			WriteTemp: func(string, string, []byte, os.FileMode) (string, error) {
				return "", errors.New("disk full while writing " + manageResolvedSecret)
			},
		}
		status, raw, _ = configManageRequest(t, http.MethodPost, f.base+"/api/v1/config/rollback", f.ownerToken, "", nil, nil)
		f.reloader.writeOps = originalOps
		if status != http.StatusInternalServerError || decodeJSONErrorCode(t, raw) != "internal" {
			t.Fatalf("io failure rollback = %d %s", status, raw)
		}
		if bytes.Contains(raw, []byte(manageResolvedSecret)) {
			t.Fatalf("io failure leaked resolved secret: %s", raw)
		}
		assertConfigWriteFile(t, f.path, candidateRaw)
		if _, err := os.Stat(f.path + ".bad"); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("io failure left .bad: %v", err)
		}
		assertNoConfigWriteTempFiles(t, f.dir)
	})

	t.Run("concurrent write and rollback serialize with revision conflict", func(t *testing.T) {
		for _, mode := range []string{"write-write", "write-rollback"} {
			t.Run(mode, func(t *testing.T) {
				f := newConfigManageFixture(t)
				initialRev := app.ConfigRevision(f.initialRaw)
				entered := make(chan struct{})
				release := make(chan struct{})
				var once sync.Once
				originalApply := f.reloader.apply
				f.reloader.apply = func(cfg *Config) error {
					once.Do(func() { close(entered) })
					<-release
					return originalApply(cfg)
				}
				candidateA := configManageRaw("debug", manageCandidateToken, f.secretDir)
				candidateB := configManageRaw("warn", "OTHER-TOKEN-555", f.secretDir)
				type result struct {
					status int
					body   []byte
					err    error
				}
				firstDone := make(chan result, 1)
				go func() {
					status, raw, _, err := configManageDo(http.MethodPut, f.base+"/api/v1/config", f.ownerToken, "",
						map[string]string{control.HeaderIfMatch: initialRev}, candidateA)
					firstDone <- result{status, raw, err}
				}()
				select {
				case <-entered:
				case <-time.After(2 * time.Second):
					close(release)
					t.Fatal("first write did not reach apply barrier")
				}
				secondDone := make(chan result, 1)
				go func() {
					if mode == "write-write" {
						status, raw, _, err := configManageDo(http.MethodPut, f.base+"/api/v1/config", f.ownerToken, "",
							map[string]string{control.HeaderIfMatch: initialRev}, candidateB)
						secondDone <- result{status, raw, err}
						return
					}
					status, raw, _, err := configManageDo(http.MethodPost, f.base+"/api/v1/config/rollback", f.ownerToken, "",
						map[string]string{control.HeaderIfMatch: initialRev}, nil)
					secondDone <- result{status, raw, err}
				}()
				close(release)
				first := <-firstDone
				if first.err != nil || first.status != http.StatusOK {
					t.Fatalf("first request = %d err=%v body=%s", first.status, first.err, first.body)
				}
				second := <-secondDone
				if second.err != nil || second.status != http.StatusConflict ||
					decodeJSONErrorCode(t, second.body) != "revision_conflict" {
					t.Fatalf("second request = %d err=%v body=%s", second.status, second.err, second.body)
				}
				assertConfigWriteFile(t, f.path, candidateA)
				assertConfigWriteFile(t, f.path+".bak", f.initialRaw)
				if _, err := os.Stat(f.path + ".bad"); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("conflicting %s created .bad: %v", mode, err)
				}
				assertNoConfigWriteTempFiles(t, f.dir)
				if f.rec.count() != 1 || f.reloader.CurrentConfig().Logging.Level != "debug" {
					t.Fatalf("final runtime apply=%d logging=%+v", f.rec.count(), f.reloader.CurrentConfig().Logging)
				}
			})
		}
	})
}
