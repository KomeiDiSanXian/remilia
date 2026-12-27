package ai

import (
	"context"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/media"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

// TestAIHistoryWatchDependencyRefreshesAcrossLifecycle 验证 ai 通过 WatchDependency
// 跟踪同 scope 的 messagelog 可选依赖：reload 换新实例，disable 不可用，enable 恢复。
func TestAIHistoryWatchDependencyRefreshesAcrossLifecycle(t *testing.T) {
	_, host, _, p := startAIHost(t, map[string]any{
		"provider": "echo", "stream": false, "history_limit": 5, "history_chats": []any{"g"},
	}, nil)
	first := p.historySource()
	if first == nil {
		t.Fatal("historySource() nil after Start, want messagelog dependency")
	}
	ctx := context.Background()
	if err := host.ReloadPlugin(ctx, "messagelog"); err != nil {
		t.Fatalf("ReloadPlugin messagelog: %v", err)
	}
	second := p.historySource()
	if second == nil || second == first {
		t.Fatalf("historySource() after reload = %#v, want new instance", second)
	}
	if err := host.DisablePlugin(ctx, "messagelog"); err != nil {
		t.Fatalf("DisablePlugin messagelog: %v", err)
	}
	if got := p.historySource(); got != nil {
		t.Fatalf("historySource() after disable = %#v, want nil", got)
	}
	if err := host.EnablePlugin(ctx, "messagelog"); err != nil {
		t.Fatalf("EnablePlugin messagelog: %v", err)
	}
	third := p.historySource()
	if third == nil || third == second {
		t.Fatalf("historySource() after enable = %#v, want fresh instance", third)
	}
}

// TestAIHandlesMalformedOptionalServices 验证媒体、工具中心、平台与历史服务为错误类型、
// typed nil 或 nil 时 ai Setup 安全降级。
func TestAIHandlesMalformedOptionalServices(t *testing.T) {
	var nilCache *media.Cache
	cases := map[string]map[string]any{
		"wrong-types": {
			plugin.ServiceMedia:   "bad-media",
			plugin.ServiceAITools: 42,
			"platform":            "not-a-reporter",
			plugin.ServiceOffline: "yes",
		},
		"typed-nil": {
			plugin.ServiceMedia: nilCache,
		},
	}
	for name, services := range cases {
		t.Run(name, func(t *testing.T) {
			_, host, _, p := startAIHost(t, map[string]any{"provider": "echo"}, services)
			if p.media != nil {
				t.Fatalf("media = %#v, want nil", p.media)
			}
			if p.streamSupported {
				t.Fatal("streamSupported = true for malformed platform service")
			}
			if host == nil {
				t.Fatal("host is nil")
			}
		})
	}
}

// TestAIBindHistoryToleratesInvalidMessagelogService 验证手工 Setup Context 下
// messagelog 服务错误类型或 typed nil 安全降级为无历史。
func TestAIBindHistoryToleratesInvalidMessagelogService(t *testing.T) {
	cases := map[string]any{
		"wrong-type": "bad-history",
		"typed-nil":  (*recordingHistoryFake)(nil),
		"nil":        nil,
	}
	for name, service := range cases {
		t.Run(name, func(t *testing.T) {
			p := &Plugin{}
			p.bindHistory(&plugin.Context{Services: map[string]any{"messagelog": service}})
			if p.history != nil {
				t.Fatalf("history = %#v, want nil", p.history)
			}
			if got := p.historySource(); got != nil {
				t.Fatalf("historySource() = %#v, want nil", got)
			}
		})
	}
}
