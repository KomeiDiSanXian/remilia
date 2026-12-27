package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"go/parser"
	"go/token"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/plugin/trust"
	"github.com/KomeiDiSanXian/remilia/v2/plugin/wasm/harness"
)

const (
	validateStageProject  = "project"
	validateStagePackage  = "package"
	validateStageFixtures = "fixtures"
	validateStageTrust    = "trust"
	validateStageImports  = "imports"
	validateStageTests    = "tests"
)

type pluginValidateOptions struct {
	Dir         string
	TrustConfig string
	Lockfile    string
	Artifact    string
	NoTests     bool
	JSON        bool
}

type pluginValidateReport struct {
	Dir    string              `json:"dir"`
	Plugin string              `json:"plugin,omitempty"`
	Type   string              `json:"type"`
	OK     bool                `json:"ok"`
	Checks []plugin.Diagnostic `json:"checks"`
}

type validateProjectDescriptor struct {
	Schema       int                  `yaml:"schema"`
	Name         string               `yaml:"name"`
	Type         string               `yaml:"type"`
	Manifest     string               `yaml:"manifest"`
	ConfigSchema string               `yaml:"config_schema"`
	Config       string               `yaml:"config"`
	Fixtures     string               `yaml:"fixtures"`
	Build        validateProjectBuild `yaml:"build"`
}

type validateProjectBuild struct {
	Command string   `yaml:"command"`
	Args    []string `yaml:"args"`
	Output  string   `yaml:"output"`
}

func runPluginValidate(args []string, stdout, stderr io.Writer) int {
	var opts pluginValidateOptions
	fs := flag.NewFlagSet("plugin validate", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&opts.Dir, "dir", "", "plugin project directory (default: positional dir or .)")
	fs.BoolVar(&opts.JSON, "json", false, "print deterministic structured JSON checks")
	fs.StringVar(&opts.TrustConfig, "trust-config", "", "trust policy YAML (plugins.trust or keys/revoked/lockfile/require_signature)")
	fs.StringVar(&opts.Lockfile, "lockfile", "", "lockfile path override for trust verification")
	fs.StringVar(&opts.Artifact, "artifact", "", "artifact path override for trust verification")
	fs.BoolVar(&opts.NoTests, "no-tests", false, "skip go test ./... for native projects")
	if err := parsePluginFlags(fs, args); err != nil {
		return pluginFlagUsageError("validate", err, stderr)
	}
	if fs.NArg() > 1 {
		return pluginFlagUsageError("validate", errors.New("usage: remilia plugin validate [dir] [--dir path] [--json] [--trust-config path] [--lockfile path] [--artifact path] [--no-tests]"), stderr)
	}
	if fs.NArg() == 1 {
		if opts.Dir != "" {
			return pluginFlagUsageError("validate", errors.New("specify project directory either positionally or with --dir, not both"), stderr)
		}
		opts.Dir = fs.Arg(0)
	}
	if strings.TrimSpace(opts.Dir) == "" {
		opts.Dir = "."
	}
	ctx, cancel := newPluginCommandContext()
	defer cancel()
	report := validatePluginProject(ctx, opts)
	if opts.JSON {
		if err := printPluginJSON(stdout, report); err != nil {
			fmt.Fprintf(stderr, "remilia plugin validate: encode report: %v\n", err)
			return 1
		}
	} else {
		printPluginValidateReport(stdout, report)
	}
	if !report.OK {
		return 1
	}
	return 0
}

func validatePluginProject(ctx context.Context, opts pluginValidateOptions) pluginValidateReport {
	report := pluginValidateReport{Dir: opts.Dir, Type: "unknown"}
	abs, err := filepath.Abs(opts.Dir)
	if err != nil {
		report.Checks = []plugin.Diagnostic{validateCheck("", validateStageProject, plugin.DiagnosticError, "resolve project directory: "+err.Error(), nil, "Pass a valid project directory")}
		return report
	}
	report.Dir = abs
	info, err := os.Stat(abs)
	if err != nil {
		report.Checks = []plugin.Diagnostic{validateCheck("", validateStageProject, plugin.DiagnosticError, fmt.Sprintf("project directory %s: %v", abs, err), nil, "Ensure the directory exists and is readable")}
		return report
	}
	if !info.IsDir() {
		report.Checks = []plugin.Diagnostic{validateCheck("", validateStageProject, plugin.DiagnosticError, fmt.Sprintf("project path %s is not a directory", abs), nil, "Pass a plugin project directory")}
		return report
	}
	descPath := filepath.Join(abs, "plugin.yaml")
	rawDesc, hasDescriptor, descErr := readValidateProjectDescriptor(descPath)
	if descErr != nil {
		report.Checks = []plugin.Diagnostic{validateCheck("", validateStageProject, plugin.DiagnosticError, descErr.Error(), map[string]any{"file": descPath}, "Fix plugin.yaml YAML/schema metadata")}
		return report
	}
	projectType := strings.TrimSpace(rawDesc.Type)
	if projectType == "" {
		projectType = "wasm"
	}
	report.Type = projectType
	switch projectType {
	case "wasm":
		report.Checks = validateWasmProject(ctx, abs, rawDesc, hasDescriptor, opts)
	case "native":
		report.Checks = validateNativeProject(ctx, abs, rawDesc, opts)
	default:
		report.Checks = []plugin.Diagnostic{validateCheck(rawDesc.Name, validateStageProject, plugin.DiagnosticError,
			fmt.Sprintf("unsupported project type %q in plugin.yaml (want wasm|native)", rawDesc.Type),
			map[string]any{"file": descPath}, "Set plugin.yaml type to wasm or native")}
	}
	for _, check := range report.Checks {
		if check.Plugin != "" && report.Plugin == "" {
			report.Plugin = check.Plugin
		}
	}
	if report.Plugin == "" {
		report.Plugin = rawDesc.Name
	}
	report.OK = !plugin.HasDiagnosticError(report.Checks)
	return report
}

func readValidateProjectDescriptor(path string) (validateProjectDescriptor, bool, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return validateProjectDescriptor{}, false, nil
		}
		return validateProjectDescriptor{}, false, fmt.Errorf("read %s: %w", path, err)
	}
	var desc validateProjectDescriptor
	dec := yaml.NewDecoder(strings.NewReader(string(raw)))
	dec.KnownFields(true)
	if err := dec.Decode(&desc); err != nil {
		return validateProjectDescriptor{}, true, fmt.Errorf("parse %s: %w", path, err)
	}
	if desc.Schema == 0 {
		desc.Schema = 1
	}
	if desc.Schema != 1 {
		return validateProjectDescriptor{}, true, fmt.Errorf("parse %s: unsupported schema %d (want 1)", path, desc.Schema)
	}
	return desc, true, nil
}

func validateWasmProject(ctx context.Context, dir string, desc validateProjectDescriptor, hasDescriptor bool, opts pluginValidateOptions) []plugin.Diagnostic {
	var checks []plugin.Diagnostic
	add := func(pluginName, stage, severity, reason string, details map[string]any, suggestions ...string) {
		checks = append(checks, validateCheck(pluginName, stage, severity, reason, details, suggestions...))
	}
	_ = ctx
	add("", validateStageProject, plugin.DiagnosticInfo, "project type wasm detected", map[string]any{"type": "wasm", "dir": dir})

	if !hasDescriptor {
		// 兼容旧项目：没有 plugin.yaml 时按 scaffold 默认布局推断。
		desc = validateProjectDescriptor{Schema: 1, Manifest: "manifest.json", Config: "config.yaml", Fixtures: "fixtures"}
		if _, err := os.Stat(filepath.Join(dir, "config.schema.json")); err == nil {
			desc.ConfigSchema = "config.schema.json"
		}
	}
	if strings.TrimSpace(desc.Manifest) == "" {
		desc.Manifest = "manifest.json"
	}
	if strings.TrimSpace(desc.Config) == "" {
		desc.Config = "config.yaml"
	}
	if strings.TrimSpace(desc.ConfigSchema) == "" {
		if _, err := os.Stat(filepath.Join(dir, "config.schema.json")); err == nil {
			desc.ConfigSchema = "config.schema.json"
		}
	}
	if strings.TrimSpace(desc.Fixtures) == "" {
		desc.Fixtures = "fixtures"
	}
	if strings.TrimSpace(desc.Build.Output) == "" {
		desc.Build.Output = "plugin.wasm"
	}

	resolve := func(field, rel string) (string, bool) {
		path, err := validateSafeProjectPath(dir, rel)
		if err != nil {
			add(desc.Name, validateStagePackage, plugin.DiagnosticError,
				fmt.Sprintf("plugin.yaml %s path %q: %v", field, rel, err),
				map[string]any{"field": field, "path": rel},
				fmt.Sprintf("Use a relative path inside the project directory for %s", field))
			return "", false
		}
		return path, true
	}

	// manifest.json
	manifestPath, ok := resolve("manifest", desc.Manifest)
	var manifest plugin.Manifest
	manifestLoaded := false
	if ok {
		data, err := os.ReadFile(manifestPath)
		if err != nil {
			stage := "manifest"
			reason := fmt.Sprintf("read manifest %s: %v", manifestPath, err)
			if errors.Is(err, os.ErrNotExist) {
				reason = fmt.Sprintf("manifest file %s is missing (referenced by plugin.yaml)", manifestPath)
			}
			add(desc.Name, stage, plugin.DiagnosticError, reason, map[string]any{"file": manifestPath},
				"Create manifest.json or fix plugin.yaml manifest path")
		} else if err := jsonx.Unmarshal(data, &manifest); err != nil {
			add(desc.Name, "manifest", plugin.DiagnosticError,
				fmt.Sprintf("parse manifest %s: %v", manifestPath, err),
				map[string]any{"file": manifestPath},
				"Fix manifest.json JSON syntax and fields (api_version/name/version/scope/source/isolation)")
		} else {
			manifestLoaded = true
		}
	}
	pluginName := manifest.Name
	if pluginName == "" {
		pluginName = desc.Name
	}
	if hasDescriptor && desc.Name != "" && manifestLoaded && desc.Name != manifest.Name {
		add(pluginName, validateStageProject, plugin.DiagnosticError,
			fmt.Sprintf("plugin.yaml name %q does not match manifest name %q", desc.Name, manifest.Name),
			map[string]any{"descriptor_name": desc.Name, "manifest_name": manifest.Name},
			"Align plugin.yaml name and manifest.json name")
	}

	// config schema
	var schema []plugin.ConfigField
	schemaParsed := true
	if strings.TrimSpace(desc.ConfigSchema) != "" {
		schemaPath, resolved := resolve("config_schema", desc.ConfigSchema)
		if resolved {
			data, err := os.ReadFile(schemaPath)
			if err != nil {
				schemaParsed = false
				reason := fmt.Sprintf("read config schema %s: %v", schemaPath, err)
				if errors.Is(err, os.ErrNotExist) {
					reason = fmt.Sprintf("config schema file %s is missing (referenced by plugin.yaml)", schemaPath)
				}
				add(pluginName, "config_schema", plugin.DiagnosticError, reason, map[string]any{"file": schemaPath},
					"Create config.schema.json or fix plugin.yaml config_schema path")
			} else if err := jsonx.Unmarshal(data, &schema); err != nil {
				schemaParsed = false
				add(pluginName, "config_schema", plugin.DiagnosticError,
					fmt.Sprintf("parse config schema %s: %v", schemaPath, err),
					map[string]any{"file": schemaPath},
					"Fix config.schema.json JSON syntax ([]plugin.ConfigField)")
			}
		} else {
			schemaParsed = false
		}
	}

	// config.yaml
	var rawConfig map[string]any
	configPath, configPathOK := resolve("config", desc.Config)
	configLoaded := false
	if configPathOK {
		data, err := os.ReadFile(configPath)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				add(pluginName, "config", plugin.DiagnosticError,
					fmt.Sprintf("config file %s is missing (referenced by plugin.yaml)", configPath),
					map[string]any{"file": configPath},
					"Create config.yaml or fix plugin.yaml config path")
			} else {
				add(pluginName, "config", plugin.DiagnosticError,
					fmt.Sprintf("read config %s: %v", configPath, err), map[string]any{"file": configPath},
					"Ensure config.yaml is readable")
			}
		} else {
			if err := yaml.Unmarshal(data, &rawConfig); err != nil {
				add(pluginName, "config", plugin.DiagnosticError,
					fmt.Sprintf("parse config %s: %v", configPath, err), map[string]any{"file": configPath},
					"Fix config.yaml YAML syntax")
			} else {
				if rawConfig == nil {
					rawConfig = map[string]any{}
				}
				configLoaded = true
			}
		}
	}

	// manifest + schema diagnostics
	if manifestLoaded {
		descriptor := &plugin.Descriptor{Manifest: manifest}
		if schemaParsed {
			descriptor.ConfigSchema = schema
		}
		if manifest.Source != plugin.SourceWASM || manifest.Isolation != plugin.IsolationSandbox {
			add(pluginName, "source", plugin.DiagnosticError,
				fmt.Sprintf("wasm project manifest must declare source=wasm and isolation=sandbox (got source=%s isolation=%s)", manifest.Source, manifest.Isolation),
				map[string]any{"source": string(manifest.Source), "isolation": string(manifest.Isolation), "expected_source": "wasm", "expected_isolation": "sandbox"},
				"Set manifest.json source to wasm and isolation to sandbox")
		}
		for _, diagnostic := range plugin.DiagnoseDescriptor(descriptor, nil) {
			if diagnostic.Plugin == "" {
				diagnostic.Plugin = pluginName
			}
			// source/isolation mismatch already reported above; avoid duplicate generic source errors only when valid-but-wrong kind.
			if diagnostic.Stage == "capability_enforcement" || diagnostic.Stage == "config_schema" || diagnostic.Stage == "dependency" ||
				diagnostic.Stage == "capability" || diagnostic.Stage == "identifier" || diagnostic.Stage == "api_version" ||
				diagnostic.Stage == "scope" || diagnostic.Stage == "source" || diagnostic.Stage == "isolation" || diagnostic.Stage == "manifest" {
				checks = append(checks, diagnostic)
			}
		}
		if manifestLoaded && schemaParsed && plugin.ValidateConfigSchema(schema) == nil && configLoaded {
			configDesc := &plugin.Descriptor{Manifest: manifest, ConfigSchema: schema}
			if configDiags := plugin.DiagnoseConfig(configDesc, rawConfig); len(configDiags) > 0 {
				checks = append(checks, configDiags...)
				configLoaded = false
			}
		}
		if manifestLoaded && schemaParsed && plugin.ValidateConfigSchema(schema) == nil && configLoaded {
			add(pluginName, "config", plugin.DiagnosticInfo,
				fmt.Sprintf("config validated with %d schema field(s)", len(schema)),
				map[string]any{"file": configPath}, "Update config.yaml or ConfigSchema as needed")
		}
	} else if schemaParsed && len(schema) > 0 {
		if err := plugin.ValidateConfigSchema(schema); err != nil {
			add(pluginName, "config_schema", plugin.DiagnosticError, err.Error(),
				map[string]any{"file": desc.ConfigSchema},
				"Fix ConfigSchema keys/types/defaults/constraints")
		}
	}

	// fixtures
	if strings.TrimSpace(desc.Fixtures) != "" {
		fixturesDir, resolved := resolve("fixtures", desc.Fixtures)
		if resolved {
			info, statErr := os.Stat(fixturesDir)
			if statErr != nil {
				add(pluginName, validateStageFixtures, plugin.DiagnosticError,
					fmt.Sprintf("fixtures directory %s is missing: %v", fixturesDir, statErr),
					map[string]any{"path": fixturesDir},
					"Create the fixtures directory with valid fixture JSON files or fix plugin.yaml fixtures path")
			} else if !info.IsDir() {
				add(pluginName, validateStageFixtures, plugin.DiagnosticError,
					fmt.Sprintf("fixtures path %s is not a directory", fixturesDir),
					map[string]any{"path": fixturesDir},
					"Point plugin.yaml fixtures at a directory containing *.json fixture files")
			} else if fixtures, err := harness.LoadFixtures(fixturesDir); err != nil {
				add(pluginName, validateStageFixtures, plugin.DiagnosticError, err.Error(),
					map[string]any{"path": fixturesDir},
					"Fix fixture JSON schema/fields under fixtures/")
			} else {
				add(pluginName, validateStageFixtures, plugin.DiagnosticInfo,
					fmt.Sprintf("%d fixture(s) loaded", len(fixtures)),
					map[string]any{"path": fixturesDir}, "Fixtures are ready for remilia plugin test")
			}
		}
	}

	// required package files
	requiredFiles := []string{"go.mod"}
	for _, rel := range requiredFiles {
		path := filepath.Join(dir, rel)
		if info, err := os.Stat(path); err != nil || info.IsDir() {
			add(pluginName, validateStagePackage, plugin.DiagnosticError,
				fmt.Sprintf("required project file %s is missing", rel),
				map[string]any{"file": rel}, "Generate the project with remilia plugin new or add "+rel)
		}
	}
	if !validateHasGoSource(dir) {
		add(pluginName, validateStagePackage, plugin.DiagnosticError,
			"project has no Go source files",
			map[string]any{"dir": dir}, "Add the guest plugin source (plugin.go/main.go)")
	}

	// artifact + trust
	artifactPath := strings.TrimSpace(opts.Artifact)
	artifactFromFlag := artifactPath != ""
	if artifactPath == "" {
		if p, err := validateSafeProjectPath(dir, desc.Build.Output); err == nil {
			artifactPath = p
		}
	} else if !filepath.IsAbs(artifactPath) {
		if abs, err := filepath.Abs(artifactPath); err == nil {
			artifactPath = abs
		}
	}
	var artifactData []byte
	artifactLoaded := false
	if artifactFromFlag {
		data, err := os.ReadFile(artifactPath)
		if err != nil {
			add(pluginName, validateStagePackage, plugin.DiagnosticError,
				fmt.Sprintf("artifact %s: %v", artifactPath, err),
				map[string]any{"artifact": artifactPath},
				"Build the artifact or pass an existing --artifact path")
		} else {
			artifactData = data
			artifactLoaded = true
		}
	} else if artifactPath != "" {
		if data, err := os.ReadFile(artifactPath); err == nil {
			artifactData = data
			artifactLoaded = true
		}
	}

	if strings.TrimSpace(opts.TrustConfig) == "" {
		add(pluginName, validateStageTrust, plugin.DiagnosticInfo,
			"signature not required for this distribution mode (no trust config provided)",
			map[string]any{"trust_config": false, "enforced": false},
			"For signed external distribution, pass --trust-config and --lockfile; otherwise the build is trusted by the loading distribution")
	} else if manifestLoaded {
		checks = append(checks, validateWasmTrust(pluginName, manifest, artifactPath, artifactData, artifactLoaded, opts)...)
	}
	return checks
}

func validateWasmTrust(pluginName string, manifest plugin.Manifest, artifactPath string, artifactData []byte, artifactLoaded bool, opts pluginValidateOptions) []plugin.Diagnostic {
	var checks []plugin.Diagnostic
	add := func(severity, reason string, details map[string]any, suggestions ...string) {
		checks = append(checks, validateCheck(pluginName, validateStageTrust, severity, reason, details, suggestions...))
	}
	cfg, err := loadValidateTrustConfig(opts.TrustConfig, opts.Lockfile)
	if err != nil {
		add(plugin.DiagnosticError, "trust config: "+err.Error(), map[string]any{"file": opts.TrustConfig},
			"Fix the trust config keys/revoked/lockfile/require_signature policy")
		return checks
	}
	if !artifactLoaded {
		add(plugin.DiagnosticError, "artifact is required for signed external plugin verification but was not found",
			map[string]any{"artifact": artifactPath},
			"Build plugin.wasm or pass --artifact before validating a signed WASM distribution")
		return checks
	}
	lockPath := strings.TrimSpace(opts.Lockfile)
	if lockPath == "" {
		lockPath = strings.TrimSpace(cfg.Lockfile)
	}
	if lockPath == "" {
		add(plugin.DiagnosticError, "lockfile is required for trust verification",
			map[string]any{"lockfile": lockPath},
			"Pass --lockfile or set lockfile in the trust config")
		return checks
	}
	if !filepath.IsAbs(lockPath) {
		candidates := []string{
			filepath.Join(filepath.Dir(opts.TrustConfig), lockPath),
			lockPath,
		}
		picked := filepath.Clean(lockPath)
		for _, candidate := range candidates {
			if _, statErr := os.Stat(candidate); statErr == nil {
				if abs, absErr := filepath.Abs(candidate); absErr == nil {
					picked = abs
				}
				break
			}
		}
		if !filepath.IsAbs(picked) {
			if abs, absErr := filepath.Abs(picked); absErr == nil {
				picked = abs
			}
		}
		lockPath = picked
	}
	lock, err := trust.LoadLockfile(lockPath)
	if err != nil {
		add(plugin.DiagnosticError, fmt.Sprintf("lockfile %s: %v", lockPath, err), map[string]any{"file": lockPath},
			"Regenerate the lockfile with plugin-sign sign or fix --lockfile")
		return checks
	}
	keys, err := cfg.TrustedKeys()
	if err != nil {
		add(plugin.DiagnosticError, err.Error(), map[string]any{"file": opts.TrustConfig},
			"Fix plugins.trust.keys public_key values")
		return checks
	}
	revoked := make([]string, 0, len(cfg.Revoked))
	for _, id := range cfg.Revoked {
		revoked = append(revoked, strings.TrimSpace(id))
	}
	policy := &trust.Policy{
		TrustedKeys:          keys,
		RevokedKeys:          revoked,
		RequireSignature:     cfg.RequireSignature,
		AllowUnsignedBuiltin: true,
		Lockfile:             lock,
	}
	if err := policy.Validate(); err != nil {
		add(plugin.DiagnosticError, "trust policy: "+err.Error(), map[string]any{"file": opts.TrustConfig},
			"Fix trust policy keys/revoked/require_signature/lockfile")
		return checks
	}
	desc := trust.Descriptor{Name: manifest.Name, Version: manifest.Version, Source: string(manifest.Source)}
	if err := policy.VerifyDescriptor(desc, manifest, artifactData); err != nil {
		suggestions := []string{"Re-sign the manifest and artifact with plugin-sign and update the lockfile"}
		switch {
		case errors.Is(err, trust.ErrUnsigned):
			suggestions = []string{"Sign the plugin with plugin-sign, update the lockfile, or disable require_signature"}
		case errors.Is(err, trust.ErrRevoked):
			suggestions = []string{"Rotate to a non-revoked signing key and re-sign the plugin/lockfile"}
		case errors.Is(err, trust.ErrUnknownKey):
			suggestions = []string{"Add the signing key public key to plugins.trust.keys or re-sign with a trusted key"}
		case strings.Contains(err.Error(), "hash mismatch"), strings.Contains(err.Error(), "has no artifact hash"), strings.Contains(err.Error(), "missing artifact_sha256"):
			suggestions = []string{"Re-sign manifest/artifact and regenerate the lockfile after changing files"}
		case strings.Contains(err.Error(), "missing from lockfile"), strings.Contains(err.Error(), "version drift"), strings.Contains(err.Error(), "source drift"):
			suggestions = []string{"Regenerate or update the lockfile for this plugin name/version/source"}
		}
		add(plugin.DiagnosticError, err.Error(), map[string]any{
			"manifest": manifest.Name, "version": manifest.Version,
			"artifact": filepath.Base(artifactPath), "lockfile": lockPath,
		}, suggestions...)
		return checks
	}
	add(plugin.DiagnosticInfo,
		fmt.Sprintf("trust policy verified manifest/artifact checksum and signature (key=%s)", firstKeyID(lock, manifest.Name)),
		map[string]any{"lockfile": lockPath, "artifact": filepath.Base(artifactPath), "require_signature": cfg.RequireSignature},
		"Keep the lockfile and signature updated after any manifest/artifact change")
	return checks
}

func firstKeyID(lock *trust.Lockfile, name string) string {
	if entry, ok := lock.Entry(name); ok && entry.KeyID != "" {
		return entry.KeyID
	}
	return "-"
}

func loadValidateTrustConfig(path, lockfileOverride string) (*trust.Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	var root map[string]any
	if err := yaml.Unmarshal(data, &root); err != nil {
		return nil, fmt.Errorf("decode %s: %w", path, err)
	}
	raw := data
	if plugins, ok := root["plugins"].(map[string]any); ok {
		value, ok := plugins["trust"]
		if !ok {
			return nil, fmt.Errorf("trust config %s has no plugins.trust", path)
		}
		raw, err = yaml.Marshal(value)
		if err != nil {
			return nil, fmt.Errorf("trust config %s: %w", path, err)
		}
	}
	var cfg trust.Config
	dec := yaml.NewDecoder(strings.NewReader(string(raw)))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil {
		return nil, fmt.Errorf("trust config %s: %w", path, err)
	}
	if strings.TrimSpace(lockfileOverride) != "" {
		cfg.Lockfile = lockfileOverride
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

func validateNativeProject(ctx context.Context, dir string, desc validateProjectDescriptor, opts pluginValidateOptions) []plugin.Diagnostic {
	var checks []plugin.Diagnostic
	pluginName := desc.Name
	add := func(stage, severity, reason string, details map[string]any, suggestions ...string) {
		checks = append(checks, validateCheck(pluginName, stage, severity, reason, details, suggestions...))
	}
	add(validateStageProject, plugin.DiagnosticInfo, "project type native detected", map[string]any{"type": "native", "dir": dir})
	if strings.TrimSpace(desc.Name) == "" {
		add(validateStageProject, plugin.DiagnosticError, "plugin.yaml name is required for native projects",
			map[string]any{"file": filepath.Join(dir, "plugin.yaml")}, "Set plugin.yaml name to the plugin identifier")
	} else if err := plugin.ValidatePluginName(desc.Name); err != nil {
		add(validateStageProject, plugin.DiagnosticError, err.Error(),
			map[string]any{"name": desc.Name}, "Use a valid plugin identifier in plugin.yaml name")
	}
	if desc.Schema != 1 {
		add(validateStageProject, plugin.DiagnosticError, fmt.Sprintf("unsupported plugin.yaml schema %d (want 1)", desc.Schema),
			map[string]any{"schema": desc.Schema}, "Set plugin.yaml schema to 1")
	}

	if info, err := os.Stat(filepath.Join(dir, "go.mod")); err != nil || info.IsDir() {
		add(validateStagePackage, plugin.DiagnosticError, "required project file go.mod is missing",
			map[string]any{"file": "go.mod"}, "Generate the project with remilia plugin new --type native or add go.mod")
	}
	sources, parseDiags := validateNativeGoSources(dir, pluginName)
	if len(sources) == 0 {
		add(validateStagePackage, plugin.DiagnosticError, "project has no Go source files",
			map[string]any{"dir": dir}, "Add the plugin Go sources (plugin.go/config.go/handler.go)")
	}
	for _, d := range parseDiags {
		checks = append(checks, d)
	}
	for _, source := range sources {
		for _, importPath := range source.imports {
			if isForbiddenFrameworkImport(importPath) {
				add(validateStageImports, plugin.DiagnosticError,
					fmt.Sprintf("%s imports forbidden framework internal package %q", source.rel, importPath),
					map[string]any{"file": source.rel, "import": importPath},
					"Use only public plugin/engine/event/command/plugin/plugintest APIs; internal/ and cmd/ packages are not a plugin extension surface")
			}
		}
	}
	if !hasDiagnosticStageError(checks, validateStageImports) && !hasDiagnosticStageError(checks, validateStagePackage) {
		add(validateStageImports, plugin.DiagnosticInfo, "imports use only public framework packages", nil)
	}

	if opts.NoTests {
		add(validateStageTests, plugin.DiagnosticInfo, "go test ./... skipped (--no-tests)", nil,
			"Run without --no-tests before delivery to execute manifest/schema/plugin contract tests")
	} else if !hasDiagnosticStageError(checks, validateStagePackage) {
		checks = append(checks, runNativeValidateTests(ctx, dir, pluginName)...)
	}
	add(validateStageTrust, plugin.DiagnosticInfo,
		"signature requirement N/A for native compile-time trusted plugins (in-process build)",
		map[string]any{"enforced": false, "source": "native"},
		"Native plugins are trusted because they are compiled into the distribution; use WASM sandbox for external runtime plugins")
	return checks
}

type validateGoSource struct {
	rel     string
	imports []string
}

func validateNativeGoSources(dir, pluginName string) ([]validateGoSource, []plugin.Diagnostic) {
	var sources []validateGoSource
	var diags []plugin.Diagnostic
	err := filepath.WalkDir(dir, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			name := entry.Name()
			if path != dir && (name == "vendor" || name == "testdata" || name == "node_modules" || strings.HasPrefix(name, ".")) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(entry.Name(), ".go") {
			return nil
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			rel = path
		}
		rel = filepath.ToSlash(rel)
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
		if err != nil {
			diags = append(diags, validateCheck(pluginName, validateStageImports, plugin.DiagnosticError,
				fmt.Sprintf("parse %s: %v", rel, err), map[string]any{"file": rel},
				"Fix Go syntax errors before validating"))
			return nil
		}
		source := validateGoSource{rel: rel}
		for _, imp := range file.Imports {
			importPath := strings.Trim(imp.Path.Value, "\"")
			source.imports = append(source.imports, importPath)
		}
		sources = append(sources, source)
		return nil
	})
	if err != nil {
		diags = append(diags, validateCheck(pluginName, validateStagePackage, plugin.DiagnosticError,
			fmt.Sprintf("scan Go sources: %v", err), map[string]any{"dir": dir},
			"Ensure the project directory is readable"))
	}
	sort.Slice(sources, func(i, j int) bool { return sources[i].rel < sources[j].rel })
	return sources, diags
}

func isForbiddenFrameworkImport(importPath string) bool {
	const module = "github.com/KomeiDiSanXian/remilia/v2"
	return importPath == module+"/internal" || strings.HasPrefix(importPath, module+"/internal/") ||
		importPath == module+"/cmd" || strings.HasPrefix(importPath, module+"/cmd/")
}

func hasDiagnosticStageError(checks []plugin.Diagnostic, stage string) bool {
	for _, check := range checks {
		if check.Stage == stage && check.IsError() {
			return true
		}
	}
	return false
}

func runNativeValidateTests(ctx context.Context, dir, pluginName string) []plugin.Diagnostic {
	cmd := exec.CommandContext(ctx, "go", "test", "./...")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOWORK=off")
	output, err := cmd.CombinedOutput()
	text := truncateValidateOutput(string(output), 4000)
	if ctx != nil && ctx.Err() != nil {
		return []plugin.Diagnostic{validateCheck(pluginName, validateStageTests, plugin.DiagnosticError,
			fmt.Sprintf("go test ./... canceled: %v", ctx.Err()),
			map[string]any{"output": text},
			"Re-run validation with enough time or tests enabled")}
	}
	if err != nil {
		return []plugin.Diagnostic{validateCheck(pluginName, validateStageTests, plugin.DiagnosticError,
			"go test ./... failed: "+err.Error(),
			map[string]any{"output": text, "dir": dir},
			"Fix the failing plugin tests/manifest/config assertions; run go test ./... locally")}
	}
	return []plugin.Diagnostic{validateCheck(pluginName, validateStageTests, plugin.DiagnosticInfo,
		"go test ./... passed", map[string]any{"dir": dir},
		"Tests also verify plugin manifest/config contract in the generated template")}
}

func truncateValidateOutput(text string, max int) string {
	if len(text) <= max {
		return strings.TrimSpace(text)
	}
	return strings.TrimSpace(text[:max]) + "\n... (truncated)"
}

func validateSafeProjectPath(root, rel string) (string, error) {
	clean := filepath.Clean(strings.TrimSpace(rel))
	if clean == "" || clean == "." {
		return "", errors.New("path is empty")
	}
	if filepath.IsAbs(clean) {
		return "", errors.New("path must be relative to the project directory")
	}
	full := filepath.Join(root, clean)
	relBack, err := filepath.Rel(root, full)
	if err != nil || relBack == ".." || strings.HasPrefix(relBack, ".."+string(filepath.Separator)) {
		return "", errors.New("path escapes the project directory")
	}
	return full, nil
}

func validateHasGoSource(dir string) bool {
	found := false
	_ = filepath.WalkDir(dir, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if entry.IsDir() {
			name := entry.Name()
			if path != dir && (name == "vendor" || name == "testdata" || strings.HasPrefix(name, ".")) {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasSuffix(entry.Name(), ".go") {
			found = true
			return filepath.SkipAll
		}
		return nil
	})
	return found
}

func validateCheck(pluginName, stage, severity, reason string, details map[string]any, suggestions ...string) plugin.Diagnostic {
	return plugin.Diagnostic{
		Plugin:      pluginName,
		Stage:       stage,
		Severity:    severity,
		Reason:      reason,
		Details:     details,
		Suggestions: suggestions,
	}
}

func printPluginValidateReport(w io.Writer, report pluginValidateReport) {
	status := "OK"
	if !report.OK {
		status = "FAIL"
	}
	fmt.Fprintf(w, "plugin %s (%s) validation: %s\n", dashValue(report.Plugin), report.Type, status)
	for _, check := range report.Checks {
		label := "PASS"
		switch check.Severity {
		case plugin.DiagnosticError:
			label = "FAIL"
		case plugin.DiagnosticWarning:
			label = "WARN"
		case plugin.DiagnosticInfo:
			label = "INFO"
		}
		fmt.Fprintf(w, "  %s [%s] %s\n", label, check.Stage, check.Reason)
		if len(check.Details) > 0 {
			keys := make([]string, 0, len(check.Details))
			for key := range check.Details {
				keys = append(keys, key)
			}
			sort.Strings(keys)
			parts := make([]string, 0, len(keys))
			for _, key := range keys {
				parts = append(parts, fmt.Sprintf("%s=%v", key, check.Details[key]))
			}
			fmt.Fprintf(w, "    details: %s\n", strings.Join(parts, ", "))
		}
		for _, suggestion := range check.Suggestions {
			fmt.Fprintf(w, "    suggested action: %s\n", suggestion)
		}
	}
}
