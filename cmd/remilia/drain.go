package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/control"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

// drainOptions 是 remilia drain 的命令行参数。
type drainOptions struct {
	ConfigPath     string
	Account        string
	Admin          string
	Token          string
	IdempotencyKey string
	Timeout        time.Duration
}

// parseDrainArgs 解析 remilia drain 的参数；helper 单独抽出便于测试。
func parseDrainArgs(args []string, stderr io.Writer) (drainOptions, error) {
	opts := drainOptions{Timeout: 30 * time.Second}
	fs := flag.NewFlagSet("drain", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&opts.ConfigPath, "config", "config.v2.yaml", "v2 config path (used for admin.listen/admin.token)")
	fs.StringVar(&opts.Account, "account", "", "account to drain: tenant/platform/account")
	fs.StringVar(&opts.Admin, "admin", "", "override admin listen address (host:port)")
	fs.StringVar(&opts.Token, "token", "", "override admin bearer token (default: admin.token or first operator/owner token)")
	fs.StringVar(&opts.IdempotencyKey, "idempotency-key", "", "optional Idempotency-Key header for safe retries")
	fs.DurationVar(&opts.Timeout, "timeout", 30*time.Second, "drain timeout")
	fs.Usage = func() {
		fmt.Fprintln(stderr, "usage: remilia drain --account tenant/platform/account [--config path] [--admin host:port] [--token token] [--idempotency-key key] [--timeout 30s]")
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

// runDrainCommand 通过 admin API 触发账号 drain，返回进程退出码：
// 0 = 成功，1 = drain 失败，2 = 用法/配置错误。
//
// drain 必须由持有租约的进程执行；CLI 只负责把请求送到该节点的 admin API，
// 不直接操作租约，避免绕过程序内的排空顺序。
func runDrainCommand(args []string, stdout, stderr io.Writer) int {
	opts, err := parseDrainArgs(args, stderr)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		fmt.Fprintf(stderr, "drain: %v\n", err)
		return 2
	}
	account, _ := identity.ParseKey(opts.Account)

	adminAddr := opts.Admin
	token := opts.Token
	// 未传 -token 时回退到配置文件中的 admin.token 或首条 operator/owner token；
	// 即使显式传了 -admin，也仍可复用同一份配置里的默认 token。
	if adminAddr == "" || token == "" {
		cfg, loadErr := LoadConfig(opts.ConfigPath)
		if loadErr != nil {
			if adminAddr == "" {
				fmt.Fprintf(stderr, "drain: load config: %v\n", loadErr)
				return 2
			}
		} else {
			if adminAddr == "" {
				adminAddr = cfg.Admin.Listen
			}
			if token == "" {
				token = cfg.AdminOperatorToken()
			}
		}
	}
	if adminAddr == "" {
		fmt.Fprintln(stderr, "drain: admin.listen is not configured; start the node with admin.listen or pass --admin")
		return 2
	}

	endpoint := drainEndpoint(adminAddr, account)
	ctx, cancel := context.WithTimeout(context.Background(), opts.Timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, nil)
	if err != nil {
		fmt.Fprintf(stderr, "drain: request: %v\n", err)
		return 2
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if opts.IdempotencyKey != "" {
		req.Header.Set(control.HeaderIdempotencyKey, opts.IdempotencyKey)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		fmt.Fprintf(stderr, "drain: %v\n", err)
		return 1
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		fmt.Fprintf(stderr, "drain: read response: %v\n", err)
		return 1
	}

	var result control.DrainResponse
	decodeErr := jsonx.Unmarshal(body, &result)
	if resp.StatusCode != http.StatusOK {
		if decodeErr == nil && result.Error != "" {
			fmt.Fprintf(stderr, "drain %s failed: %s\n", account.Key(), result.Error)
		} else {
			fmt.Fprintf(stderr, "drain %s failed: HTTP %d: %s\n", account.Key(), resp.StatusCode, strings.TrimSpace(string(body)))
		}
		return 1
	}
	if decodeErr != nil {
		fmt.Fprintf(stderr, "drain: decode response: %v\n", decodeErr)
		return 1
	}
	fmt.Fprintf(stdout, "drained %s in %.3fs (epoch=%d next_epoch=%d phase=%s)\n",
		account.Key(), result.Result.DurationSeconds, result.Result.Epoch, result.Result.NextEpoch, result.Result.Phase)
	return 0
}

// drainEndpoint 把 admin 监听地址与账号 key 组合成 drain URL。
//
// 监听在 0.0.0.0/::/:port 时客户端改用回环地址；账号 key 的三段分别转义，
// 与 control 的三个 path value 匹配。
func drainEndpoint(adminAddr string, account identity.AccountRef) string {
	host := adminAddr
	if parsedHost, port, err := net.SplitHostPort(adminAddr); err == nil {
		if parsedHost == "" || parsedHost == "0.0.0.0" || parsedHost == "::" {
			parsedHost = "127.0.0.1"
		}
		host = net.JoinHostPort(parsedHost, port)
	}
	return "http://" + host + "/api/v1/accounts/" +
		url.PathEscape(account.Tenant) + "/" +
		url.PathEscape(account.Platform) + "/" +
		url.PathEscape(account.Account) + "/drain"
}
