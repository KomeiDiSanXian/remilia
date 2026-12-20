package schema

// 回归 #702：保留根 tenant 之外的账号命名空间解析与 schema 校验。

import (
	"errors"
	"testing"
)

func TestReservedRootTenantNamespacesResolveAndEnforceSchema702(t *testing.T) {
	tenants := []struct {
		name    string
		account string
	}{
		{"plugin tenant", "plugin/onebot/10001"},
		{"wasm tenant", "wasm/onebot/10001"},
		{"connector tenant", "connector/onebot/10001"},
		{"at-prefixed tenant", "@tenant/onebot/10001"},
	}
	shapes := knownVersionedShapes701()
	for _, tenant := range tenants {
		t.Run(tenant.name, func(t *testing.T) {
			for _, shape := range shapes {
				// Replace the canonical account prefix with the tenant under test.
				suffix := shape.ns[len("default/onebot/10001"):]
				ns := tenant.account + suffix
				max, known := SupportedVersionFor(ns, shape.key)
				if !known || max != shape.max {
					t.Fatalf("SupportedVersionFor(%s/%s) = (%d,%v), want (%d,true)", ns, shape.key, max, known, shape.max)
				}
				if nsVersion, ok := SupportedVersion(ns); !ok || nsVersion < max {
					t.Fatalf("SupportedVersion(%s) = (%d,%v), want >= %d known", ns, nsVersion, ok, max)
				}
				if err := Check(ns, shape.key, []byte(`{"schema_version":1}`)); shape.max == 1 && err != nil {
					t.Fatalf("current record %s/%s rejected: %v", ns, shape.key, err)
				}
				for _, raw := range [][]byte{nil, []byte("  "), []byte("null"), []byte("[]"), []byte("123"), []byte(`"str"`), []byte("not json"), []byte("{broken")} {
					_, err := Inspect(ns, shape.key, raw)
					if !errors.Is(err, ErrCorrupt) {
						t.Fatalf("Inspect(%s/%s, %q) err = %v, want ErrCorrupt", ns, shape.key, raw, err)
					}
					var schemaErr *Error
					if !errors.As(err, &schemaErr) || len(schemaErr.Issues) != 1 || schemaErr.Issues[0].Supported != shape.max {
						t.Fatalf("Inspect(%s/%s) typed error = %#v, want *Error supported=%d", ns, shape.key, err, shape.max)
					}
				}
				if _, err := Inspect(ns, shape.key, []byte(`{"state":"missing"}`)); !errors.Is(err, ErrMissingSchemaVersion) {
					t.Fatalf("Inspector missing version %s/%s err = %v, want ErrMissingSchemaVersion", ns, shape.key, err)
				}
				future := []byte(`{"schema_version":99,"state":"future"}`)
				err := Check(ns, shape.key, future)
				if !errors.Is(err, ErrFutureVersion) {
					t.Fatalf("future Check(%s/%s) err = %v, want ErrFutureVersion", ns, shape.key, err)
				}
				var schemaErr *Error
				if !errors.As(err, &schemaErr) || schemaErr.Issues[0].Supported != shape.max {
					t.Fatalf("future Check(%s/%s) issue = %+v, want supported=%d", ns, shape.key, schemaErr, shape.max)
				}
			}
		})
	}
}

func TestProbeCasesForIssue702ResolveKnownSchema(t *testing.T) {
	cases := []struct {
		ns, key string
		max     int
	}{
		{"plugin/onebot/10001/fsm", "form/g/u", 1},
		{"wasm/onebot/10001/ai.session", "chat:g", 1},
		{"connector/onebot/10001/scheduler", "job/x", 1},
		{"@tenant/onebot/10001/fsm", "form/g/u", 1},
	}
	for _, tc := range cases {
		max, known := SupportedVersionFor(tc.ns, tc.key)
		if !known || max != tc.max {
			t.Fatalf("SupportedVersionFor(%s/%s) = (%d,%v), want (%d,true)", tc.ns, tc.key, max, known, tc.max)
		}
		future := []byte(`{"schema_version":99,"machine":"x"}`)
		err := Check(tc.ns, tc.key, future)
		if !errors.Is(err, ErrFutureVersion) {
			t.Fatalf("Check(%s/%s future) err = %v, want ErrFutureVersion", tc.ns, tc.key, err)
		}
		if _, err := Inspect(tc.ns, tc.key, []byte("not json")); !errors.Is(err, ErrCorrupt) {
			t.Fatalf("Inspect(%s/%s non-object) err = %v, want ErrCorrupt", tc.ns, tc.key, err)
		}
		if _, err := Inspect(tc.ns, tc.key, []byte(`{"machine":"x"}`)); !errors.Is(err, ErrMissingSchemaVersion) {
			t.Fatalf("Inspect(%s/%s missing version) err = %v, want ErrMissingSchemaVersion", tc.ns, tc.key, err)
		}
	}
}

func TestPluginOwnedAndReservedScopeNamespacesStayUnvalidated702(t *testing.T) {
	account := "default/onebot/10001"
	for _, ns := range []string{
		account + "/my.ns/ai.kb",
		account + "/my.ns/fsm",
		account + "/plugin/foo/ai.kb",
		account + "/plugin/foo/fsm",
		account + "/wasm/" + account + "/guest/my.ns/fsm",
		"plugin/foo/ai.kb",
		"wasm/foo/ai.kb",
		"@node/node-a/scheduler",
		"@node/node-a/plugin/foo/fsm",
		"@cluster/plugin/foo/ai.kb",
		"@node/onebot/10001/fsm",
		"@cluster/onebot/10001/ai.session",
	} {
		if max, ok := SupportedVersionFor(ns, "doc:d1"); ok || max != 0 {
			t.Fatalf("SupportedVersionFor(%s) = (%d,%v), want unknown", ns, max, ok)
		}
		if v, err := Inspect(ns, "k", []byte(`{"schema_version":99}`)); err != nil || v != 99 {
			t.Fatalf("Inspect(%s future) = (%d,%v), want (99,nil)", ns, v, err)
		}
		if v, err := Inspect(ns, "k", []byte("not json")); err != nil || v != LegacyVersion {
			t.Fatalf("Inspect(%s non-object) = (%d,%v), want (0,nil)", ns, v, err)
		}
		if v, err := Inspect(ns, "k", nil); err != nil || v != LegacyVersion {
			t.Fatalf("Inspect(%s empty) = (%d,%v), want (0,nil)", ns, v, err)
		}
	}
}
