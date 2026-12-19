package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/control"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/runtime"
)

type resumeOptions struct {
	ConfigPath     string
	Account        string
	Admin          string
	Token          string
	IdempotencyKey string
	Timeout        time.Duration
}

func parseResumeArgs(args []string, stderr io.Writer) (resumeOptions, error) {
	opts := resumeOptions{Timeout: 30 * time.Second}
	fs := flag.NewFlagSet("resume", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&opts.ConfigPath, "config", "config.v2.yaml", "v2 config path (used for admin.listen/admin.token)")
	fs.StringVar(&opts.Account, "account", "", "account to resume: tenant/platform/account")
	fs.StringVar(&opts.Admin, "admin", "", "override admin listen address (host:port)")
	fs.StringVar(&opts.Token, "token", "", "override admin bearer token (default: admin.token or first operator/owner token)")
	fs.StringVar(&opts.IdempotencyKey, "idempotency-key", "", "optional Idempotency-Key header for safe retries")
	fs.DurationVar(&opts.Timeout, "timeout", 30*time.Second, "resume timeout")
	fs.Usage = func() {
		fmt.Fprintln(stderr, "usage: remilia resume --account tenant/platform/account [--config path] [--admin host:port] [--token token] [--idempotency-key key] [--timeout 30s]")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return opts, err
	}
	if fs.NArg() > 0 {
		return opts, fmt.Errorf("unexpected arguments: %s", strings.Join(fs.Args(), " "))
	}
	if opts.Timeout <= 0 {
		return opts, errors.New("--timeout must be positive")
	}
	if _, err := identity.ParseKey(opts.Account); err != nil {
		return opts, fmt.Errorf("--account: %w", err)
	}
	return opts, nil
}

func accountActionEndpoint(adminAddr string, account identity.AccountRef, action string) string {
	return adminBaseURL(adminAddr) + "/api/v1/accounts/" +
		url.PathEscape(account.Tenant) + "/" +
		url.PathEscape(account.Platform) + "/" +
		url.PathEscape(account.Account) + "/" + action
}

// runResumeCommand 通过 admin API 恢复本节点已 drain 的账号（#430）。
// 退出码：0 成功、1 失败/冲突、2 用法或配置错误。
func runResumeCommand(args []string, stdout, stderr io.Writer) int {
	opts, err := parseResumeArgs(args, stderr)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		fmt.Fprintf(stderr, "resume: %v\n", err)
		return 2
	}
	account, _ := identity.ParseKey(opts.Account)
	baseURL, token, _, err := resolveAdminTarget(adminCLIOptions{
		ConfigPath: opts.ConfigPath, Admin: opts.Admin, Token: opts.Token, Timeout: opts.Timeout,
	}, false)
	if err != nil {
		fmt.Fprintf(stderr, "resume: %v\n", err)
		return 2
	}
	ctx, cancel := context.WithTimeout(context.Background(), opts.Timeout)
	defer cancel()
	endpoint := accountActionEndpoint(baseURL, account, "resume")
	status, _, raw, err := doAdminRequest(ctx, adminHTTPClient(), http.MethodPost, endpoint, token, opts.IdempotencyKey, nil)
	if err != nil {
		fmt.Fprintf(stderr, "resume: %v\n", err)
		return 1
	}
	var result control.ResumeResponse
	decodeErr := jsonx.Unmarshal(raw, &result)
	if status != http.StatusOK {
		if decodeErr == nil && result.Error != "" {
			fmt.Fprintf(stderr, "resume %s failed: %s\n", account.Key(), result.Error)
		} else {
			fmt.Fprintf(stderr, "resume %s failed: %s\n", account.Key(), adminErrorFromBody(status, raw))
		}
		return 1
	}
	if decodeErr != nil {
		fmt.Fprintf(stderr, "resume: decode response: %v\n", decodeErr)
		return 1
	}
	phase := result.Result.Phase
	if phase == "" {
		phase = runtime.DrainPhaseRunning
	}
	fmt.Fprintf(stdout, "resumed %s (owned=%t allowed=%t phase=%s epoch=%d)\n",
		account.Key(), result.Result.Owned, result.Result.Allowed, phase, result.Result.Epoch)
	return 0
}

type drainAllOptions struct {
	ConfigPath     string
	Admin          string
	Token          string
	IdempotencyKey string
	Timeout        time.Duration
}

func parseDrainAllArgs(args []string, stderr io.Writer) (drainAllOptions, error) {
	opts := drainAllOptions{Timeout: 60 * time.Second}
	fs := flag.NewFlagSet("drain-all", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&opts.ConfigPath, "config", "config.v2.yaml", "v2 config path (used for admin.listen/admin.token)")
	fs.StringVar(&opts.Admin, "admin", "", "override admin listen address (host:port)")
	fs.StringVar(&opts.Token, "token", "", "override admin bearer token (default: admin.token or first operator/owner token)")
	fs.StringVar(&opts.IdempotencyKey, "idempotency-key", "", "optional Idempotency-Key header for safe retries")
	fs.DurationVar(&opts.Timeout, "timeout", 60*time.Second, "drain-all timeout")
	fs.Usage = func() {
		fmt.Fprintln(stderr, "usage: remilia drain-all [--config path] [--admin host:port] [--token token] [--idempotency-key key] [--timeout 60s]")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return opts, err
	}
	if fs.NArg() > 0 {
		return opts, fmt.Errorf("unexpected arguments: %s", strings.Join(fs.Args(), " "))
	}
	if opts.Timeout <= 0 {
		return opts, errors.New("--timeout must be positive")
	}
	return opts, nil
}

// runDrainAllCommand 通过 admin API 触发节点级 drain-all（#430）。
// 退出码：0 全部成功、1 失败/部分失败、2 用法或配置错误。
func runDrainAllCommand(args []string, stdout, stderr io.Writer) int {
	opts, err := parseDrainAllArgs(args, stderr)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		fmt.Fprintf(stderr, "drain-all: %v\n", err)
		return 2
	}
	baseURL, token, _, err := resolveAdminTarget(adminCLIOptions{
		ConfigPath: opts.ConfigPath, Admin: opts.Admin, Token: opts.Token, Timeout: opts.Timeout,
	}, false)
	if err != nil {
		fmt.Fprintf(stderr, "drain-all: %v\n", err)
		return 2
	}
	ctx, cancel := context.WithTimeout(context.Background(), opts.Timeout)
	defer cancel()
	endpoint := baseURL + "/api/v1/accounts/drain-all"
	status, _, raw, err := doAdminRequest(ctx, adminHTTPClient(), http.MethodPost, endpoint, token, opts.IdempotencyKey, nil)
	if err != nil {
		fmt.Fprintf(stderr, "drain-all: %v\n", err)
		return 1
	}
	var result control.DrainAllResponse
	decodeErr := jsonx.Unmarshal(raw, &result)
	if status != http.StatusOK {
		if decodeErr == nil && result.Error != "" {
			fmt.Fprintf(stderr, "drain-all failed: %s\n", result.Error)
		} else {
			fmt.Fprintf(stderr, "drain-all failed: %s\n", adminErrorFromBody(status, raw))
		}
		return 1
	}
	if decodeErr != nil {
		fmt.Fprintf(stderr, "drain-all: decode response: %v\n", decodeErr)
		return 1
	}
	fmt.Fprintf(stdout, "drained %d account(s)\n", result.Count)
	for _, res := range result.Results {
		fmt.Fprintf(stdout, "  %s phase=%s epoch=%d next_epoch=%d duration=%.3fs\n",
			res.Account.Key(), res.Phase, res.Epoch, res.NextEpoch, res.DurationSeconds)
	}
	return 0
}
