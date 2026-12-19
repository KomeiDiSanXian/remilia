// Command remilia-bench runs the bounded end-to-end runtime load harness
// scenarios and writes machine-readable JSON metadata/metrics (#640).
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/internal/loadtest"
)

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	fs := flag.NewFlagSet("remilia-bench", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	suite := fs.String("suite", "smoke", "scenario suite: smoke, matrix, all, or single")
	out := fs.String("out", "", "write JSON report to file (default stdout)")
	name := fs.String("name", "custom", "scenario name for --suite single")
	accounts := fs.Int("accounts", 1, "account count for --suite single")
	chats := fs.Int("chats", 16, "chats per account for --suite single")
	events := fs.Int("events", 100, "events per account for --suite single")
	rate := fs.Int("rate", 0, "offered events/second per account; 0 = burst")
	workers := fs.Int("workers", 16, "chat workers per account")
	queueSize := fs.Int("queue-size", 64, "chat queue size")
	dispatchQueue := fs.Int("dispatch-queue", 0, "dispatch queue size; 0 = derived from events")
	backend := fs.String("backend", "memory", "memory|wal|fileoutbox|wal+fileoutbox|redis")
	backlog := fs.Bool("backlog", false, "block chat-0 handlers until backlog is built, then measure recovery")
	seed := fs.Uint64("seed", 1, "deterministic load generator seed")
	timeout := fs.Duration("timeout", 60*time.Second, "per-scenario timeout")
	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return 0
		}
		return 2
	}

	scenarios, err := selectScenarios(*suite, loadtest.Scenario{
		Name:             *name,
		Accounts:         *accounts,
		ChatsPerAccount:  *chats,
		EventsPerAccount: *events,
		OfferedPerSecond: *rate,
		Workers:          *workers,
		QueueSize:        *queueSize,
		DispatchQueue:    *dispatchQueue,
		Backend:          loadtest.Backend(*backend),
		Backlog:          *backlog,
		Seed:             *seed,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "remilia-bench: %v\n", err)
		return 2
	}

	opts := loadtest.Options{Timeout: *timeout, Commit: os.Getenv("GITHUB_SHA")}
	if opts.Commit == "" {
		if out, err := exec.Command("git", "rev-parse", "HEAD").Output(); err == nil {
			opts.Commit = strings.TrimSpace(string(out))
		}
	}
	suiteReport, err := loadtest.RunSuite(context.Background(), scenarios, opts)
	if err != nil {
		for _, report := range suiteReport.Reports {
			if report.Error != "" {
				fmt.Fprintf(os.Stderr, "scenario %s failed: %s\n", report.Scenario.Name, report.Error)
			}
		}
		fmt.Fprintf(os.Stderr, "remilia-bench: %v\n", err)
	}
	encoded, marshalErr := jsonx.MarshalIndent(suiteReport)
	if marshalErr != nil {
		fmt.Fprintf(os.Stderr, "remilia-bench: encode report: %v\n", marshalErr)
		return 1
	}
	encoded = append(encoded, '\n')
	if *out == "" {
		if _, writeErr := os.Stdout.Write(encoded); writeErr != nil {
			fmt.Fprintf(os.Stderr, "remilia-bench: write stdout: %v\n", writeErr)
			return 1
		}
	} else {
		if mkErr := os.MkdirAll(filepath.Dir(*out), 0o755); mkErr != nil && filepath.Dir(*out) != "." {
			fmt.Fprintf(os.Stderr, "remilia-bench: mkdir: %v\n", mkErr)
			return 1
		}
		if writeErr := os.WriteFile(*out, encoded, 0o644); writeErr != nil {
			fmt.Fprintf(os.Stderr, "remilia-bench: write report: %v\n", writeErr)
			return 1
		}
		printSummary(suiteReport)
		fmt.Printf("report written to %s\n", *out)
	}
	if err != nil {
		return 1
	}
	return 0
}

func selectScenarios(suite string, single loadtest.Scenario) ([]loadtest.Scenario, error) {
	switch suite {
	case "smoke":
		return loadtest.SmokeScenarios(), nil
	case "matrix":
		return loadtest.MatrixScenarios(), nil
	case "all":
		all := append([]loadtest.Scenario{}, loadtest.SmokeScenarios()...)
		all = append(all, loadtest.MatrixScenarios()...)
		return all, nil
	case "single":
		single = single.Normalize()
		if err := single.Validate(); err != nil {
			return nil, err
		}
		return []loadtest.Scenario{single}, nil
	default:
		return nil, fmt.Errorf("unknown suite %q (want smoke|matrix|all|single)", suite)
	}
}

func printSummary(report loadtest.SuiteReport) {
	fmt.Printf("go=%s %s/%s cpus=%d gomaxprocs=%d cpu=%q\n",
		report.Metadata.GoVersion, report.Metadata.GOOS, report.Metadata.GOARCH,
		report.Metadata.NumCPU, report.Metadata.GOMAXPROCS, report.Metadata.CPUModel)
	for _, r := range report.Reports {
		if r.Skipped {
			fmt.Printf("%-28s SKIPPED %s\n", r.Scenario.Name, r.SkipReason)
			continue
		}
		if r.Error != "" {
			fmt.Printf("%-28s ERROR %s\n", r.Scenario.Name, r.Error)
			continue
		}
		fmt.Printf("%-28s events=%d throughput=%.0f/s e2e_ms p50=%.3f p95=%.3f p99=%.3f dispatch_p95=%.3f allocs/event=%.1f recovery_ms=%.3f digest=%s\n",
			r.Scenario.Name, r.EventsHandled, r.ThroughputPerSec,
			r.EndToEndLatency.P50Ms, r.EndToEndLatency.P95Ms, r.EndToEndLatency.P99Ms,
			r.DispatchWait.P95Ms, r.AllocsPerEvent, r.RecoveryMs, r.PlanDigest[:12])
	}
}
