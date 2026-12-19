package transport_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

type redriveTestCodec struct {
	called bool
}

func (c *redriveTestCodec) Decode(d transport.Delivery) (event.Event, error) {
	c.called = true
	return event.Event{ID: "inner", DedupKey: string(d.Receipt), Chat: event.Chat{ID: "inner-chat"}}, nil
}

func (c *redriveTestCodec) Encode(e effect.Effect) (transport.RawCommand, error) {
	return transport.RawCommand{ChatID: e.Chat.ID, Payload: []byte("encoded")}, nil
}

func TestRedriveDeliveryRoundTripAndCodecFallback(t *testing.T) {
	at := time.Date(2026, 12, 19, 6, 0, 0, 0, time.UTC)
	ev := event.Event{
		Schema: event.SchemaVersion, ID: "ev-1", DedupKey: "old-receipt", NativeID: "native-1",
		Tenant: "default", Platform: "onebot", Account: "10001", Kind: event.KindGroupMessage,
		OccurredAt: at, ReceivedAt: at, Chat: event.Chat{ID: "chat-1", IsGroup: true},
		Sender: event.User{ID: "u1"}, Segments: []event.Segment{{Type: event.SegmentText, Text: "hello"}},
	}
	d1, err := transport.NewRedriveDelivery(ev, "record-abc")
	if err != nil {
		t.Fatalf("NewRedriveDelivery: %v", err)
	}
	d2, err := transport.NewRedriveDelivery(ev, "record-abc")
	if err != nil {
		t.Fatal(err)
	}
	if d1.Receipt == "" || d1.Receipt != d2.Receipt || string(d1.Receipt) == "old-receipt" {
		t.Fatalf("receipt = %q vs %q, want deterministic fresh receipt", d1.Receipt, d2.Receipt)
	}
	if d1.Raw.Headers[transport.HeaderDLQRedrive] != transport.DLQRedriveEventV1 {
		t.Fatalf("headers = %+v", d1.Raw.Headers)
	}
	inner := &redriveTestCodec{}
	codec := transport.WithRedrive(inner)
	d1.Seq = 7
	decoded, err := codec.Decode(d1)
	if err != nil {
		t.Fatalf("decode redrive: %v", err)
	}
	if inner.called {
		t.Fatal("redrive delivery delegated to inner codec")
	}
	if decoded.ID != "ev-1" || decoded.DedupKey != string(d1.Receipt) || decoded.Seq != 7 ||
		decoded.Chat.ID != "chat-1" || len(decoded.Segments) != 1 || decoded.Segments[0].Text != "hello" {
		t.Fatalf("decoded redrive event = %+v", decoded)
	}
	// 普通 delivery 仍交给 inner codec。
	normal, err := codec.Decode(transport.Delivery{Receipt: "normal-r", Raw: transport.RawEvent{Payload: []byte("raw")}})
	if err != nil || !inner.called || normal.ID != "inner" || normal.DedupKey != "normal-r" {
		t.Fatalf("normal decode = (%+v, %v) inner.called=%t", normal, err, inner.called)
	}
	rawCmd, err := codec.Encode(effect.Effect{Chat: event.Chat{ID: "c1"}})
	if err != nil || rawCmd.ChatID != "c1" || string(rawCmd.Payload) != "encoded" {
		t.Fatalf("encode = (%+v, %v)", rawCmd, err)
	}
	badVersion := d1
	badVersion.Raw.Headers = map[string]string{transport.HeaderDLQRedrive: "event/v99"}
	if _, err := codec.Decode(badVersion); err == nil || !strings.Contains(err.Error(), "unsupported redrive") {
		t.Fatalf("bad version error = %v", err)
	}
	badPayload := d1
	badPayload.Raw.Payload = []byte("{broken")
	if _, err := codec.Decode(badPayload); err == nil || !strings.Contains(err.Error(), "decode redrive event") {
		t.Fatalf("bad payload error = %v", err)
	}
	if _, err := transport.NewRedriveDelivery(ev, ""); err == nil {
		t.Fatal("empty record id must fail")
	}
	if transport.WithRedrive(nil) != nil {
		t.Fatal("WithRedrive(nil) must be nil")
	}
	_ = context.Background()
}
