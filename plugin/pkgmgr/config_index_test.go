package pkgmgr

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/plugin/trust"
)

func TestConfigDefaultsAndValidation(t *testing.T) {
	var zero Config
	if err := zero.Validate(); err != nil {
		t.Fatalf("zero config should be valid: %v", err)
	}
	normalized := zero.WithDefaults()
	if normalized.InstallDir != DefaultInstallDir || normalized.StateDir != DefaultStateDir ||
		normalized.Channel != "stable" || normalized.MaxIndexBytes != DefaultMaxIndexBytes ||
		normalized.MaxArtifactBytes != DefaultMaxArtifactBytes || normalized.Retries != 0 {
		t.Fatalf("defaults = %+v", normalized)
	}
	if err := normalized.Validate(); err != nil {
		t.Fatalf("normalized validate: %v", err)
	}
	if d := normalized.ParseTimeout(); d != DefaultTimeout {
		t.Fatalf("ParseTimeout = %v", d)
	}

	validSource := SourceConfig{Name: "local", Type: "directory", Path: "registry"}
	valid := Config{
		Sources: []SourceConfig{validSource}, Channel: "rc", Retries: 3, Timeout: "2s",
		MaxIndexBytes: 1024, MaxArtifactBytes: 2048, MaxExtractBytes: 4096, MaxExtractFiles: 4,
	}
	if err := valid.Validate(); err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}

	cases := []struct {
		name string
		cfg  Config
		want string
	}{
		{"duplicate source", Config{Sources: []SourceConfig{validSource, validSource}}, "duplicate source name"},
		{"bad channel", Config{Channel: "nightly"}, "channel"},
		{"negative retries", Config{Retries: -1}, "retries"},
		{"too many retries", Config{Retries: 6}, "retries"},
		{"bad timeout", Config{Timeout: "nope"}, "timeout"},
		{"zero timeout", Config{Timeout: "0s"}, "timeout"},
		{"negative limit", Config{MaxIndexBytes: -1}, "max_index_bytes"},
		{"huget index", Config{MaxIndexBytes: maxIndexBytesLimit + 1}, "max_index_bytes"},
		{"negative extract files", Config{MaxExtractFiles: -1}, "max_extract_files"},
		{"huget extract files", Config{MaxExtractFiles: maxExtractFilesMax + 1}, "max_extract_files"},
		{"directory with url", Config{Sources: []SourceConfig{{Name: "x", Type: "directory", Path: "p", URL: "https://example.com"}}}, "does not accept url"},
		{"directory with token_env", Config{Sources: []SourceConfig{{Name: "x", Type: "directory", Path: "p", TokenEnv: "TOKEN"}}}, "does not accept token_env"},
		{"directory with ca_file", Config{Sources: []SourceConfig{{Name: "x", Type: "directory", Path: "p", CAFile: "ca.pem"}}}, "does not accept ca_file"},
		{"directory scheme", Config{Sources: []SourceConfig{{Name: "x", Type: "directory", Path: "https://example.com/index.json"}}}, "unsupported scheme"},
		{"https missing url", Config{Sources: []SourceConfig{{Name: "x", Type: "https"}}}, "requires url"},
		{"https http scheme", Config{Sources: []SourceConfig{{Name: "x", Type: "https", URL: "http://example.com/index.json"}}}, "https"},
		{"https file scheme", Config{Sources: []SourceConfig{{Name: "x", Type: "https", URL: "file:///tmp/index.json"}}}, "https"},
		{"https embedded credentials", Config{Sources: []SourceConfig{{Name: "x", Type: "https", URL: "https://user:pass@example.com/index.json"}}}, "credentials"},
		{"https missing host", Config{Sources: []SourceConfig{{Name: "x", Type: "https", URL: "https:///index.json"}}}, "host"},
		{"https path set", Config{Sources: []SourceConfig{{Name: "x", Type: "https", URL: "https://example.com/i.json", Path: "p"}}}, "does not accept path"},
		{"unknown type", Config{Sources: []SourceConfig{{Name: "x", Type: "git", URL: "https://example.com"}}}, "unsupported source type"},
		{"bad source name", Config{Sources: []SourceConfig{{Name: "bad name", Type: "directory", Path: "p"}}}, "invalid character"},
		{"bad token env", Config{Sources: []SourceConfig{{Name: "x", Type: "https", URL: "https://example.com/i.json", TokenEnv: "A B"}}}, "token_env"},
		{"malformed url hides credentials", Config{Sources: []SourceConfig{{Name: "x", Type: "https", URL: "https://user:SUPER_SECRET@example.com/%zz"}}}, "invalid URL"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.cfg.Validate()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Validate() = %v, want contains %q", err, tc.want)
			}
			if tc.name == "malformed url hides credentials" && strings.Contains(err.Error(), "SUPER_SECRET") {
				t.Fatalf("Validate leaked URL credential: %v", err)
			}
		})
	}
}

func TestSourceByNameAndChannels(t *testing.T) {
	cfg := Config{Sources: []SourceConfig{{Name: "local", Type: "directory", Path: "p"}}}
	if source, ok := cfg.SourceByName("local"); !ok || source.Name != "local" {
		t.Fatalf("SourceByName = %+v, %v", source, ok)
	}
	if _, ok := cfg.SourceByName("missing"); ok {
		t.Fatal("missing source found")
	}
	for _, channel := range []string{"stable", "rc", "beta", "", " STABLE "} {
		if !ValidChannel(channel) {
			t.Fatalf("ValidChannel(%q) = false", channel)
		}
	}
	if ValidChannel("nightly") {
		t.Fatal("nightly channel accepted")
	}
	if NormalizeChannel("") != "stable" || NormalizeChannel(" RC ") != "rc" {
		t.Fatal("NormalizeChannel mismatch")
	}
}

func encodeIndex(t *testing.T, idx Index) []byte {
	t.Helper()
	data, err := jsonx.Marshal(idx)
	if err != nil {
		t.Fatalf("Marshal index: %v", err)
	}
	return data
}

func validIndexVersion(t *testing.T, env *testEnv, name, version string) Version {
	t.Helper()
	reg := env.newRegistry()
	return reg.addWasm(env.key, name, version, "", "", minimalWasm("valid-"+version))
}

func TestParseIndexValidAndChannelDerivation(t *testing.T) {
	env := newTestEnv(t)
	reg := env.newRegistry()
	reg.addWasm(env.key, "stable", "1.0.0", "", "", minimalWasm("stable"))
	reg.addWasm(env.key, "rc", "1.1.0-rc.1", "", "rc", minimalWasm("rc"))
	reg.addWasm(env.key, "beta", "1.2.0-beta.2", "", "", minimalWasm("beta"))
	data := readTestFile(t, indexFile(reg.dir))
	idx, err := ParseIndex(data)
	if err != nil {
		t.Fatalf("ParseIndex: %v", err)
	}
	if idx.Schema != 1 || len(idx.Packages) != 3 {
		t.Fatalf("index = %+v", idx)
	}
	for _, pkg := range idx.Packages {
		switch pkg.Name {
		case "stable":
			if pkg.Versions[0].Source != trust.SourceWASM || pkg.Versions[0].Channel != "stable" {
				t.Fatalf("stable defaults = %+v", pkg.Versions[0])
			}
		case "rc":
			if pkg.Versions[0].Channel != "rc" {
				t.Fatalf("rc channel = %+v", pkg.Versions[0])
			}
		case "beta":
			if pkg.Versions[0].Channel != "beta" {
				t.Fatalf("beta channel = %+v", pkg.Versions[0])
			}
		}
	}
}

func indexFile(dir string) string { return dir + "/index.json" }

func TestParseIndexRejectsInvalidEntries(t *testing.T) {
	env := newTestEnv(t)
	base := validIndexVersion(t, env, "weather", "1.0.0")
	basePkg := func(versions ...Version) Index {
		return Index{Schema: 1, Packages: []Package{{Name: "weather", Versions: versions}}}
	}
	cases := []struct {
		name  string
		build func() []byte
		want  string
	}{
		{"empty", func() []byte { return []byte("  ") }, "empty index"},
		{"malformed json", func() []byte { return []byte("{") }, "decode JSON"},
		{"bad schema", func() []byte {
			idx := basePkg(base)
			idx.Schema = 2
			return encodeIndex(t, idx)
		}, "unsupported schema"},
		{"duplicate package", func() []byte {
			return encodeIndex(t, Index{Schema: 1, Packages: []Package{{Name: "a", Versions: []Version{base}}, {Name: "a", Versions: []Version{base}}}})
		}, "duplicate package name"},
		{"duplicate version", func() []byte {
			v2 := base
			v2.Version = "v1.0.0"
			return encodeIndex(t, basePkg(base, v2))
		}, "duplicate version"},
		{"reserved name", func() []byte {
			idx := basePkg(base)
			idx.Packages[0].Name = "trust"
			return encodeIndex(t, idx)
		}, "reserved"},
		{"invalid package name", func() []byte {
			idx := basePkg(base)
			idx.Packages[0].Name = "bad/name"
			return encodeIndex(t, idx)
		}, "invalid character"},
		{"no versions", func() []byte { return encodeIndex(t, Index{Schema: 1, Packages: []Package{{Name: "empty"}}}) }, "no versions"},
		{"invalid version", func() []byte {
			v := base
			v.Version = "not-a-version"
			return encodeIndex(t, basePkg(v))
		}, "invalid version"},
		{"unsupported source", func() []byte {
			v := base
			v.Source = "process"
			return encodeIndex(t, basePkg(v))
		}, "unsupported source"},
		{"explicit channel mismatch", func() []byte {
			v := base
			v.Version = "1.0.0-rc.1"
			v.Channel = "beta"
			return encodeIndex(t, basePkg(v))
		}, "does not match"},
		{"invalid channel", func() []byte {
			v := base
			v.Channel = "nightly"
			return encodeIndex(t, basePkg(v))
		}, "channel"},
		{"http artifact scheme", func() []byte {
			v := base
			v.Artifact = "http://example.com/plugin.wasm"
			return encodeIndex(t, basePkg(v))
		}, "unsupported URL scheme"},
		{"file manifest scheme", func() []byte {
			v := base
			v.Manifest = "file:///etc/passwd"
			return encodeIndex(t, basePkg(v))
		}, "unsupported URL scheme"},
		{"https artifact query", func() []byte {
			v := base
			v.Artifact = "https://example.com/plugin.wasm?token=secret"
			return encodeIndex(t, basePkg(v))
		}, "must not contain query or fragment"},
		{"https artifact fragment", func() []byte {
			v := base
			v.Artifact = "https://example.com/plugin.wasm#frag"
			return encodeIndex(t, basePkg(v))
		}, "must not contain query or fragment"},
		{"malformed url reference", func() []byte {
			v := base
			v.Manifest = "https://user:SUPER_SECRET@example.com/%zz"
			return encodeIndex(t, basePkg(v))
		}, "not a valid path or URL"},
		{"data scheme", func() []byte {
			v := base
			v.Artifact = "data:application/wasm;base64,AAAA"
			return encodeIndex(t, basePkg(v))
		}, "unsupported URL scheme"},
		{"absolute path", func() []byte {
			v := base
			v.Artifact = "/abs/plugin.wasm"
			return encodeIndex(t, basePkg(v))
		}, "must be relative"},
		{"path traversal", func() []byte {
			v := base
			v.Artifact = "packages/../../plugin.wasm"
			return encodeIndex(t, basePkg(v))
		}, "invalid path segment"},
		{"relative query", func() []byte {
			v := base
			v.Artifact = "packages/plugin.wasm?x=1"
			return encodeIndex(t, basePkg(v))
		}, "must not contain query"},
		{"missing manifest hash", func() []byte {
			v := base
			v.ManifestSHA256 = ""
			return encodeIndex(t, basePkg(v))
		}, "manifest_sha256"},
		{"uppercase hash", func() []byte {
			v := base
			v.ArtifactSHA256 = strings.ToUpper(v.ArtifactSHA256)
			return encodeIndex(t, basePkg(v))
		}, "lowercase hex"},
		{"bad artifact extension", func() []byte {
			v := base
			v.Artifact = "packages/weather/1.0.0/plugin.exe"
			return encodeIndex(t, basePkg(v))
		}, "unsupported artifact format"},
		{"archive missing archive hash", func() []byte {
			v := base
			v.Artifact = "packages/weather/1.0.0/plugin.zip"
			return encodeIndex(t, basePkg(v))
		}, "archive_sha256"},
		{"archive hash on raw wasm", func() []byte {
			v := base
			v.ArchiveSHA256 = v.ArtifactSHA256
			return encodeIndex(t, basePkg(v))
		}, "only valid for zip"},
		{"missing key id", func() []byte {
			v := base
			v.KeyID = ""
			return encodeIndex(t, basePkg(v))
		}, "key_id"},
		{"bad signature base64", func() []byte {
			v := base
			v.Signature = "!!!"
			return encodeIndex(t, basePkg(v))
		}, "base64"},
		{"short signature", func() []byte {
			v := base
			v.Signature = "AAAA"
			return encodeIndex(t, basePkg(v))
		}, "decoded to"},
		{"unknown fields ignored per schema", func() []byte {
			data := encodeIndex(t, basePkg(base))
			return append(data[:len(data)-1], []byte(`,"future_field":{"x":1}}`)...)
		}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			data := tc.build()
			idx, err := ParseIndex(data)
			if tc.want == "" {
				if err != nil || idx == nil {
					t.Fatalf("ParseIndex = %v, %v", idx, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("ParseIndex err = %v, want contains %q", err, tc.want)
			}
			if tc.name == "malformed url reference" && strings.Contains(err.Error(), "SUPER_SECRET") {
				t.Fatalf("ParseIndex leaked URL credential: %v", err)
			}
		})
	}
}

func TestParseIndexRejectsTooManyVersionsOrPackages(t *testing.T) {
	env := newTestEnv(t)
	base := validIndexVersion(t, env, "weather", "1.0.0")
	versions := make([]Version, maxIndexVersionsPerPkg+1)
	for i := range versions {
		v := base
		v.Version = fmt.Sprintf("1.0.%d", i)
		versions[i] = v
	}
	data, err := jsonx.Marshal(Index{Schema: 1, Packages: []Package{{Name: "weather", Versions: versions[:1]}}})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if _, err := ParseIndex(data); err != nil {
		t.Fatalf("small index rejected: %v", err)
	}
	tooMany, err := jsonx.Marshal(Index{Schema: 1, Packages: []Package{{Name: "weather", Versions: versions}}})
	if err != nil {
		t.Fatalf("marshal many: %v", err)
	}
	if _, err := ParseIndex(tooMany); !errors.Is(err, ErrInvalidIndex) || !strings.Contains(err.Error(), "limit") {
		t.Fatalf("too many versions err = %v", err)
	}
}

func TestChannelAllowsAndConstraints(t *testing.T) {
	mustVersion := func(s string) plugin.Version {
		parsed, err := plugin.ParseVersion(s)
		if err != nil {
			t.Fatalf("parse %s: %v", s, err)
		}
		return parsed
	}
	stable := mustVersion("1.0.0")
	rc := mustVersion("1.1.0-rc.1")
	beta := mustVersion("1.2.0-beta.1")
	if !channelAllows("stable", stable, false) || channelAllows("stable", rc, false) || channelAllows("stable", beta, false) {
		t.Fatal("stable channel semantics wrong")
	}
	if !channelAllows("rc", stable, false) || !channelAllows("rc", rc, false) || channelAllows("rc", beta, false) {
		t.Fatal("rc channel semantics wrong")
	}
	if !channelAllows("beta", beta, false) || !channelAllows("stable", beta, true) {
		t.Fatal("beta/allow prerelease semantics wrong")
	}
	dep, err := parseConstraint("weather", "^1.0.0")
	if err != nil || !dep.Matches(stable) || dep.Matches(mustVersion("2.0.0")) {
		t.Fatalf("constraint parse/match: %v", err)
	}
	if _, err := parseConstraint("weather", ">="); err == nil {
		t.Fatal("invalid constraint accepted")
	}
	if deriveChannel(stable) != "stable" || deriveChannel(rc) != "rc" || deriveChannel(beta) != "beta" {
		t.Fatal("deriveChannel mismatch")
	}
}
