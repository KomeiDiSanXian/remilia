package egress

import (
	"context"
	"errors"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

func appendTestRecord(t *testing.T, store *DLQ, subscription, id string) []byte {
	t.Helper()
	env := EnvelopeForEvent(testEvent(id))
	body, err := jsonx.Marshal(env)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if err := store.Append(DLQRecord{
		Subscription: subscription,
		DeliveryID:   id,
		Type:         TypeEvent,
		Kind:         env.Kind,
		Attempts:     4,
		Reason:       "receiver unavailable",
		BodyHash:     BodyHash(body),
		Body:         body,
	}); err != nil {
		t.Fatalf("Append: %v", err)
	}
	return body
}

func TestDLQListAndRequeue(t *testing.T) {
	dir := t.TempDir()
	store, err := OpenDLQ(dir)
	if err != nil {
		t.Fatalf("OpenDLQ: %v", err)
	}
	appendTestRecord(t, store, "sub", "e1")
	appendTestRecord(t, store, "sub", "e2")

	records, err := store.List(context.Background(), "sub")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(records) != 2 || records[0].DeliveryID != "e1" || records[1].DeliveryID != "e2" {
		t.Fatalf("unexpected records: %+v", records)
	}
	if records[0].BodyHash != BodyHash(records[0].Body) {
		t.Fatal("body hash mismatch")
	}

	env, err := store.Requeue(context.Background(), "sub", "e1")
	if err != nil {
		t.Fatalf("Requeue: %v", err)
	}
	if env.ID != "e1" || env.Type != TypeEvent {
		t.Fatalf("unexpected requeued envelope: %+v", env)
	}
	records, err = store.List(context.Background(), "sub")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(records) != 1 || records[0].DeliveryID != "e2" {
		t.Fatalf("requeue must remove exactly one record: %+v", records)
	}
	requeued, err := store.Requeued("sub")
	if err != nil {
		t.Fatalf("Requeued: %v", err)
	}
	if len(requeued) != 1 || requeued[0].ID != "e1" {
		t.Fatalf("unexpected requeue file: %+v", requeued)
	}
	if err := store.ClearRequeued("sub"); err != nil {
		t.Fatalf("ClearRequeued: %v", err)
	}
	if requeued, err := store.Requeued("sub"); err != nil || len(requeued) != 0 {
		t.Fatalf("requeue file should be empty: %v %+v", err, requeued)
	}
}

func TestDLQRequeueUnknown(t *testing.T) {
	store, err := OpenDLQ(t.TempDir())
	if err != nil {
		t.Fatalf("OpenDLQ: %v", err)
	}
	if _, err := store.Requeue(context.Background(), "sub", "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("error = %v, want ErrNotFound", err)
	}
}

func TestDLQRejectsInvalidName(t *testing.T) {
	store, err := OpenDLQ(t.TempDir())
	if err != nil {
		t.Fatalf("OpenDLQ: %v", err)
	}
	if _, err := store.List(context.Background(), "../escape"); err == nil {
		t.Fatal("path traversal name must be rejected")
	}
	if err := store.Append(DLQRecord{Subscription: "../escape"}); err == nil {
		t.Fatal("append with invalid name must be rejected")
	}
}

func TestDLQRejectsCorruptBodyHash(t *testing.T) {
	store, err := OpenDLQ(t.TempDir())
	if err != nil {
		t.Fatalf("OpenDLQ: %v", err)
	}
	env := EnvelopeForEvent(testEvent("e1"))
	body, err := jsonx.Marshal(env)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if err := store.Append(DLQRecord{
		Subscription: "sub",
		DeliveryID:   "e1",
		Type:         TypeEvent,
		Kind:         env.Kind,
		BodyHash:     "sha256:deadbeef",
		Body:         body,
	}); err != nil {
		t.Fatalf("Append: %v", err)
	}
	if _, err := store.Requeue(context.Background(), "sub", "e1"); err == nil {
		t.Fatal("corrupt body hash must be rejected")
	}
}
