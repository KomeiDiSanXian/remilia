package connector

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func testAccount() identity.AccountRef {
	return identity.AccountRef{Tenant: "t", Platform: "onebot", Account: "a"}
}

func TestValidateNameAndURL(t *testing.T) {
	for _, name := range []string{"ci", "feed-1", "a.b_c", "A"} {
		if err := ValidateName(name); err != nil {
			t.Fatalf("ValidateName(%q): %v", name, err)
		}
	}
	for _, name := range []string{"", "-bad", "a/b", strings.Repeat("a", 65)} {
		if err := ValidateName(name); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("ValidateName(%q) = %v, want ErrInvalidConfig", name, err)
		}
	}
	if err := ValidateURL("https://example.com/feed"); err != nil {
		t.Fatalf("https url: %v", err)
	}
	if err := ValidateURL("http://127.0.0.1:8080/feed"); err != nil {
		t.Fatalf("loopback http url: %v", err)
	}
	if err := ValidateURL("http://localhost:8080/feed"); err != nil {
		t.Fatalf("localhost http url: %v", err)
	}
	for _, raw := range []string{
		"",
		"http://example.com/feed",
		"ftp://example.com/feed",
		"https://user:pass@example.com/feed",
		"://bad",
	} {
		err := ValidateURL(raw)
		if !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("ValidateURL(%q) = %v, want ErrInvalidConfig", raw, err)
		}
		if strings.Contains(err.Error(), "user:pass") {
			t.Fatalf("ValidateURL leaked credentials: %v", err)
		}
	}
}

func TestResolveSecretFileAndValidation(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "secret.txt")
	if err := os.WriteFile(path, []byte("file-secret-value\r\n"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	got, err := ResolveSecret("", path, "test.secret")
	if err != nil {
		t.Fatalf("ResolveSecret: %v", err)
	}
	if got != "file-secret-value" {
		t.Fatalf("resolved secret = %q", got)
	}
	if _, err := ResolveSecret("direct", path, "test.secret"); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("both set error = %v, want ErrInvalidConfig", err)
	}
	if _, err := ResolveSecret("", filepath.Join(dir, "missing"), "test.secret"); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("missing file error = %v, want ErrInvalidConfig", err)
	}
	empty := filepath.Join(dir, "empty.txt")
	if err := os.WriteFile(empty, []byte("\n"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if _, err := ResolveSecret("", empty, "test.secret"); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("empty file error = %v, want ErrInvalidConfig", err)
	}
	if err := ValidateSecretConfig("", "", "test.secret"); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("missing secret error = %v", err)
	}
	if err := ValidateSecretConfig("literal", "", "test.secret"); err != nil {
		t.Fatalf("literal secret: %v", err)
	}
}

func TestRedactString(t *testing.T) {
	text := "failed Authorization: Bearer abc.def token=top-secret https://user:pass@example.com/x"
	got := RedactString(text, "top-secret")
	for _, leaked := range []string{"top-secret", "abc.def", "user:pass"} {
		if strings.Contains(got, leaked) {
			t.Fatalf("RedactString leaked %q: %s", leaked, got)
		}
	}
	if !strings.Contains(got, "<redacted>") {
		t.Fatalf("RedactString missing marker: %s", got)
	}
}

type platformCodec struct {
	decoded transport.Receipt
	encoded effect.Effect
}

func (p *platformCodec) Decode(d transport.Delivery) (event.Event, error) {
	p.decoded = d.Receipt
	return event.Event{ID: "platform", DedupKey: "platform"}, nil
}

func (p *platformCodec) Encode(e effect.Effect) (transport.RawCommand, error) {
	p.encoded = e
	return transport.RawCommand{ChatID: e.Chat.ID}, nil
}

func TestCodecRoutesConnectorAndPlatformDeliveries(t *testing.T) {
	mapper, err := NewMapper(testAccount(), "ci", TypeWebhook, Mapping{
		Kind:     "notice",
		ChatID:   "ci",
		UserID:   "ci-user",
		NativeID: "event-1",
		Text:     "hello",
	}, DefaultWebhookMapping(), func() time.Time { return time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC) })
	if err != nil {
		t.Fatalf("NewMapper: %v", err)
	}
	ev, err := mapper.Render(Input{Payload: map[string]any{"x": "y"}, Raw: []byte(`{"x":"y"}`)})
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	d, err := NewDelivery("ci", ev, nil)
	if err != nil {
		t.Fatalf("NewDelivery: %v", err)
	}
	platform := &platformCodec{}
	codec := NewCodec(platform)
	decoded, err := codec.Decode(d)
	if err != nil {
		t.Fatalf("Decode connector: %v", err)
	}
	if decoded.DedupKey != ev.DedupKey || decoded.Tenant != "t" || platform.decoded != "" {
		t.Fatalf("decoded connector event = %+v, platform called = %q", decoded, platform.decoded)
	}
	platformDelivery := transport.Delivery{Receipt: "platform-1", Raw: transport.RawEvent{Payload: []byte("platform")}}
	if _, err := codec.Decode(platformDelivery); err != nil {
		t.Fatalf("Decode platform: %v", err)
	}
	if platform.decoded != "platform-1" {
		t.Fatalf("platform codec not delegated: %q", platform.decoded)
	}
	if _, err := codec.Encode(effect.Effect{Chat: event.Chat{ID: "c1"}}); err != nil {
		t.Fatalf("Encode: %v", err)
	}
	if platform.encoded.Chat.ID != "c1" {
		t.Fatalf("Encode not delegated: %+v", platform.encoded)
	}
	bad := transport.Delivery{Receipt: "bad", Raw: transport.RawEvent{Payload: []byte("not-json"), Headers: map[string]string{HeaderConnector: "ci"}}}
	if _, err := codec.Decode(bad); !errors.Is(err, ErrInvalidPayload) {
		t.Fatalf("Decode invalid connector payload = %v, want ErrInvalidPayload", err)
	}
	if _, err := (&Codec{}).Decode(platformDelivery); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("Decode without platform = %v, want ErrInvalidConfig", err)
	}
	if _, err := (&Codec{}).Encode(effect.Effect{}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("Encode without platform = %v, want ErrInvalidConfig", err)
	}
	if WrapPlatformCodec(platform, 0) != platform {
		t.Fatal("WrapPlatformCodec(0) must return platform codec unchanged")
	}
	wrapped := WrapPlatformCodec(platform, 1)
	if _, ok := wrapped.(*Codec); !ok {
		t.Fatalf("WrapPlatformCodec(1) = %T, want *Codec", wrapped)
	}
}

func TestNewDeliveryStoresOnlyStandardEventAndMarker(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	ev := event.Event{
		Schema: event.SchemaVersion, ID: "id", DedupKey: "dedup", NativeID: "n",
		Tenant: "t", Platform: "onebot", Account: "a", Kind: event.KindNotice,
		OccurredAt: now, ReceivedAt: now, Chat: event.Chat{ID: "c"}, Sender: event.User{ID: "u"},
	}
	cursor := transport.Cursor("poll:abc")
	d, err := NewDelivery("ci", ev, &cursor)
	if err != nil {
		t.Fatalf("NewDelivery: %v", err)
	}
	if d.Receipt != "dedup" {
		t.Fatalf("Receipt = %q, want dedup", d.Receipt)
	}
	if len(d.Raw.Headers) != 1 || d.Raw.Headers[HeaderConnector] != "ci" {
		t.Fatalf("delivery headers = %+v, want only connector marker", d.Raw.Headers)
	}
	if d.Cursor == nil || *d.Cursor != cursor {
		t.Fatalf("cursor = %v, want %q", d.Cursor, cursor)
	}
	var decoded event.Event
	if err := jsonx.Unmarshal(d.Raw.Payload, &decoded); err != nil {
		t.Fatalf("unmarshal event payload: %v", err)
	}
	if decoded.DedupKey != "dedup" {
		t.Fatalf("decoded event = %+v", decoded)
	}
	if _, err := NewCodec(nil).Decode(transport.Delivery{Receipt: "x", Raw: transport.RawEvent{Headers: map[string]string{HeaderConnector: "ci"}, Payload: []byte(`{"schema":1}`)}}); !errors.Is(err, ErrInvalidPayload) {
		t.Fatalf("invalid event payload error = %v, want ErrInvalidPayload", err)
	}
	if _, err := NewMapper(testAccount(), "ci", Type("bogus"), Mapping{}, DefaultWebhookMapping(), nil); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("invalid source type error = %v", err)
	}
	if _, err := NewMapper(identity.AccountRef{}, "ci", TypeWebhook, Mapping{}, DefaultWebhookMapping(), nil); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("invalid account error = %v", err)
	}
	_ = context.Background()
}
