package schema

import (
	"errors"
	"testing"
)

func TestRecordSchemaInspectLegacyCurrentFutureCorruptAndUnknown649(t *testing.T) {
	// 无 schema_version 的历史记录按 legacy 0 接受。
	legacy := []byte(`{"state":"pending"}`)
	if v, err := Inspect("acct/fsm", "machine/chat/user", legacy); err != nil || v != 0 {
		t.Fatalf("legacy inspect = (%d, %v), want 0,nil", v, err)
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
	if _, err := Inspect("acct/ai.session", "k", []byte("plain-text")); err != nil {
		t.Fatalf("non-JSON arbitrary value rejected: %v", err)
	}
	entries := []Entry{
		{Namespace: "acct/fsm", Key: "ok", Value: legacy},
		{Namespace: "acct/fsm", Key: "future", Value: future},
	}
	issues := InspectEntries(entries)
	if len(issues) != 1 || issues[0].Key != "future" || !errors.Is(issues[0].Err, ErrFutureVersion) {
		t.Fatalf("InspectEntries issues = %+v", issues)
	}
}
