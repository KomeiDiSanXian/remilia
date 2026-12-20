package backup

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/state/schema"
)

func buildStateArchive701(t *testing.T, records []StateRecord) []byte {
	t.Helper()
	ctx := context.Background()
	account := testAccount
	var payload bytes.Buffer
	if err := EncodeStateRecords(ctx, &payload, AccountScope(account), nil, records); err != nil {
		t.Fatalf("EncodeStateRecords: %v", err)
	}
	comp := validComponent(account+"/state", "state", KindState, account, StatePayloadFormat, len(records), payload.Bytes())
	manifest := testManifest([]string{account}, comp)
	var archive bytes.Buffer
	if err := WriteArchive(&archive, manifest, []ArchiveEntry{{Component: comp, Data: payload.Bytes()}}); err != nil {
		t.Fatalf("WriteArchive: %v", err)
	}
	return archive.Bytes()
}

func TestBackupVerifyDecodeRejectEmptyAndNonObjectKnownRecords701(t *testing.T) {
	account := testAccount
	shapes := []struct {
		ns, key string
		max     int
	}{
		{account + "/fsm", "form/g/u", 1},
		{account + "/scheduler", "job/x", 1},
		{account + "/jobs", "job/x", 1},
		{account + "/job", "job/x", 1},
		{account + "/ai.session", "chat:g", 1},
		{account + "/ai.policy", "chat:g", 1},
		{account + "/ai.budget", "chat:g", 1},
		{account + "/ai.quota", "account:state", 1},
		{account + "/ai.kb", "doc:d1", 2},
		{account + "/ai.kb", "idx:meta", 1},
		{account + "/interaction", "approval:req1", 1},
		{account + "/connector:feed", "cursor", 1},
	}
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
	for _, shape := range shapes {
		for _, corrupt := range corruptValues {
			t.Run(shape.ns+"/"+shape.key+"/"+corrupt.name, func(t *testing.T) {
				raw := buildStateArchive701(t, []StateRecord{{Namespace: shape.ns, Key: shape.key, Value: corrupt.raw}})
				report, err := VerifyReader(bytes.NewReader(raw), VerifyOptions{})
				if !errors.Is(err, schema.ErrCorrupt) {
					t.Fatalf("VerifyReader error = %v, want schema.ErrCorrupt (report=%+v)", err, report)
				}
				var schemaErr *schema.Error
				if !errors.As(err, &schemaErr) || len(schemaErr.Issues) != 1 {
					t.Fatalf("VerifyReader typed error = %#v, want one *schema.Error issue", err)
				}
				issue := schemaErr.Issues[0]
				if issue.Namespace != shape.ns || issue.Key != shape.key || issue.Supported != shape.max ||
					issue.Reason != "corrupt" || issue.SchemaVersion != schema.LegacyVersion {
					t.Fatalf("VerifyReader issue = %+v, want corrupt supported=%d", issue, shape.max)
				}
				if _, err := DecodeReader(bytes.NewReader(raw), VerifyOptions{}); !errors.Is(err, schema.ErrCorrupt) {
					t.Fatalf("DecodeReader error = %v, want schema.ErrCorrupt", err)
				}
				if corrupt.name == "empty" {
					// DecodeFile fails closed before any restore caller can use the archive.
					path := filepath.Join(t.TempDir(), "corrupt.rbk")
					if err := os.WriteFile(path, raw, 0o600); err != nil {
						t.Fatal(err)
					}
					if _, err := DecodeFile(path, VerifyOptions{}); !errors.Is(err, schema.ErrCorrupt) {
						t.Fatalf("DecodeFile error = %v, want schema.ErrCorrupt", err)
					}
				}
			})
		}
	}
}

func TestBackupVerifyDecodeStillAcceptsNonObjectUnknownAndPluginSubnamespaces701(t *testing.T) {
	account := testAccount
	records := []StateRecord{
		{Namespace: account + "/my.ns/fsm", Key: "empty", Value: nil},
		{Namespace: account + "/my.ns/ai.kb", Key: "doc:invalid", Value: []byte("not json")},
		{Namespace: account + "/plugin/foo/fsm", Key: "k", Value: []byte("null")},
		{Namespace: account + "/wasm/default/onebot/10001/guest/my.ns/fsm", Key: "k", Value: []byte("[]")},
		{Namespace: account + "/mystery", Key: "number", Value: []byte("123")},
		{Namespace: account + "/state", Key: "versioned-future", Value: []byte(`{"schema_version":99}`)},
	}
	raw := buildStateArchive701(t, records)
	if _, err := VerifyReader(bytes.NewReader(raw), VerifyOptions{}); err != nil {
		t.Fatalf("VerifyReader rejected plugin/unknown records: %v", err)
	}
	archive, err := DecodeReader(bytes.NewReader(raw), VerifyOptions{})
	if err != nil {
		t.Fatalf("DecodeReader rejected plugin/unknown records: %v", err)
	}
	if len(archive.Components) != 1 || len(archive.Components[0].StateRecords) != len(records) {
		t.Fatalf("decoded archive = %+v, want %d records", archive, len(records))
	}
	got := archive.Components[0].StateRecords
	if len(got) != len(records) {
		t.Fatalf("decoded records = %d, want %d", len(got), len(records))
	}
	gotByID := make(map[string]StateRecord, len(got))
	for _, rec := range got {
		gotByID[rec.Namespace+"\x00"+rec.Key] = rec
	}
	for _, want := range records {
		rec, ok := gotByID[want.Namespace+"\x00"+want.Key]
		if !ok || !bytes.Equal(rec.Value, want.Value) {
			t.Fatalf("decoded record %s/%s = %q (ok=%v), want %q", want.Namespace, want.Key, rec.Value, ok, want.Value)
		}
	}
}
