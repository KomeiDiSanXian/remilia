package media

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

func TestPrepareEffectStoresLocalMediaWithoutBytesInPayload(t *testing.T) {
	store := newTestStore(t, Config{})
	path := filepath.Join(t.TempDir(), "image.png")
	data := []byte("\x89PNG\r\n\x1a\nUNIQUE-MEDIA-PAYLOAD-238")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	e := effect.Effect{
		ID:      "e1",
		Action:  effect.ActionSend,
		Chat:    event.Chat{ID: "c1"},
		Message: effect.Message{Segments: []event.Segment{{Type: event.SegmentImage, Extra: map[string]jsonx.RawMessage{"file_path": jsonx.RawMessage(strconv.Quote(path))}}}},
	}
	prepared, err := PrepareEffect(context.Background(), store, e)
	if err != nil {
		t.Fatalf("PrepareEffect: %v", err)
	}
	segment := prepared.Message.Segments[0]
	hash := HashBytes(data)
	if segment.MediaHash != hash {
		t.Fatalf("MediaHash = %q, want %q", segment.MediaHash, hash)
	}
	if prepared.Message.MediaHash != hash {
		t.Fatalf("Message.MediaHash = %q", prepared.Message.MediaHash)
	}
	if segment.Size != int64(len(data)) || segment.MIME != "image/png" {
		t.Fatalf("segment = %+v", segment)
	}
	if event.SegmentFilePath(segment) != path {
		t.Fatalf("file_path compatibility lost: %+v", segment.Extra)
	}
	got, err := store.Get(context.Background(), Ref{Hash: hash})
	if err != nil {
		t.Fatalf("Get stored media: %v", err)
	}
	if !bytes.Equal(got, data) {
		t.Fatalf("stored bytes = %q", got)
	}
	payload, err := jsonx.Marshal(prepared)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if bytes.Contains(payload, data) || bytes.Contains(payload, []byte("UNIQUE-MEDIA-PAYLOAD-238")) {
		t.Fatalf("outbox payload contains media bytes: %s", payload)
	}
	if !bytes.Contains(payload, []byte(hash)) {
		t.Fatalf("outbox payload missing media hash: %s", payload)
	}
	var roundTrip effect.Effect
	if err := jsonx.Unmarshal(payload, &roundTrip); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if roundTrip.Message.Segments[0].MediaHash != hash || roundTrip.Message.MediaHash != hash {
		t.Fatalf("hash lost in wire round-trip: %+v", roundTrip.Message)
	}
}

func TestPrepareEffectUsesURLMapping(t *testing.T) {
	store := newTestStore(t, Config{})
	ctx := context.Background()
	data := []byte("url cached media")
	ref, err := store.Put(ctx, data, Meta{MIME: "image/png", SourceURL: "https://cdn.example/a.png"})
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	e := effect.Effect{
		Action:  effect.ActionSend,
		Message: effect.Message{Segments: []event.Segment{{Type: event.SegmentImage, URL: "https://cdn.example/a.png"}}},
	}
	prepared, err := PrepareEffect(ctx, store, e)
	if err != nil {
		t.Fatalf("PrepareEffect: %v", err)
	}
	if prepared.Message.Segments[0].MediaHash != ref.Hash || prepared.Message.MediaHash != ref.Hash {
		t.Fatalf("URL mapping not applied: %+v", prepared.Message)
	}
}

func TestPrepareEffectBestEffortOnMissingFile(t *testing.T) {
	store := newTestStore(t, Config{})
	e := effect.Effect{
		Action: effect.ActionSend,
		Message: effect.Message{Segments: []event.Segment{{
			Type:  event.SegmentImage,
			Extra: map[string]jsonx.RawMessage{"file_path": jsonx.RawMessage(strconv.Quote(filepath.Join(t.TempDir(), "missing.png")))},
		}}},
	}
	prepared, err := PrepareEffect(context.Background(), store, e)
	if err == nil {
		t.Fatal("PrepareEffect error = nil, want missing file error")
	}
	if prepared.Message.Segments[0].MediaHash != "" {
		t.Fatalf("unexpected hash: %+v", prepared.Message.Segments[0])
	}
}

func TestPrepareEffectWithoutStoreIsNoop(t *testing.T) {
	e := effect.Effect{Action: effect.ActionSend, Message: effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: "hi"}}}}
	prepared, err := PrepareEffect(context.Background(), nil, e)
	if err != nil {
		t.Fatalf("PrepareEffect: %v", err)
	}
	if len(prepared.Message.Segments) != 1 || prepared.Message.Segments[0].Text != "hi" {
		t.Fatalf("effect changed: %+v", prepared)
	}
}
