package effect

import (
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

func TestMessageAdvancedContentRoundTrip(t *testing.T) {
	msg := Message{
		Buttons: []Button{
			{ID: "b1", Label: "one", Style: ButtonPrimary},
			{Label: "link", URL: "https://example.com", Style: ButtonLink, Row: 1},
		},
		Embeds: []Embed{{
			Title: "t", Description: "d", Color: 0x5865F2,
			Fields:    []EmbedField{{Name: "a", Value: "b", Inline: true}},
			Timestamp: time.Unix(1700000000, 0).UTC(),
		}},
		Ephemeral: true,
	}
	raw, err := jsonx.Marshal(msg)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	var out Message
	if err := jsonx.Unmarshal(raw, &out); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if !out.Ephemeral || len(out.Buttons) != 2 || out.Buttons[1].URL != "https://example.com" || len(out.Embeds) != 1 || out.Embeds[0].Color != 0x5865F2 {
		t.Fatalf("out = %+v", out)
	}
}
