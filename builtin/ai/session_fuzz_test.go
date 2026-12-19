package ai

import (
	"errors"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

// FuzzSessionRecordDecode 验证任意字节输入都不会 panic，且合法解码结果满足 schema 约束。
func FuzzSessionRecordDecode(f *testing.F) {
	sessions, err := NewSessionStore(state.NewMemory(), SessionStoreConfig{Now: func() time.Time { return time.Unix(0, 0).UTC() }})
	if err != nil {
		f.Fatalf("NewSessionStore: %v", err)
	}
	valid, _ := jsonx.Marshal(SessionRecord{
		SchemaVersion: SessionSchemaVersion,
		ChatID:        "chat-fuzz",
		Revision:      1,
		Entries:       []SessionEntry{{ID: "u", Role: roleUser, Content: "hello"}},
	})
	f.Add(valid)
	f.Add([]byte(`{"schema_version":1,"chat_id":"chat-fuzz","entries":[]}`))
	f.Add([]byte(`{"schema_version":99,"chat_id":"chat-fuzz"}`))
	f.Add([]byte(`{"schema_version":1,"chat_id":"other-chat"}`))
	f.Add([]byte(`{not-json`))
	f.Add([]byte(`[]`))
	f.Add([]byte(``))
	f.Fuzz(func(t *testing.T, data []byte) {
		rec, derr := sessions.decode("chat-fuzz", data)
		if derr != nil {
			if !errors.Is(derr, ErrSessionCorrupt) && !errors.Is(derr, ErrSessionIncompatible) {
				t.Fatalf("decode error not typed: %v", derr)
			}
			return
		}
		if rec.SchemaVersion != SessionSchemaVersion || rec.ChatID != "chat-fuzz" {
			t.Fatalf("decoded record violated schema constraints: %+v", rec)
		}
		for _, entry := range rec.Entries {
			switch entry.Role {
			case roleUser, roleAssistant, roleTool:
			default:
				t.Fatalf("decoded invalid role: %q", entry.Role)
			}
		}
	})
}

// FuzzSessionPolicyDecode 验证策略解码/校验对任意 JSON 输入不 panic 且错误类型稳定。
func FuzzSessionPolicyDecode(f *testing.F) {
	policies, err := NewPolicyStore(state.NewMemory(), ChatPolicy{
		SchemaVersion: PolicySchemaVersion, Enabled: false, HistoryMode: HistoryModeSession, HistoryLimit: 10, RateWindow: "1m",
	}, PolicyStoreConfig{Now: func() time.Time { return time.Unix(0, 0).UTC() }})
	if err != nil {
		f.Fatalf("NewPolicyStore: %v", err)
	}
	f.Add([]byte(`{"schema_version":1,"chat_id":"chat-fuzz","enabled":true,"history_mode":"session","history_limit":5,"rate_window":"1m0s"}`))
	f.Add([]byte(`{"schema_version":2,"chat_id":"chat-fuzz"}`))
	f.Add([]byte(`{"schema_version":1,"chat_id":"other","enabled":true}`))
	f.Add([]byte(`{"schema_version":1,"chat_id":"chat-fuzz","history_limit":-1}`))
	f.Add([]byte(`{bad`))
	f.Add([]byte(`null`))
	f.Fuzz(func(t *testing.T, data []byte) {
		policy, derr := policies.decode("chat-fuzz", data)
		if derr != nil {
			if !errors.Is(derr, ErrPolicyCorrupt) && !errors.Is(derr, ErrPolicyIncompatible) {
				t.Fatalf("policy decode error not typed: %v", derr)
			}
			return
		}
		if policy.SchemaVersion != PolicySchemaVersion || policy.ChatID != "chat-fuzz" {
			t.Fatalf("policy decode violated schema: %+v", policy)
		}
		if err := policy.Validate(); err != nil {
			t.Fatalf("decoded policy failed validation: %v", err)
		}
	})
}

// FuzzHistoryFilterUnsafe 验证过滤正则对任意 UTF-8 文本不 panic。
func FuzzHistoryFilterUnsafe(f *testing.F) {
	filter := newHistoryFilter()
	f.Add("hello")
	f.Add("/perm grant u admin")
	f.Add("user@example.com")
	f.Add("我的密码是 hunter2")
	f.Add("13800138000")
	f.Add("")
	f.Fuzz(func(t *testing.T, text string) {
		_ = filter.unsafe(text)
	})
}
