package ai

// 回归 #577：对应修复的确定性回归测试。

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	coreai "github.com/KomeiDiSanXian/remilia/v2/ai"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

type chunkStreamProvider struct {
	chunks  []string
	failErr error
	calls   atomic.Int32
}

func (p *chunkStreamProvider) Chat(_ context.Context, _ coreai.Request) (coreai.Response, error) {
	p.calls.Add(1)
	return coreai.Response{Message: coreai.Message{
		Role:    coreai.RoleAssistant,
		Content: strings.Join(p.chunks, ""),
	}}, nil
}

func (p *chunkStreamProvider) Stream(_ context.Context, _ coreai.Request, fn func(coreai.Delta) error) error {
	p.calls.Add(1)
	for _, chunk := range p.chunks {
		if err := fn(coreai.Delta{Content: chunk}); err != nil {
			return err
		}
	}
	if p.failErr != nil {
		return p.failErr
	}
	return fn(coreai.Delta{Done: true})
}

func capturedStreamSnapshots(em *captureEmitter) []string {
	var out []string
	for _, eff := range em.snapshot() {
		if eff.Message.Stream == nil || len(eff.Message.Segments) == 0 {
			continue
		}
		out = append(out, eff.Message.Segments[0].Text)
	}
	return out
}

func assertNoSecretPrefixFrames(t *testing.T, snapshots []string, secret string) {
	t.Helper()
	if len(secret) < 2 {
		return
	}
	for _, snapshot := range snapshots {
		if strings.Contains(snapshot, secret) {
			t.Fatalf("stream snapshot leaked full secret: %q", snapshot)
		}
		for k := 2; k < len(secret); k++ {
			if strings.Contains(snapshot, secret[:k]) {
				t.Fatalf("stream snapshot leaked secret prefix %q (secret=%q): %q", secret[:k], secret, snapshot)
			}
		}
	}
}

func TestAIStreamingRedactionHoldsBackSplitSecretsAndLinkCodes577(t *testing.T) {
	const secret = "SUPERSECRETVALUE"
	eng, _, em, p, logs := startAISecurityHost(t, map[string]any{
		"provider": "openai",
		"stream":   true,
		"base_url": "http://127.0.0.1:1/v1",
		"api_key":  secret,
		"model":    "m",
	}, map[string]any{"platform": fakePlatform{stream: true}})
	grantPermission(t, eng, em, "u", permissionUse)

	// 秘密在每一个分片边界被拆开：任何中间/最终快照都不得含完整秘密或前缀。
	for split := 1; split < len(secret); split++ {
		em.reset()
		p.provider = &chunkStreamProvider{chunks: []string{
			"note " + secret[:split],
			secret[split:] + " end",
		}}
		processEvent(t, eng, em, aiEvent(fmt.Sprintf("split-secret-577-%d", split), "g", "u", "/ai split"))
		snapshots := capturedStreamSnapshots(em)
		if len(snapshots) == 0 {
			t.Fatalf("split %d emitted no stream snapshots", split)
		}
		assertNoSecretPrefixFrames(t, snapshots, secret)
		last := snapshots[len(snapshots)-1]
		if last != "note [REDACTED] end" {
			t.Fatalf("split %d final snapshot = %q, want redacted full text", split, last)
		}
	}

	// 10 位关联码跨多个分片也必须保持中间帧不泄漏前缀，最终帧完整脱敏。
	em.reset()
	code := "ABCDE23456"
	p.provider = &chunkStreamProvider{chunks: []string{"id AB", "CDE2", "3456 end"}}
	processEvent(t, eng, em, aiEvent("split-code-577", "g", "u", "/ai code"))
	codeSnaps := capturedStreamSnapshots(em)
	if len(codeSnaps) == 0 {
		t.Fatal("code stream emitted no snapshots")
	}
	assertNoSecretPrefixFrames(t, codeSnaps, code)
	if last := codeSnaps[len(codeSnaps)-1]; last != "id [REDACTED] end" {
		t.Fatalf("code final snapshot = %q, want redacted", last)
	}

	// 正常文本流行为不变。
	em.reset()
	p.provider = &chunkStreamProvider{chunks: []string{"hello ", "normal ", "text"}}
	processEvent(t, eng, em, aiEvent("normal-stream-577", "g", "u", "/ai normal"))
	normalSnaps := capturedStreamSnapshots(em)
	if len(normalSnaps) == 0 || normalSnaps[len(normalSnaps)-1] != "hello normal text" {
		t.Fatalf("normal stream snapshots = %v", normalSnaps)
	}

	// 流错误前不得冲刷已缓冲的秘密前缀；错误回复与日志也不含秘密。
	em.reset()
	p.provider = &chunkStreamProvider{chunks: []string{"note SUPERSEC"}, failErr: errors.New("stream broke")}
	processEvent(t, eng, em, aiEvent("stream-error-577", "g", "u", "/ai fail"))
	errSnaps := capturedStreamSnapshots(em)
	assertNoSecretPrefixFrames(t, errSnaps, secret)
	if !strings.Contains(em.text(), "AI 调用失败") {
		t.Fatalf("stream error reply = %q", em.text())
	}
	if strings.Contains(logs.String(), "SUPERSEC") || strings.Contains(logs.String(), secret) {
		t.Fatalf("logs leaked secret prefix: %s", logs.String())
	}
}

type kbEmbeddingAuditSink struct {
	records []plugin.AuditRecord
}

func TestAIKBEmbeddingErrorsRedactDocumentAndQueryText577(t *testing.T) {
	const (
		embedKey      = "sk-kb-embed-issue577-key"
		docSentinel   = "CONFIDENTIAL-KB-DOCUMENT-577-RECORD"
		querySentinel = "CONFIDENTIAL-KB-QUERY-577-QUESTION"
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req struct {
			Input []string `json:"input"`
		}
		_ = jsonx.Unmarshal(raw, &req)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		resp, _ := jsonx.Marshal(map[string]any{
			"error": map[string]any{"message": "invalid embedding input: " + strings.Join(req.Input, " | ") + " key=" + embedKey},
		})
		_, _ = w.Write(resp)
	}))
	defer server.Close()

	eng, _, em, p, logs := startAISecurityHost(t, map[string]any{
		"provider": "echo",
		"stream":   false,
		"kb": map[string]any{
			"embedding": map[string]any{
				"provider": "openai",
				"model":    "embed-test",
				"api_key":  embedKey,
				"base_url": server.URL,
				"timeout":  "2s",
				"on_error": "fail",
			},
		},
	}, nil)
	var auditSink kbEmbeddingAuditSink
	p.audit = func(rec plugin.AuditRecord) {
		auditSink.records = append(auditSink.records, rec)
	}

	em.reset()
	processEvent(t, eng, em, aiEvent("kb-add-577", "g", "admin", "/ai kb add Notes "+docSentinel))
	addReply := em.text()
	if !strings.Contains(addReply, "写入知识库失败") {
		t.Fatalf("kb add reply = %q", addReply)
	}
	for _, forbidden := range []string{embedKey, docSentinel} {
		if strings.Contains(addReply, forbidden) {
			t.Fatalf("kb add reply leaked %q: %q", forbidden, addReply)
		}
	}
	if !strings.Contains(addReply, "[REDACTED_PROMPT]") {
		t.Fatalf("kb add reply missing input redaction marker: %q", addReply)
	}

	em.reset()
	processEvent(t, eng, em, aiEvent("kb-query-577", "g", "admin", "/ai kb query "+querySentinel))
	queryReply := em.text()
	for _, forbidden := range []string{embedKey, querySentinel} {
		if strings.Contains(queryReply, forbidden) {
			t.Fatalf("kb query reply leaked %q: %q", forbidden, queryReply)
		}
	}

	var combined strings.Builder
	combined.WriteString(addReply)
	combined.WriteString("\n")
	combined.WriteString(queryReply)
	combined.WriteString("\n")
	combined.WriteString(logs.String())
	for _, rec := range auditSink.records {
		combined.WriteString(fmt.Sprintf("%+v\n", rec))
		if text, ok := rec.Meta["error"].(string); ok {
			combined.WriteString(text)
		}
	}
	text := combined.String()
	for _, forbidden := range []string{embedKey, docSentinel, querySentinel} {
		if strings.Contains(text, forbidden) {
			t.Fatalf("kb reply/audit/log leaked %q: %s", forbidden, text)
		}
	}
	var sawAddAudit, sawQueryAudit bool
	for _, rec := range auditSink.records {
		if rec.Action != "ai.kb" {
			continue
		}
		if rec.Content == "add" && rec.Meta["status"] == "error" {
			sawAddAudit = true
			if errText, _ := rec.Meta["error"].(string); !strings.Contains(errText, "[REDACTED_PROMPT]") {
				t.Fatalf("kb add audit error missing redaction marker: %q", errText)
			}
		}
		if rec.Content == "query" {
			sawQueryAudit = true
		}
	}
	if !sawAddAudit || !sawQueryAudit {
		t.Fatalf("kb audits = %+v", auditSink.records)
	}
}
