package ai

import (
	"bytes"
	"errors"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

// FuzzKnowledgeScopeJSON 覆盖 #556 scope 解析/校验/规范化/序列化契约：
// 任何被接受的 scope 必须可规范化并稳定往返；畸形 scope 必须返回错误而不 panic。
func FuzzKnowledgeScopeJSON(f *testing.F) {
	for _, seed := range []string{
		`{"visibility":"public"}`,
		`{"visibility":"restricted","chats":["g1","g2"],"users":["u1"],"roles":["Admin","mod"],"namespaces":["ns"]}`,
		`{"visibility":"restricted"}`,
		`{"chats":["g1"]}`,
		`{"visibility":"secret"}`,
		`{"visibility":"public","chats":["g1"]}`,
		`{"visibility":"restricted","chats":[""]}`,
		`{"visibility":"restricted","chats":["g\n1"]}`,
		`{"visibility":"restricted","chats":["g1","g1"]}`,
		`{"visibility":"restricted","unknown":[]}`,
		`{"visibility":1}`,
		`{`,
		`[]`,
		`null`,
		``,
	} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 16<<10 {
			return
		}
		scope, err := ParseDocumentScopeJSON(data)
		if err != nil {
			if !errors.Is(err, ErrInvalidScope) {
				t.Fatalf("ParseDocumentScopeJSON error = %v, want ErrInvalidScope", err)
			}
			return
		}
		normalized, err := NormalizeDocumentScope(scope, ScopeVisibilityPublic)
		if err != nil {
			if !errors.Is(err, ErrInvalidScope) {
				t.Fatalf("NormalizeDocumentScope error = %v, want ErrInvalidScope", err)
			}
			return
		}
		raw1, err := jsonx.Marshal(normalized)
		if err != nil {
			t.Fatalf("marshal normalized scope: %v", err)
		}
		parsed, err := ParseDocumentScopeJSON(raw1)
		if err != nil {
			t.Fatalf("parse normalized scope: %v raw=%s", err, raw1)
		}
		roundTrip, err := NormalizeDocumentScope(parsed, ScopeVisibilityPublic)
		if err != nil {
			t.Fatalf("normalize round-trip scope: %v", err)
		}
		raw2, err := jsonx.Marshal(roundTrip)
		if err != nil {
			t.Fatalf("marshal round-trip scope: %v", err)
		}
		if !bytes.Equal(raw1, raw2) {
			t.Fatalf("scope round-trip not deterministic:\n%s\n%s", raw1, raw2)
		}
		if normalized.Visibility != roundTrip.Visibility ||
			len(normalized.Chats) != len(roundTrip.Chats) ||
			len(normalized.Users) != len(roundTrip.Users) ||
			len(normalized.Roles) != len(roundTrip.Roles) ||
			len(normalized.Namespaces) != len(roundTrip.Namespaces) {
			t.Fatalf("scope round-trip mismatch: %+v vs %+v", normalized, roundTrip)
		}
	})
}
