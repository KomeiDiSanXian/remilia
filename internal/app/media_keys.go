package app

import (
	"context"
	"errors"
	"os"
	"strings"

	"github.com/KomeiDiSanXian/remilia/v2/media"
)

// ErrMediaKeyScanPending 表示对象存储后端的媒体 key 扫描需要在线访问（--online）。
var ErrMediaKeyScanPending = errors.New("config: media key scan for object backend requires online access")

// MediaKeySummary 返回媒体加密配置的 active key id、全部 key id 与是否配置 keyring。
func (c *Config) MediaKeySummary() (active string, ids []string, configured bool) {
	if c == nil {
		return "", nil, false
	}
	active = c.mediaActiveKeyID()
	if active == "" && c.Media.EncryptKey != "" {
		active = media.LegacyKeyID
	}
	for _, key := range c.Media.Encryption.Keys {
		if id := strings.TrimSpace(key.ID); id != "" {
			ids = append(ids, id)
		}
	}
	if active == "" && len(ids) == 1 {
		active = ids[0]
	}
	if len(ids) > 0 || c.Media.EncryptKey != "" {
		configured = true
	}
	return active, ids, configured
}

// MediaKeyReport 扫描配置的媒体缓存并返回 key 分布；local 后端离线可扫描，
// object 后端离线返回 ErrMediaKeyScanPending，避免 doctor 离线触网。
func (c *Config) MediaKeyReport(ctx context.Context, online bool) (media.KeyReport, error) {
	if c == nil || !c.Media.Enabled() {
		return media.KeyReport{}, nil
	}
	active, ids, _ := c.MediaKeySummary()
	report := media.KeyReport{
		Backend:     c.Media.BackendKind(),
		ActiveKeyID: active,
		KeyIDs:      ids,
	}
	if c.Media.BackendKind() == "object" && !online {
		return report, ErrMediaKeyScanPending
	}
	if c.Media.BackendKind() != "object" {
		if _, err := os.Stat(c.Media.Dir); errors.Is(err, os.ErrNotExist) {
			return report, nil
		} else if err != nil {
			return report, err
		}
		legacyKey, err := c.MediaKey()
		if err != nil {
			return report, err
		}
		ring, err := c.MediaKeyring()
		if err != nil {
			return report, err
		}
		return media.InspectFileKeys(ctx, media.Config{
			Dir:        c.Media.Dir,
			EncryptKey: legacyKey,
			Keyring:    ring,
		})
	}
	cache, err := BuildMedia(c)
	if err != nil {
		return report, err
	}
	if cache == nil {
		return report, nil
	}
	defer func() { _ = cache.Close() }()
	return cache.KeyReport(ctx)
}
