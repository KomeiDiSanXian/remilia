package app

import (
	"slices"
	"strings"
	"testing"
)

func TestClassifyConfigChangesPluginReloadabilityAndSchedulerJobs(t *testing.T) {
	const baseYAML = `
logging: {level: info, format: text}
accounts:
  - tenant: default
    platform: onebot
    account: "10001"
    onebot: {listen: "127.0.0.1:8080"}
plugins:
  workflow:
    version: 1
  ping:
    enabled: true
scheduler:
  jobs:
    - name: hb
      schedule: "@daily"
`
	mustParse := func(body string) *Config {
		t.Helper()
		cfg, err := ParseConfig([]byte(body))
		if err != nil {
			t.Fatalf("ParseConfig: %v", err)
		}
		return cfg
	}
	canReload := func(name string) bool { return name == "workflow" }
	base := mustParse(baseYAML)

	t.Run("reloadable plugin only", func(t *testing.T) {
		next := mustParse(strings.Replace(baseYAML, "version: 1", "version: 1\n    dry_run: true", 1))
		got := ClassifyConfigChanges(base, next, canReload)
		if !slices.Equal(got.ChangedSections, []string{"plugins"}) ||
			!slices.Equal(got.AppliedSections, []string{"plugins"}) ||
			!slices.Equal(got.AppliedPlugins, []string{"workflow"}) ||
			len(got.RestartRequired) != 0 || len(got.RestartRequiredPlugins) != 0 || len(got.RestartDiagnostics) != 0 {
			t.Fatalf("classification = %+v", got)
		}
	})

	t.Run("non-reloadable plugin restart required with per-plugin diagnostic", func(t *testing.T) {
		next := mustParse(strings.Replace(baseYAML, "enabled: true", "enabled: false", 1))
		// enabled 开关变化同样按重启专属报告。
		got := ClassifyConfigChanges(base, next, canReload)
		if !slices.Equal(got.RestartRequired, []string{"plugins"}) ||
			!slices.Equal(got.RestartRequiredPlugins, []string{"ping"}) ||
			len(got.AppliedSections) != 0 || len(got.AppliedPlugins) != 0 {
			t.Fatalf("enabled flag classification = %+v", got)
		}
		if len(got.RestartDiagnostics) != 2 || !strings.Contains(got.RestartDiagnostics[0], "plugins:") ||
			!strings.Contains(got.RestartDiagnostics[1], "plugins.ping:") ||
			!strings.Contains(got.RestartDiagnostics[1], "restart required") {
			t.Fatalf("diagnostics = %v", got.RestartDiagnostics)
		}

		plain := mustParse(strings.Replace(baseYAML, "enabled: true", "enabled: true\n    mode: fast", 1))
		got = ClassifyConfigChanges(base, plain, canReload)
		if !slices.Equal(got.RestartRequired, []string{"plugins"}) ||
			!slices.Equal(got.RestartRequiredPlugins, []string{"ping"}) ||
			len(got.AppliedPlugins) != 0 || len(got.AppliedSections) != 0 {
			t.Fatalf("plain plugin classification = %+v", got)
		}
	})

	t.Run("mixed plugins report per-plugin applied and restart", func(t *testing.T) {
		next := mustParse(`
logging: {level: info, format: text}
accounts:
  - tenant: default
    platform: onebot
    account: "10001"
    onebot: {listen: "127.0.0.1:8080"}
plugins:
  workflow:
    version: 1
    dry_run: true
  ping:
    enabled: true
    mode: slow
scheduler:
  jobs:
    - name: hb
      schedule: "@daily"
`)
		got := ClassifyConfigChanges(base, next, canReload)
		if !slices.Equal(got.AppliedPlugins, []string{"workflow"}) ||
			!slices.Equal(got.RestartRequiredPlugins, []string{"ping"}) ||
			!slices.Equal(got.AppliedSections, []string{"plugins"}) ||
			!slices.Equal(got.RestartRequired, []string{"plugins"}) {
			t.Fatalf("mixed classification = %+v", got)
		}
	})

	t.Run("nil canReload keeps all plugins restart required", func(t *testing.T) {
		next := mustParse(strings.Replace(baseYAML, "version: 1", "version: 1\n    dry_run: true", 1))
		got := ClassifyConfigChanges(base, next, nil)
		if len(got.AppliedPlugins) != 0 || !slices.Equal(got.RestartRequiredPlugins, []string{"workflow"}) ||
			!slices.Equal(got.RestartRequired, []string{"plugins"}) || len(got.AppliedSections) != 0 {
			t.Fatalf("nil canReload classification = %+v", got)
		}
	})

	t.Run("scheduler jobs only hot applied", func(t *testing.T) {
		next := mustParse(strings.Replace(baseYAML, "schedule: \"@daily\"", "schedule: \"@hourly\"", 1))
		if !SchedulerJobsOnlyChange(base, next) {
			t.Fatal("SchedulerJobsOnlyChange = false")
		}
		got := ClassifyConfigChanges(base, next, canReload)
		if !slices.Equal(got.ChangedSections, []string{"scheduler"}) ||
			!slices.Equal(got.AppliedSections, []string{"scheduler"}) ||
			len(got.RestartRequired) != 0 || len(got.RestartDiagnostics) != 0 {
			t.Fatalf("scheduler jobs classification = %+v", got)
		}
	})

	t.Run("scheduler non-jobs fields remain restart required", func(t *testing.T) {
		next := mustParse(baseYAML + "  timezone: Asia/Shanghai\n")
		if SchedulerJobsOnlyChange(base, next) {
			t.Fatal("SchedulerJobsOnlyChange = true for timezone change")
		}
		got := ClassifyConfigChanges(base, next, canReload)
		if !slices.Contains(got.RestartRequired, "scheduler") || slices.Contains(got.AppliedSections, "scheduler") ||
			len(got.RestartDiagnostics) != 1 || !strings.Contains(got.RestartDiagnostics[0], "scheduler:") {
			t.Fatalf("scheduler timezone classification = %+v", got)
		}
	})

	t.Run("trust change forces plugins restart required", func(t *testing.T) {
		next := mustParse(strings.Replace(baseYAML, "version: 1", "version: 1\n    dry_run: true", 1))
		next.PluginTrust.Lockfile = "plugin.lock"
		got := ClassifyConfigChanges(base, next, canReload)
		if !slices.Equal(got.AppliedPlugins, []string{"workflow"}) ||
			!slices.Equal(got.RestartRequired, []string{"plugins"}) ||
			len(got.RestartDiagnostics) == 0 {
			t.Fatalf("trust classification = %+v", got)
		}
	})
}

func TestRedactConfigYAMLAndRevisionHideSecrets(t *testing.T) {
	raw := []byte(`
logging: {level: debug, format: text}
accounts:
  - tenant: default
    platform: onebot
    account: "10001"
    onebot:
      listen: "127.0.0.1:8080"
      token: "TOKEN-SENTINEL-554"
plugins:
  ai:
    api_key: "KEY-SENTINEL-554"
  workflow:
    secrets:
      token: "secret:file/token@v1"
    exposed_commands:
      - name: echo
        authorization: "Bearer HEADER-SENTINEL-554"
`)
	rendered, err := RedactConfigYAML(raw, "RESOLVED-SENTINEL-554")
	if err != nil {
		t.Fatalf("RedactConfigYAML: %v", err)
	}
	for _, secret := range []string{
		"TOKEN-SENTINEL-554", "KEY-SENTINEL-554", "HEADER-SENTINEL-554",
		"secret:file/token@v1", "RESOLVED-SENTINEL-554",
	} {
		if strings.Contains(rendered, secret) {
			t.Fatalf("rendered config leaked %q:\n%s", secret, rendered)
		}
	}
	if !strings.Contains(rendered, "level: debug") || !strings.Contains(rendered, "[redacted]") {
		t.Fatalf("rendered config missing non-sensitive or redaction marker:\n%s", rendered)
	}
	if rev := ConfigRevision(raw); len(rev) != 64 || rev != ConfigRevision(append([]byte(nil), raw...)) {
		t.Fatalf("ConfigRevision = %q", rev)
	}
	if _, err := RedactConfigYAML([]byte("logging: [unterminated\n")); err == nil {
		t.Fatal("invalid YAML should fail redaction")
	}
	if _, err := RedactConfigYAML(nil); err == nil {
		t.Fatal("empty config should fail redaction")
	}
	secrets := CollectAllConfigSecrets(raw, nil)
	for _, want := range []string{"TOKEN-SENTINEL-554", "KEY-SENTINEL-554"} {
		if !slices.Contains(secrets, want) {
			t.Fatalf("CollectAllConfigSecrets = %v, missing %q", secrets, want)
		}
	}
}
