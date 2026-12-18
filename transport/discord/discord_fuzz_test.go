package discord

import (
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func newFuzzDiscordAdapter(t *testing.T) *Adapter {
	t.Helper()
	a, err := New(Config{
		Account: identity.AccountRef{Tenant: "t", Platform: "discord", Account: "app"},
		Token:   "fuzz-token",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return a
}

func FuzzDiscordDecodeWire(f *testing.F) {
	for _, seed := range [][]byte{
		[]byte(`{"type":"message_create","channel_id":"c1","guild_id":"g1","message":{"id":"m1","channel_id":"c1","guild_id":"g1","content":"hello <@1>","author":{"id":"u1","username":"alice","bot":false},"mention_everyone":true,"mentions":[{"id":"u2","username":"bob","bot":true}],"attachments":[{"id":"a1","url":"https://example.com/a.png","filename":"a.png","content_type":"image/png","size":12}],"referenced_message":{"id":"m0"}}}`),
		[]byte(`{"type":"message_update","channel_id":"c1","message":{"id":"m1","content":"edited","author":{"id":"u1","username":"alice"}}}`),
		[]byte(`{"type":"message_delete","channel_id":"c1","message_id":"m1"}`),
		[]byte(`{"type":"guild_create","guild_id":"g1","guild":{"id":"g1","name":"G"}}`),
		[]byte(`{"type":"member_add","guild_id":"g1","user_id":"u1"}`),
		[]byte(`{"type":"reaction_add","channel_id":"c1","message_id":"m1","user_id":"u1","emoji":{"name":"👍"}}`),
		[]byte(`{"type":"reaction_remove","channel_id":"c1","message_id":"m1","user_id":"u1"}`),
		[]byte(`{"type":"interaction_create","interaction":{"id":"i1","type":2,"channel_id":"c1","guild_id":"g1","member":{"user":{"id":"u1","username":"alice"}},"token":"tok","data":{"name":"ping","options":[{"name":"x","type":3,"value":1.5}]}}}`),
		[]byte(`{"type":"interaction_create","interaction":{"id":"i2","type":3,"channel_id":"c1","data":{"custom_id":"btn","component_type":2}}}`),
		[]byte(`{"type":"unknown_event","channel_id":"c1"}`),
		[]byte(`{"type":"message_create","message":null}`),
		[]byte(`{"type":"interaction_create","interaction":null}`),
		[]byte(`{}`),
		[]byte(`null`),
		[]byte(`{`),
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 64<<10 {
			return
		}
		a := newFuzzDiscordAdapter(t)
		ev, err := a.Decode(transport.Delivery{
			Receipt: "fuzz-receipt",
			Raw:     transport.RawEvent{Payload: data},
		})
		if err != nil {
			return
		}
		if ev.Schema != event.SchemaVersion || ev.Platform != "discord" ||
			ev.DedupKey != "fuzz-receipt" || ev.ID == "" || ev.Kind == "" ||
			ev.OccurredAt.IsZero() || ev.ReceivedAt.IsZero() {
			t.Fatalf("Decode accepted payload but produced malformed event: %+v\npayload=%s", ev, data)
		}
	})
}
