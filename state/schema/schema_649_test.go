package schema

import (
	"errors"
	"testing"
)

func TestRecordSchemaInspectLegacyCurrentFutureCorruptAndUnknown649(t *testing.T) {
	// #679：已知 namespace 缺少 schema_version 或 schema_version=0 均按预发布数据拒绝。
	legacy := []byte(`{"state":"pending"}`)
	if _, err := Inspect("acct/fsm", "machine/chat/user", legacy); !errors.Is(err, ErrMissingSchemaVersion) {
		t.Fatalf("missing schema_version inspect err = %v, want ErrMissingSchemaVersion", err)
	}
	zero := []byte(`{"schema_version":0,"state":"pending"}`)
	if _, err := Inspect("acct/fsm", "machine/chat/user", zero); !errors.Is(err, ErrMissingSchemaVersion) {
		t.Fatalf("schema_version 0 inspect err = %v, want ErrMissingSchemaVersion", err)
	}
	// 当前版本接受。
	current := []byte(`{"schema_version":1,"chat_id":"g"}`)
	if v, err := Inspect("acct/ai.session", "chat:g", current); err != nil || v != 1 {
		t.Fatalf("current inspect = (%d, %v), want 1,nil", v, err)
	}
	// 未来版本 fail closed 且 typed。
	future := []byte(`{"schema_version":99,"chat_id":"g"}`)
	if err := Check("acct/ai.session", "chat:g", future); !errors.Is(err, ErrFutureVersion) {
		t.Fatalf("future Check err = %v, want ErrFutureVersion", err)
	}
	var schemaErr *Error
	if !errors.As(func() error { _, err := Inspect("acct/scheduler", "job/x", future); return err }(), &schemaErr) ||
		len(schemaErr.Issues) != 1 || schemaErr.Issues[0].SchemaVersion != 99 {
		t.Fatalf("future Error = %#v, want issue version 99", schemaErr)
	}
	// 严重损坏 JSON / 非整数版本为 ErrCorrupt。
	if err := Check("acct/job", "job/x", []byte(`{broken`)); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("corrupt JSON Check err = %v, want ErrCorrupt", err)
	}
	if err := Check("acct/job", "job/x", []byte(`{"schema_version":"1"}`)); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("string schema_version Check err = %v, want ErrCorrupt", err)
	}
	// 未知 namespace / 非 JSON 值不在此层误判。
	if v, err := Inspect("other", "k", []byte(`{"schema_version":99}`)); err != nil || v != 99 {
		t.Fatalf("unknown namespace inspect = (%d, %v)", v, err)
	}
	if v, err := Inspect("other", "k", []byte(`{"state":"unversioned"}`)); err != nil || v != LegacyVersion {
		t.Fatalf("unknown namespace unversioned inspect = (%d, %v), want 0,nil", v, err)
	}
	// #701：已知 namespace/key 形状的非对象/非 JSON 值按损坏记录拒绝；未知
	// namespace 仍保持 legacy 兼容。
	if v, err := Inspect("other", "k", []byte("plain-text")); err != nil || v != LegacyVersion {
		t.Fatalf("unknown namespace non-JSON inspect = (%d, %v), want 0,nil", v, err)
	}
	if _, err := Inspect("acct/ai.session", "k", []byte("plain-text")); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("known namespace non-JSON inspect err = %v, want ErrCorrupt", err)
	}
	entries := []Entry{
		{Namespace: "acct/fsm", Key: "ok", Value: current},
		{Namespace: "acct/fsm", Key: "legacy", Value: legacy},
		{Namespace: "acct/fsm", Key: "future", Value: future},
	}
	issues := InspectEntries(entries)
	if len(issues) != 2 {
		t.Fatalf("InspectEntries issues = %+v, want 2", issues)
	}
	if issues[0].Key != "legacy" || !errors.Is(issues[0].Err, ErrMissingSchemaVersion) {
		t.Fatalf("legacy issue = %+v", issues[0])
	}
	if issues[1].Key != "future" || !errors.Is(issues[1].Err, ErrFutureVersion) {
		t.Fatalf("future issue = %+v", issues[1])
	}
}
