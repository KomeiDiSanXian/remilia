package replay

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
)

var fixedDiffTestTime = time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)

func testReport(effects []EffectRecord, handlers []string, errText string) *Report {
	return &Report{
		Schema:      Schema,
		Account:     identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"},
		GeneratedAt: time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC),
		Events: []EventRecord{{
			Seq:      1,
			Receipt:  "r-1",
			EventID:  "r-1",
			DedupKey: "r-1",
			Kind:     event.KindGroupMessage,
			ChatID:   "chat",
			UserID:   "user",
			Handlers: handlers,
			Effects:  effects,
			Error:    errText,
		}},
	}
}

func TestMessageDigestStable(t *testing.T) {
	msg := effect.Message{
		Segments:  []event.Segment{{Type: event.SegmentText, Text: "pong"}},
		MessageID: "m-1",
	}
	a, err := MessageDigest(msg)
	if err != nil {
		t.Fatalf("MessageDigest: %v", err)
	}
	b, err := MessageDigest(msg)
	if err != nil {
		t.Fatalf("MessageDigest: %v", err)
	}
	if a != b {
		t.Fatalf("digest not stable: %q != %q", a, b)
	}
	if !strings.HasPrefix(a, "sha256:") {
		t.Fatalf("digest = %q", a)
	}
	c, err := MessageDigest(effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: "other"}}})
	if err != nil {
		t.Fatalf("MessageDigest: %v", err)
	}
	if a == c {
		t.Fatal("different messages produced the same digest")
	}
}

func TestDiffEffectsAndHandlers(t *testing.T) {
	baseEffect := EffectRecord{Action: effect.ActionSend, ChatID: "chat", MessageDigest: "sha256:a", DedupKey: "effect:a"}
	candEffect := baseEffect
	candEffect.MessageDigest = "sha256:b"
	base := testReport([]EffectRecord{baseEffect}, []string{"ping/group"}, "")
	cand := testReport([]EffectRecord{candEffect}, []string{"ping/group", "extra/group"}, "boom")
	diff, err := Diff(base, cand, "base.json", "cand.json", fixedDiffTestTime)
	if err != nil {
		t.Fatalf("Diff: %v", err)
	}
	if !diff.HasChanges() {
		t.Fatal("expected changes")
	}
	if diff.Summary.EffectsChanged != 1 {
		t.Fatalf("effects_changed = %d, want 1", diff.Summary.EffectsChanged)
	}
	if diff.Summary.HandlersChanged != 1 {
		t.Fatalf("handlers_changed = %d, want 1", diff.Summary.HandlersChanged)
	}
	if diff.Summary.ErrorsChanged != 1 {
		t.Fatalf("errors_changed = %d, want 1", diff.Summary.ErrorsChanged)
	}
	var kinds []DiffChangeKind
	for _, ev := range diff.Events {
		for _, c := range ev.Changes {
			kinds = append(kinds, c.Kind)
		}
	}
	if len(kinds) != 3 {
		t.Fatalf("changes = %v, want 3", kinds)
	}
}

func TestDiffEffectAddedRemoved(t *testing.T) {
	base := testReport([]EffectRecord{
		{Action: effect.ActionSend, ChatID: "chat", MessageDigest: "sha256:a", DedupKey: "a"},
	}, []string{"h"}, "")
	cand := testReport([]EffectRecord{
		{Action: effect.ActionSend, ChatID: "chat", MessageDigest: "sha256:a", DedupKey: "a"},
		{Action: effect.ActionSend, ChatID: "chat", MessageDigest: "sha256:b", DedupKey: "b"},
	}, []string{"h"}, "")
	diff, err := Diff(base, cand, "", "", fixedDiffTestTime)
	if err != nil {
		t.Fatalf("Diff: %v", err)
	}
	if diff.Summary.EffectsAdded != 1 || diff.Summary.EffectsRemoved != 0 {
		t.Fatalf("added=%d removed=%d", diff.Summary.EffectsAdded, diff.Summary.EffectsRemoved)
	}
	diff, err = Diff(cand, base, "", "", fixedDiffTestTime)
	if err != nil {
		t.Fatalf("Diff reverse: %v", err)
	}
	if diff.Summary.EffectsRemoved != 1 || diff.Summary.EffectsAdded != 0 {
		t.Fatalf("reverse added=%d removed=%d", diff.Summary.EffectsAdded, diff.Summary.EffectsRemoved)
	}
}

func TestDiffAddedRemovedEvents(t *testing.T) {
	base := testReport(nil, nil, "")
	cand := testReport(nil, nil, "")
	cand.Events = append(cand.Events, EventRecord{Seq: 2, Receipt: "r-2", EventID: "r-2", DedupKey: "r-2", Handlers: []string{}, Effects: []EffectRecord{}})
	diff, err := Diff(base, cand, "", "", fixedDiffTestTime)
	if err != nil {
		t.Fatalf("Diff: %v", err)
	}
	if diff.Summary.Added != 1 || diff.Summary.Removed != 0 {
		t.Fatalf("added=%d removed=%d", diff.Summary.Added, diff.Summary.Removed)
	}
	diff, err = Diff(cand, base, "", "", fixedDiffTestTime)
	if err != nil {
		t.Fatalf("Diff reverse: %v", err)
	}
	if diff.Summary.Removed != 1 || diff.Summary.Added != 0 {
		t.Fatalf("reverse added=%d removed=%d", diff.Summary.Added, diff.Summary.Removed)
	}
}

func TestDiffNoChanges(t *testing.T) {
	base := testReport([]EffectRecord{{Action: effect.ActionSend, ChatID: "c", MessageDigest: "sha256:a", DedupKey: "a"}}, []string{"h"}, "")
	cand := testReport([]EffectRecord{{Action: effect.ActionSend, ChatID: "c", MessageDigest: "sha256:a", DedupKey: "a"}}, []string{"h"}, "")
	diff, err := Diff(base, cand, "", "", fixedDiffTestTime)
	if err != nil {
		t.Fatalf("Diff: %v", err)
	}
	if diff.HasChanges() {
		t.Fatalf("unexpected changes: %+v", diff)
	}
}

// #345：diff 必须拒绝不同账号或不同时间窗口，不能把错误账号的基线当成“无变化”。
func TestDiffRejectsMismatchedAccounts(t *testing.T) {
	base := testReport([]EffectRecord{{Action: effect.ActionSend, ChatID: "c", MessageDigest: "sha256:a", DedupKey: "a"}}, []string{"h"}, "")
	cand := testReport([]EffectRecord{{Action: effect.ActionSend, ChatID: "c", MessageDigest: "sha256:a", DedupKey: "a"}}, []string{"h"}, "")
	cand.Account = identity.AccountRef{Tenant: "t", Platform: "p", Account: "b"}
	if diff, err := Diff(base, cand, "base.json", "cand.json", time.Time{}); err == nil || diff != nil {
		t.Fatalf("mismatched accounts accepted: diff=%+v err=%v", diff, err)
	}

	// 账号一致但窗口起点不同也必须拒绝。
	base = testReport(nil, []string{"h"}, "")
	cand = testReport(nil, []string{"h"}, "")
	base.From = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	cand.From = time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	if _, err := Diff(base, cand, "", "", time.Time{}); err == nil {
		t.Fatal("mismatched from window accepted")
	}

	// 窗口终点不同同样拒绝；仅时区表示不同但时刻相同仍可比较。
	base = testReport(nil, []string{"h"}, "")
	cand = testReport(nil, []string{"h"}, "")
	base.To = time.Date(2026, 12, 13, 23, 59, 59, 0, time.UTC)
	cand.To = time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	if _, err := Diff(base, cand, "", "", time.Time{}); err == nil {
		t.Fatal("mismatched to window accepted")
	}

	// 账号与窗口一致时正常比较。
	same := testReport(nil, []string{"h"}, "")
	same.From = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	same.To = time.Date(2026, 12, 13, 23, 59, 59, 0, time.UTC)
	base = testReport(nil, []string{"h"}, "")
	base.From = same.From
	base.To = same.To
	diff, err := Diff(base, same, "", "", time.Time{})
	if err != nil {
		t.Fatalf("Diff identical reports: %v", err)
	}
	if diff.HasChanges() {
		t.Fatalf("unexpected changes: %+v", diff)
	}
}

func TestRecorderNeverSends(t *testing.T) {
	rec := NewRecorder()
	ctx := WithEvent(context.Background(), "event-1")
	e := effect.Effect{
		Action:   effect.ActionSend,
		Chat:     event.Chat{ID: "chat"},
		Message:  effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: "hi"}}},
		DedupKey: "effect-1",
	}
	if err := rec.Emit(ctx, e); err != nil {
		t.Fatalf("Emit: %v", err)
	}
	got := rec.Take("event-1")
	if len(got) != 1 || got[0].ChatID != "chat" || got[0].DedupKey != "effect-1" {
		t.Fatalf("recorded = %+v", got)
	}
	if rec.Emitted() != 1 {
		t.Fatalf("emitted = %d, want 1", rec.Emitted())
	}
	if orphans := rec.Orphans(); len(orphans) != 0 {
		t.Fatalf("orphans = %+v", orphans)
	}
	// 没有事件上下文的异步效果进入 orphan，而不是被丢弃或发送。
	if err := rec.Emit(context.Background(), e); err != nil {
		t.Fatalf("Emit orphan: %v", err)
	}
	if len(rec.Orphans()) != 1 {
		t.Fatalf("orphans = %d, want 1", len(rec.Orphans()))
	}
}

func TestReportRoundTrip(t *testing.T) {
	r := testReport(nil, []string{"h"}, "")
	data, err := MarshalReport(r)
	if err != nil {
		t.Fatalf("MarshalReport: %v", err)
	}
	parsed, err := ParseReport(data)
	if err != nil {
		t.Fatalf("ParseReport: %v", err)
	}
	if parsed.Account != r.Account || len(parsed.Events) != 1 || parsed.Events[0].Receipt != "r-1" {
		t.Fatalf("round trip = %+v", parsed)
	}
	if _, err := ParseReport([]byte(`{"schema":"other"}`)); err == nil {
		t.Fatal("expected schema validation error")
	}
}
