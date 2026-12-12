package main

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

func TestLoadConfigLoggingDefaults(t *testing.T) {
	cfg, err := LoadConfig(writeConfig(t, `
accounts:
  - account: "10001"
    onebot: {listen: "127.0.0.1:8080"}
`))
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.Logging.Level != "info" || cfg.Logging.Format != "text" || cfg.Logging.File != "" || cfg.Logging.AddSource {
		t.Fatalf("unexpected logging defaults: %+v", cfg.Logging)
	}
	if cfg.Reload.Enabled || cfg.Reload.Interval != "2s" {
		t.Fatalf("unexpected reload defaults: %+v", cfg.Reload)
	}
}

func TestLoadConfigLoggingValidation(t *testing.T) {
	base := `
accounts:
  - account: "10001"
    onebot: {listen: "127.0.0.1:8080"}
`
	cases := []struct {
		name string
		body string
		ok   bool
	}{
		{
			name: "debug-json-file",
			body: base + `
logging:
  level: DEBUG
  format: json
  file: logs/remilia.log
  add_source: true
`,
			ok: true,
		},
		{
			name: "warn-text",
			body: base + `
logging: {level: warn, format: text}
`,
			ok: true,
		},
		{
			name: "bad-level",
			body: base + `
logging: {level: verbose}
`,
		},
		{
			name: "bad-format",
			body: base + `
logging: {format: xml}
`,
		},
		{
			name: "unknown-field",
			body: base + `
logging: {level: info, colour: true}
`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := LoadConfig(writeConfig(t, tc.body))
			if tc.ok {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if tc.name == "debug-json-file" {
					if cfg.Logging.Level != "debug" || cfg.Logging.Format != "json" || !cfg.Logging.AddSource {
						t.Fatalf("logging not normalized: %+v", cfg.Logging)
					}
				}
				return
			}
			if err == nil {
				t.Fatal("expected validation error")
			}
		})
	}
}

func TestParseLogLevel(t *testing.T) {
	cases := map[string]slog.Level{
		"":      slog.LevelInfo,
		"DEBUG": slog.LevelDebug,
		"info":  slog.LevelInfo,
		"warn":  slog.LevelWarn,
		"ERROR": slog.LevelError,
	}
	for input, want := range cases {
		got, err := parseLogLevel(input)
		if err != nil {
			t.Fatalf("parseLogLevel(%q): %v", input, err)
		}
		if got != want {
			t.Fatalf("parseLogLevel(%q) = %v, want %v", input, got, want)
		}
	}
	if _, err := parseLogLevel("trace"); err == nil {
		t.Fatal("unsupported level should fail")
	}
}

// TestLogManagerJSONOutputAndFile 覆盖 JSON 形状、source 字段与文件创建。
func TestLogManagerJSONOutputAndFile(t *testing.T) {
	dir := t.TempDir()
	console := &bytes.Buffer{}
	logPath := filepath.Join(dir, "nested", "remilia.log")
	m, err := newLogManager(LoggingConfig{
		Level:     "info",
		Format:    "json",
		File:      logPath,
		AddSource: true,
	}, console, nil)
	if err != nil {
		t.Fatalf("newLogManager: %v", err)
	}
	defer func() { _ = m.Close() }()

	m.Logger().Info("hello", "k", "v")

	line := strings.TrimSpace(console.String())
	if line == "" {
		t.Fatal("console output is empty")
	}
	var record map[string]any
	if err := jsonx.Unmarshal([]byte(line), &record); err != nil {
		t.Fatalf("console output is not JSON: %v\n%s", err, line)
	}
	if record["level"] != "INFO" || record["msg"] != "hello" || record["k"] != "v" {
		t.Fatalf("unexpected JSON record: %+v", record)
	}
	if _, ok := record["time"]; !ok {
		t.Fatalf("JSON record missing time: %+v", record)
	}
	if _, ok := record["source"]; !ok {
		t.Fatalf("JSON record missing source: %+v", record)
	}

	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read log file: %v", err)
	}
	if !strings.Contains(string(raw), `"msg":"hello"`) {
		t.Fatalf("log file missing entry:\n%s", raw)
	}
}

func TestLogManagerLevelFilteringAndTextFormat(t *testing.T) {
	console := &bytes.Buffer{}
	m, err := newLogManager(LoggingConfig{Level: "warn", Format: "text"}, console, nil)
	if err != nil {
		t.Fatalf("newLogManager: %v", err)
	}
	defer func() { _ = m.Close() }()

	m.Logger().Debug("debug-hidden")
	m.Logger().Info("info-hidden")
	m.Logger().Warn("warn-visible")

	out := console.String()
	if strings.Contains(out, "hidden") {
		t.Fatalf("below-threshold records leaked:\n%s", out)
	}
	if !strings.Contains(out, "warn-visible") || !strings.Contains(out, "WARN") {
		t.Fatalf("warn record missing:\n%s", out)
	}
}

// TestLogManagerApplySwapsExistingLogger 确认热加载后旧 logger 与派生 logger
// 都使用新的 level/format，不需要重新注入。
func TestLogManagerApplySwapsExistingLogger(t *testing.T) {
	console := &bytes.Buffer{}
	m, err := newLogManager(LoggingConfig{Level: "error", Format: "text"}, console, nil)
	if err != nil {
		t.Fatalf("newLogManager: %v", err)
	}
	defer func() { _ = m.Close() }()

	logger := m.Logger()
	child := logger.With("component", "test")
	logger.Info("before-apply")
	if console.Len() != 0 {
		t.Fatalf("error level logged info output: %s", console.String())
	}

	if err := m.Apply(LoggingConfig{Level: "debug", Format: "json"}); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	logger.Debug("after-apply")
	child.Info("child-apply")

	out := console.String()
	if !strings.Contains(out, `"msg":"after-apply"`) || !strings.Contains(out, `"level":"DEBUG"`) {
		t.Fatalf("old logger did not pick up new level/format:\n%s", out)
	}
	if !strings.Contains(out, `"component":"test"`) {
		t.Fatalf("derived logger lost attrs after swap:\n%s", out)
	}
}

// TestLogManagerApplyFailureKeepsOldConfig 确认日志文件打开失败时旧 handler 继续生效。
func TestLogManagerApplyFailureKeepsOldConfig(t *testing.T) {
	console := &bytes.Buffer{}
	m, err := newLogManager(LoggingConfig{Level: "info", Format: "text"}, console, nil)
	if err != nil {
		t.Fatalf("newLogManager: %v", err)
	}
	defer func() { _ = m.Close() }()

	// 用一个目录当日志文件：os.OpenFile 必然失败。
	if err := m.Apply(LoggingConfig{Level: "info", Format: "json", File: t.TempDir()}); err == nil {
		t.Fatal("Apply should fail when logging.file is a directory")
	}
	m.Logger().Info("still-text")
	out := console.String()
	if !strings.HasPrefix(strings.TrimSpace(out), "time=") {
		t.Fatalf("old text handler was not preserved:\n%s", out)
	}
	if m.Config().Format != "text" {
		t.Fatalf("config changed after failed apply: %+v", m.Config())
	}
}

// TestLogManagerStdlibWriter 覆盖标准库 log 与环形缓冲的复用与热加载。
func TestLogManagerStdlibWriter(t *testing.T) {
	console := &bytes.Buffer{}
	ring := &bytes.Buffer{}
	dir := t.TempDir()
	logPath := filepath.Join(dir, "stdlib.log")
	m, err := newLogManager(LoggingConfig{Level: "info", Format: "text", File: logPath}, console, ring)
	if err != nil {
		t.Fatalf("newLogManager: %v", err)
	}
	defer func() { _ = m.Close() }()

	if _, err := m.Write([]byte("first-line\n")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if !strings.Contains(console.String(), "first-line") || !strings.Contains(ring.String(), "first-line") {
		t.Fatalf("stdlib sink missing output: console=%q ring=%q", console.String(), ring.String())
	}

	if err := m.Apply(LoggingConfig{Level: "debug", Format: "text", File: logPath}); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if _, err := m.Write([]byte("second-line\n")); err != nil {
		t.Fatalf("Write after apply: %v", err)
	}
	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read log file: %v", err)
	}
	if !strings.Contains(string(raw), "second-line") || !strings.Contains(string(raw), "first-line") {
		t.Fatalf("log file missing output:\n%s", raw)
	}
}

func TestNewLogManagerRejectsInvalidConfig(t *testing.T) {
	if _, err := newLogManager(LoggingConfig{Level: "trace"}, nil, nil); err == nil {
		t.Fatal("invalid level should fail")
	}
	if _, err := newLogManager(LoggingConfig{Format: "xml"}, nil, nil); err == nil {
		t.Fatal("invalid format should fail")
	}
}
