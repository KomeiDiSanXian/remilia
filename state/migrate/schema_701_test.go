package migrate

import (
	"context"
	"errors"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/state/schema"
)

func knownMigrateShapes701() []struct {
	name, ns, key string
	max           int
} {
	account := "default/onebot/10001"
	return []struct {
		name, ns, key string
		max           int
	}{
		{"fsm", account + "/fsm", "form/g/u", 1},
		{"scheduler", account + "/scheduler", "job/x", 1},
		{"jobs", account + "/jobs", "job/x", 1},
		{"job", account + "/job", "job/x", 1},
		{"ai.session", account + "/ai.session", "chat:g", 1},
		{"ai.policy", account + "/ai.policy", "chat:g", 1},
		{"ai.budget", account + "/ai.budget", "chat:g", 1},
		{"ai.quota", account + "/ai.quota", "account:state", 1},
		{"ai.kb doc", account + "/ai.kb", "doc:d1", 2},
		{"ai.kb idx", account + "/ai.kb", "idx:meta", 1},
		{"interaction approval", account + "/interaction", "approval:req1", 1},
		{"connector cursor", account + "/connector:feed", "cursor", 1},
	}
}

func TestMigrateRejectsEmptyAndNonObjectKnownRecords701(t *testing.T) {
	ctx := context.Background()
	corruptValues := []struct {
		name string
		raw  []byte
	}{
		{"nil", nil},
		{"empty", []byte{}},
		{"whitespace", []byte(" \t\n")},
		{"null", []byte("null")},
		{"array", []byte("[]")},
		{"number", []byte("123")},
		{"string", []byte(`"str"`)},
		{"boolean", []byte("true")},
		{"invalid json", []byte("not json")},
		{"broken object", []byte("{broken")},
	}
	for _, shape := range knownMigrateShapes701() {
		for _, corrupt := range corruptValues {
			t.Run(shape.name+"/"+corrupt.name, func(t *testing.T) {
				src := state.NewMemory()
				dst := state.NewMemory()
				if err := src.Put(ctx, shape.ns, shape.key, corrupt.raw); err != nil {
					t.Fatal(err)
				}
				if err := dst.Put(ctx, "default/onebot/10001/state", "marker", []byte("destination-keep")); err != nil {
					t.Fatal(err)
				}
				srcBefore := snapshotMap649(t, src)
				dstBefore := snapshotMap649(t, dst)
				_, err := Run(ctx, src, dst, Options{})
				if !errors.Is(err, schema.ErrCorrupt) {
					t.Fatalf("Run error = %v, want schema.ErrCorrupt", err)
				}
				var schemaErr *schema.Error
				if !errors.As(err, &schemaErr) || len(schemaErr.Issues) != 1 {
					t.Fatalf("Run typed error = %#v, want one *schema.Error issue", err)
				}
				issue := schemaErr.Issues[0]
				if issue.Namespace != shape.ns || issue.Key != shape.key ||
					issue.SchemaVersion != schema.LegacyVersion || issue.Supported != shape.max ||
					issue.Reason != "corrupt" || !errors.Is(issue.Err, schema.ErrCorrupt) {
					t.Fatalf("Run issue = %+v, want corrupt supported=%d", issue, shape.max)
				}
				assertSnapshotEqual649(t, srcBefore, snapshotMap649(t, src))
				assertSnapshotEqual649(t, dstBefore, snapshotMap649(t, dst))
				if got, _ := src.Get(ctx, shape.ns, shape.key); string(got) != string(corrupt.raw) {
					t.Fatalf("source bytes changed: got %q want %q", got, corrupt.raw)
				}
			})
		}
	}
}

func TestMigrateRejectsCorruptDestinationAndKeepsBothSides701(t *testing.T) {
	ctx := context.Background()
	account := "default/onebot/10001"
	valid := []byte(`{"schema_version":1,"machine":"signup","state":"name"}`)
	for _, raw := range [][]byte{nil, []byte(""), []byte("null"), []byte("[]"), []byte("123"), []byte("not json")} {
		src := state.NewMemory()
		dst := state.NewMemory()
		if err := src.Put(ctx, account+"/fsm", "form/g/u", valid); err != nil {
			t.Fatal(err)
		}
		if err := dst.Put(ctx, account+"/fsm", "form/g/u", raw); err != nil {
			t.Fatal(err)
		}
		if err := dst.Put(ctx, account+"/state", "marker", []byte("keep")); err != nil {
			t.Fatal(err)
		}
		srcBefore := snapshotMap649(t, src)
		dstBefore := snapshotMap649(t, dst)
		if _, err := Run(ctx, src, dst, Options{}); !errors.Is(err, schema.ErrCorrupt) {
			t.Fatalf("Run with corrupt destination %q error = %v, want schema.ErrCorrupt", raw, err)
		}
		assertSnapshotEqual649(t, srcBefore, snapshotMap649(t, src))
		assertSnapshotEqual649(t, dstBefore, snapshotMap649(t, dst))
	}
}

func TestMigrateStillCopiesNonObjectUnknownAndPluginSubnamespaces701(t *testing.T) {
	ctx := context.Background()
	src := state.NewMemory()
	dst := state.NewMemory()
	account := "default/onebot/10001"
	entries := []state.Entry{
		{Namespace: account + "/my.ns/fsm", Key: "empty", Value: nil},
		{Namespace: account + "/my.ns/ai.kb", Key: "doc:bad", Value: []byte("not json")},
		{Namespace: account + "/plugin/foo/fsm", Key: "k", Value: []byte("null")},
		{Namespace: "plugin/foo/ai.kb", Key: "doc:x", Value: []byte("[]")},
		{Namespace: "wasm/foo/ai.kb", Key: "doc:x", Value: []byte("123")},
		{Namespace: "@cluster/plugin/foo/ai.kb", Key: "doc:x", Value: []byte(`{"schema_version":99}`)},
		{Namespace: "@node/node-a/scheduler", Key: "job/x", Value: []byte("{}")},
	}
	for _, entry := range entries {
		if err := src.Put(ctx, entry.Namespace, entry.Key, entry.Value); err != nil {
			t.Fatal(err)
		}
	}
	result, err := Run(ctx, src, dst, Options{DryRun: true})
	if err != nil {
		t.Fatalf("dry-run migrate plugin/unknown namespaces: %v", err)
	}
	if result.SourceRecords != len(entries) || result.RecordsWritten != len(entries) {
		t.Fatalf("dry-run result = %+v, want %d source/written records", result, len(entries))
	}
	result, err = Run(ctx, src, dst, Options{})
	if err != nil {
		t.Fatalf("migrate plugin/unknown namespaces: %v", err)
	}
	if result.RecordsWritten != len(entries) || !result.Verified {
		t.Fatalf("migrate result = %+v, want %d written verified", result, len(entries))
	}
	after := snapshotMap649(t, dst)
	for _, entry := range entries {
		if got := after[entry.Namespace+"\x00"+entry.Key]; got != string(entry.Value) {
			t.Fatalf("migrated unknown record %s/%s = %q, want %q", entry.Namespace, entry.Key, got, entry.Value)
		}
	}
}
