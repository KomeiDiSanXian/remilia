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
	if m.Backend != "object" {
		return passCheck("media backend local has no remote dependency")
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
	check := passCheck("media object backend reachable (bucket=%s region=%s)", cfg.Bucket, cfg.Region)
	check.Details = details
	return check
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
