package main

import (
	"fmt"
	"strings"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/cassette"
	"github.com/KomeiDiSanXian/remilia/v2/internal/app"
)

type deterministicCLI struct {
	Enabled          bool
	Seed             uint64
	VirtualStart     time.Time
	VirtualEnd       time.Time
	CassetteDir      string
	CassetteMode     cassette.Mode
	CassetteMiss     cassette.MissPolicy
	MaxResponseBytes int64
	MaxRequestBytes  int64
	MaxEntries       int
	RedactHeaders    []string
	RedactQuery      []string
	RedactValues     []string
}

func resolveDeterministicCLI(cfg app.ReplayConfig, opts options, set map[string]bool) (deterministicCLI, error) {
	out := deterministicCLI{
		Enabled:      cfg.Deterministic || opts.deterministic,
		Seed:         cfg.Seed,
		CassetteMode: cassette.ModeOff,
		CassetteMiss: cassette.MissFail,
	}
	if set["seed"] {
		out.Seed = opts.seed
	}
	startRaw := cfg.VirtualStart
	if set["virtual-start"] {
		startRaw = opts.virtualStart
	}
	endRaw := cfg.VirtualEnd
	if set["virtual-end"] {
		endRaw = opts.virtualEnd
	}
	var err error
	if out.VirtualStart, err = parseBoundary(startRaw, false); err != nil {
		return out, fmt.Errorf("--virtual-start: %w", err)
	}
	if out.VirtualEnd, err = parseBoundary(endRaw, true); err != nil {
		return out, fmt.Errorf("--virtual-end: %w", err)
	}
	if !out.VirtualStart.IsZero() && !out.VirtualEnd.IsZero() && out.VirtualEnd.Before(out.VirtualStart) {
		return out, fmt.Errorf("--virtual-end must not be before --virtual-start")
	}

	modeRaw := cfg.Cassette.Mode
	if set["cassette-mode"] {
		modeRaw = opts.cassetteMode
	}
	modeRaw = strings.ToLower(strings.TrimSpace(modeRaw))
	switch modeRaw {
	case "", "off":
		out.CassetteMode = cassette.ModeOff
	case "record":
		out.CassetteMode = cassette.ModeRecord
	case "replay":
		out.CassetteMode = cassette.ModeReplay
	default:
		return out, fmt.Errorf("--cassette-mode must be off|record|replay, got %q", modeRaw)
	}
	missRaw := cfg.Cassette.MissPolicy
	if set["cassette-miss"] {
		missRaw = opts.cassetteMiss
	}
	missRaw = strings.ToLower(strings.TrimSpace(missRaw))
	switch missRaw {
	case "", "fail":
		out.CassetteMiss = cassette.MissFail
	case "record":
		out.CassetteMiss = cassette.MissRecord
	case "passthrough":
		out.CassetteMiss = cassette.MissPassthrough
	case "fallback":
		out.CassetteMiss = cassette.MissFallback
	default:
		return out, fmt.Errorf("--cassette-miss must be fail|record|passthrough|fallback, got %q", missRaw)
	}
	out.CassetteDir = strings.TrimSpace(cfg.Cassette.Dir)
	if set["cassette-dir"] {
		out.CassetteDir = strings.TrimSpace(opts.cassetteDir)
	}
	out.MaxResponseBytes = cfg.Cassette.MaxResponseBytes
	if set["cassette-max-response-bytes"] {
		out.MaxResponseBytes = opts.cassetteMaxResponseBytes
	}
	out.MaxRequestBytes = cfg.Cassette.MaxRequestBytes
	if set["cassette-max-request-bytes"] {
		out.MaxRequestBytes = opts.cassetteMaxRequestBytes
	}
	out.MaxEntries = cfg.Cassette.MaxEntries
	if set["cassette-max-entries"] {
		out.MaxEntries = opts.cassetteMaxEntries
	}
	if out.MaxResponseBytes < 0 {
		return out, fmt.Errorf("--cassette-max-response-bytes must be >= 0")
	}
	if out.MaxRequestBytes < 0 {
		return out, fmt.Errorf("--cassette-max-request-bytes must be >= 0")
	}
	if out.MaxEntries < 0 {
		return out, fmt.Errorf("--cassette-max-entries must be >= 0")
	}
	out.RedactHeaders = append([]string(nil), cfg.Cassette.RedactHeaders...)
	out.RedactQuery = append([]string(nil), cfg.Cassette.RedactQuery...)
	out.RedactValues = append([]string(nil), cfg.Cassette.RedactValues...)
	if out.CassetteMode != cassette.ModeOff && out.CassetteDir == "" {
		return out, fmt.Errorf("--cassette-dir is required for cassette mode %s", out.CassetteMode)
	}
	return out, nil
}

func (c deterministicCLI) openManager() (*cassette.Manager, error) {
	if c.CassetteMode == cassette.ModeOff {
		return nil, nil
	}
	return cassette.New(cassette.Options{
		Dir:              c.CassetteDir,
		Mode:             c.CassetteMode,
		MissPolicy:       c.CassetteMiss,
		MaxResponseBytes: c.MaxResponseBytes,
		MaxRequestBytes:  c.MaxRequestBytes,
		MaxEntries:       c.MaxEntries,
		RedactHeaders:    c.RedactHeaders,
		RedactQuery:      c.RedactQuery,
		RedactValues:     c.RedactValues,
	})
}
