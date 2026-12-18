package connector

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

func fixedNow() time.Time {
	return time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
}

func TestMappingRenderConfiguredFieldsAndDeterministicIdentity(t *testing.T) {
	account := testAccount()
	mapping := Mapping{
		Kind:         `{{ .kind }}`,
		ChatID:       `ci/{{ .repo }}`,
		ChatName:     `{{ .repo }}`,
		ChatParentID: `org/{{ .org }}`,
		IsGroup:      true,
		UserID:       `{{ .sender }}`,
		UserName:     `{{ .sender }}`,
		Text:         `{{ .action }}: {{ .summary }}`,
		NativeID:     `{{ .delivery_id }}`,
		OccurredAt:   `{{ .occurred_at }}`,
	}
	mapper, err := NewMapper(account, "ci-connector", TypeWebhook, mapping, DefaultWebhookMapping(), fixedNow)
	if err != nil {
		t.Fatalf("NewMapper: %v", err)
	}
	body := []byte(`{"kind":"notice","repo":"remilia","org":"komei","sender":"github","action":"push","summary":"fix","delivery_id":"delivery-42","occurred_at":"2026-12-19T11:59:00Z","number":123456789}`)
	payload, flat, err := DecodeJSONPayload(body)
	if err != nil {
		t.Fatalf("DecodeJSONPayload: %v", err)
	}
	input := Input{
		Payload: payload,
		Flat:    flat,
		Headers: map[string]string{"X-Remilia-Delivery": "ignored-by-mapping"},
		Raw:     body,
	}
	first, err := mapper.Render(input)
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	second, err := mapper.Render(input)
	if err != nil {
		t.Fatalf("Render second: %v", err)
	}
	if first.DedupKey != second.DedupKey || first.ID != second.ID {
		t.Fatalf("identity not deterministic: %+v vs %+v", first, second)
	}
	wantDedup := MakeDedupKey(account, "ci-connector", "ci/remilia", "delivery-42")
	if first.DedupKey != wantDedup {
		t.Fatalf("DedupKey = %q, want %q", first.DedupKey, wantDedup)
	}
	if first.ID != EventID("ci-connector", wantDedup) {
		t.Fatalf("ID = %q", first.ID)
	}
	if first.Kind != event.KindNotice || first.Chat.ID != "ci/remilia" || first.Chat.Name != "remilia" ||
		first.Chat.ParentID != "org/komei" || !first.Chat.IsGroup || first.Sender.ID != "github" ||
		first.Sender.DisplayName != "github" || first.NativeID != "delivery-42" {
		t.Fatalf("unexpected mapped event: %+v", first)
	}
	if len(first.Segments) != 1 || first.Segments[0].Text != "push: fix" {
		t.Fatalf("segments = %+v", first.Segments)
	}
	if !first.OccurredAt.Equal(time.Date(2026, 12, 19, 11, 59, 0, 0, time.UTC)) {
		t.Fatalf("OccurredAt = %s", first.OccurredAt)
	}
	if !first.ReceivedAt.Equal(fixedNow()) {
		t.Fatalf("ReceivedAt = %s", first.ReceivedAt)
	}
	if first.Tenant != "t" || first.Platform != "onebot" || first.Account != "a" || first.Schema != event.SchemaVersion {
		t.Fatalf("account/schema fields = %+v", first)
	}

	// 不同连接器名必须产生不同的 DedupKey（source identity 进入身份）。
	other, err := NewMapper(account, "ci-other", TypeWebhook, mapping, DefaultWebhookMapping(), fixedNow)
	if err != nil {
		t.Fatalf("NewMapper other: %v", err)
	}
	otherEv, err := other.Render(input)
	if err != nil {
		t.Fatalf("Render other: %v", err)
	}
	if otherEv.DedupKey == first.DedupKey {
		t.Fatal("different connector names must not collide on DedupKey")
	}
	// 同一租户/账号 id 但不同平台账号也必须隔离。
	otherPlatform := account
	otherPlatform.Platform = "telegram"
	platformMapper, err := NewMapper(otherPlatform, "ci-connector", TypeWebhook, mapping, DefaultWebhookMapping(), fixedNow)
	if err != nil {
		t.Fatalf("NewMapper other platform: %v", err)
	}
	platformEv, err := platformMapper.Render(input)
	if err != nil {
		t.Fatalf("Render other platform: %v", err)
	}
	if platformEv.DedupKey == first.DedupKey {
		t.Fatal("different account platforms must not collide on DedupKey")
	}
}

func TestMappingDefaultsAndFallbacks(t *testing.T) {
	account := testAccount()
	mapper, err := NewMapper(account, "hook", TypeWebhook, Mapping{}, DefaultWebhookMapping(), fixedNow)
	if err != nil {
		t.Fatalf("NewMapper: %v", err)
	}
	body := []byte(`{"hello":"世界","big":9007199254740991}`)
	payload, flat, err := DecodeJSONPayload(body)
	if err != nil {
		t.Fatalf("DecodeJSONPayload: %v", err)
	}
	ev, err := mapper.Render(Input{Payload: payload, Flat: flat, Raw: body})
	if err != nil {
		t.Fatalf("Render default: %v", err)
	}
	if ev.Kind != event.KindNotice || ev.Chat.ID != "connector:hook" || ev.Sender.ID != "connector:hook" {
		t.Fatalf("default identity = %+v", ev)
	}
	if len(ev.Segments) != 1 || !strings.Contains(ev.Segments[0].Text, `"hello":"世界"`) {
		t.Fatalf("default text segment = %+v", ev.Segments)
	}
	if !strings.Contains(ev.Segments[0].Text, "9007199254740991") {
		t.Fatalf("integer normalization failed: %s", ev.Segments[0].Text)
	}
	// 没有 native_id 时按原始 payload 做确定性摘要。
	if !strings.HasPrefix(ev.NativeID, "sha256:") {
		t.Fatalf("fallback NativeID = %q", ev.NativeID)
	}
	// 使用 X-Remilia-Delivery 头作为默认 NativeID。
	ev2, err := mapper.Render(Input{
		Payload: payload,
		Flat:    flat,
		Headers: map[string]string{"x-remilia-delivery": "delivery-9"},
		Raw:     body,
	})
	if err != nil {
		t.Fatalf("Render with header: %v", err)
	}
	if ev2.NativeID != "delivery-9" {
		t.Fatalf("header-derived NativeID = %q", ev2.NativeID)
	}

	// Poll 默认映射：feed item 扁平字段。
	pollMapper, err := NewMapper(account, "feed", TypePoll, Mapping{}, DefaultPollMapping(), fixedNow)
	if err != nil {
		t.Fatalf("NewMapper poll: %v", err)
	}
	item := map[string]any{
		"id": "item-1", "dedup_id": "sha256:abc", "title": "Release", "summary": "notes",
		"content": "", "link": "https://example.com/r", "author": "alice",
		"published": "2026-12-19T10:00:00Z", "feed_title": "Feed",
	}
	pollEv, err := pollMapper.Render(Input{Payload: item, Flat: item, Raw: []byte("sha256:abc")})
	if err != nil {
		t.Fatalf("Render poll: %v", err)
	}
	if pollEv.NativeID != "sha256:abc" || pollEv.Sender.ID != "alice" || pollEv.Chat.ID != "connector:feed" {
		t.Fatalf("poll default event = %+v", pollEv)
	}
	if len(pollEv.Segments) != 1 || pollEv.Segments[0].Text != "Release: notes" {
		t.Fatalf("poll text = %+v", pollEv.Segments)
	}
	if !pollEv.OccurredAt.Equal(time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)) {
		t.Fatalf("poll occurred = %s", pollEv.OccurredAt)
	}
}

func TestMappingErrorsAndValidation(t *testing.T) {
	account := testAccount()
	if _, err := NewMapper(account, "hook", TypeWebhook, Mapping{Kind: `{{ .missing }}`}, DefaultWebhookMapping(), fixedNow); err != nil {
		t.Fatalf("valid template should compile: %v", err)
	} else {
		mapper, _ := NewMapper(account, "hook", TypeWebhook, Mapping{Kind: `{{ .missing }}`}, DefaultWebhookMapping(), fixedNow)
		if _, err := mapper.Render(Input{Payload: map[string]any{"x": 1}}); !errors.Is(err, ErrMapping) {
			t.Fatalf("missing key render = %v, want ErrMapping", err)
		}
	}
	if _, err := NewMapper(account, "hook", TypeWebhook, Mapping{Text: `{{ .unterminated`}, DefaultWebhookMapping(), fixedNow); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("bad template = %v, want ErrInvalidConfig", err)
	}
	mapper, err := NewMapper(account, "hook", TypeWebhook, Mapping{OccurredAt: `{{ .ts }}`}, DefaultWebhookMapping(), fixedNow)
	if err != nil {
		t.Fatalf("NewMapper: %v", err)
	}
	if _, err := mapper.Render(Input{Payload: map[string]any{"ts": "not-a-time"}}); !errors.Is(err, ErrMapping) {
		t.Fatalf("bad timestamp = %v, want ErrMapping", err)
	}
	if _, err := mapper.Render(Input{Payload: map[string]any{"ts": "1700000000"}}); err != nil {
		// Unix 秒时间戳受支持。
		t.Fatalf("unix timestamp render: %v", err)
	} else {
		tsMapper, _ := NewMapper(account, "hook", TypeWebhook, Mapping{OccurredAt: `{{ .ts }}`, NativeID: `{{ .id }}`, Kind: "notice"}, DefaultWebhookMapping(), fixedNow)
		ev, err := tsMapper.Render(Input{Payload: map[string]any{"ts": "1700000000", "id": "x"}})
		if err != nil {
			t.Fatalf("unix timestamp render: %v", err)
		}
		if !ev.OccurredAt.Equal(time.Unix(1700000000, 0).UTC()) {
			t.Fatalf("OccurredAt = %s", ev.OccurredAt)
		}
	}
	if _, _, err := DecodeJSONPayload([]byte("{bad")); !errors.Is(err, ErrInvalidPayload) {
		t.Fatalf("DecodeJSONPayload bad = %v, want ErrInvalidPayload", err)
	}
	if NormalizeMediaType("Application/JSON; charset=utf-8") != "application/json" {
		t.Fatal("NormalizeMediaType mismatch")
	}
}

func TestMappingDefaultMergeAndJSONRoundTrip(t *testing.T) {
	cfg := MergeMapping(Mapping{ChatID: "custom"}, DefaultPollMapping())
	if cfg.Kind == "" || cfg.NativeID == "" || cfg.ChatID != "custom" {
		t.Fatalf("MergeMapping = %+v", cfg)
	}
	mapper, err := NewMapper(testAccount(), "ci", TypeWebhook, Mapping{Kind: "notice", ChatID: "c", UserID: "u", NativeID: "n", Text: "t"}, DefaultWebhookMapping(), fixedNow)
	if err != nil {
		t.Fatalf("NewMapper: %v", err)
	}
	ev, err := mapper.Render(Input{Payload: map[string]any{}})
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	raw, err := jsonx.Marshal(ev)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	var decoded event.Event
	if err := jsonx.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if decoded.DedupKey != ev.DedupKey || decoded.Kind != ev.Kind {
		t.Fatalf("round trip mismatch: %+v vs %+v", decoded, ev)
	}
}
