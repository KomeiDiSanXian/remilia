package updater

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

const (
	// maxAssetBytes 是单个归档/校验文件的下载上限。
	maxAssetBytes = 512 << 20
	// maxChecksumsBytes 是 checksums.txt 的读取上限。
	maxChecksumsBytes = 4 << 20
	// maxAttestationOutput 是失败时保留的校验命令输出长度。
	maxAttestationOutput = 1024
)

// httpsRedirectClient 返回 hc 的浅拷贝，并在每一跳重定向前强制要求 HTTPS。
//
// 直接修改共享的 http.Client 会与并发请求竞争，因此每次请求复制客户端并
// 组合既有 CheckRedirect，保留调用方的 Transport/Timeout/Jar（例如测试自签证书）。
func httpsRedirectClient(hc *http.Client) *http.Client {
	if hc == nil {
		hc = http.DefaultClient
	}
	clone := *hc
	prev := hc.CheckRedirect
	clone.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if req == nil || req.URL == nil || !isHTTPS(req.URL.String()) {
			return errors.New("拒绝重定向到非 HTTPS 地址")
		}
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		if prev != nil {
			return prev(req, via)
		}
		return nil
	}
	return &clone
}

// downloadFile 将 rawURL 下载到 dest（.part → rename），并限制大小。
//
// requireHTTPS=true 时在初始地址及每一跳重定向上都强制 HTTPS，防止
// https → http → https 链经明文中间跳转被篡改；测试使用 http://127.0.0.1
// 时由调用方显式关闭 requireHTTPS。
func downloadFile(ctx context.Context, hc *http.Client, rawURL, dest string, requireHTTPS bool) (int64, error) {
	if requireHTTPS && !isHTTPS(rawURL) {
		return 0, errors.New("拒绝非 HTTPS 下载地址")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("User-Agent", "remilia-updater")
	client := hc
	if requireHTTPS {
		client = httpsRedirectClient(hc)
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("下载失败（%s）: %w", redactURL(rawURL), unwrapURLError(err))
	}
	defer resp.Body.Close()

	if requireHTTPS && (resp.Request == nil || resp.Request.URL == nil || !isHTTPS(resp.Request.URL.String())) {
		return 0, errors.New("下载被重定向到非 HTTPS 地址，已拒绝")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return 0, fmt.Errorf("下载失败（%s）: HTTP %d", redactURL(rawURL), resp.StatusCode)
	}
	if resp.ContentLength > maxAssetBytes {
		return 0, fmt.Errorf("下载内容过大（%d 字节，上限 %d）", resp.ContentLength, maxAssetBytes)
	}

	tmp := dest + ".part"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return 0, fmt.Errorf("创建临时文件失败: %w", err)
	}
	cleanup := func() {
		_ = f.Close()
		_ = os.Remove(tmp)
	}
	n, err := io.Copy(f, io.LimitReader(resp.Body, maxAssetBytes+1))
	if err != nil {
		cleanup()
		return 0, fmt.Errorf("写入下载内容失败: %w", err)
	}
	if n > maxAssetBytes {
		cleanup()
		return 0, fmt.Errorf("下载内容过大（上限 %d 字节）", maxAssetBytes)
	}
	if err := f.Sync(); err != nil {
		cleanup()
		return 0, fmt.Errorf("落盘失败: %w", err)
	}
	if err := f.Close(); err != nil {
		cleanup()
		return 0, fmt.Errorf("关闭下载文件失败: %w", err)
	}
	if err := os.Rename(tmp, dest); err != nil {
		_ = os.Remove(tmp)
		return 0, fmt.Errorf("保存下载文件失败: %w", err)
	}
	return n, nil
}

func isHTTPS(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && strings.EqualFold(u.Scheme, "https")
}

// redactURL 去掉 URL 中的 userinfo 与查询串，避免凭据/令牌进入错误文本或日志。
func redactURL(raw string) string {
	parseFailed := false
	if parsed, err := url.Parse(raw); err == nil {
		if parsed.User != nil {
			parsed.User = nil
			raw = parsed.String()
		}
	} else {
		parseFailed = true
	}
	if before, _, ok := strings.Cut(raw, "?"); ok {
		raw = before
	}
	if parseFailed {
		raw = stripMalformedURLUserinfo(raw)
	}
	return raw
}

func stripMalformedURLUserinfo(raw string) string {
	idx := strings.Index(raw, "://")
	prefix := ""
	start := 0
	if idx >= 0 {
		prefix = raw[:idx+3]
		start = idx + 3
	} else if strings.HasPrefix(raw, "//") {
		prefix = "//"
		start = 2
	} else {
		return raw
	}
	tail := raw[start:]
	authority := tail
	suffix := ""
	if end := strings.IndexAny(tail, "/?#"); end >= 0 {
		authority = tail[:end]
		suffix = tail[end:]
	}
	at := strings.LastIndex(authority, "@")
	if at < 0 {
		return raw
	}
	return prefix + authority[at+1:] + suffix
}

// unwrapURLError 去掉 net/url 包装中的完整 URL，避免查询参数或 userinfo 泄漏。
func unwrapURLError(err error) error {
	if urlErr, ok := errors.AsType[*url.Error](err); ok {
		return urlErr.Err
	}
	return err
}

// parseChecksums 解析 goreleaser 的 checksums.txt：
// 每行 `<sha256>  <file>`，兼容 `*file` 与任意空白。
func parseChecksums(r io.Reader) (map[string]string, error) {
	sums := make(map[string]string)
	sc := bufio.NewScanner(io.LimitReader(r, maxChecksumsBytes))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			return nil, fmt.Errorf("checksums.txt 格式错误: %q", line)
		}
		sumHex := fields[0]
		name := strings.TrimPrefix(strings.Join(fields[1:], " "), "*")
		if len(sumHex) != sha256.Size*2 {
			return nil, fmt.Errorf("checksums.txt 哈希长度错误: %q", line)
		}
		if _, err := hex.DecodeString(sumHex); err != nil {
			return nil, fmt.Errorf("checksums.txt 哈希非十六进制: %q", line)
		}
		sums[name] = strings.ToLower(sumHex)
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("读取 checksums.txt 失败: %w", err)
	}
	return sums, nil
}

// verifyFileSHA256 校验文件的 sha256。
func verifyFileSHA256(path, wantHex string) error {
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("打开文件失败: %w", err)
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return fmt.Errorf("计算文件哈希失败: %w", err)
	}
	got := hex.EncodeToString(h.Sum(nil))
	if !strings.EqualFold(got, wantHex) {
		return fmt.Errorf("sha256 校验失败：期望 %s，实际 %s", wantHex, got)
	}
	return nil
}

// verifyAttestation 在配置 attestation_command 时执行来源校验。
//
// 命令形式：`<attestation_command> attestation verify <file> --repo <repo>`。
// 例如 plugins.updater.attestation_command: "gh" 等价于
// `gh attestation verify remilia_Windows_x86_64.zip --repo KomeiDiSanXian/remilia`。
func (p *Plugin) verifyAttestation(ctx context.Context, path string) error {
	fields := strings.Fields(p.cfg.attestationCommand)
	if len(fields) == 0 {
		return nil
	}
	args := append([]string(nil), fields[1:]...)
	args = append(args, "attestation", "verify", path, "--repo", p.cfg.repo)
	runCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	cmd := p.execCommand(runCtx, fields[0], args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		text := strings.TrimSpace(string(out))
		if len(text) > maxAttestationOutput {
			text = text[len(text)-maxAttestationOutput:]
		}
		if text == "" {
			return fmt.Errorf("attestation 校验失败（%s 未找到或退出非零）: %w", fields[0], err)
		}
		return fmt.Errorf("attestation 校验失败（%s）: %v: %s", fields[0], err, text)
	}
	return nil
}
