package connector

// #908 回归：webhook connector JSON 数字解码必须保留 >2^53 的精确整数，
// 在规范化、模板渲染与 DedupKey 生成中不能经 float64 舍入。

import (
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

func TestDecodeJSONPayloadPreservesExactIntegerIDs908(t *testing.T) {
	body := []byte(`{
		"id": 9007199254740993,
		"max_int64": 9223372036854775807,
		"above_int64": 9223372036854775808,
		"min_int64": -9223372036854775808,
		"max_uint64": 18446744073709551615,
		"above_uint64": 18446744073709551616,
		"nested": {"id": 9007199254740995, "list": [9007199254740997, 9223372036854775807]},
		"fraction": 1.5,
		"integral_float": 2.0,
		"scientific": 1e3,
		"large_float": 1e20
	}`)
	payload, flat, err := DecodeJSONPayload(body)
	if err != nil {
		t.Fatalf("DecodeJSONPayload: %v", err)
	}
	obj, ok := payload.(map[string]any)
	if !ok {
		t.Fatalf("payload type = %T, want map[string]any", payload)
	}
	if got := obj["id"]; got != int64(9007199254740993) {
		t.Fatalf("id = %#v (%T), want exact int64 9007199254740993", got, got)
	}
	if got := obj["max_int64"]; got != int64(math.MaxInt64) {
		t.Fatalf("max_int64 = %#v (%T), want %d", got, got, int64(math.MaxInt64))
	}
	if got := obj["above_int64"]; got != uint64(9223372036854775808) {
		t.Fatalf("above_int64 = %#v (%T), want uint64 9223372036854775808", got, got)
	}
	if got := obj["min_int64"]; got != int64(math.MinInt64) {
		t.Fatalf("min_int64 = %#v (%T), want %d", got, got, int64(math.MinInt64))
	}
	if got := obj["max_uint64"]; got != uint64(math.MaxUint64) {
		t.Fatalf("max_uint64 = %#v (%T), want uint64 %d", got, got, uint64(math.MaxUint64))
	}
	if got := obj["above_uint64"]; got != float64(18446744073709551616) {
		t.Fatalf("above_uint64 = %#v (%T), want float64 fallback", got, got)
	}
	if got := flat["id"]; got != int64(9007199254740993) {
		t.Fatalf("flat[id] = %#v (%T), want exact int64", got, got)
	}
	nested, ok := obj["nested"].(map[string]any)
	if !ok {
		t.Fatalf("nested type = %T", obj["nested"])
	}
	if got := nested["id"]; got != int64(9007199254740995) {
		t.Fatalf("nested.id = %#v (%T), want exact int64", got, got)
	}
	list, ok := nested["list"].([]any)
	if !ok || len(list) != 2 || list[0] != int64(9007199254740997) || list[1] != int64(math.MaxInt64) {
		t.Fatalf("nested.list = %#v, want exact integers", nested["list"])
	}

	// 浮点语义保持不变：非整数保持 float64，整数值 float64 仍规范化为 int64。
	if got := obj["fraction"]; got != float64(1.5) {
		t.Fatalf("fraction = %#v (%T), want float64(1.5)", got, got)
	}
	if got := obj["integral_float"]; got != int64(2) {
		t.Fatalf("integral_float = %#v (%T), want int64(2)", got, got)
	}
	if got := obj["scientific"]; got != int64(1000) {
		t.Fatalf("scientific = %#v (%T), want int64(1000)", got, got)
	}
	if got := obj["large_float"]; got != float64(1e20) {
		t.Fatalf("large_float = %#v (%T), want float64(1e20)", got, got)
	}

	// 直接传入 NormalizeJSONValue 的旧 float64 路径边界也不能溢出为 MinInt64。
	if got := NormalizeJSONValue(float64(1)); got != int64(1) {
		t.Fatalf("NormalizeJSONValue(1.0) = %#v (%T), want int64(1)", got, got)
	}
	if got := NormalizeJSONValue(float64(1 << 63)); got != float64(1<<63) {
		t.Fatalf("NormalizeJSONValue(2^63) = %#v (%T), want float64 unchanged", got, got)
	}
}

func TestDecodeJSONPayloadTemplateRenderAndDedupKeyPreserveInteger908(t *testing.T) {
	account := testAccount()
	mapper, err := NewMapper(account, "hook908", TypeWebhook, Mapping{
		Kind:     "notice",
		ChatID:   `chat-{{ .id }}`,
		UserID:   `user-{{ .sender_id }}`,
		Text:     `id={{ .id }} payload={{ toJSON .payload }}`,
		NativeID: `{{ .id }}`,
	}, DefaultWebhookMapping(), fixedNow)
	if err != nil {
		t.Fatalf("NewMapper: %v", err)
	}
	cases := []struct {
		name string
		id   string
	}{
		{"above-2^53", "9007199254740993"},
		{"max-int64", "9223372036854775807"},
		{"min-int64", "-9223372036854775808"},
		{"max-uint64", "18446744073709551615"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(fmt.Sprintf(`{"kind":"notice","id":%s,"sender_id":9007199254740993,"nested":{"id":%s}}`, tc.id, tc.id))
			payload, flat, err := DecodeJSONPayload(body)
			if err != nil {
				t.Fatalf("DecodeJSONPayload: %v", err)
			}
			render := func() (eventView, error) {
				ev, err := mapper.Render(Input{Payload: payload, Flat: flat, Raw: body})
				if err != nil {
					return eventView{}, err
				}
				text := ""
				if len(ev.Segments) > 0 {
					text = ev.Segments[0].Text
				}
				return eventView{id: ev.ID, dedup: ev.DedupKey, native: ev.NativeID, chat: ev.Chat.ID, user: ev.Sender.ID, text: text}, nil
			}
			first, err := render()
			if err != nil {
				t.Fatalf("Render: %v", err)
			}
			second, err := render()
			if err != nil {
				t.Fatalf("Render second: %v", err)
			}
			if first != second {
				t.Fatalf("render not deterministic: %+v vs %+v", first, second)
			}
			if first.native != tc.id || first.chat != "chat-"+tc.id || first.user != "user-9007199254740993" {
				t.Fatalf("rendered fields = %+v, want exact id %s", first, tc.id)
			}
			if !strings.Contains(first.text, "id="+tc.id) || !strings.Contains(first.text, `"id":`+tc.id) {
				t.Fatalf("text = %q, want exact id %s", first.text, tc.id)
			}
			if strings.Contains(first.text, "9007199254740992") {
				t.Fatalf("text contains float64-rounded id: %q", first.text)
			}
			wantDedup := MakeDedupKey(account, "hook908", "chat-"+tc.id, tc.id)
			if first.dedup != wantDedup {
				t.Fatalf("DedupKey = %q, want %q", first.dedup, wantDedup)
			}
			if first.id != EventID("hook908", wantDedup) {
				t.Fatalf("ID = %q, want derived from exact DedupKey", first.id)
			}
		})
	}
}

type eventView struct {
	id, dedup, native, chat, user, text string
}

func TestDecodeJSONPayloadRejectsInvalidAndPreservesJSONSemantics908(t *testing.T) {
	invalid := []struct {
		name string
		body string
	}{
		{"empty", ``},
		{"truncated-object", `{"a":1`},
		{"truncated-array", `[1,2`},
		{"bad-literal", `{bad`},
		{"trailing-data", `{"a":1} trailing`},
		{"duplicate-key", `{"a":1,"a":2}`},
		{"duplicate-escaped-key", `{"a":1,"\u0061":2}`},
		{"out-of-range-float", `{"a":1e999}`},
		{"object-trailing-comma", `{"a":1,}`},
		{"array-trailing-comma", `[1,]`},
		{"leading-zero", `{"a":01}`},
		{"missing-value", `{"a":}`},
		{"unterminated-string", `"unterminated`},
		{"nan", `NaN`},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, err := DecodeJSONPayload([]byte(tc.body)); !errors.Is(err, ErrInvalidPayload) {
				t.Fatalf("DecodeJSONPayload(%q) err = %v, want ErrInvalidPayload", tc.body, err)
			}
		})
	}

	// 顶层标量、转义字符串、null/bool/数组等合法 JSON 语义保持不变。
	payload, flat, err := DecodeJSONPayload([]byte(`{"s":"a\n\u0041\u4e16","n":null,"t":true,"f":false,"arr":[1,2.5]}`))
	if err != nil {
		t.Fatalf("DecodeJSONPayload valid: %v", err)
	}
	if flat == nil {
		t.Fatal("flat map is nil for object payload")
	}
	obj := payload.(map[string]any)
	if obj["s"] != "a\nA世" || obj["n"] != nil || obj["t"] != true || obj["f"] != false {
		t.Fatalf("decoded values = %#v", obj)
	}
	arr, ok := obj["arr"].([]any)
	if !ok || len(arr) != 2 || arr[0] != int64(1) || arr[1] != float64(2.5) {
		t.Fatalf("arr = %#v", obj["arr"])
	}
	scalar, _, err := DecodeJSONPayload([]byte(`9007199254740993`))
	if err != nil || scalar != int64(9007199254740993) {
		t.Fatalf("top-level scalar = %#v err=%v, want exact int64", scalar, err)
	}
	if _, _, err := DecodeJSONPayload([]byte(`null`)); err != nil {
		t.Fatalf("top-level null: %v", err)
	}
}

func TestDecodeJSONPayloadConcurrentIndependent908(t *testing.T) {
	const workers = 16
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := range workers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			id := int64(9007199254740993 + i)
			body := []byte(fmt.Sprintf(`{"id":%d,"nested":[%d]}`, id, id))
			payload, flat, err := DecodeJSONPayload(body)
			if err != nil {
				errs <- fmt.Errorf("worker %d decode: %w", i, err)
				return
			}
			obj, ok := payload.(map[string]any)
			if !ok || obj["id"] != id {
				errs <- fmt.Errorf("worker %d got %#v, want %d", i, obj, id)
				return
			}
			if flat["id"] != id {
				errs <- fmt.Errorf("worker %d flat id = %#v, want %d", i, flat["id"], id)
				return
			}
			raw, err := jsonx.Marshal(payload)
			if err != nil {
				errs <- fmt.Errorf("worker %d marshal: %w", i, err)
				return
			}
			if !strings.Contains(string(raw), fmt.Sprintf(`"id":%d`, id)) {
				errs <- fmt.Errorf("worker %d marshal lost exact id: %s", i, raw)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
}
