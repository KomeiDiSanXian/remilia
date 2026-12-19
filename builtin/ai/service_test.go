package ai

import (
	"context"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/workflow"
)

func identityAccount(tenant, platform, account string) identity.AccountRef {
	return identity.AccountRef{Tenant: tenant, Platform: platform, Account: account}
}

func TestAICompleteServiceScopesRedactsAndHonorsDisabled(t *testing.T) {
	ctx := context.Background()
	_, _, _, p := startAIHost(t, map[string]any{
		"provider": "echo",
		"model":    "echo-model",
		"api_key":  "sk-servicetest-440-secret",
	}, nil)
	scopeCtx := workflow.WithScope(ctx, workflow.Scope{
		Account: identityAccount("t", "p", "a"), ChatID: "chat-1", UserID: "user-1", RuleID: "r1",
	})
	out, err := p.Complete(scopeCtx, workflow.AIRequest{
		System: "system", Prompt: "secret sk-servicetest-440-secret", Model: "", MaxTokens: 32,
	})
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if !strings.Contains(out, "echo:") {
		t.Fatalf("echo provider response = %q", out)
	}
	if strings.Contains(out, "sk-servicetest-440-secret") {
		t.Fatalf("api key leaked in AI service response: %q", out)
	}
	if !strings.Contains(out, "[REDACTED]") {
		t.Fatalf("expected redaction marker: %q", out)
	}
	// 禁用（provider 为空）时返回明确错误。
	_, _, _, disabled := startAIHost(t, map[string]any{}, nil)
	if _, err := disabled.Complete(ctx, workflow.AIRequest{Prompt: "hi"}); err == nil {
		t.Fatal("disabled AI service returned response")
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := p.Complete(canceled, workflow.AIRequest{Prompt: "hi"}); err == nil {
		t.Fatal("canceled context not propagated")
	}
}
