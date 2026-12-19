package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/control"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

type cliErrorResponse struct {
	Error string `json:"error"`
	Code  string `json:"code,omitempty"`
}

// adminCLIOptions 是运维 CLI 子命令共享的 admin 连接参数。
type adminCLIOptions struct {
	ConfigPath string
	Admin      string
	Token      string
	Timeout    time.Duration
}

// adminBaseURL 把 admin 监听地址规整为 http://host:port 基址。
func adminBaseURL(adminAddr string) string {
	addr := strings.TrimSpace(adminAddr)
	if strings.HasPrefix(addr, "http://") || strings.HasPrefix(addr, "https://") {
		return strings.TrimRight(addr, "/")
	}
	host := addr
	if parsedHost, port, err := net.SplitHostPort(addr); err == nil {
		if parsedHost == "" || parsedHost == "0.0.0.0" || parsedHost == "::" {
			parsedHost = "127.0.0.1"
		}
		host = net.JoinHostPort(parsedHost, port)
	}
	return "http://" + host
}

// resolveAdminTarget 根据显式参数与配置文件解析 admin 基址与 token。
func resolveAdminTarget(opts adminCLIOptions, viewer bool) (baseURL, token string, cfg *Config, err error) {
	adminAddr := strings.TrimSpace(opts.Admin)
	token = strings.TrimSpace(opts.Token)
	if adminAddr == "" || token == "" {
		loaded, loadErr := LoadConfig(opts.ConfigPath)
		if loadErr != nil {
			if adminAddr == "" {
				return "", "", nil, fmt.Errorf("load config: %w", loadErr)
			}
		} else {
			cfg = loaded
			if adminAddr == "" {
				adminAddr = loaded.Admin.Listen
			}
			if token == "" {
				if viewer {
					token = loaded.AdminViewerToken()
				} else {
					token = loaded.AdminOperatorToken()
				}
			}
		}
	}
	if adminAddr == "" {
		return "", "", cfg, errors.New("admin.listen is not configured; start the node with admin.listen or pass --admin")
	}
	return adminBaseURL(adminAddr), token, cfg, nil
}

// adminHTTPClient 构造有超时的独立 HTTP client（不依赖全局默认状态）。
func adminHTTPClient() *http.Client {
	return &http.Client{Timeout: 30 * time.Second}
}

// adminErrorFromBody 从错误响应中提取可读错误文本。
func adminErrorFromBody(status int, body []byte) string {
	var resp cliErrorResponse
	if err := jsonx.Unmarshal(body, &resp); err == nil && resp.Error != "" {
		if resp.Code != "" {
			return fmt.Sprintf("%s (%s)", resp.Error, resp.Code)
		}
		return resp.Error
	}
	text := strings.TrimSpace(string(body))
	if text == "" {
		return fmt.Sprintf("HTTP %d", status)
	}
	if len(text) > 300 {
		text = text[:300]
	}
	return fmt.Sprintf("HTTP %d: %s", status, text)
}

// doAdminRequest 发送一次 admin JSON/HTTP 请求并读取有界响应体。
func doAdminRequest(ctx context.Context, client *http.Client, method, url, token, idempotencyKey string, body io.Reader) (status int, header http.Header, raw []byte, err error) {
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return 0, nil, nil, err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if idempotencyKey != "" {
		req.Header.Set(control.HeaderIdempotencyKey, idempotencyKey)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if client == nil {
		client = adminHTTPClient()
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, nil, err
	}
	defer resp.Body.Close()
	const maxAdminResponseBytes = 16 << 20
	raw, err = io.ReadAll(io.LimitReader(resp.Body, maxAdminResponseBytes+1))
	if err != nil {
		return resp.StatusCode, resp.Header, nil, fmt.Errorf("read response: %w", err)
	}
	if len(raw) > maxAdminResponseBytes {
		return resp.StatusCode, resp.Header, nil, errors.New("admin response exceeds 16 MiB")
	}
	return resp.StatusCode, resp.Header, raw, nil
}
