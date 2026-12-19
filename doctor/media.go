package doctor

import (
	"context"
	"errors"
	"strings"

	"github.com/KomeiDiSanXian/remilia/v2/media"
)

// MediaConfig 是 doctor 需要的媒体缓存后端快照（#432）。
type MediaConfig struct {
	Enabled     bool
	Backend     string
	ObjectStore media.ObjectStoreConfig
	// ConfigErr 是凭据文件/静态配置投影错误（不含密钥内容）。
	ConfigErr string
	// KeyCheck 可选：扫描媒体缓存对象的 key 分布（#583）。offline 时 local
	// 后端不触网，object 后端返回 pending；不包含任何密钥材料。
	KeyCheck func(ctx context.Context, online bool) MediaKeyStatus
}

// MediaKeyStatus 是媒体缓存 key 分布诊断投影（#583，不含密钥材料）。
type MediaKeyStatus struct {
	Checked           bool
	Pending           bool
	ActiveKeyID       string
	KeyIDs            []string
	Scanned           int
	Plaintext         int
	LegacyFormat      int
	OldKeyObjects     int
	UnknownKeyObjects int
	Errors            int
	Error             string
}

// checkMediaBackend 校验媒体后端配置；离线模式不访问网络，--online 模式对
// 对象存储执行只读 HEAD bucket 探测（凭据/连通性）。
func (s *session) checkMediaBackend(ctx context.Context) Check {
	if s.cfg == nil {
		return unknownCheck("config is unavailable; cannot resolve the media backend")
	}
	m := s.cfg.Media
	if !m.Enabled {
		if strings.EqualFold(strings.TrimSpace(m.Backend), "object") && m.ConfigErr != "" {
			check := failCheck("media object backend config is invalid: %s", m.ConfigErr)
			check.Hint = "fix media.object_store endpoint/bucket/credentials; no secret values are printed"
			return check
		}
		return skipCheck("media cache is disabled")
	}
	keyStatus, keyFailure, keyCheckOK := doctorMediaKeyStatus(ctx, s, m)
	if !keyCheckOK {
		return keyFailure
	}
	if m.Backend != "object" {
		details := map[string]any{}
		attachMediaKeyDetails(details, keyStatus)
		check := passCheck("media backend local has no remote dependency")
		check.Details = details
		return check
	}
	if m.ConfigErr != "" {
		check := failCheck("media object backend config is invalid: %s", m.ConfigErr)
		check.Hint = "fix media.object_store endpoint/bucket/credentials; no secret values are printed"
		return check
	}
	cfg := m.ObjectStore
	if err := media.ValidateObjectStoreConfig(&cfg); err != nil {
		check := failCheck("media object backend config is invalid: %v", err)
		check.Hint = "fix media.object_store endpoint/bucket/credentials; no secret values are printed"
		return check
	}
	details := map[string]any{
		"backend": "object",
		"bucket":  cfg.Bucket,
		"region":  cfg.Region,
		"prefix":  cfg.Prefix,
		"tls":     strings.HasPrefix(strings.ToLower(strings.TrimSpace(cfg.Endpoint)), "https://"),
	}
	attachMediaKeyDetails(details, keyStatus)
	if !s.in.Online {
		check := passCheck("media object backend config is valid (offline; re-run doctor --online to probe connectivity)")
		check.Hint = "doctor --online performs a read-only HEAD bucket probe"
		check.Details = details
		return check
	}
	if s.in.SecretResolveErr != nil {
		check := failCheck("media object backend credentials were not probed: external secret resolution failed: %v", s.in.SecretResolveErr)
		check.Hint = "fix the secret provider/reference reported by the secrets check; no media endpoint request was sent"
		check.Details = details
		return check
	}
	cfg.HTTPClient = s.client
	backend, err := media.NewS3Backend(cfg)
	if err != nil {
		check := failCheck("media object backend config is invalid: %v", err)
		check.Hint = "fix media.object_store endpoint/bucket/credentials; no secret values are printed"
		check.Details = details
		return check
	}
	defer func() { _ = backend.Close() }()
	if err := backend.Health(ctx); err != nil {
		details["failure"] = mediaHealthFailure(err)
		check := failCheck("media object backend health check failed: %v", err)
		switch {
		case errors.Is(err, media.ErrBackendAuth):
			check.Hint = "verify media.object_store credentials (access_key/secret_key or *_file) and bucket permissions"
		case errors.Is(err, media.ErrBackendTimeout):
			check.Hint = "verify network reachability and media.object_store.timeout/--timeout"
		default:
			check.Hint = "verify media.object_store.endpoint, bucket and network reachability"
		}
		check.Details = details
		return check
	}
	attachMediaKeyDetails(details, keyStatus)
	check := passCheck("media object backend reachable (bucket=%s region=%s)", cfg.Bucket, cfg.Region)
	check.Details = details
	return check
}

func doctorMediaKeyStatus(ctx context.Context, s *session, m MediaConfig) (MediaKeyStatus, Check, bool) {
	if m.KeyCheck == nil {
		return MediaKeyStatus{}, Check{}, true
	}
	if ctx == nil {
		ctx = context.Background()
	}
	status := m.KeyCheck(ctx, s.in.Online)
	if status.Error != "" {
		check := failCheck("media encryption key scan failed: %s", status.Error)
		check.Hint = "verify media.encryption keys/secrets and backend connectivity; no key material is printed"
		return status, check, false
	}
	if status.Pending {
		return status, Check{}, true
	}
	if status.OldKeyObjects > 0 || status.UnknownKeyObjects > 0 {
		details := map[string]any{}
		attachMediaKeyDetails(details, status)
		check := failCheck("media cache has %d old-key and %d unknown-key object(s); run remilia media rekey or retain the old key", status.OldKeyObjects, status.UnknownKeyObjects)
		check.Hint = "run remilia media rekey --config <path> --dry-run then apply, or restore the removed key until migration completes"
		check.Details = details
		return status, check, false
	}
	return status, Check{}, true
}

func attachMediaKeyDetails(details map[string]any, status MediaKeyStatus) {
	if details == nil {
		return
	}
	if status.Pending {
		details["key_scan"] = "pending (online required for object backend)"
		return
	}
	if !status.Checked && status.ActiveKeyID == "" && len(status.KeyIDs) == 0 && status.Scanned == 0 {
		return
	}
	if status.ActiveKeyID != "" {
		details["active_key_id"] = status.ActiveKeyID
	}
	if len(status.KeyIDs) > 0 {
		details["key_ids"] = append([]string(nil), status.KeyIDs...)
	}
	if status.Checked {
		details["key_scanned"] = status.Scanned
		details["plaintext_objects"] = status.Plaintext
		details["legacy_format_objects"] = status.LegacyFormat
		details["old_key_objects"] = status.OldKeyObjects
		details["unknown_key_objects"] = status.UnknownKeyObjects
		if status.Errors > 0 {
			details["key_scan_errors"] = status.Errors
		}
	}
}

func mediaHealthFailure(err error) string {
	switch {
	case errors.Is(err, media.ErrBackendAuth):
		return "auth"
	case errors.Is(err, media.ErrBackendTimeout):
		return "timeout"
	case errors.Is(err, media.ErrNotFound):
		return "bucket"
	default:
		return "connection"
	}
}
