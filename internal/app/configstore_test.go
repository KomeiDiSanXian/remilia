package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/control"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

func storeTestConfig(level, token string) []byte {
	return []byte(fmt.Sprintf(`logging:
  level: %s
  format: text
accounts:
  - tenant: default
    platform: onebot
    account: "10001"
    onebot:
      listen: "127.0.0.1:8080"
      token: %q
`, level, token))
}

func storeFixture(t *testing.T) (dir, path string, initialRaw []byte, initialCfg *Config, store *ConfigFileStore) {
	t.Helper()
	dir = t.TempDir()
	path = filepath.Join(dir, "config.yaml")
	initialRaw = storeTestConfig("info", "old-onebot-token")
	if err := os.WriteFile(path, initialRaw, 0o640); err != nil {
		t.Fatalf("WriteFile initial: %v", err)
	}
	initialCfg, err := ParseConfig(initialRaw)
	if err != nil {
		t.Fatalf("ParseConfig initial: %v", err)
	}
	store = &ConfigFileStore{Path: path}
	return dir, path, initialRaw, initialCfg, store
}

func assertNoConfigTempFiles(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	for _, entry := range entries {
		if strings.Contains(entry.Name(), ".tmp-") {
			t.Fatalf("stale temp file left behind: %s", entry.Name())
		}
	}
}

func assertFileContent(t *testing.T, path string, want []byte) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile %s: %v", path, err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("file %s content mismatch:\ngot:  %s\nwant: %s", path, got, want)
	}
}

func assertOpErrorKind(t *testing.T, err error, want control.OpErrorKind) {
	t.Helper()
	var op *control.OpError
	if !errors.As(err, &op) {
		t.Fatalf("error %v is not *control.OpError", err)
	}
	if op.Kind != want {
		t.Fatalf("OpError kind = %v, want %v (err=%v)", op.Kind, want, err)
	}
}

func TestConfigFileStoreWritesAtomicallyAndCreatesBackup(t *testing.T) {
	dir, path, initialRaw, initialCfg, store := storeFixture(t)
	nextRaw := storeTestConfig("debug", "new-onebot-token")

	var (
		commits  int
		previous *Config
		applied  *Config
	)
	meta, err := store.Write(context.Background(), nextRaw, initialCfg, func(prev, next *Config, _ ConfigWriteMeta) error {
		commits++
		previous, applied = prev, next
		return nil
	})
	if err != nil {
		t.Fatalf("Write: %v", err)
	}
	if commits != 1 || previous == nil || applied == nil {
		t.Fatalf("commit calls = %d prev=%v next=%v", commits, previous, applied)
	}
	if previous.Logging.Level != "info" || applied.Logging.Level != "debug" {
		t.Fatalf("commit configs = %+v -> %+v", previous.Logging, applied.Logging)
	}
	if got := strings.Join(meta.ChangedSections, ","); got != "logging,accounts" {
		t.Fatalf("changed sections = %q, want logging,accounts", got)
	}
	if got := strings.Join(meta.HotAppliedSections, ","); got != "logging" {
		t.Fatalf("hot applied sections = %q, want logging", got)
	}
	if got := strings.Join(meta.RestartRequired, ","); got != "accounts" {
		t.Fatalf("restart required = %q, want accounts", got)
	}
	assertFileContent(t, path, nextRaw)
	backupPath := path + ".bak"
	assertFileContent(t, backupPath, initialRaw)
	assertNoConfigTempFiles(t, dir)
	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("Stat: %v", err)
		}
		if got := info.Mode().Perm(); got != 0o640 {
			t.Fatalf("target mode = %o, want 640", got)
		}
		backupInfo, err := os.Stat(backupPath)
		if err != nil {
			t.Fatalf("Stat backup: %v", err)
		}
		if got := backupInfo.Mode().Perm(); got != 0o600 {
			t.Fatalf("backup mode = %o, want 600", got)
		}
	}

	byPath := make(map[string]control.ConfigChange, len(meta.Changes))
	for _, change := range meta.Changes {
		byPath[change.Path] = change
	}
	if got := byPath["logging.level"]; got.Previous != "info" || got.Current != "debug" || got.Redacted {
		t.Fatalf("logging.level diff = %+v", got)
	}
	if got := byPath["accounts[0].onebot.token"]; !got.Redacted || got.Previous != configRedactedValue || got.Current != configRedactedValue {
		t.Fatalf("secret diff not redacted: %+v", got)
	}
	rawMeta, err := jsonx.Marshal(meta.Changes)
	if err != nil {
		t.Fatalf("marshal changes: %v", err)
	}
	for _, secret := range []string{"old-onebot-token", "new-onebot-token"} {
		if bytes.Contains(rawMeta, []byte(secret)) {
			t.Fatalf("meta changes leaked %q: %s", secret, rawMeta)
		}
	}

	// 第二次写入只改 token：logging 不再热加载，只有 accounts 需要重启。
	thirdRaw := storeTestConfig("debug", "third-onebot-token")
	meta2, err := store.Write(context.Background(), thirdRaw, applied, func(prev, next *Config, _ ConfigWriteMeta) error {
		commits++
		return nil
	})
	if err != nil {
		t.Fatalf("second Write: %v", err)
	}
	if len(meta2.HotAppliedSections) != 0 || strings.Join(meta2.RestartRequired, ",") != "accounts" {
		t.Fatalf("second write meta = %+v", meta2)
	}
	assertFileContent(t, path, thirdRaw)
	assertFileContent(t, backupPath, nextRaw)
	assertNoConfigTempFiles(t, dir)
}

func TestConfigFileStoreWriteTempFailureLeavesOriginal(t *testing.T) {
	dir, path, initialRaw, initialCfg, store := storeFixture(t)
	store.Ops = ConfigWriteOps{
		WriteTemp: func(string, string, []byte, os.FileMode) (string, error) {
			return "", errors.New("disk full")
		},
	}
	nextRaw := storeTestConfig("debug", "new-token")
	commits := 0
	_, err := store.Write(context.Background(), nextRaw, initialCfg, func(*Config, *Config, ConfigWriteMeta) error {
		commits++
		return nil
	})
	if err == nil {
		t.Fatal("write temp failure should fail")
	}
	assertOpErrorKind(t, err, control.OpInternal)
	if commits != 0 {
		t.Fatalf("commit called %d times after write temp failure", commits)
	}
	assertFileContent(t, path, initialRaw)
	if _, statErr := os.Stat(path + ".bak"); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("backup should not exist before first backup write: %v", statErr)
	}
	assertNoConfigTempFiles(t, dir)
}

func TestConfigFileStoreRenameFailureRollsBackAndRetrySucceeds(t *testing.T) {
	dir, path, initialRaw, initialCfg, store := storeFixture(t)
	nextRaw := storeTestConfig("debug", "new-token")
	renameCalls := 0
	store.Ops = ConfigWriteOps{
		BeforeRename: func(_ string, target string) error {
			renameCalls++
			if target == path && renameCalls == 2 {
				return errors.New("simulated target rename failure")
			}
			return nil
		},
	}
	commits := 0
	_, err := store.Write(context.Background(), nextRaw, initialCfg, func(*Config, *Config, ConfigWriteMeta) error {
		commits++
		return nil
	})
	if err == nil {
		t.Fatal("rename failure should fail")
	}
	assertOpErrorKind(t, err, control.OpInternal)
	if !strings.Contains(err.Error(), "simulated target rename failure") {
		t.Fatalf("error = %v", err)
	}
	if commits != 0 {
		t.Fatalf("commit called %d times after rename failure", commits)
	}
	assertFileContent(t, path, initialRaw)
	assertFileContent(t, path+".bak", initialRaw)
	assertNoConfigTempFiles(t, dir)

	// 恢复文件操作后重试成功，确保回滚不污染后续写入。
	store.Ops = ConfigWriteOps{}
	if _, err := store.Write(context.Background(), nextRaw, initialCfg, func(*Config, *Config, ConfigWriteMeta) error {
		commits++
		return nil
	}); err != nil {
		t.Fatalf("retry Write: %v", err)
	}
	if commits != 1 {
		t.Fatalf("commit calls = %d, want 1", commits)
	}
	assertFileContent(t, path, nextRaw)
	assertFileContent(t, path+".bak", initialRaw)
	assertNoConfigTempFiles(t, dir)
}

func TestConfigFileStoreCommitFailureRollsBackAndRedactsError(t *testing.T) {
	dir, path, initialRaw, initialCfg, store := storeFixture(t)
	nextRaw := storeTestConfig("debug", "new-onebot-token")
	commits := 0
	_, err := store.Write(context.Background(), nextRaw, initialCfg, func(*Config, *Config, ConfigWriteMeta) error {
		commits++
		return fmt.Errorf("apply failed for old-onebot-token and new-onebot-token")
	})
	if err == nil {
		t.Fatal("commit failure should fail")
	}
	assertOpErrorKind(t, err, control.OpConflict)
	if commits != 1 {
		t.Fatalf("commit calls = %d, want 1", commits)
	}
	if strings.Contains(err.Error(), "old-onebot-token") || strings.Contains(err.Error(), "new-onebot-token") {
		t.Fatalf("commit error leaked secret: %v", err)
	}
	if !strings.Contains(err.Error(), configRedactedValue) || !strings.Contains(err.Error(), "apply failed") {
		t.Fatalf("commit error missing redaction/context: %v", err)
	}
	assertFileContent(t, path, initialRaw)
	assertFileContent(t, path+".bak", initialRaw)
	assertNoConfigTempFiles(t, dir)

	// 重试成功（绿色路径）。
	if _, err := store.Write(context.Background(), nextRaw, initialCfg, func(*Config, *Config, ConfigWriteMeta) error {
		commits++
		return nil
	}); err != nil {
		t.Fatalf("retry Write: %v", err)
	}
	if commits != 2 {
		t.Fatalf("commit calls after retry = %d, want 2", commits)
	}
	assertFileContent(t, path, nextRaw)
	assertFileContent(t, path+".bak", initialRaw)
	assertNoConfigTempFiles(t, dir)
}

func TestConfigFileStoreCancellationLeavesFileUnchanged(t *testing.T) {
	t.Run("canceled before write", func(t *testing.T) {
		dir, path, initialRaw, initialCfg, store := storeFixture(t)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		commits := 0
		_, err := store.Write(ctx, storeTestConfig("debug", "new-token"), initialCfg, func(*Config, *Config, ConfigWriteMeta) error {
			commits++
			return nil
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("error = %v, want context.Canceled", err)
		}
		if commits != 0 {
			t.Fatalf("commit called %d times", commits)
		}
		assertFileContent(t, path, initialRaw)
		assertNoConfigTempFiles(t, dir)
	})

	t.Run("canceled via BeforeRename before target replace", func(t *testing.T) {
		dir, path, initialRaw, initialCfg, store := storeFixture(t)
		store.Ops = ConfigWriteOps{
			BeforeRename: func(_ string, target string) error {
				if target == path {
					return context.Canceled
				}
				return nil
			},
		}
		commits := 0
		_, err := store.Write(context.Background(), storeTestConfig("debug", "new-token"), initialCfg, func(*Config, *Config, ConfigWriteMeta) error {
			commits++
			return nil
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("error = %v, want context.Canceled", err)
		}
		if commits != 0 {
			t.Fatalf("commit called %d times", commits)
		}
		assertFileContent(t, path, initialRaw)
		assertNoConfigTempFiles(t, dir)
	})

	t.Run("canceled after target replace rolls back before commit", func(t *testing.T) {
		dir, path, initialRaw, initialCfg, store := storeFixture(t)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		store.Ops = ConfigWriteOps{
			Rename: func(oldPath, newPath string) error {
				if err := os.Rename(oldPath, newPath); err != nil {
					return err
				}
				if newPath == path {
					cancel()
				}
				return nil
			},
		}
		commits := 0
		_, err := store.Write(ctx, storeTestConfig("debug", "new-token"), initialCfg, func(*Config, *Config, ConfigWriteMeta) error {
			commits++
			return nil
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("error = %v, want context.Canceled", err)
		}
		if commits != 0 {
			t.Fatalf("canceled write invoked commit %d times", commits)
		}
		assertFileContent(t, path, initialRaw)
		assertFileContent(t, path+".bak", initialRaw)
		assertNoConfigTempFiles(t, dir)
	})
}

func TestConfigFileStoreMissingOriginalAndStaleTempRecovery(t *testing.T) {
	t.Run("creates new file and removes it on commit failure", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "config.yaml")
		store := &ConfigFileStore{Path: path}
		raw := storeTestConfig("debug", "token-a")
		cfg, err := ParseConfig(raw)
		if err != nil {
			t.Fatalf("ParseConfig: %v", err)
		}
		if _, err := store.Write(context.Background(), raw, cfg, func(*Config, *Config, ConfigWriteMeta) error {
			return errors.New("apply failed")
		}); err == nil {
			t.Fatal("commit failure should fail")
		}
		if _, statErr := os.Stat(path); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("failed new-file write should be removed: %v", statErr)
		}
		if _, statErr := os.Stat(path + ".bak"); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("missing original should not produce backup: %v", statErr)
		}
		assertNoConfigTempFiles(t, dir)
		if _, err := store.Write(context.Background(), raw, cfg, func(*Config, *Config, ConfigWriteMeta) error {
			return nil
		}); err != nil {
			t.Fatalf("new-file Write: %v", err)
		}
		assertFileContent(t, path, raw)
		assertNoConfigTempFiles(t, dir)
	})

	t.Run("stale interrupted temp file is ignored and cleanable", func(t *testing.T) {
		dir, path, initialRaw, initialCfg, store := storeFixture(t)
		stale := filepath.Join(dir, ".config.yaml.tmp-interrupted")
		if err := os.WriteFile(stale, []byte("partial-write"), 0o600); err != nil {
			t.Fatalf("WriteFile stale temp: %v", err)
		}
		nextRaw := storeTestConfig("warn", "next-token")
		if _, err := store.Write(context.Background(), nextRaw, initialCfg, func(*Config, *Config, ConfigWriteMeta) error {
			return nil
		}); err != nil {
			t.Fatalf("Write with stale temp: %v", err)
		}
		assertFileContent(t, path, nextRaw)
		// 原配置始终有效：旧配置可被 ParseConfig 加载，stale 临时文件不影响目标。
		if _, err := ParseConfig(initialRaw); err != nil {
			t.Fatalf("ParseConfig initial: %v", err)
		}
		if _, err := os.Stat(stale); err != nil {
			t.Fatalf("unrelated stale temp should remain for operator cleanup: %v", err)
		}
		if err := os.Remove(stale); err != nil {
			t.Fatalf("Remove stale temp: %v", err)
		}
		assertNoConfigTempFiles(t, dir)
	})
}

func e2eBodyRequest(t *testing.T, method, url, token, key string, body string) (int, []byte, http.Header) {
	t.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if key != "" {
		req.Header.Set(control.HeaderIdempotencyKey, key)
	}
	req.Header.Set("Content-Type", "application/yaml")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return resp.StatusCode, raw, resp.Header
}

// TestConfigWriteControlE2E 用真实 control server + 配置文件持久化（backup）+
// 文件审计/幂等存储覆盖 RBAC、热加载/重启段报告、审计查询、幂等重放与拒绝回滚。
func TestConfigWriteControlE2E(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	initialRaw := storeTestConfig("info", "old-onebot-token")
	if err := os.WriteFile(path, initialRaw, 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	initialCfg, err := ParseConfig(initialRaw)
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	nextRaw := storeTestConfig("debug", "new-onebot-token")

	store := &ConfigFileStore{Path: path}
	var (
		stateMu    sync.Mutex
		currentCfg = initialCfg
		applyCalls int
	)
	applyCount := func() int {
		stateMu.Lock()
		defer stateMu.Unlock()
		return applyCalls
	}
	writeCallback := func(ctx context.Context, raw []byte) (control.ConfigWriteResult, error) {
		stateMu.Lock()
		defer stateMu.Unlock()
		meta, err := store.Write(ctx, raw, currentCfg, func(_, next *Config, _ ConfigWriteMeta) error {
			currentCfg = next
			applyCalls++
			return nil
		})
		result := control.ConfigWriteResult{
			ChangedSections: meta.ChangedSections,
			AppliedSections: meta.HotAppliedSections,
			RestartRequired: meta.RestartRequired,
			Changes:         meta.Changes,
			Status:          control.ReloadStatus{RestartRequired: meta.RestartRequired},
		}
		if err != nil {
			return result, err
		}
		result.Persisted = true
		result.Applied = true
		return result, nil
	}

	auditPath := filepath.Join(dir, "audit.jsonl")
	auditStore, err := control.OpenFileAuditLog(auditPath)
	if err != nil {
		t.Fatalf("OpenFileAuditLog: %v", err)
	}
	t.Cleanup(func() { _ = auditStore.Close() })
	idempotencyStore, err := control.OpenFileIdempotencyStore(filepath.Join(dir, "idempotency.json"), time.Hour)
	if err != nil {
		t.Fatalf("OpenFileIdempotencyStore: %v", err)
	}
	const (
		viewerToken   = "e2e-viewer-token"
		operatorToken = "e2e-operator-token"
		ownerToken    = "e2e-owner-token"
	)
	server, err := control.New(control.Config{
		Node: "node-config-e2e",
		Addr: "127.0.0.1:0",
		Tokens: []control.TokenRule{
			{Name: "viewer", Token: viewerToken, Role: control.RoleViewer},
			{Name: "operator", Token: operatorToken, Role: control.RoleOperator},
			{Name: "owner", Token: ownerToken, Role: control.RoleOwner},
		},
		AuditStore:  auditStore,
		Idempotency: idempotencyStore,
		ConfigWrite: writeCallback,
	})
	if err != nil {
		t.Fatalf("control.New: %v", err)
	}
	if err := server.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = server.Stop(ctx)
	})
	base := "http://" + server.Addr()

	// viewer/operator 均不能写入配置。
	for _, token := range []string{viewerToken, operatorToken} {
		status, raw, _ := e2eBodyRequest(t, http.MethodPut, base+"/api/v1/config", token, "", string(nextRaw))
		if status != http.StatusForbidden {
			t.Fatalf("token %s write = %d %s", token, status, raw)
		}
	}
	if got := applyCount(); got != 0 {
		t.Fatalf("denied writes applied config %d times", got)
	}

	// owner 使用 Idempotency-Key 持久化合法配置。
	status, raw, header := e2eBodyRequest(t, http.MethodPut, base+"/api/v1/config", ownerToken, "e2e-config-1", string(nextRaw))
	if status != http.StatusOK {
		t.Fatalf("owner write = %d %s", status, raw)
	}
	var response control.MutationResponse
	if err := jsonx.Unmarshal(raw, &response); err != nil {
		t.Fatalf("decode response: %v (%s)", err, raw)
	}
	if response.ConfigWrite == nil || !response.ConfigWrite.Persisted || !response.ConfigWrite.Applied {
		t.Fatalf("config_write response = %+v", response.ConfigWrite)
	}
	if got := strings.Join(response.ConfigWrite.AppliedSections, ","); got != "logging" {
		t.Fatalf("applied_sections = %q, want logging", got)
	}
	if got := strings.Join(response.ConfigWrite.RestartRequired, ","); got != "accounts" {
		t.Fatalf("restart_required = %q, want accounts", got)
	}
	if len(response.ConfigWrite.Changes) == 0 {
		t.Fatal("response missing redacted changes")
	}
	for _, rawBody := range [][]byte{raw} {
		for _, secret := range []string{"old-onebot-token", "new-onebot-token", ownerToken, viewerToken, operatorToken} {
			if bytes.Contains(rawBody, []byte(secret)) {
				t.Fatalf("response leaked secret %q: %s", secret, rawBody)
			}
		}
	}
	for key, values := range header {
		for _, value := range values {
			for _, secret := range []string{ownerToken, viewerToken, operatorToken, "old-onebot-token", "new-onebot-token"} {
				if strings.Contains(value, secret) {
					t.Fatalf("response header %s leaked %q", key, secret)
				}
			}
		}
	}
	assertFileContent(t, path, nextRaw)
	assertFileContent(t, path+".bak", initialRaw)
	assertNoConfigTempFiles(t, dir)
	if got := applyCount(); got != 1 {
		t.Fatalf("apply calls = %d, want 1", got)
	}

	// 幂等重放：相同 key+payload 返回原响应，不重新写入/应用。
	replayStatus, replayRaw, replayHeader := e2eBodyRequest(t, http.MethodPut, base+"/api/v1/config", ownerToken, "e2e-config-1", string(nextRaw))
	if replayStatus != http.StatusOK || replayHeader.Get(control.HeaderIdempotent) != "true" {
		t.Fatalf("replay = %d headers=%v %s", replayStatus, replayHeader, replayRaw)
	}
	if !bytes.Equal(replayRaw, raw) {
		t.Fatalf("replay body mismatch")
	}
	if got := applyCount(); got != 1 {
		t.Fatalf("replay applied config again: calls=%d", got)
	}

	// 非法 schema 返回 409，磁盘与运行期状态都不变。
	invalidRaw := []byte("logging:\n  level: verbose\naccounts: []\n")
	invalidStatus, invalidBody, _ := e2eBodyRequest(t, http.MethodPut, base+"/api/v1/config", ownerToken, "", string(invalidRaw))
	if invalidStatus != http.StatusConflict {
		t.Fatalf("invalid write = %d %s", invalidStatus, invalidBody)
	}
	var errorResp struct {
		Error string `json:"error"`
		Code  string `json:"code"`
	}
	if err := jsonx.Unmarshal(invalidBody, &errorResp); err != nil {
		t.Fatalf("decode error: %v", err)
	}
	if errorResp.Code != "config_rejected" {
		t.Fatalf("invalid error = %+v", errorResp)
	}
	assertFileContent(t, path, nextRaw)
	assertFileContent(t, path+".bak", initialRaw)
	assertNoConfigTempFiles(t, dir)
	if got := applyCount(); got != 1 {
		t.Fatalf("invalid write applied config: calls=%d", got)
	}
	stateMu.Lock()
	if currentCfg.Logging.Level != "debug" || currentCfg.Accounts[0].OneBot.Token != "new-onebot-token" {
		stateMu.Unlock()
		t.Fatalf("runtime config changed after rejected write: %+v", currentCfg)
	}
	stateMu.Unlock()

	// 审计查询与审计文件：config.write 成功/拒绝均有记录且不含密钥。
	logsStatus, logsRaw, _ := e2eBodyRequest(t, http.MethodGet, base+"/api/v1/logs?action=config.write&limit=50", viewerToken, "", "")
	if logsStatus != http.StatusOK {
		t.Fatalf("logs = %d %s", logsStatus, logsRaw)
	}
	var logs struct {
		Events []control.AuditEvent `json:"events"`
	}
	if err := jsonx.Unmarshal(logsRaw, &logs); err != nil {
		t.Fatalf("decode logs: %v", err)
	}
	var sawSuccess, sawDenied, sawRejected bool
	for _, event := range logs.Events {
		switch event.Result {
		case control.AuditResultSuccess:
			sawSuccess = true
			if event.Config == nil || !event.Config.Persisted || len(event.Config.Changes) == 0 {
				t.Fatalf("success audit missing config summary: %+v", event)
			}
		case control.AuditResultDenied:
			sawDenied = true
		case control.AuditResultConflict:
			sawRejected = true
		}
	}
	if !sawSuccess || !sawDenied || !sawRejected {
		t.Fatalf("audit events missing: success=%t denied=%t rejected=%t events=%+v", sawSuccess, sawDenied, sawRejected, logs.Events)
	}
	auditFile, err := os.ReadFile(auditPath)
	if err != nil {
		t.Fatalf("ReadFile audit: %v", err)
	}
	for _, rawBody := range [][]byte{logsRaw, auditFile} {
		for _, secret := range []string{"old-onebot-token", "new-onebot-token", ownerToken, viewerToken, operatorToken} {
			if bytes.Contains(rawBody, []byte(secret)) {
				t.Fatalf("audit/logs leaked secret %q: %s", secret, rawBody)
			}
		}
	}
	if !bytes.Contains(auditFile, []byte(configRedactedValue)) {
		t.Fatalf("audit file missing redaction marker: %s", auditFile)
	}

	// 只读端点保持可用。
	if status, raw, _ := e2eBodyRequest(t, http.MethodGet, base+"/api/v1/accounts", viewerToken, "", ""); status != http.StatusOK {
		t.Fatalf("viewer accounts = %d %s", status, raw)
	}
	if status, _, _ := e2eBodyRequest(t, http.MethodPut, base+"/api/v1/config", "", "", string(nextRaw)); status != http.StatusUnauthorized {
		t.Fatalf("unauthenticated config write = %d, want 401", status)
	}
}
