package app

import (
	"testing"
	"time"
)

func TestConfigTUIAndPlacementWatchDefaultsAndValidation(t *testing.T) {
	cfg, err := ParseConfig([]byte(placementBase + `
placement:
  watch:
    enabled: true
    dry_run: true
    hysteresis: 4
    cooldown: 2m
    max_moves_per_cycle: 2
tui:
  interval: 500ms
  width: 120
`))
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	watch := cfg.PlacementWatch()
	if !watch.Enabled || !watch.DryRun || watch.Hysteresis != 4 || watch.Cooldown != 2*time.Minute ||
		watch.MaxMovesPerCycle != 2 || watch.Interval != 5*time.Second {
		t.Fatalf("watch config = %+v", watch)
	}
	if cfg.TUI.Interval != "500ms" || cfg.TUI.Width != 120 {
		t.Fatalf("tui config = %+v", cfg.TUI)
	}
	// 默认值：TUI 2s/100，watch 关闭且保守默认。
	defaults, err := ParseConfig([]byte(placementBase))
	if err != nil {
		t.Fatalf("ParseConfig defaults: %v", err)
	}
	if defaults.TUI.Interval != "2s" || defaults.TUI.Width != 100 {
		t.Fatalf("default tui = %+v", defaults.TUI)
	}
	defaultWatch := defaults.PlacementWatch()
	if defaultWatch.Enabled || defaultWatch.Interval != 5*time.Second || defaultWatch.Hysteresis != 3 ||
		defaultWatch.Cooldown != 5*time.Minute || defaultWatch.MaxMovesPerCycle != 1 {
		t.Fatalf("default watch = %+v", defaultWatch)
	}
	defaults.Admin.SSEMaxSubscribers = 8
	defaults.Admin.SSESubscriberBuffer = 4
	defaults.Admin.SSEHeartbeat = "5s"
	// 修改后需重新验证（直接调用内部 validate 需完整配置默认值）。
	if err := defaults.validate(); err != nil {
		t.Fatalf("validate SSE settings: %v", err)
	}

	invalidCases := []struct {
		name string
		body string
	}{
		{"watch bad interval", placementBase + "\nplacement:\n  watch:\n    interval: nope\n"},
		{"watch bad hysteresis", placementBase + "\nplacement:\n  watch:\n    hysteresis: -1\n"},
		{"watch bad cooldown", placementBase + "\nplacement:\n  watch:\n    cooldown: -1s\n"},
		{"watch bad max moves", placementBase + "\nplacement:\n  watch:\n    max_moves_per_cycle: 101\n"},
		{"tui bad interval", placementBase + "\ntui:\n  interval: 10ms\n"},
		{"tui bad width", placementBase + "\ntui:\n  width: 10\n"},
		{"sse bad subscribers", placementBase + "\nadmin:\n  listen: 127.0.0.1:8090\n  sse_max_subscribers: 999\n"},
		{"sse bad heartbeat", placementBase + "\nadmin:\n  listen: 127.0.0.1:8090\n  sse_heartbeat: 1ms\n"},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ParseConfig([]byte(tc.body)); err == nil {
				t.Fatal("config should be rejected")
			}
		})
	}
}

func TestConfigDiffIncludesTUIAndPlacementWatchAsRestartRequired(t *testing.T) {
	base, err := ParseConfig([]byte(placementBase))
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	next := *base
	next.TUI.Width = 140
	next.Placement.Watch.Enabled = true
	next.Placement.Watch.Hysteresis = 5
	changed := ChangedConfigSections(base, &next)
	foundTUI, foundPlacement := false, false
	for _, section := range changed {
		if section == "tui" {
			foundTUI = true
		}
		if section == "placement" {
			foundPlacement = true
		}
	}
	if !foundTUI || !foundPlacement {
		t.Fatalf("changed sections = %v", changed)
	}
	restart := RestartRequiredConfigSections(base, &next)
	foundTUI, foundPlacement = false, false
	for _, section := range restart {
		if section == "tui" {
			foundTUI = true
		}
		if section == "placement" {
			foundPlacement = true
		}
	}
	if !foundTUI || !foundPlacement {
		t.Fatalf("restart required = %v", restart)
	}
}
