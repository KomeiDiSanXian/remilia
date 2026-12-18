package updater

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

func TestSelectReleaseChannelPolicy(t *testing.T) {
	releases := []release{
		{TagName: "remilia-v2.0.5"},
		{TagName: "remilia-v2.1.0-rc.1"},
		{TagName: "remilia-v2.1.0-beta.2"},
		{TagName: "v2.2.0"},         // framework tag，忽略
		{TagName: "remilia-v1.9.0"}, // v1 tag，忽略
		{TagName: "remilia-v2.2.0", Draft: true},
	}
	cases := []struct {
		name     string
		channel  string
		allowPre bool
		want     string
	}{
		{name: "stable", channel: "stable", want: "2.0.5"},
		{name: "rc", channel: "rc", want: "2.1.0-rc.1"},
		{name: "beta", channel: "beta", want: "2.1.0-rc.1"},
		{name: "stable+allow", channel: "stable", allowPre: true, want: "2.1.0-rc.1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cand, err := selectRelease(releases, tc.channel, tc.allowPre)
			if err != nil {
				t.Fatalf("selectRelease: %v", err)
			}
			if got := cand.version.String(); got != tc.want {
				t.Fatalf("selected %s, want %s", got, tc.want)
			}
		})
	}
}

func TestChannelAllows(t *testing.T) {
	stable := plugin.Version{Major: 2, Minor: 1, Patch: 0}
	rc := plugin.Version{Major: 2, Minor: 1, Patch: 0, Pre: []string{"rc", "1"}}
	beta := plugin.Version{Major: 2, Minor: 1, Patch: 0, Pre: []string{"beta", "2"}}
	cases := []struct {
		name    string
		channel string
		version plugin.Version
		flag    bool
		allow   bool
		want    bool
	}{
		{"stable final", "stable", stable, false, false, true},
		{"stable rc", "stable", rc, false, false, false},
		{"stable flagged", "stable", stable, true, false, false},
		{"stable allow", "stable", rc, false, true, true},
		{"rc rc", "rc", rc, false, false, true},
		{"rc beta", "rc", beta, false, false, false},
		{"rc final", "rc", stable, false, false, true},
		{"beta beta", "beta", beta, false, false, true},
		{"beta rc", "beta", rc, false, false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := channelAllows(tc.channel, tc.version, tc.flag, tc.allow); got != tc.want {
				t.Fatalf("channelAllows(%s,%s,flag=%t,allow=%t) = %t, want %t",
					tc.channel, tc.version, tc.flag, tc.allow, got, tc.want)
			}
		})
	}
}

func TestParseReleaseTag(t *testing.T) {
	valid := []string{
		"remilia-v2.0.0",
		"remilia-v2.1.0-rc.1",
		"remilia-v2.1.0-beta.2",
	}
	for _, tag := range valid {
		if _, ok := parseReleaseTag(tag); !ok {
			t.Errorf("parseReleaseTag(%q) = false", tag)
		}
	}
	invalid := []string{
		"v2.0.0",
		"remilia-v2.0",
		"remilia-v2.0.0.1",
		"remilia-v2.0.0-",
		"remilia-vdev",
		"remilia-v1.0.0",
	}
	for _, tag := range invalid {
		if _, ok := parseReleaseTag(tag); ok {
			t.Errorf("parseReleaseTag(%q) = true", tag)
		}
	}
}

func TestListReleasesPagination(t *testing.T) {
	var pages []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/releases") {
			http.NotFound(w, r)
			return
		}
		page := r.URL.Query().Get("page")
		pages = append(pages, page)
		var body []release
		switch page {
		case "1":
			for range releasePageSize {
				body = append(body, release{TagName: "v2.0.0"})
			}
		case "2":
			body = []release{{TagName: "remilia-v2.1.0"}}
		}
		data, _ := jsonx.Marshal(body)
		_, _ = w.Write(data)
	}))
	defer srv.Close()

	client := newGitHubClient(srv.URL, "owner/repo", false)
	releases, err := client.listReleases(context.Background())
	if err != nil {
		t.Fatalf("listReleases: %v", err)
	}
	if len(pages) != 2 || pages[0] != "1" || pages[1] != "2" {
		t.Fatalf("pages = %v", pages)
	}
	if len(releases) != releasePageSize+1 {
		t.Fatalf("releases = %d", len(releases))
	}
	cand, err := selectRelease(releases, "stable", false)
	if err != nil {
		t.Fatalf("selectRelease: %v", err)
	}
	if cand.release.TagName != "remilia-v2.1.0" {
		t.Fatalf("tag = %q", cand.release.TagName)
	}
}

// TestFetchJSONRejectsPlaintextIntermediateRedirect 直接覆盖 #383 验证计划
// 指定的 fetchJSON https → http → https 中间明文跳转拒绝语义。
func TestFetchJSONRejectsPlaintextIntermediateRedirect(t *testing.T) {
	var finalHits atomic.Int32
	finalSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		finalHits.Add(1)
		_, _ = w.Write([]byte("[]"))
	}))
	t.Cleanup(finalSrv.Close)

	plainSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, finalSrv.URL+r.URL.RequestURI(), http.StatusFound)
	}))
	t.Cleanup(plainSrv.Close)

	startSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, plainSrv.URL+r.URL.RequestURI(), http.StatusFound)
	}))
	t.Cleanup(startSrv.Close)

	client := newGitHubClient(startSrv.URL, "owner/repo", true)
	client.hc = newTLSClientTrusting(t, startSrv, finalSrv)
	var out []release
	err := client.fetchJSON(context.Background(), startSrv.URL+"/repos/owner/repo/releases", &out)
	if err == nil || !strings.Contains(err.Error(), "非 HTTPS") {
		t.Fatalf("fetchJSON err = %v, want plaintext intermediate redirect rejection", err)
	}
	if hits := finalHits.Load(); hits != 0 {
		t.Fatalf("plaintext redirect target requested %d times, want 0", hits)
	}
}

// #383 JSON 客户端回归：requireHTTPS=true 时，Release API 的
// https → http → https 中间明文跳转必须被拒绝，且不得请求明文跳转后的目标。
func TestListReleasesRejectsPlaintextIntermediateRedirect(t *testing.T) {
	var finalHits atomic.Int32
	finalSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		finalHits.Add(1)
		body, _ := jsonx.Marshal([]release{{TagName: "remilia-v2.1.0"}})
		_, _ = w.Write(body)
	}))
	t.Cleanup(finalSrv.Close)

	plainSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, finalSrv.URL+r.URL.RequestURI(), http.StatusFound)
	}))
	t.Cleanup(plainSrv.Close)

	startSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, plainSrv.URL+r.URL.RequestURI(), http.StatusFound)
	}))
	t.Cleanup(startSrv.Close)

	client := newGitHubClient(startSrv.URL, "owner/repo", true)
	client.hc = newTLSClientTrusting(t, startSrv, finalSrv)
	_, err := client.listReleases(context.Background())
	if err == nil || !strings.Contains(err.Error(), "非 HTTPS") {
		t.Fatalf("err = %v, want plaintext intermediate redirect rejection", err)
	}
	if hits := finalHits.Load(); hits != 0 {
		t.Fatalf("plaintext redirect target requested %d times, want 0", hits)
	}
}

// #383 JSON 客户端正向兼容：https → https 重定向仍可取得 Release 元数据。
func TestListReleasesFollowsHTTPSRedirect(t *testing.T) {
	finalSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := jsonx.Marshal([]release{{TagName: "remilia-v2.1.0"}})
		_, _ = w.Write(body)
	}))
	t.Cleanup(finalSrv.Close)

	startSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, finalSrv.URL+r.URL.RequestURI(), http.StatusFound)
	}))
	t.Cleanup(startSrv.Close)

	client := newGitHubClient(startSrv.URL, "owner/repo", true)
	client.hc = newTLSClientTrusting(t, startSrv, finalSrv)
	releases, err := client.listReleases(context.Background())
	if err != nil {
		t.Fatalf("listReleases: %v", err)
	}
	if len(releases) != 1 || releases[0].TagName != "remilia-v2.1.0" {
		t.Fatalf("releases = %+v", releases)
	}
}

func TestListReleasesRateLimited(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-RateLimit-Reset", "1700000000")
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()
	client := newGitHubClient(srv.URL, "owner/repo", false)
	_, err := client.listReleases(context.Background())
	if err == nil || !strings.Contains(err.Error(), "限流") {
		t.Fatalf("err = %v, want rate limit hint", err)
	}
}

func TestListReleasesOfflineActionable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	base := srv.URL
	srv.Close()
	client := newGitHubClient(base, "owner/repo", false)
	_, err := client.listReleases(context.Background())
	if err == nil {
		t.Fatal("expected offline error")
	}
	if !strings.Contains(err.Error(), "网络") || !strings.Contains(err.Error(), "UPDATER.md") {
		t.Fatalf("error should mention network/offline docs, got %v", err)
	}
}

func TestExpectedAssetName(t *testing.T) {
	cases := []struct {
		goos, goarch, goarm, want string
	}{
		{"linux", "amd64", "", "remilia_Linux_x86_64.tar.gz"},
		{"linux", "386", "", "remilia_Linux_i386.tar.gz"},
		{"linux", "arm64", "", "remilia_Linux_arm64.tar.gz"},
		{"linux", "arm", "7", "remilia_Linux_armv7.tar.gz"},
		{"linux", "arm", "6", "remilia_Linux_armv6.tar.gz"},
		{"linux", "arm", "", "remilia_Linux_armv7.tar.gz"},
		{"windows", "amd64", "", "remilia_Windows_x86_64.zip"},
		{"windows", "arm64", "", "remilia_Windows_arm64.zip"},
		{"darwin", "amd64", "", "remilia_Darwin_x86_64.tar.gz"},
		{"darwin", "arm64", "", "remilia_Darwin_arm64.tar.gz"},
	}
	for _, tc := range cases {
		if got := expectedAssetName(tc.goos, tc.goarch, tc.goarm); got != tc.want {
			t.Errorf("expectedAssetName(%s,%s,%s) = %q, want %q",
				tc.goos, tc.goarch, tc.goarm, got, tc.want)
		}
	}
}

func TestSplitRepo(t *testing.T) {
	owner, repo, err := splitRepo("KomeiDiSanXian/remilia")
	if err != nil || owner != "KomeiDiSanXian" || repo != "remilia" {
		t.Fatalf("split = %s/%s, err=%v", owner, repo, err)
	}
	for _, bad := range []string{"", "owner", "owner/repo/extra", "owner//repo", "own er/repo"} {
		if _, _, err := splitRepo(bad); err == nil {
			t.Errorf("splitRepo(%q) should fail", bad)
		}
	}
}

func TestCompareVersions(t *testing.T) {
	target, err := plugin.ParseVersion("2.1.0")
	if err != nil {
		t.Fatal(err)
	}
	if cmp, known := compareVersions("2.0.0", target); !known || cmp <= 0 {
		t.Fatalf("cmp=%d known=%t", cmp, known)
	}
	if cmp, known := compareVersions("2.1.0", target); !known || cmp != 0 {
		t.Fatalf("cmp=%d known=%t", cmp, known)
	}
	if cmp, known := compareVersions("2.2.0", target); !known || cmp >= 0 {
		t.Fatalf("cmp=%d known=%t", cmp, known)
	}
	if _, known := compareVersions("dev", target); known {
		t.Fatal("dev should be unknown")
	}
}
