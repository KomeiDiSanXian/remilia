package doctor

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"strings"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

const (
	telegramDefaultBase = "https://api.telegram.org"
	qqDefaultTokenURL   = "https://api.bot.qq.com/app/getAppAccessToken"
)

// checkCredentials 在 --online 模式下探测平台凭据；离线模式直接跳过。
func (s *session) checkCredentials(ctx context.Context) Check {
	accounts, skip := s.accountScope()
	if skip != nil {
		return *skip
	}
	if !s.in.Online {
		check := skipCheck("platform credentials are not probed in offline mode")
		check.Hint = "re-run with --online; probes only read identity and never open an event gateway"
		return check
	}
	if len(accounts) == 0 {
		return skipCheck("no accounts configured")
	}
	if s.in.SecretResolveErr != nil {
		check := failCheck("platform credentials were not probed: external secret resolution failed: %v", s.in.SecretResolveErr)
		check.Hint = "fix the secret provider/reference reported by the secrets check; no platform request was sent"
		check.Details = map[string]any{
			"mode":              "online",
			"resolution_failed": true,
			"error":             s.in.SecretResolveErr.Error(),
		}
		return check
	}

	entries := make([]any, 0, len(accounts))
	var passed, failed, skipped int
	for _, account := range accounts {
		status, message := s.probeAccount(ctx, account)
		switch status {
		case StatusPass:
			passed++
		case StatusFail:
			failed++
		default:
			skipped++
		}
		entries = append(entries, map[string]any{
			"account":  account.Ref.Key(),
			"platform": account.Ref.Platform,
			"status":   string(status),
			"message":  message,
		})
	}
	details := map[string]any{"mode": "online", "accounts": entries}
	switch {
	case failed > 0:
		check := failCheck("%d of %d account credentials failed", failed, len(accounts))
		check.Hint = "fix the listed tokens/permissions; no secret values are printed in this report"
		check.Details = details
		return check
	case passed > 0:
		check := passCheck("%d of %d account credentials verified (%d skipped)", passed, len(accounts), skipped)
		check.Details = details
		return check
	default:
		check := skipCheck("no account has a supported credential probe")
		check.Hint = "onebot/wechat/terminal have no read-only credential endpoint"
		check.Details = details
		return check
	}
}

func (s *session) probeAccount(ctx context.Context, account Account) (Status, string) {
	platform := account.Ref.Platform
	switch platform {
	case "telegram":
		if account.Telegram.Token == "" {
			return StatusFail, "telegram.token is empty"
		}
		return probeResult(s.probeTelegram(ctx, account.Telegram))
	case "discord":
		if account.Discord.Token == "" {
			return StatusFail, "discord.token is empty"
		}
		return probeResult(s.probeDiscord(ctx, account.Discord))
	case "qq":
		if account.QQ.AppID == "" || account.QQ.AppSecret == "" {
			return StatusFail, "qq.app_id or qq.app_secret is empty"
		}
		return probeResult(s.probeQQ(ctx, account.QQ))
	case "satori":
		if account.Satori.ServerURL == "" {
			return StatusFail, "satori.server_url is empty"
		}
		return probeResult(s.probeSatori(ctx, account.Satori))
	case "milky":
		if account.Milky.BaseURL == "" {
			return StatusFail, "milky.base_url is empty"
		}
		return probeResult(s.probeMilky(ctx, account.Milky))
	default:
		return StatusSkip, fmt.Sprintf("no read-only credential probe for platform %q", platform)
	}
}

func probeResult(message string, err error) (Status, string) {
	if err != nil {
		return StatusFail, err.Error()
	}
	return StatusPass, message
}

// probeTelegram 调用 getMe（只读，不消费 update）。
func (s *session) probeTelegram(ctx context.Context, cfg TelegramCredential) (string, error) {
	base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if base == "" {
		base = telegramDefaultBase
	}
	endpoint := base + "/bot" + cfg.Token + "/getMe"
	status, raw, err := s.request(ctx, http.MethodGet, endpoint, nil, nil)
	if err != nil {
		return "", fmt.Errorf("telegram getMe: %w", err)
	}
	var api struct {
		OK          bool   `json:"ok"`
		ErrorCode   int    `json:"error_code"`
		Description string `json:"description"`
		Result      struct {
			ID       int64  `json:"id"`
			Username string `json:"username"`
			IsBot    bool   `json:"is_bot"`
		} `json:"result"`
	}
	if err := jsonx.Unmarshal(raw, &api); err != nil {
		return "", fmt.Errorf("telegram getMe: HTTP %d (unexpected response body)", status)
	}
	if status != http.StatusOK || !api.OK {
		code := api.ErrorCode
		if code == 0 {
			code = status
		}
		return "", fmt.Errorf("telegram getMe: HTTP %d (error_code=%d) %s", status, code, strings.TrimSpace(api.Description))
	}
	if api.Result.Username != "" {
		return fmt.Sprintf("getMe ok (bot @%s)", api.Result.Username), nil
	}
	return "getMe ok", nil
}

// probeDiscord 调用 /users/@me（只读）。
func (s *session) probeDiscord(ctx context.Context, cfg DiscordCredential) (string, error) {
	endpoint := s.discord + "/users/@me"
	headers := map[string]string{"Authorization": "Bot " + cfg.Token}
	status, raw, err := s.request(ctx, http.MethodGet, endpoint, nil, headers)
	if err != nil {
		return "", fmt.Errorf("discord users/@me: %w", err)
	}
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		return "", fmt.Errorf("discord users/@me: HTTP %d (token rejected)", status)
	}
	if status != http.StatusOK {
		return "", fmt.Errorf("discord users/@me: HTTP %d", status)
	}
	var me struct {
		ID       string `json:"id"`
		Username string `json:"username"`
	}
	if err := jsonx.Unmarshal(raw, &me); err != nil {
		return "", fmt.Errorf("discord users/@me: HTTP %d (unexpected response body)", status)
	}
	if me.Username != "" {
		return fmt.Sprintf("users/@me ok (%s#%s)", me.Username, me.ID), nil
	}
	return "users/@me ok", nil
}

// probeQQ 申请 app access token（只读身份探测，不发送消息）。
func (s *session) probeQQ(ctx context.Context, cfg QQCredential) (string, error) {
	endpoint := strings.TrimSpace(cfg.TokenURL)
	if endpoint == "" {
		endpoint = qqDefaultTokenURL
	}
	body, err := jsonx.Marshal(map[string]string{
		"appId":        cfg.AppID,
		"clientSecret": cfg.AppSecret,
	})
	if err != nil {
		return "", fmt.Errorf("qq token: encode request: %w", err)
	}
	headers := map[string]string{"Content-Type": "application/json"}
	status, raw, err := s.request(ctx, http.MethodPost, endpoint, body, headers)
	if err != nil {
		return "", fmt.Errorf("qq token: %w", err)
	}
	var api struct {
		AccessToken string `json:"access_token"`
		Code        int    `json:"code"`
		Message     string `json:"message"`
	}
	_ = jsonx.Unmarshal(raw, &api)
	if status != http.StatusOK || api.AccessToken == "" {
		return "", fmt.Errorf("qq token: HTTP %d (code=%d) %s", status, api.Code, strings.TrimSpace(api.Message))
	}
	return "app access token issued", nil
}

// probeSatori 探测 Satori 事件端点是否可达；不做 WebSocket 升级，不消费事件。
func (s *session) probeSatori(ctx context.Context, cfg SatoriCredential) (string, error) {
	base := strings.TrimRight(strings.TrimSpace(cfg.ServerURL), "/")
	version := strings.TrimSpace(cfg.Version)
	if version == "" {
		version = "v1"
	}
	endpoint := base + "/" + version + "/events"
	var headers map[string]string
	if cfg.Token != "" {
		headers = map[string]string{"Authorization": "Bearer " + cfg.Token}
	}
	status, _, err := s.request(ctx, http.MethodGet, endpoint, nil, headers)
	if err != nil {
		return "", fmt.Errorf("satori events: %w", err)
	}
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return "", fmt.Errorf("satori events: HTTP %d (token rejected)", status)
	case status == http.StatusNotFound:
		return "", fmt.Errorf("satori events: HTTP 404 (check satori.server_url and version)")
	case status >= 500:
		return "", fmt.Errorf("satori events: HTTP %d", status)
	default:
		return fmt.Sprintf("events endpoint reachable (HTTP %d)", status), nil
	}
}

// probeMilky 调用 get_login_info（只读）。
func (s *session) probeMilky(ctx context.Context, cfg MilkyCredential) (string, error) {
	base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	endpoint := base + "/api/get_login_info"
	var headers map[string]string
	if cfg.AccessToken != "" {
		headers = map[string]string{"Authorization": "Bearer " + cfg.AccessToken}
	}
	status, raw, err := s.request(ctx, http.MethodPost, endpoint, []byte("{}"), mergeHeaders(headers, map[string]string{"Content-Type": "application/json"}))
	if err != nil {
		return "", fmt.Errorf("milky get_login_info: %w", err)
	}
	if status != http.StatusOK {
		return "", fmt.Errorf("milky get_login_info: HTTP %d", status)
	}
	var api struct {
		Status  string `json:"status"`
		Retcode int    `json:"retcode"`
		Message string `json:"message"`
		Data    struct {
			UserID int64 `json:"user_id"`
		} `json:"data"`
	}
	if err := jsonx.Unmarshal(raw, &api); err != nil {
		return "", fmt.Errorf("milky get_login_info: HTTP %d (unexpected response body)", status)
	}
	if api.Status != "ok" || api.Retcode != 0 {
		return "", fmt.Errorf("milky get_login_info: retcode=%d %s", api.Retcode, strings.TrimSpace(api.Message))
	}
	if api.Data.UserID != 0 {
		return fmt.Sprintf("get_login_info ok (user_id=%d)", api.Data.UserID), nil
	}
	return "get_login_info ok", nil
}

func mergeHeaders(base, extra map[string]string) map[string]string {
	if len(base) == 0 {
		return extra
	}
	out := make(map[string]string, len(base)+len(extra))
	maps.Copy(out, base)
	maps.Copy(out, extra)
	return out
}

// request 执行一次带超时上下文的 HTTP 请求并限制响应体大小。
// 错误文本可能包含 URL；调用方最终会用 redactor 抹除路径中的凭据。
func (s *session) request(ctx context.Context, method, endpoint string, body []byte, headers map[string]string) (int, []byte, error) {
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, reader)
	if err != nil {
		return 0, nil, err
	}
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		if redirectErr, ok := errors.AsType[*doctorRedirectError](err); ok {
			// guard/caller 拒绝与 Location 解析失败均归一化为固定重定向错误，
			// 去掉 url.Error 中的目标 Location/路径/query，避免进入报告。
			return 0, nil, redirectErr
		}
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return resp.StatusCode, nil, err
	}
	return resp.StatusCode, raw, nil
}
