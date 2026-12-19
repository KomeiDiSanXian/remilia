package pkgmgr

import (
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

func TestIndexStateAndSourceRejectInvalidIdentifiers609(t *testing.T) {
	env := newTestEnv(t)
	base := validIndexVersion(t, env, "weather", "1.0.0")
	invalid := []string{"../evil", "foo/bar", `foo\bar`, "foo:bar", "..", "foo..bar", ".hidden", "-bad", "_bad", "trust", "registry", strings.Repeat("a", 101)}
	for _, name := range invalid {
		t.Run("index/"+name, func(t *testing.T) {
			idx := Index{Schema: 1, Packages: []Package{{Name: name, Versions: []Version{base}}}}
			if _, err := ParseIndex(encodeIndex(t, idx)); err == nil {
				t.Fatalf("ParseIndex accepted package name %q", name)
			}
			state := State{Schema: 1, Plugins: []Record{{Name: name, Removed: true}}}
			raw, err := jsonx.Marshal(state)
			if err != nil {
				t.Fatalf("Marshal state: %v", err)
			}
			if _, err := ParseState(raw); err == nil {
				t.Fatalf("ParseState accepted plugin name %q", name)
			}
		})
	}
	validIdx := Index{Schema: 1, Packages: []Package{{Name: "foo.bar-1_2", Versions: []Version{base}}}}
	if _, err := ParseIndex(encodeIndex(t, validIdx)); err != nil {
		t.Fatalf("ParseIndex rejected valid dotted/hyphenated name: %v", err)
	}
	validState := State{Schema: 1, Plugins: []Record{{Name: "foo.bar-1_2", Removed: true}}}
	raw, err := jsonx.Marshal(validState)
	if err != nil {
		t.Fatalf("Marshal state: %v", err)
	}
	if _, err := ParseState(raw); err != nil {
		t.Fatalf("ParseState rejected valid dotted/hyphenated name: %v", err)
	}

	badSources := []string{"../evil", "foo/bar", `foo\bar`, "foo:bar", "foo..bar", ".hidden", "-bad", "_bad"}
	for _, name := range badSources {
		cfg := Config{Sources: []SourceConfig{{Name: name, Type: "directory", Path: "p"}}}
		if err := cfg.Validate(); err == nil {
			t.Fatalf("Config.Validate accepted source name %q", name)
		}
	}
	good := Config{Sources: []SourceConfig{{Name: "team.registry-1_2", Type: "directory", Path: "p"}}}
	if err := good.Validate(); err != nil {
		t.Fatalf("Config.Validate rejected valid source name: %v", err)
	}
}
