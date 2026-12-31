package connector

import (
	"errors"
	"testing"
	"time"
)

func FuzzDecodeJSONPayloadAndRender(f *testing.F) {
	for _, seed := range []string{
		`{"a":1}`,
		`{"kind":"notice","text":"hello 世界","nested":{"x":[1,2,3]}}`,
		`[1,2,3]`,
		`null`,
		`"string"`,
		`{"big":9007199254740991}`,
		// #908：>2^53 与 uint64 边界种子，确保精确数字路径持续被 fuzz 覆盖。
		`{"id":9007199254740993,"max_uint64":18446744073709551615}`,
		`not json`,
		``,
	} {
		f.Add([]byte(seed))
	}
	mapper, err := NewMapper(testAccount(), "fuzz", TypeWebhook, Mapping{}, DefaultWebhookMapping(), func() time.Time {
		return time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	})
	if err != nil {
		f.Fatalf("NewMapper: %v", err)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 16<<10 {
			return
		}
		payload, flat, err := DecodeJSONPayload(data)
		if err != nil {
			if !errors.Is(err, ErrInvalidPayload) {
				t.Fatalf("unexpected decode error: %v", err)
			}
			return
		}
		ev, err := mapper.Render(Input{
			Payload: payload,
			Flat:    flat,
			Headers: map[string]string{"X-Remilia-Delivery": "delivery-1"},
			Raw:     data,
		})
		if err != nil {
			t.Fatalf("Render valid decoded payload: %v", err)
		}
		if err := ev.Validate(); err != nil {
			t.Fatalf("invalid rendered event: %v", err)
		}
		if ev.NativeID != "delivery-1" || ev.DedupKey == "" {
			t.Fatalf("unexpected identity: %+v", ev)
		}
	})
}
