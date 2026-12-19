package wasm

import (
	"bytes"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

func FuzzParseEventKindsList(f *testing.F) {
	for _, seed := range []string{
		"group_message\x00private_message\x00group_message",
		"interaction\x00guild_message",
		"unknown\x00private_message",
		"\x00group_message",
		"",
		"group_message\x00\x00",
		"private_message ",
	} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 16<<10 {
			return
		}
		values := strings.Split(string(data), "\x00")
		first, err1 := ParseEventKinds(values)
		second, err2 := ParseEventKinds(values)
		if (err1 == nil) != (err2 == nil) || !reflect.DeepEqual(first, second) {
			t.Fatalf("ParseEventKinds not deterministic: %+v/%v vs %+v/%v", first, err1, second, err2)
		}
		if err1 != nil {
			if first != nil {
				t.Fatalf("ParseEventKinds returned result on error: %+v", first)
			}
			if !errors.Is(err1, ErrInvalidEventKind) {
				t.Fatalf("ParseEventKinds error = %v, want ErrInvalidEventKind", err1)
			}
			return
		}
		if len(first) == 0 {
			t.Fatal("ParseEventKinds returned no kinds")
		}
		seen := make(map[event.Kind]bool, len(first))
		for _, kind := range first {
			if !isSupportedEventKind(kind) {
				t.Fatalf("ParseEventKinds accepted unsupported kind %q", kind)
			}
			if seen[kind] {
				t.Fatalf("ParseEventKinds returned duplicate kind %q: %+v", kind, first)
			}
			seen[kind] = true
		}
	})
}

func FuzzWASMProtocolJSON(f *testing.F) {
	fixedTime := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	ev := event.Event{
		Schema:     event.SchemaVersion,
		ID:         "evt-1",
		DedupKey:   "dedup-1",
		NativeID:   "native-1",
		Tenant:     "t",
		Platform:   "wasm",
		Account:    "a",
		Kind:       event.KindGroupMessage,
		OccurredAt: fixedTime,
		ReceivedAt: fixedTime,
		Chat:       event.Chat{ID: "chat-1", IsGroup: true},
		Sender:     event.User{ID: "user-1"},
	}
	reqSeed, _ := jsonx.Marshal(request{Schema: SchemaVersion, Op: OpEvent, Event: ev})
	for _, seed := range [][]byte{
		reqSeed,
		[]byte(`{"schema":1,"op":"event","event":{"id":"e1","dedup_key":"k1"}}`),
		[]byte(`{"schema":1,"effects":[{"action":"send","chat":{"id":"c1"},"message":{"segments":[{"type":"text","text":"hi"}]}}]}`),
		[]byte(`{"schema":1,"effects":[{"action":"delete","chat":{"id":"c1"},"message":{"message_id":"m1"}}],"error":""}`),
		[]byte(`{"schema":1,"effects":[{"action":"","chat":{"id":"c1"}}]}`),
		[]byte(`{"schema":2,"effects":[],"error":""}`),
		[]byte(`{"schema":1,"effects":null,"error":"guest failed"}`),
		[]byte(`{"schema":1,"effects":[{"action":"react","chat":{"id":"c1"},"message":{"message_id":"m1","reaction_remove":true}}]}`),
		[]byte(`{"schema":1,"effects":[{"action":"send","proactive":true,"chat":{"id":"c2"},"message":{"segments":[{"type":"text","text":"cross"}]}}]}`),
		[]byte(`{"schema":1,"effects":[{"action":"send","message":{"segments":[{"type":"text","text":"hi"}]}}],"error":"","error_code":"capability_denied"}`),
		[]byte(`{"schema":1,"effects":[{"action":"send","chat":{"id":"c1"},"message":{"segments":[{"type":"text","text":"hi"}]}}],"error":""}`),
		[]byte(`{"schema":1,"effects":[],"error":""}`),
		[]byte(`null`),
		[]byte(`{`),
		[]byte(``),
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 64<<10 {
			return
		}
		var req request
		if err := jsonx.Unmarshal(data, &req); err == nil {
			raw1, err := jsonx.Marshal(req)
			if err != nil {
				t.Fatalf("Marshal(request): %v", err)
			}
			raw2, err := jsonx.Marshal(req)
			if err != nil {
				t.Fatalf("Marshal(request) second: %v", err)
			}
			if !bytes.Equal(raw1, raw2) {
				t.Fatalf("request encoding not deterministic:\n%s\n%s", raw1, raw2)
			}
			var round request
			if err := jsonx.Unmarshal(raw1, &round); err != nil {
				t.Fatalf("request round-trip: %v", err)
			}
		}
		var resp response
		if err := jsonx.Unmarshal(data, &resp); err != nil {
			return
		}
		if resp.Schema != SchemaVersion {
			// Handle rejects schema mismatches before normalizing effects; just
			// ensure decoding arbitrary schema values is safe.
			return
		}
		if resp.Error != "" {
			return
		}
		before := slices.Clone(resp.Effects)
		effects1, err1 := normalizeEffects("fuzz", ev, resp.Effects)
		if err1 != nil {
			if !errors.Is(err1, ErrProtocol) {
				t.Fatalf("normalizeEffects error = %v, want ErrProtocol", err1)
			}
			if effects1 != nil {
				t.Fatalf("normalizeEffects returned partial effects on error: %+v", effects1)
			}
			if !reflect.DeepEqual(resp.Effects, before) {
				t.Fatalf("normalizeEffects mutated input effects: %+v vs %+v", resp.Effects, before)
			}
			return
		}
		if !reflect.DeepEqual(resp.Effects, before) {
			t.Fatalf("normalizeEffects mutated input effects: %+v vs %+v", resp.Effects, before)
		}
		for i, e := range effects1 {
			if err := e.Validate(); err != nil {
				t.Fatalf("normalizeEffects returned invalid effect[%d]: %v", i, err)
			}
			if e.Chat.ID == "" || e.ShardKey == "" || e.DedupKey == "" || e.ID == "" || e.ReplyTo == "" {
				t.Fatalf("normalizeEffects returned incomplete effect[%d]: %+v", i, e)
			}
		}
		effects2, err2 := normalizeEffects("fuzz", ev, resp.Effects)
		if (err1 == nil) != (err2 == nil) || !reflect.DeepEqual(effects1, effects2) {
			t.Fatalf("normalizeEffects not deterministic: %+v/%v vs %+v/%v", effects1, err1, effects2, err2)
		}
	})
}
