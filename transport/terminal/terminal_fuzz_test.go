package terminal

import (
	"bytes"
	"io"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func FuzzTerminalDecodeWire(f *testing.F) {
	a, err := New(Config{
		Account: identity.AccountRef{Tenant: "t", Platform: "terminal", Account: "local"},
		Input:   bytes.NewReader(nil),
		Output:  io.Discard,
	})
	if err != nil {
		f.Fatalf("New: %v", err)
	}
	for _, seed := range [][]byte{
		[]byte(`{"text":"hello"}`),
		[]byte(`{"text":"  trimmed is not applied to text payload?  "}`),
		[]byte(`{"text":""}`),
		[]byte(`{"other":"ignored"}`),
		[]byte(`plain raw line`),
		[]byte(`/command arg1 arg2`),
		[]byte(`   `),
		[]byte(``),
		[]byte(`{`),
		[]byte("\x00\xff"),
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 64<<10 {
			return
		}
		ev, err := a.Decode(transport.Delivery{
			Receipt: "fuzz-receipt",
			Raw:     transport.RawEvent{Payload: data},
		})
		if err != nil {
			return
		}
		if err := ev.Validate(); err != nil {
			t.Fatalf("Decode accepted payload but produced invalid event: %v\npayload=%q", err, data)
		}
		if ev.Schema != event.SchemaVersion || ev.Platform != "terminal" || ev.DedupKey != "fuzz-receipt" {
			t.Fatalf("unexpected event identity: %+v", ev)
		}
	})
}
