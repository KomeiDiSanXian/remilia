package doctor

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

// TestRunCheckRecoversPanicAndSanitizesSecret 覆盖 #394：单项检查 panic 被隔离为
// unknown + 诊断 hint，随后报告清洗阶段必须抹除 panic 文本中的嵌套凭据。
func TestRunCheckRecoversPanicAndSanitizesSecret(t *testing.T) {
	const secret = "PANIC_SECRET_TOKEN_123"
	in := baseInput(t)
	in.Config.Secrets = append(in.Config.Secrets, secret)
	s := newSession(in)

	check := s.runCheck(context.Background(), "panic-check", func(context.Context) Check {
		panic(fmt.Sprintf("boom map[token=%s] url=https://user:%s@example.test/cb?access_token=%s", secret, secret, secret))
	})
	if check.Name != "panic-check" || check.Status != StatusUnknown {
		t.Fatalf("panic check header = %+v, want unknown panic-check", check)
	}
	if !strings.Contains(check.Message, "check panicked: boom") {
		t.Fatalf("panic message = %q, want prefix check panicked", check.Message)
	}
	if check.Hint != "this is a doctor bug; include the report when filing an issue" {
		t.Fatalf("panic hint = %q", check.Hint)
	}
	if check.DurationMS < 0 {
		t.Fatalf("panic duration = %d, must be non-negative", check.DurationMS)
	}

	s.sanitizeCheck(&check)
	if strings.Contains(check.Message, secret) {
		t.Fatalf("panic message leaked secret: %q", check.Message)
	}
	if !strings.Contains(check.Message, Redacted) {
		t.Fatalf("panic message missing redaction marker: %q", check.Message)
	}
	if check.Status != StatusUnknown || check.Name != "panic-check" {
		t.Fatalf("sanitizeCheck changed panic result header: %+v", check)
	}
	raw, err := jsonx.Marshal(check)
	if err != nil {
		t.Fatalf("Marshal panic check: %v", err)
	}
	if strings.Contains(string(raw), secret) {
		t.Fatalf("panic check JSON leaked secret: %s", raw)
	}
}

type nestedDetail struct {
	Label string
	Count int
}

// TestSanitizeCheckNestedValuesRedactWithoutMutatingOriginal 覆盖 map/切片/结构体/
// 接口嵌套字符串与 map key 的递归脱敏、nil 容器保留以及原始数据不被原地修改。
func TestSanitizeCheckNestedValuesRedactWithoutMutatingOriginal(t *testing.T) {
	const secret = "NESTED_SECRET_VALUE"
	red := newRedactor([]string{secret})
	original := map[string]any{
		"plain":  "keep",
		"secret": "prefix " + secret + " https://user:" + secret + "@example.test/x?token=" + secret + "&name=bob",
		"list": []any{
			"a",
			map[string]any{"inner": "x-" + secret},
			[]string{secret, "keep"},
		},
		"map": map[string]string{
			"key-" + secret: "v-" + secret,
			"keep":          "safe",
		},
		"struct":       nestedDetail{Label: "lbl-" + secret, Count: 7},
		"nilMap":       map[string]string(nil),
		"nilSlice":     []string(nil),
		"nilInterface": nil,
	}
	check := Check{
		Name:    "details",
		Status:  StatusFail,
		Message: "failed for " + secret,
		Hint:    "check bearer " + secret,
		Details: original,
	}
	sanitizeCheckForRedactor(t, &check, red)

	if strings.Contains(check.Message, secret) || strings.Contains(check.Hint, secret) {
		t.Fatalf("message/hint leaked secret: %+v", check)
	}
	if !strings.Contains(check.Message, Redacted) {
		t.Fatalf("message missing redaction marker: %q", check.Message)
	}
	// 原始 map 及其嵌套值不得被原地修改。
	if got := original["secret"].(string); !strings.Contains(got, secret) {
		t.Fatalf("sanitize mutated original details map: %q", got)
	}
	if got := original["list"].([]any)[1].(map[string]any)["inner"].(string); !strings.Contains(got, secret) {
		t.Fatalf("sanitize mutated original nested list map: %q", got)
	}

	if _, ok := check.Details["plain"].(string); !ok {
		t.Fatalf("plain detail changed: %#v", check.Details["plain"])
	}
	if got := check.Details["plain"].(string); got != "keep" {
		t.Fatalf("plain = %q, want keep", got)
	}
	if got := check.Details["secret"].(string); strings.Contains(got, secret) || !strings.Contains(got, "name=bob") || !strings.Contains(got, Redacted) {
		t.Fatalf("nested secret redaction = %q", got)
	}
	list := check.Details["list"].([]any)
	if list[0].(string) != "a" {
		t.Fatalf("list[0] = %#v, want a", list[0])
	}
	if got := list[1].(map[string]any)["inner"].(string); strings.Contains(got, secret) || !strings.Contains(got, Redacted) {
		t.Fatalf("nested map in list = %q", got)
	}
	if got := list[2].([]string); got[0] != Redacted || got[1] != "keep" {
		t.Fatalf("nested string slice = %#v, want [%s keep]", got, Redacted)
	}
	strMap := check.Details["map"].(map[string]string)
	if got := strMap["key-"+Redacted]; got != "v-"+Redacted {
		t.Fatalf("map key/value redaction = %#v", strMap)
	}
	if strMap["keep"] != "safe" {
		t.Fatalf("safe map entry changed: %#v", strMap)
	}
	detail := check.Details["struct"].(nestedDetail)
	if detail.Label != "lbl-"+Redacted || detail.Count != 7 {
		t.Fatalf("struct redaction = %+v", detail)
	}
	if got, ok := check.Details["nilMap"].(map[string]string); !ok || got != nil {
		t.Fatalf("nilMap not preserved as typed nil: %#v", check.Details["nilMap"])
	}
	if got, ok := check.Details["nilSlice"].([]string); !ok || got != nil {
		t.Fatalf("nilSlice not preserved as typed nil: %#v", check.Details["nilSlice"])
	}
	if check.Details["nilInterface"] != nil {
		t.Fatalf("nilInterface = %#v, want nil", check.Details["nilInterface"])
	}
	if sanitizeValue(nil, red) != nil {
		t.Fatal("sanitizeValue(nil) must return nil")
	}

	raw, err := jsonx.Marshal(check)
	if err != nil {
		t.Fatalf("Marshal sanitized check: %v", err)
	}
	if strings.Contains(string(raw), secret) {
		t.Fatalf("sanitized check JSON leaked secret: %s", raw)
	}
	if !strings.Contains(string(raw), Redacted) {
		t.Fatalf("sanitized check JSON missing redaction marker: %s", raw)
	}
}

// sanitizeCheckForRedactor 用给定 redactor 调用生产 sanitizeCheck 逻辑。
func sanitizeCheckForRedactor(t *testing.T, check *Check, red *redactor) {
	t.Helper()
	s := &session{red: red}
	s.sanitizeCheck(check)
}

// TestConfigErrorRedactsNestedYAMLListEnvAndQueryParams 覆盖嵌套 map/list YAML 中
// 的敏感键扫描、环境变量展开后的值与原始引用同时脱敏、URL userinfo/query 参数
// 脱敏，并确认配置文件作为只读输入未被修改。
func TestConfigErrorRedactsNestedYAMLListEnvAndQueryParams(t *testing.T) {
	const (
		envName       = "REMILIA_DOCTOR_NESTED_TOKEN_ENV"
		expandedValue = "env-expanded-secret-42"
		literalSecret = "yaml-literal-secret-9x"
		listSecret    = "list-secret-77"
		quotedSecret  = "quoted-secret-55"
		ignoredSecret = "ignored-comment-secret-11"
	)
	t.Setenv(envName, expandedValue)
	path := filepath.Join(t.TempDir(), "config.yaml")
	body := "admin:\n" +
		"  token: ${" + envName + "}\n" +
		"plugins:\n" +
		"  nested:\n" +
		"    password: \"" + literalSecret + "\" # inline comment\n" +
		"    list:\n" +
		"      - secret: " + listSecret + "\n" +
		"      - api_token: '" + quotedSecret + "'\n" +
		"# token: " + ignoredSecret + "\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	scanned := scanSecretValues(path)
	seen := make(map[string]bool, len(scanned))
	for _, value := range scanned {
		seen[value] = true
	}
	for _, want := range []string{
		"${" + envName + "}", expandedValue, literalSecret, listSecret, quotedSecret,
	} {
		if !seen[want] {
			t.Fatalf("scanSecretValues missing %q in %v", want, scanned)
		}
	}
	if seen[ignoredSecret] {
		t.Fatalf("scanSecretValues included commented secret: %v", scanned)
	}
	if seen[literalSecret+"\" # inline comment"] {
		t.Fatalf("scanSecretValues kept inline comment in %v", scanned)
	}
	if scanned := scanSecretValues(""); scanned != nil {
		t.Fatalf("scanSecretValues(empty path) = %v, want nil", scanned)
	}
	if scanned := scanSecretValues(filepath.Join(t.TempDir(), "missing.yaml")); scanned != nil {
		t.Fatalf("scanSecretValues(missing) = %v, want nil", scanned)
	}

	in := baseInput(t)
	in.ConfigPath = path
	in.Config = nil
	errMessage := fmt.Sprintf(
		"config: nested map[password=%s] list=[%s,%s] url=https://user:urlpass@example.test/hook?access_token=%s&key=%s raw=${%s} expanded=%s",
		literalSecret, listSecret, quotedSecret, literalSecret, expandedValue, envName, expandedValue,
	)
	in.ConfigErr = errors.New(errMessage)
	report := Run(context.Background(), in)
	check := findCheck(t, report, "config")
	if check.Status != StatusFail || !strings.Contains(check.Message, "nested map") {
		t.Fatalf("config check = %+v", check)
	}
	raw, err := jsonx.Marshal(report)
	if err != nil {
		t.Fatalf("Marshal report: %v", err)
	}
	for _, secret := range []string{literalSecret, listSecret, quotedSecret, expandedValue, "${" + envName + "}", "urlpass"} {
		if strings.Contains(string(raw), secret) {
			t.Fatalf("config report leaked %q: %s", secret, raw)
		}
	}
	if strings.Count(string(raw), Redacted) < 3 {
		t.Fatalf("config report missing multiple redaction markers: %s", raw)
	}

	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile config after Run: %v", err)
	}
	if string(after) != body {
		t.Fatalf("doctor modified config file:\nwant %q\ngot  %q", body, after)
	}
}

// TestAdminCheckRedactsSecretInMessageAndDetails 覆盖 admin 检查失败消息和嵌套
// Details map 中的凭据脱敏，确保报告 JSON 不泄露。
func TestAdminCheckRedactsSecretInMessageAndDetails(t *testing.T) {
	const secret = "admin-listen-secret-88"
	in := baseInput(t)
	in.Config.State.Password = secret
	in.Config.Admin = AdminConfig{Listen: secret + ":8090"}
	report := Run(context.Background(), in)
	check := findCheck(t, report, "admin")
	if check.Status != StatusFail {
		t.Fatalf("admin check = %+v, want fail", check)
	}
	if strings.Contains(check.Message, secret) || !strings.Contains(check.Message, Redacted) {
		t.Fatalf("admin message = %q, want redacted", check.Message)
	}
	listen, ok := check.Details["listen"].(string)
	if !ok || strings.Contains(listen, secret) || listen != Redacted+":8090" {
		t.Fatalf("admin details listen = %#v, want %s:8090", check.Details["listen"], Redacted)
	}
	raw, err := jsonx.Marshal(report)
	if err != nil {
		t.Fatalf("Marshal report: %v", err)
	}
	if strings.Contains(string(raw), secret) {
		t.Fatalf("admin report leaked secret: %s", raw)
	}
}

type doctorRoundTripFunc func(*http.Request) (*http.Response, error)

func (f doctorRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// TestOnlineCredentialErrorsRedactURLQueryAndNestedResponseSecrets 覆盖在线凭据
// 探测失败时的 URL query 参数与嵌套 JSON message 凭据脱敏。
func TestOnlineCredentialErrorsRedactURLQueryAndNestedResponseSecrets(t *testing.T) {
	t.Run("qq transport url query secret", func(t *testing.T) {
		const secret = "QQ_QUERY_SECRET_77"
		var sawSecret atomic.Bool
		in := baseInput(t)
		in.Online = true
		in.Config.Accounts = []Account{testAccount(t, t.TempDir(), identity.AccountRef{Tenant: "t", Platform: "qq", Account: "1"})}
		in.Config.Accounts[0].QQ = QQCredential{
			AppID:     "app-id",
			AppSecret: secret,
			TokenURL:  "https://qq.example.invalid/token?client_secret=" + secret,
		}
		in.HTTPClient = &http.Client{Transport: doctorRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.Query().Get("client_secret") == secret {
				sawSecret.Store(true)
			}
			return nil, fmt.Errorf("dial failed for %s", req.URL.String())
		})}
		report := Run(context.Background(), in)
		check := findCheck(t, report, "platform-credentials")
		if check.Status != StatusFail {
			t.Fatalf("credentials check = %+v, want fail", check)
		}
		if !sawSecret.Load() {
			t.Fatal("QQ probe did not send secret query parameter")
		}
		raw, err := jsonx.Marshal(report)
		if err != nil {
			t.Fatalf("Marshal report: %v", err)
		}
		if strings.Contains(string(raw), secret) {
			t.Fatalf("online report leaked QQ query secret: %s", raw)
		}
		if !strings.Contains(string(raw), Redacted) {
			t.Fatalf("online report missing redaction marker: %s", raw)
		}
	})

	t.Run("milky nested response message secret", func(t *testing.T) {
		const secret = "MILKY_NESTED_SECRET_99"
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/api/get_login_info" {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"failed","retcode":1,"message":"denied token ` + secret + `"}`))
		}))
		t.Cleanup(server.Close)
		in := baseInput(t)
		in.Online = true
		in.Config.Accounts = []Account{testAccount(t, t.TempDir(), identity.AccountRef{Tenant: "t", Platform: "milky", Account: "2"})}
		in.Config.Accounts[0].Milky = MilkyCredential{BaseURL: server.URL, AccessToken: secret}
		in.HTTPClient = server.Client()
		report := Run(context.Background(), in)
		check := findCheck(t, report, "platform-credentials")
		if check.Status != StatusFail {
			t.Fatalf("credentials check = %+v, want fail", check)
		}
		accounts, ok := check.Details["accounts"].([]any)
		if !ok || len(accounts) != 1 {
			t.Fatalf("credential details accounts = %#v", check.Details["accounts"])
		}
		entry, ok := accounts[0].(map[string]any)
		if !ok {
			t.Fatalf("credential detail entry = %#v", accounts[0])
		}
		message, _ := entry["message"].(string)
		if strings.Contains(message, secret) || !strings.Contains(message, Redacted) {
			t.Fatalf("milky detail message = %q, want redacted", message)
		}
		raw, err := jsonx.Marshal(report)
		if err != nil {
			t.Fatalf("Marshal report: %v", err)
		}
		if strings.Contains(string(raw), secret) {
			t.Fatalf("online report leaked milky secret: %s", raw)
		}
	})
}
