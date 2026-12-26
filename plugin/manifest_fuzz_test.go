package plugin

import (
	"bytes"
	"reflect"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

func FuzzManifestJSONValidation(f *testing.F) {
	for _, seed := range [][]byte{
		[]byte(`{"api_version":"v2","name":"ping","version":"1.2.3","description":"ping plugin","scope":"account","source":"builtin","isolation":"inproc"}`),
		[]byte(`{"api_version":"v2","name":"weather","version":"0.1.0","scope":"node","source":"wasm","isolation":"sandbox","deps":["permission@>=2.1.0"],"optional_deps":["i18n"],"capabilities":["state","http"]}`),
		[]byte(`{"api_version":"v2","name":"bad-cap","version":"0.1.0","scope":"account","source":"wasm","isolation":"sandbox","capabilities":["state","network"]}`),
		[]byte(`{"api_version":"v2","name":"dup-cap","version":"0.1.0","scope":"account","source":"wasm","isolation":"sandbox","capabilities":["state","state"]}`),
		[]byte(`{"api_version":"v2","name":"native","version":"1.0.0","scope":"cluster","source":"native","isolation":"inproc"}`),
		[]byte(`{"api_version":"v2","name":"proc","version":"1.0.0","scope":"account","source":"process","isolation":"process"}`),
		[]byte(`{"api_version":"v2","name":"bad-source","version":"1.0.0","scope":"account","source":"wasm","isolation":"inproc"}`),
		[]byte(`{"api_version":"v2","name":"bad-scope","version":"1.0.0","scope":"global","source":"builtin","isolation":"inproc"}`),
		[]byte(`{"api_version":"v2","name":"bad-dep","version":"1.0.0","scope":"account","source":"builtin","isolation":"inproc","deps":["permission@>=bad","permission"]}`),
		[]byte(`{"api_version":"v2","name":"","version":"1.0.0","scope":"account","source":"builtin","isolation":"inproc"}`),
		[]byte(`{"api_version":"v2","name":"dup","version":"1.0.0","scope":"account","source":"builtin","isolation":"inproc","deps":["a","a"]}`),
		[]byte(`{"api_version":"v2","name":"unicode-\u0000","version":"1.0.0","scope":"account","source":"builtin","isolation":"inproc"}`),
		[]byte(`null`),
		[]byte(`{`),
		// 回归 #723：显式空数组解码出的非 nil 空切片在 omitempty 往返后变 nil。
		[]byte(`{"api_version":"v2","name":"empty-arrays","version":"1.0.0","scope":"node","source":"wasm","isolation":"sandbox","deps":[],"optional_deps":[],"capabilities":[],"state_namespaces":[],"rebuildable_state_namespaces":[]}`),
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 64<<10 {
			return
		}
		var m Manifest
		if err := jsonx.Unmarshal(data, &m); err != nil {
			return
		}
		err1 := m.Validate()
		err2 := m.Validate()
		if (err1 == nil) != (err2 == nil) {
			t.Fatalf("Manifest.Validate not deterministic: %v vs %v", err1, err2)
		}
		req, opt, depErr := m.Dependencies()
		if depErr != nil && err1 == nil {
			t.Fatalf("Validate accepted manifest with invalid dependencies: %v", depErr)
		}
		if err1 != nil {
			return
		}
		if m.Name == "" {
			t.Fatal("Validate accepted empty manifest name")
		}
		if m.Source == SourceKind("process") {
			t.Fatal("Validate accepted unimplemented process source")
		}
		switch m.Scope {
		case ScopeAccount, ScopeNode, ScopeCluster:
		default:
			t.Fatalf("Validate accepted invalid scope %q", m.Scope)
		}
		switch m.Source {
		case SourceBuiltin, SourceNative:
			if m.Isolation != IsolationInProc {
				t.Fatalf("Validate accepted %s/%s", m.Source, m.Isolation)
			}
		case SourceWASM:
			if m.Isolation != IsolationSandbox {
				t.Fatalf("Validate accepted wasm/%s", m.Isolation)
			}
		default:
			t.Fatalf("Validate accepted invalid source %q", m.Source)
		}
		if len(req)+len(opt) == 0 && (len(m.Deps) > 0 || len(m.OptionalDeps) > 0) {
			t.Fatalf("Dependencies dropped declarations: %+v", m)
		}
		raw1, err := jsonx.Marshal(m)
		if err != nil {
			t.Fatalf("Marshal(valid manifest): %v", err)
		}
		raw2, err := jsonx.Marshal(m)
		if err != nil {
			t.Fatalf("Marshal(valid manifest) second: %v", err)
		}
		if !bytes.Equal(raw1, raw2) {
			t.Fatalf("manifest encoding not deterministic:\n%s\n%s", raw1, raw2)
		}
		var round Manifest
		if err := jsonx.Unmarshal(raw1, &round); err != nil {
			t.Fatalf("round-trip Unmarshal: %v", err)
		}
		// 回归 #723：JSON 空数组与缺省无法区分，omitempty 往返后空切片变 nil。
		got := canonicalManifestForRoundTrip(round)
		want := canonicalManifestForRoundTrip(m)
		if !reflect.DeepEqual(want, got) {
			t.Fatalf("manifest round-trip mismatch:\n got=%+v\nwant=%+v", got, want)
		}
	})
}

func canonicalManifestForRoundTrip(m Manifest) Manifest {
	if len(m.Deps) == 0 {
		m.Deps = nil
	}
	if len(m.OptionalDeps) == 0 {
		m.OptionalDeps = nil
	}
	if len(m.Capabilities) == 0 {
		m.Capabilities = nil
	}
	if len(m.StateNamespaces) == 0 {
		m.StateNamespaces = nil
	}
	if len(m.RebuildableStateNamespaces) == 0 {
		m.RebuildableStateNamespaces = nil
	}
	return m
}
