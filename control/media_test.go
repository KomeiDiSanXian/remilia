package control

import (
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/media"
	"github.com/KomeiDiSanXian/remilia/v2/runtime"
)

// TestMediaMetrics 对应 #238：媒体缓存容量与命中统计进入 /metrics。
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
				InboundAttempts: 4, InboundSuccess: 3, InboundFailures: 1,
				InboundCacheHits: 2, InboundBytes: 2048,
			}
		},
	}
	_, base := startServer(t, cfg)
	status, body := get(t, base+"/metrics", "")
	if status != 200 {
		t.Fatalf("metrics = %d %s", status, body)
	}
	for _, want := range []string{
		`remilia_v2_media_cache_bytes{node="node-a"} 4096`,
		`remilia_v2_media_cache_entries{node="node-a"} 3`,
		`remilia_v2_media_cache_hits_total{node="node-a"} 5`,
		`remilia_v2_media_cache_misses_total{node="node-a"} 2`,
		`remilia_v2_media_cache_evictions_total{node="node-a"} 1`,
		`remilia_v2_media_inbound_downloads_total{node="node-a"} 4`,
		`remilia_v2_media_inbound_download_success_total{node="node-a"} 3`,
		`remilia_v2_media_inbound_download_failures_total{node="node-a"} 1`,
		`remilia_v2_media_inbound_cache_hits_total{node="node-a"} 2`,
		`remilia_v2_media_inbound_download_bytes_total{node="node-a"} 2048`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("metrics missing %q:\n%s", want, body)
		}
	}
}
