package control

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/media"
	"github.com/KomeiDiSanXian/remilia/v2/runtime"
)

// TestMediaMetrics 对应 #238/#432：媒体缓存容量/命中/错误/GC 统计进入 /metrics。
func TestMediaMetrics(t *testing.T) {
	cfg := Config{
		Node: "node-a",
		Addr: "127.0.0.1:0",
		Accounts: func() []runtime.AccountStatus {
			return nil
		},
		MediaStats: func() media.Stats {
			return media.Stats{
				Entries: 3, Bytes: 4096, Hits: 5, Misses: 2, Evictions: 1,
				Backend: "object", BackendErrors: 4,
				GCRuns: 6, GCRemoved: 7, GCBytes: 1024, GCExpired: 8, GCEvicted: 9, GCOrphans: 10,
				UploadHits: 11, UploadMisses: 12, UploadErrors: 13,
			}
		},
	}
	_, base := startServer(t, cfg)
	status, body := get(t, base+"/metrics", "")
	if status != 200 {
		t.Fatalf("metrics = %d %s", status, body)
	}
	if strings.Contains(body, "remilia_v2_media_old_key_objects") {
		t.Fatalf("media old-key metric emitted without MediaKeyStatus callback:\n%s", body)
	}
	for _, want := range []string{
		`remilia_v2_media_cache_bytes{node="node-a"} 4096`,
		`remilia_v2_media_cache_entries{node="node-a"} 3`,
		`remilia_v2_media_cache_hits_total{node="node-a"} 5`,
		`remilia_v2_media_cache_misses_total{node="node-a"} 2`,
		`remilia_v2_media_cache_evictions_total{node="node-a"} 1`,
		`remilia_v2_media_backend_errors_total{node="node-a"} 4`,
		`remilia_v2_media_gc_runs_total{node="node-a"} 6`,
		`remilia_v2_media_gc_removed_total{node="node-a"} 7`,
		`remilia_v2_media_gc_bytes_total{node="node-a"} 1024`,
		`remilia_v2_media_gc_expired_total{node="node-a"} 8`,
		`remilia_v2_media_gc_evicted_total{node="node-a"} 9`,
		`remilia_v2_media_gc_orphans_total{node="node-a"} 10`,
		`remilia_v2_media_upload_hits_total{node="node-a"} 11`,
		`remilia_v2_media_upload_misses_total{node="node-a"} 12`,
		`remilia_v2_media_upload_errors_total{node="node-a"} 13`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("metrics missing %q:\n%s", want, body)
		}
	}
}

// TestMediaOldKeyObjectsMetric583 验证媒体 at-rest 旧 key 对象数量指标（#583）。
func TestMediaOldKeyObjectsMetric583(t *testing.T) {
	cfg := Config{
		Node: "node-a",
		Addr: "127.0.0.1:0",
		Accounts: func() []runtime.AccountStatus {
			return nil
		},
		MediaStats: func() media.Stats { return media.Stats{Entries: 3, Backend: "local"} },
		MediaKeyStatus: func(context.Context) (media.KeyReport, error) {
			return media.KeyReport{Backend: "local", ActiveKeyID: "k2", OldKeyObjects: 2, LegacyFormat: 1}, nil
		},
	}
	_, base := startServer(t, cfg)
	status, body := get(t, base+"/metrics", "")
	if status != 200 {
		t.Fatalf("metrics = %d %s", status, body)
	}
	if !strings.Contains(body, `remilia_v2_media_old_key_objects{node="node-a"} 2`) {
		t.Fatalf("metrics missing old-key gauge:\n%s", body)
	}
	if strings.Contains(body, "k2") {
		t.Fatalf("metrics leaked key id/secret text:\n%s", body)
	}
}

func TestMediaAdminStatsAndHealth(t *testing.T) {
	stats := media.Stats{
		Entries: 2, Bytes: 2048, MaxBytes: 1 << 20, MaxEntries: 100,
		Hits: 3, Misses: 1, Backend: "object", BackendErrors: 2,
		GCRuns: 1, GCRemoved: 1, GCBytes: 64, GCExpired: 1,
		UploadHits: 4, UploadMisses: 5, UploadErrors: 6,
	}
	cfg := Config{
		Node:     "node-a",
		Addr:     "127.0.0.1:0",
		Accounts: func() []runtime.AccountStatus { return nil },
		MediaStats: func() media.Stats {
			return stats
		},
		MediaHealth: func(context.Context) error { return nil },
	}
	_, base := startServer(t, cfg)

	status, body := get(t, base+"/api/v1/media", "")
	if status != http.StatusOK {
		t.Fatalf("media stats = %d %s", status, body)
	}
	var resp mediaResponse
	if err := jsonx.Unmarshal([]byte(body), &resp); err != nil {
		t.Fatalf("decode media response: %v", err)
	}
	if !resp.Enabled || resp.Backend != "object" || resp.Health != "ok" || resp.Error != "" {
		t.Fatalf("media response = %+v", resp)
	}
	if resp.Stats.Entries != 2 || resp.Stats.Bytes != 2048 || resp.Stats.BackendErrors != 2 ||
		resp.Stats.GCRuns != 1 || resp.Stats.GCRemoved != 1 || resp.Stats.GCBytes != 64 ||
		resp.Stats.UploadHits != 4 || resp.Stats.UploadMisses != 5 || resp.Stats.UploadErrors != 6 {
		t.Fatalf("media stats = %+v", resp.Stats)
	}

	status, body = get(t, base+"/healthz", "")
	if status != http.StatusOK {
		t.Fatalf("healthz = %d %s", status, body)
	}
	var health healthResponse
	if err := jsonx.Unmarshal([]byte(body), &health); err != nil {
		t.Fatalf("decode health: %v", err)
	}
	if health.Media == nil || !health.Media.Enabled || health.Media.Backend != "object" || !health.Media.Healthy || health.Media.Error != "" {
		t.Fatalf("health media = %+v", health.Media)
	}

	// 媒体后端不可用：/healthz 仍 200（缓存是辅助能力），但 media.healthy=false。
	cfg.MediaHealth = func(context.Context) error { return errors.New("media: object store unavailable: HTTP 503") }
	_, failureBase := startServer(t, cfg)
	status, body = get(t, failureBase+"/healthz", "")
	if status != http.StatusOK {
		t.Fatalf("healthz failure = %d %s", status, body)
	}
	health = healthResponse{}
	if err := jsonx.Unmarshal([]byte(body), &health); err != nil {
		t.Fatalf("decode failure health: %v", err)
	}
	if health.Media == nil || health.Media.Healthy || health.Media.Error == "" {
		t.Fatalf("failure health media = %+v", health.Media)
	}
	status, body = get(t, failureBase+"/api/v1/media", "")
	if status != http.StatusOK {
		t.Fatalf("failure media stats = %d %s", status, body)
	}
	resp = mediaResponse{}
	if err := jsonx.Unmarshal([]byte(body), &resp); err != nil {
		t.Fatalf("decode failure media: %v", err)
	}
	if resp.Health != "error" || resp.Error == "" || resp.Stats.Entries != 2 {
		t.Fatalf("failure media response = %+v", resp)
	}
}

func TestMediaAdminDisabledAndAuth(t *testing.T) {
	cfg := Config{
		Node:     "node-a",
		Addr:     "127.0.0.1:0",
		Accounts: func() []runtime.AccountStatus { return nil },
	}
	_, base := startServer(t, cfg)
	status, body := get(t, base+"/api/v1/media", "")
	if status != http.StatusOK {
		t.Fatalf("disabled media stats = %d %s", status, body)
	}
	var resp mediaResponse
	if err := jsonx.Unmarshal([]byte(body), &resp); err != nil {
		t.Fatalf("decode disabled media: %v", err)
	}
	if resp.Enabled || resp.Health != "disabled" {
		t.Fatalf("disabled media response = %+v", resp)
	}
	status, body = get(t, base+"/healthz", "")
	if status != http.StatusOK {
		t.Fatalf("healthz disabled = %d %s", status, body)
	}
	var health healthResponse
	if err := jsonx.Unmarshal([]byte(body), &health); err != nil {
		t.Fatalf("decode health disabled: %v", err)
	}
	if health.Media != nil {
		t.Fatalf("disabled health media = %+v", health.Media)
	}

	// 配置 token 后 /api/v1/media 与其他读端点一样需要鉴权。
	cfg.Tokens = []TokenRule{{Name: "viewer", Token: "secret-token", Role: RoleViewer}}
	cfg.MediaStats = func() media.Stats { return media.Stats{Entries: 1} }
	_, authBase := startServer(t, cfg)
	if status, _ := get(t, authBase+"/api/v1/media", ""); status != http.StatusUnauthorized {
		t.Fatalf("unauthenticated media = %d, want 401", status)
	}
	if status, _ := get(t, authBase+"/api/v1/media", "secret-token"); status != http.StatusOK {
		t.Fatalf("authenticated media = %d, want 200", status)
	}
}
