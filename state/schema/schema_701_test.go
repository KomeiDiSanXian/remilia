package schema

// 回归 #701：已知版本化记录的空值/非对象 fail closed 校验。

import (
	"errors"
	"testing"
)

type knownShape701 struct {
	name string
	ns   string
	key  string
	max  int
}

func knownVersionedShapes701() []knownShape701 {
	account := "default/onebot/10001"
	return []knownShape701{
		{"fsm", account + "/fsm", "form/g/u", 1},
		{"scheduler job", account + "/scheduler", "job/x", 1},
		{"scheduler claim", account + "/scheduler", "claim/x/1", 1},
		{"jobs", account + "/jobs", "job/x", 1},
		{"job", account + "/job", "job/x", 1},
		{"ai.session", account + "/ai.session", "chat:g", 1},
		{"ai.policy", account + "/ai.policy", "chat:g", 1},
		{"ai.budget", account + "/ai.budget", "chat:g", 1},
		{"ai.quota state", account + "/ai.quota", "account:state", 1},
		{"ai.quota policy", account + "/ai.quota", "account:policy", 1},
		{"ai.kb document", account + "/ai.kb", "doc:d1", 2},
		{"ai.kb index meta", account + "/ai.kb", "idx:meta", 1},
		{"ai.kb index document", account + "/ai.kb", "idx:g:g1:doc:d1", 1},
		{"interaction approval", account + "/interaction", "approval:req1", 1},
		{"connector cursor", account + "/connector:feed", "cursor", 1},
	}
}

func TestKnownVersionedRecordsRejectEmptyAndNonObjectValues701(t *testing.T) {
	corruptValues := []struct {
		name string
		raw  []byte
	}{
		{"nil", nil},
		{"empty", []byte{}},
		{"whitespace", []byte(" \t\r\n ")},
		{"null", []byte("null")},
		{"array", []byte("[]")},
		{"number", []byte("123")},
		{"boolean", []byte("true")},
		{"string", []byte(`"str"`)},
		{"invalid text", []byte("not json")},
		{"broken object", []byte(`{"schema_version":1`)},
	}
	shapes := knownVersionedShapes701()
	for _, shape := range shapes {
		t.Run(shape.name, func(t *testing.T) {
			for _, tc := range corruptValues {
				t.Run(tc.name, func(t *testing.T) {
					v, err := Inspect(shape.ns, shape.key, tc.raw)
					if v != LegacyVersion {
						t.Fatalf("Inspect(%s/%s) version = %d, want 0", shape.ns, shape.key, v)
					}
					if !errors.Is(err, ErrCorrupt) {
						t.Fatalf("Inspect(%s/%s, %q) err = %v, want ErrCorrupt", shape.ns, shape.key, tc.raw, err)
					}
					var schemaErr *Error
					if !errors.As(err, &schemaErr) || schemaErr == nil || len(schemaErr.Issues) != 1 {
						t.Fatalf("Inspect(%s/%s) typed error = %#v, want one *Error issue", shape.ns, shape.key, err)
					}
					issue := schemaErr.Issues[0]
					if issue.Namespace != shape.ns || issue.Key != shape.key ||
						issue.SchemaVersion != LegacyVersion || issue.Supported != shape.max ||
						issue.Reason != "corrupt" || !errors.Is(issue.Err, ErrCorrupt) {
						t.Fatalf("Inspect(%s/%s) issue = %+v, want corrupt supported=%d", shape.ns, shape.key, issue, shape.max)
					}
					if err := Check(shape.ns, shape.key, tc.raw); !errors.Is(err, ErrCorrupt) {
						t.Fatalf("Check(%s/%s) err = %v, want ErrCorrupt", shape.ns, shape.key, err)
					}
					issues := InspectEntries([]Entry{{Namespace: shape.ns, Key: shape.key, Value: tc.raw}})
					if len(issues) != 1 || !errors.Is(issues[0].Err, ErrCorrupt) || issues[0].Supported != shape.max {
						t.Fatalf("InspectEntries(%s/%s) = %+v, want one corrupt issue", shape.ns, shape.key, issues)
					}
				})
			}

			// JSON objects keep distinct typed semantics: missing/0 is
			// ErrMissingSchemaVersion; invalid/future versions fail closed.
			missing := []byte(`{"machine":"m"}`)
			if _, err := Inspect(shape.ns, shape.key, missing); !errors.Is(err, ErrMissingSchemaVersion) {
				t.Fatalf("missing schema_version (%s/%s) err = %v, want ErrMissingSchemaVersion", shape.ns, shape.key, err)
			}
			zero := []byte(`{"schema_version":0,"machine":"m"}`)
			if _, err := Inspect(shape.ns, shape.key, zero); !errors.Is(err, ErrMissingSchemaVersion) {
				t.Fatalf("schema_version 0 (%s/%s) err = %v, want ErrMissingSchemaVersion", shape.ns, shape.key, err)
			}
			for _, raw := range [][]byte{
				[]byte(`{"schema_version":-1}`),
				[]byte(`{"schema_version":"1"}`),
				[]byte(`{"schema_version":1.5}`),
				[]byte(`{"schema_version":null}`),
				[]byte(`{"schema_version":true}`),
				[]byte(`{"schema_version":[]}`),
				[]byte(`{"schema_version":1} trailing`),
			} {
				if err := Check(shape.ns, shape.key, raw); !errors.Is(err, ErrCorrupt) {
					t.Fatalf("Check(%s/%s, %q) err = %v, want ErrCorrupt", shape.ns, shape.key, raw, err)
				}
			}
			future := []byte(`{"schema_version":100,"state":"future"}`)
			err := Check(shape.ns, shape.key, future)
			if !errors.Is(err, ErrFutureVersion) {
				t.Fatalf("future Check(%s/%s) err = %v, want ErrFutureVersion", shape.ns, shape.key, err)
			}
			var schemaErr *Error
			if !errors.As(err, &schemaErr) || len(schemaErr.Issues) != 1 ||
				schemaErr.Issues[0].Supported != shape.max || schemaErr.Issues[0].SchemaVersion != 100 {
				t.Fatalf("future Check(%s/%s) issue = %+v, want supported=%d version=100", shape.ns, shape.key, schemaErr, shape.max)
			}
			current := []byte(`{"schema_version":` + itoa(shape.max) + `,"state":"current"}`)
			v, err := Inspect(shape.ns, shape.key, current)
			if err != nil || v != shape.max {
				t.Fatalf("current Inspect(%s/%s) = (%d, %v), want (%d, nil)", shape.ns, shape.key, v, err, shape.max)
			}
		})
	}
}

func itoa(v int) string {
	switch v {
	case 1:
		return "1"
	case 2:
		return "2"
	default:
		return "0"
	}
}

func TestKnownVersionedLegacyAndDirectAliasesRejectNonObjects701(t *testing.T) {
	shapes := []knownShape701{
		{"legacy shorthand fsm", "acct/fsm", "form/g/u", 1},
		{"direct fsm", "fsm", "form/g/u", 1},
		{"direct scheduler", "scheduler", "job/x", 1},
		{"direct ai session", "ai.session", "chat:g", 1},
		{"direct ai kb doc", "ai.kb", "doc:d1", 2},
		{"direct interaction approval", "interaction", "approval:req1", 1},
		{"direct connector cursor", "connector:feed", "cursor", 1},
	}
	for _, shape := range shapes {
		for _, raw := range [][]byte{nil, []byte("   "), []byte("null"), []byte("[]"), []byte("123"), []byte(`"str"`), []byte("not json"), []byte("{broken")} {
			if _, err := Inspect(shape.ns, shape.key, raw); !errors.Is(err, ErrCorrupt) {
				t.Fatalf("Inspect(%s/%s, %q) err = %v, want ErrCorrupt", shape.ns, shape.key, raw, err)
			}
		}
	}
}

func TestUnknownNamespacesAndKeyShapesStayPermissive701(t *testing.T) {
	account := "default/onebot/10001"
	unknownNamespaces := []string{
		"other",
		"mystery-namespace",
		account + "/my.ns/ai.kb",
		account + "/my.ns/fsm",
		account + "/plugin/my.ns/ai.kb",
		"plugin/foo/ai.kb",
		"wasm/foo/ai.kb",
		"@node/node-a/scheduler",
		"@node/node-a/plugin/foo/fsm",
		"@cluster/plugin/foo/ai.kb",
	}
	for _, ns := range unknownNamespaces {
		for _, raw := range [][]byte{nil, []byte("   "), []byte("null"), []byte("[]"), []byte("not json"), []byte(`{"state":"unversioned"}`)} {
			v, err := Inspect(ns, "k", raw)
			if err != nil || v != LegacyVersion {
				t.Fatalf("unknown namespace %q raw %q Inspect = (%d, %v), want (0, nil)", ns, raw, v, err)
			}
		}
		if v, err := Inspect(ns, "k", []byte(`{"schema_version":99}`)); err != nil || v != 99 {
			t.Fatalf("unknown namespace %q versioned Inspect = (%d, %v), want (99, nil)", ns, v, err)
		}
	}
	unknownKeys := []struct {
		ns, key string
	}{
		{account + "/ai.kb", "doc"},
		{account + "/ai.kb", "unrelated"},
		{account + "/interaction", "token:abc"},
		{account + "/connector:feed", "health:last"},
	}
	for _, tc := range unknownKeys {
		if max, ok := SupportedVersionFor(tc.ns, tc.key); ok || max != 0 {
			t.Fatalf("SupportedVersionFor(%s/%s) = (%d,%v), want unknown", tc.ns, tc.key, max, ok)
		}
		for _, raw := range [][]byte{nil, []byte("null"), []byte("[]"), []byte("not json")} {
			if v, err := Inspect(tc.ns, tc.key, raw); err != nil || v != LegacyVersion {
				t.Fatalf("unknown key %s/%s raw %q Inspect = (%d, %v), want (0, nil)", tc.ns, tc.key, raw, v, err)
			}
		}
		if v, err := Inspect(tc.ns, tc.key, []byte(`{"schema_version":99}`)); err != nil || v != 99 {
			t.Fatalf("unknown key %s/%s versioned Inspect = (%d, %v), want (99, nil)", tc.ns, tc.key, v, err)
		}
	}
	// Batch inspection reports every corrupt known record and no unknown ones.
	entries := []Entry{
		{Namespace: account + "/fsm", Key: "empty", Value: nil},
		{Namespace: account + "/ai.session", Key: "null", Value: []byte("null")},
		{Namespace: account + "/my.ns/ai.kb", Key: "doc:x", Value: nil},
		{Namespace: account + "/plugin/foo/fsm", Key: "k", Value: []byte("not json")},
	}
	issues := InspectEntries(entries)
	if len(issues) != 2 {
		t.Fatalf("InspectEntries issues = %+v, want 2", issues)
	}
	if issues[0].Key != "empty" || issues[1].Key != "null" {
		t.Fatalf("InspectEntries issue order/keys = %+v", issues)
	}
	for _, issue := range issues {
		if !errors.Is(issue.Err, ErrCorrupt) || issue.Reason != "corrupt" {
			t.Fatalf("InspectEntries issue = %+v, want corrupt", issue)
		}
	}
}
