package harness

// 回归 #915：harness 审计 account 与 Session 返回错误文本脱敏。

import (
	"errors"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

func TestHarnessAuditAccountAndSessionErrorRedaction915(t *testing.T) {
	const secret = "audit-secret-\"quoted\"-915"
	patterns := harnessSecretPatterns(nil, []plugin.ConfigField{
		{Key: "api_token", Type: plugin.ConfigTypeSecret},
	}, map[string]any{"api_token": secret})
	s := &Session{secretPatterns: patterns}
	res := RunResult{
		Audits: []plugin.AuditRecord{{
			Account: "account-" + secret,
			Action:  "probe-" + secret,
			Content: "content-" + secret,
			UserID:  "user-" + secret,
			ChatID:  "chat-" + secret,
			Meta:    map[string]any{"token": secret, "nested": []any{secret}},
		}},
	}
	s.redactRunResultLocked(&res)
	if len(res.Audits) != 1 {
		t.Fatalf("audits = %+v", res.Audits)
	}
	audit := res.Audits[0]
	if strings.Contains(audit.Account, secret) || audit.Account != "account-[REDACTED]" {
		t.Fatalf("audit account = %q, want redacted", audit.Account)
	}
	if strings.Contains(audit.Content, secret) || strings.Contains(audit.Action, secret) ||
		strings.Contains(audit.UserID, secret) || strings.Contains(audit.ChatID, secret) {
		t.Fatalf("audit fields leaked secret: %+v", audit)
	}
	if audit.Meta["token"] != "[REDACTED]" {
		t.Fatalf("audit meta = %+v", audit.Meta)
	}
	if nested, _ := audit.Meta["nested"].([]any); len(nested) != 1 || nested[0] != "[REDACTED]" {
		t.Fatalf("audit nested meta = %+v", audit.Meta["nested"])
	}

	base := errors.New("failed with " + secret)
	redacted := s.redactSessionErrorLocked(base)
	if redacted == nil || strings.Contains(redacted.Error(), secret) || !strings.Contains(redacted.Error(), "[REDACTED]") {
		t.Fatalf("redacted error = %v", redacted)
	}
	if !errors.Is(redacted, base) {
		t.Fatalf("redacted error lost original cause: %v", redacted)
	}
}
