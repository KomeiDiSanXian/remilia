package main

import (
	"bytes"
	"log"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/secret"
)

func TestLogManagerRedactsSecretsAcrossConsoleFileRingAndStdLog(t *testing.T) {
	const sentinel = "LOG-SENTINEL-VALUE-429"
	const multiline = "MULTI\nLINE-SENTINEL-429"
	const rotated = "ROTATED-LOG-SENTINEL-429"
	dir := t.TempDir()
	logPath := filepath.Join(dir, "remilia.log")
	var console, ring bytes.Buffer
	reg := secret.NewRegistry(sentinel, multiline)
	mgr, err := newLogManagerWithRedactor(LoggingConfig{Level: "debug", Format: "json", File: logPath}, &console, &ring, reg)
	if err != nil {
		t.Fatalf("newLogManagerWithRedactor: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	oldOut := log.Writer()
	t.Cleanup(func() { log.SetOutput(oldOut) })
	log.SetOutput(mgr.Writer())

	logger := mgr.Logger()
	logger.Info("message with "+sentinel, "attr", sentinel, "multi", multiline)
	log.Println("stdlib message", sentinel)
	reg.Add(rotated)
	logger.Error("rotated value", slog.String("secret", rotated))

	fileRaw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("ReadFile log: %v", err)
	}
	outputs := map[string]string{
		"console": console.String(),
		"ring":    ring.String(),
		"file":    string(fileRaw),
	}
	for name, output := range outputs {
		for _, secret := range []string{sentinel, multiline, "LINE-SENTINEL-429", rotated} {
			if strings.Contains(output, secret) {
				t.Fatalf("%s output leaked %q: %s", name, secret, output)
			}
		}
		if !strings.Contains(output, "<redacted>") {
			t.Fatalf("%s output missing redaction marker: %s", name, output)
		}
	}
}
