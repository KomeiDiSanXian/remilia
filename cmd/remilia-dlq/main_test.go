package main

import (
	"context"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/egress"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

func TestParseAccount(t *testing.T) {
	ref, err := parseAccount("default/onebot/10001")
	if err != nil {
		t.Fatalf("parseAccount: %v", err)
	}
	if ref.Key() != "default/onebot/10001" {
		t.Fatalf("ref = %+v", ref)
	}
	if _, err := parseAccount("bad"); err == nil {
		t.Fatal("expected invalid account to fail")
	}
}

// TestRunEgressDLQ 覆盖 #237 的文件型死信：list、requeue 与参数校验。
func TestRunEgressDLQ(t *testing.T) {
	dir := t.TempDir()
	store, err := egress.OpenDLQ(dir)
	if err != nil {
		t.Fatalf("OpenDLQ: %v", err)
	}
	at := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	env := egress.Envelope{
		Schema:     egress.SchemaVersion,
		ID:         "e1",
		Type:       egress.TypeEvent,
		Tenant:     "t",
		Platform:   "p",
		Account:    "a",
		Kind:       string(event.KindGroupMessage),
		OccurredAt: at,
		Event: &event.Event{
			Schema:     event.SchemaVersion,
			ID:         "e1",
			DedupKey:   "d1",
			Tenant:     "t",
			Platform:   "p",
			Account:    "a",
			Kind:       event.KindGroupMessage,
			OccurredAt: at,
			ReceivedAt: at,
			Chat:       event.Chat{ID: "c1"},
		},
	}
	body, err := jsonx.Marshal(env)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if err := store.Append(egress.DLQRecord{
		Subscription: "audit",
		DeliveryID:   "e1",
		Type:         egress.TypeEvent,
		Kind:         env.Kind,
		Attempts:     3,
		Reason:       "receiver unavailable",
		BodyHash:     egress.BodyHash(body),
		Body:         body,
	}); err != nil {
		t.Fatalf("Append: %v", err)
	}

	if err := runEgressDLQ(dir, "audit", true, ""); err != nil {
		t.Fatalf("list: %v", err)
	}
	if err := runEgressDLQ(dir, "audit", false, "e1"); err != nil {
		t.Fatalf("requeue: %v", err)
	}
	records, err := store.List(context.Background(), "audit")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(records) != 0 {
		t.Fatalf("requeue must remove the record: %+v", records)
	}
	if err := runEgressDLQ(dir, "audit", true, ""); err != nil {
		t.Fatalf("list after requeue: %v", err)
	}
	if err := runEgressDLQ(dir, "", true, ""); err == nil {
		t.Fatal("missing subscription must fail")
	}
	if err := runEgressDLQ(dir, "audit", false, ""); err == nil {
		t.Fatal("missing mode must fail")
	}
}
