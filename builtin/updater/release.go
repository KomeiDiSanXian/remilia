package updater

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

const (
	// tagPrefix 是 distribution release 的 tag 前缀；framework tag（v2.x.y）
	// 与 v1 tag 都不参与自更新。
	tagPrefix = "remilia-v"
	// releasePageSize / maxReleasePages 限制分页，避免异常仓库拖住命令。
	releasePageSize = 100
	maxReleasePages = 10
	// maxAPIBody 是 GitHub API 单页响应上限。
	maxAPIBody = 4 << 20
)

var (
	// ErrNoRelease 表示仓库没有可用的 Release。
	ErrNoRelease = errors.New("仓库没有可用的 Release（检查 plugins.updater.repo）")
	// errNoMatchingRelease 表示有 Release，但没有任何 tag/channel 符合策略。
	errNoMatchingRelease = errors.New("没有符合 channel 策略的 distribution Release")
)

// releaseAsset 是 GitHub Release 的一个资产。
type releaseAsset struct {
	Name               string `json:"name"`
	BrowserDownloadURL string `json:"browser_download_url"`
}

// release 是 GitHub Release 的元数据（只保留更新器需要的字段）。
type release struct {
	TagName    string         `json:"tag_name"`
	Draft      bool           `json:"draft"`
	Prerelease bool           `json:"prerelease"`
	Assets     []releaseAsset `json:"assets"`
}

// Asset 按名字查找发布资产。
func (r release) Asset(name string) (releaseAsset, bool) {
	for _, a := range r.Assets {
		if a.Name == name {
			return a, true
		}
	}
	return releaseAsset{}, false
}

// candidate 是匹配 channel 策略的最高版本。
type candidate struct {
	release release
	version plugin.Version
}

// githubClient 是 GitHub Releases API 的极简客户端。
type githubClient struct {
	apiBase      string
	repo         string
	hc           *http.Client
	requireHTTPS bool
	apiToken     string
}

func newGitHubClient(apiBase, repo string, requireHTTPS bool) *githubClient {
	return newGitHubClientWithToken(apiBase, repo, requireHTTPS, "")
}

func newGitHubClientWithToken(apiBase, repo string, requireHTTPS bool, token string) *githubClient {
	return &githubClient{
		apiBase:      strings.TrimRight(apiBase, "/"),
		repo:         repo,
		requireHTTPS: requireHTTPS,
		apiToken:     strings.TrimSpace(token),
		hc: &http.Client{
			Timeout:   30 * time.Second,
			Transport: &http.Transport{Proxy: http.ProxyFromEnvironment},
		},
	}
}

// listReleases 分页列出 Release；GitHub 没有 "distribution latest" 语义，
// 必须自行过滤 framework/v1 tag 并比较 semver。
func (c *githubClient) listReleases(ctx context.Context) ([]release, error) {
	all := make([]release, 0, releasePageSize)
	for page := 1; page <= maxReleasePages; page++ {
		endpoint := fmt.Sprintf("%s/repos/%s/releases?per_page=%d&page=%d",
			c.apiBase, c.repo, releasePageSize, page)
		var batch []release
		if err := c.fetchJSON(ctx, endpoint, &batch); err != nil {
			return nil, err
		}
		all = append(all, batch...)
		if len(batch) < releasePageSize {
			break
		}
	}
	if len(all) == 0 {
		return nil, ErrNoRelease
	}
	return all, nil
}

func (c *githubClient) fetchJSON(ctx context.Context, endpoint string, out any) error {
	if c.requireHTTPS {
		u, err := url.Parse(endpoint)
		if err != nil || !strings.EqualFold(u.Scheme, "https") {
			return fmt.Errorf("拒绝非 HTTPS 的 GitHub API 地址: %s", redactURL(endpoint))
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "remilia-updater")
	if c.apiToken != "" {
		req.Header.Set("Authorization", "Bearer "+c.apiToken)
	}
	client := c.hc
	if c.requireHTTPS {
		client = httpsRedirectClient(c.hc)
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("请求 GitHub API 失败（网络不可用或代理拦截；离线安装见 docs/04-operations/UPDATER.md）: %w", unwrapURLError(err))
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusNotFound:
		return fmt.Errorf("%w: %s", ErrNoRelease, c.repo)
	case http.StatusForbidden, http.StatusTooManyRequests:
		hint := "GitHub API 限流或拒绝访问"
		if reset := resp.Header.Get("X-RateLimit-Reset"); reset != "" {
			if unix, err := strconv.ParseInt(reset, 10, 64); err == nil {
				hint += "（限额重置于 " + time.Unix(unix, 0).Local().Format("15:04:05") + "）"
			}
		}
		return fmt.Errorf("%s，请稍后重试或配置代理/本地镜像", hint)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		message := strings.TrimSpace(string(body))
		if c.apiToken != "" {
			message = strings.ReplaceAll(message, c.apiToken, "<redacted>")
		}
		return fmt.Errorf("GitHub API 返回 %d: %s", resp.StatusCode, message)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxAPIBody))
	if err != nil {
		return fmt.Errorf("读取 GitHub API 响应失败: %w", err)
	}
	if err := jsonx.Unmarshal(body, out); err != nil {
		return fmt.Errorf("解析 GitHub API 响应失败: %w", err)
	}
	return nil
}

// selectRelease 从 Release 列表中选出 channel 策略允许的最高 semver。
func selectRelease(releases []release, channel string, allowPrerelease bool) (*candidate, error) {
	var best *candidate
	for i := range releases {
		rel := releases[i]
		if rel.Draft {
			continue
		}
		version, ok := parseReleaseTag(rel.TagName)
		if !ok {
			continue
		}
		if !channelAllows(channel, version, rel.Prerelease, allowPrerelease) {
			continue
		}
		if best == nil || version.Compare(best.version) > 0 {
			best = &candidate{release: rel, version: version}
		}
	}
	if best == nil {
		return nil, fmt.Errorf("%w（channel=%s，tag 前缀必须为 %s）", errNoMatchingRelease, channel, tagPrefix)
	}
	return best, nil
}

// parseReleaseTag 解析 remilia-v<major>.<minor>.<patch>[-pre]。
func parseReleaseTag(tag string) (plugin.Version, bool) {
	if !strings.HasPrefix(tag, tagPrefix) {
		return plugin.Version{}, false
	}
	raw := strings.TrimPrefix(tag, tagPrefix)
	core := raw
	if i := strings.IndexAny(core, "-+"); i >= 0 {
		core = core[:i]
	}
	if strings.Count(core, ".") != 2 {
		return plugin.Version{}, false
	}
	version, err := plugin.ParseVersion(raw)
	if err != nil {
		return plugin.Version{}, false
	}
	// v2 起 distribution 才使用 remilia-v* tag；v0/v1 不参与自更新。
	if version.Major < 2 {
		return plugin.Version{}, false
	}
	return version, true
}

// channelAllows 实现通道策略：
//   - stable：只接受正式版；
//   - rc：正式版 + 首个预发布标识为 rc 的版本；
//   - beta：接受所有预发布版；
//   - allow_prerelease=true 覆盖上述限制，接受任意预发布版。
//
// 若 GitHub Release 被标记为 prerelease 但 tag 没有预发布后缀，stable 仍拒绝，
// 避免把维护者显式标记的预览版当成正式版。
func channelAllows(channel string, version plugin.Version, flaggedPrerelease, allowPrerelease bool) bool {
	isPre := len(version.Pre) > 0 || flaggedPrerelease
	if !isPre {
		return true
	}
	if allowPrerelease || channel == "beta" {
		return true
	}
	if channel == "rc" && len(version.Pre) > 0 && version.Pre[0] == "rc" {
		return true
	}
	return false
}

// compareVersions 比较当前版本与目标版本；当前版本无法解析时 known=false。
func compareVersions(current string, target plugin.Version) (int, bool) {
	cur, err := plugin.ParseVersion(strings.TrimSpace(current))
	if err != nil {
		return 0, false
	}
	return target.Compare(cur), true
}

// splitRepo 校验并拆分 owner/repo。
func splitRepo(raw string) (string, string, error) {
	raw = strings.TrimSpace(raw)
	parts := strings.Split(raw, "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", fmt.Errorf("期望 owner/repo，got %q", raw)
	}
	for _, part := range parts {
		for _, r := range part {
			switch {
			case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z',
				r >= '0' && r <= '9', r == '.', r == '-', r == '_':
			default:
				return "", "", fmt.Errorf("仓库名包含非法字符 %q: %q", r, raw)
			}
		}
	}
	return parts[0], parts[1], nil
}
