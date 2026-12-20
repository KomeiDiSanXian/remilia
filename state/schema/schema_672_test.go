package schema

import (
	"errors"
	"testing"
)

func TestSupportedVersionFullNamespaceAndKeyAware672(t *testing.T) {
	account := "default/onebot/10001"
	cases := []struct {
		name      string
		namespace string
		key       string
		wantMax   int
		wantKnown bool
	}{
		{"fsm three-segment account", account + "/fsm", "form/g/u", 1, true},
		{"scheduler job", account + "/scheduler", "job/x", 1, true},
		{"scheduler claim", account + "/scheduler", "claim/x/1", 1, true},
		{"jobs", account + "/jobs", "job/x", 1, true},
		{"job legacy alias", account + "/job", "job/x", 1, true},
		{"ai session", account + "/ai.session", "chat:g", 1, true},
		{"ai policy", account + "/ai.policy", "chat:g", 1, true},
		{"ai budget", account + "/ai.budget", "chat:g", 1, true},
		{"ai kb document v2", account + "/ai.kb", "doc:d1", 2, true},
		{"ai kb index meta v1", account + "/ai.kb", "idx:meta", 1, true},
		{"ai kb index document v1", account + "/ai.kb", "idx:g:g1:doc:d1", 1, true},
		{"ai quota usage", account + "/ai.quota", "account:state", 1, true},
		{"ai quota policy", account + "/ai.quota", "account:policy", 1, true},
		{"interaction approval", account + "/interaction", "approval:req", 1, true},
		{"connector poll cursor", account + "/connector:feed", "cursor", 1, true},
		{"legacy test shorthand", "acct/ai.session", "chat:g", 1, true},
		{"direct logical namespace", "fsm", "form/g/u", 1, true},
		// Plugin-owned subnamespaces / node/cluster scope records must not be
		// misclassified by suffix matching.
		{"plugin declared subnamespace ai.kb", account + "/my.ns/ai.kb", "doc:d1", 0, false},
		{"plugin declared subnamespace fsm", account + "/my.ns/fsm", "form/g/u", 0, false},
		{"plugin scoped namespace ai.kb", account + "/plugin/my.ns/ai.kb", "doc:d1", 0, false},
		{"wasm plugin namespace fsm", account + "/wasm/" + account + "/guest/my.ns/fsm", "k", 0, false},
		{"cluster plugin subnamespace ai.kb", "@cluster/plugin/foo/ai.kb", "doc:d1", 0, false},
		{"node plugin subnamespace fsm", "@node/node-a/fsm", "form/g/u", 0, false},
		{"bare plugin subnamespace", "my.ns/ai.kb", "doc:d1", 0, false},
		// Unknown keys in known namespaces are explicitly not validated.
		{"ai kb unknown key shape", account + "/ai.kb", "doc", 0, false},
		{"interaction token record", account + "/interaction", "token:abc", 0, false},
		{"connector non-cursor key", account + "/connector:feed", "health:last", 0, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			max, known := SupportedVersionFor(tc.namespace, tc.key)
			if max != tc.wantMax || known != tc.wantKnown {
				t.Fatalf("SupportedVersionFor(%q,%q) = (%d,%v), want (%d,%v)",
					tc.namespace, tc.key, max, known, tc.wantMax, tc.wantKnown)
			}
		})
	}
	if max, ok := SupportedVersion(account + "/ai.kb"); !ok || max != 2 {
		t.Fatalf("SupportedVersion(ai.kb) = (%d,%v), want (2,true)", max, ok)
	}
	if _, ok := SupportedVersion(account + "/my.ns/ai.kb"); ok {
		t.Fatal("plugin subnamespace with ai.kb suffix was classified as core schema")
	}
}

func TestAICurrentKnowledgeAndRegistryRecordsPassAndFutureFailClosed672(t *testing.T) {
	account := "default/onebot/10001"
	currentDoc := []byte(`{"schema_version":2,"id":"d1","title":"t","text":"hello world","updated_at":"2026-12-19T00:00:00Z"}`)
	if v, err := Inspect(account+"/ai.kb", "doc:d1", currentDoc); err != nil || v != 2 {
		t.Fatalf("current KB doc Inspect = (%d, %v), want (2,nil)", v, err)
	}
	legacyDoc := []byte(`{"id":"old","text":"legacy"}`)
	if _, err := Inspect(account+"/ai.kb", "doc:old", legacyDoc); !errors.Is(err, ErrMissingSchemaVersion) {
		t.Fatalf("schema-0 KB doc Inspect err = %v, want ErrMissingSchemaVersion", err)
	}
	indexMeta := []byte(`{"schema_version":1,"generation":"g1"}`)
	if err := Check(account+"/ai.kb", "idx:meta", indexMeta); err != nil {
		t.Fatalf("current KB index meta rejected: %v", err)
	}
	indexDoc := []byte(`{"schema_version":1,"document_id":"d1","chunks":[]}`)
	if err := Check(account+"/ai.kb", "idx:g:g1:doc:d1", indexDoc); err != nil {
		t.Fatalf("current KB index doc rejected: %v", err)
	}
	futureDoc := []byte(`{"schema_version":99,"id":"future","text":"newer"}`)
	err := Check(account+"/ai.kb", "doc:future", futureDoc)
	if !errors.Is(err, ErrFutureVersion) {
		t.Fatalf("future KB doc err = %v, want ErrFutureVersion", err)
	}
	var schemaErr *Error
	if !errors.As(err, &schemaErr) || len(schemaErr.Issues) != 1 ||
		schemaErr.Issues[0].SchemaVersion != 99 || schemaErr.Issues[0].Supported != 2 {
		t.Fatalf("future KB doc issue = %+v, want schema 99 supported 2", schemaErr)
	}
	if err := Check(account+"/ai.kb", "idx:meta", []byte(`{"schema_version":2,"generation":"g1"}`)); !errors.Is(err, ErrFutureVersion) {
		t.Fatalf("future KB index err = %v, want ErrFutureVersion", err)
	}
	if err := Check(account+"/ai.kb", "doc:corrupt", []byte(`{broken`)); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("corrupt KB doc err = %v, want ErrCorrupt", err)
	}
	if err := Check(account+"/ai.kb", "doc:str", []byte(`{"schema_version":"2"}`)); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("string version KB doc err = %v, want ErrCorrupt", err)
	}

	// Other registry namespaces wired by #672: ai.quota, interaction approvals,
	// connector cursors.
	for _, tc := range []struct {
		ns, key string
		max     int
	}{
		{account + "/ai.quota", "account:state", 1},
		{account + "/ai.quota", "account:policy", 1},
		{account + "/interaction", "approval:req", 1},
		{account + "/connector:feed", "cursor", 1},
	} {
		if err := Check(tc.ns, tc.key, []byte(`{"schema_version":1}`)); err != nil {
			t.Fatalf("current record %s/%s rejected: %v", tc.ns, tc.key, err)
		}
		future := []byte(`{"schema_version":99}`)
		err := Check(tc.ns, tc.key, future)
		if !errors.Is(err, ErrFutureVersion) {
			t.Fatalf("future record %s/%s err = %v, want ErrFutureVersion", tc.ns, tc.key, err)
		}
		if schemaErr, ok := errors.AsType[*Error](err); !ok || schemaErr.Issues[0].Supported != tc.max {
			t.Fatalf("future record %s/%s supported = %+v, want %d", tc.ns, tc.key, schemaErr, tc.max)
		}
	}
}

func TestPluginSubnamespaceAndUnknownVersionedNamespacesNotMisclassified672(t *testing.T) {
	account := "default/onebot/10001"
	future := []byte(`{"schema_version":99,"value":"plugin-owned"}`)
	for _, ns := range []string{
		account + "/my.ns/ai.kb",
		account + "/my.ns/fsm",
		account + "/my.ns/scheduler",
		account + "/my.ns/interaction",
		account + "/plugin/my.ns/ai.kb",
		account + "/plugin/my.ns/fsm",
		"acct/my.ns/ai.kb",
		"@cluster/plugin/foo/ai.kb",
		"@node/node-a/scheduler",
		"@cluster/scheduler",
		"mystery-namespace",
	} {
		key := "doc:x"
		if v, err := Inspect(ns, key, future); err != nil || v != 99 {
			t.Fatalf("plugin/unknown namespace %q Inspect = (%d, %v), want (99,nil)", ns, v, err)
		}
		if err := Check(ns, key, future); err != nil {
			t.Fatalf("plugin/unknown namespace %q Check = %v, want nil", ns, err)
		}
	}
	// Unknown versioned namespace with plugin subnamespace suffix must keep bytes
	// for backup/migrate (no false schema issue).
	entries := []Entry{{Namespace: account + "/my.ns/ai.kb", Key: "doc:x", Value: future}}
	if issues := InspectEntries(entries); len(issues) != 0 {
		t.Fatalf("plugin subnamespace produced schema issues: %+v", issues)
	}
}

func TestSupportedRegistryCoversDocumentedVersionedNamespaces672(t *testing.T) {
	// Every entry in the explicit registry table must resolve with its documented
	// key shape. This fails if a namespace entry is dropped or a new namespace is
	// added without an explicit rule.
	account := "default/onebot/10001"
	expected := map[string]struct {
		key string
		max int
	}{
		"fsm":         {"form/g/u", 1},
		"scheduler":   {"job/x", 1},
		"jobs":        {"job/x", 1},
		"job":         {"job/x", 1},
		"ai.session":  {"chat:g", 1},
		"ai.policy":   {"chat:g", 1},
		"ai.budget":   {"chat:g", 1},
		"ai.quota":    {"account:state", 1},
		"ai.kb":       {"doc:d1", 2},
		"interaction": {"approval:req", 1},
	}
	for ns, want := range expected {
		if _, ok := namespaceVersions[ns]; !ok {
			t.Fatalf("namespaceVersions missing documented namespace %q", ns)
		}
		max, ok := SupportedVersionFor(account+"/"+ns, want.key)
		if !ok || max != want.max {
			t.Fatalf("SupportedVersionFor(%q) = (%d,%v), want (%d,true)", ns, max, ok, want.max)
		}
	}
	if max, ok := SupportedVersionFor(account+"/connector:feed", "cursor"); !ok || max != 1 {
		t.Fatalf("connector cursor = (%d,%v), want (1,true)", max, ok)
	}
}
