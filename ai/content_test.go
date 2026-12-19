package ai

import (
	"bytes"
	"encoding/base64"
	"errors"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

func TestContentLimitsNormalizeAndValidateBounds(t *testing.T) {
	defaults := DefaultContentLimits()
	normalized, err := NormalizeContentLimits(ContentLimits{})
	if err != nil {
		t.Fatalf("NormalizeContentLimits zero: %v", err)
	}
	if normalized != defaults {
		t.Fatalf("normalized zero = %+v, want %+v", normalized, defaults)
	}
	bad := []ContentLimits{
		{MaxPartsPerMessage: -1},
		{MaxPartsPerMessage: hardMaxPartsPerMessage + 1},
		{MaxTextRunes: hardMaxTextRunes + 1},
		{MaxImageBytes: -1},
		{MaxImageBytes: hardMaxImageBytes + 1},
		{MaxAudioBytes: -1},
		{MaxAudioBytes: hardMaxAudioBytes + 1},
		{MaxFileBytes: -1},
		{MaxFileBytes: hardMaxFileBytes + 1},
	}
	for _, limits := range bad {
		if _, err := NormalizeContentLimits(limits); err == nil {
			t.Fatalf("NormalizeContentLimits(%+v) = nil, want error", limits)
		}
	}
}

func TestValidateRequestContentMultimodalPartsAndLimits(t *testing.T) {
	hash := strings.Repeat("a", 64)
	validImage := ContentPart{Type: PartImage, URL: "https://example.com/a.png", MIME: "image/png", MediaHash: hash, Size: 10}
	validAudio := ContentPart{Type: PartAudio, URL: "https://example.com/a.mp3", MIME: "audio/mpeg", MediaHash: hash, Size: 10}
	validFile := ContentPart{Type: PartFile, URL: "https://example.com/a.pdf", MIME: "application/pdf", MediaHash: hash, Size: 10}
	req := Request{Messages: []Message{
		{Role: RoleSystem, Content: "system"},
		{Role: RoleUser, Content: "describe", Parts: []ContentPart{validImage, validAudio, validFile}},
		{Role: RoleAssistant, ToolCalls: []ToolCall{{ID: "c1", Name: "tool"}}},
		{Role: RoleTool, ToolCallID: "c1", Name: "tool", Content: "text result", Parts: []ContentPart{validImage}},
	}}
	if err := ValidateRequestContent(req, DefaultContentLimits()); err != nil {
		t.Fatalf("valid multimodal request rejected: %v", err)
	}

	// 文本长度边界。
	if err := ValidateRequestContent(Request{Messages: []Message{{Role: RoleUser, Content: strings.Repeat("x", 17)}}}, ContentLimits{MaxTextRunes: 16}); !errors.Is(err, ErrContentTooLarge) {
		t.Fatalf("text limit error = %v", err)
	}
	// 单消息 part 数量边界。
	tooMany := make([]ContentPart, 0, 3)
	for range 3 {
		tooMany = append(tooMany, validImage)
	}
	if err := ValidateRequestContent(Request{Messages: []Message{{Role: RoleUser, Content: "x", Parts: tooMany}}}, ContentLimits{MaxPartsPerMessage: 2}); !errors.Is(err, ErrContentTooLarge) {
		t.Fatalf("part count error = %v", err)
	}
	// 逐类型大小限制。
	imageTooLarge := validImage
	imageTooLarge.Size = 2048
	if err := ValidateRequestContent(Request{Messages: []Message{{Role: RoleUser, Content: "x", Parts: []ContentPart{imageTooLarge}}}}, ContentLimits{MaxImageBytes: 1024}); !errors.Is(err, ErrContentTooLarge) {
		t.Fatalf("image size error = %v", err)
	}
	audioTooLarge := validAudio
	audioTooLarge.Size = 2048
	if err := ValidateRequestContent(Request{Messages: []Message{{Role: RoleUser, Content: "x", Parts: []ContentPart{audioTooLarge}}}}, ContentLimits{MaxAudioBytes: 1024}); !errors.Is(err, ErrContentTooLarge) {
		t.Fatalf("audio size error = %v", err)
	}
	fileTooLarge := validFile
	fileTooLarge.Size = 2048
	if err := ValidateRequestContent(Request{Messages: []Message{{Role: RoleUser, Content: "x", Parts: []ContentPart{fileTooLarge}}}}, ContentLimits{MaxFileBytes: 1024}); !errors.Is(err, ErrContentTooLarge) {
		t.Fatalf("file size error = %v", err)
	}
	// 类型与格式错误。
	invalidCases := []struct {
		name string
		part ContentPart
		want error
	}{
		{"unknown type", ContentPart{Type: "video", URL: "https://example.com/a.mp4", MIME: "video/mp4"}, ErrInvalidContent},
		{"unsupported image type", ContentPart{Type: PartImage, URL: "https://example.com/a.svg", MIME: "image/svg+xml"}, ErrUnsupportedMediaType},
		{"unsupported file type", ContentPart{Type: PartFile, URL: "https://example.com/a.exe", MIME: "application/x-msdownload"}, ErrUnsupportedMediaType},
		{"empty mime", ContentPart{Type: PartImage, URL: "https://example.com/a.png"}, ErrInvalidContent},
		{"missing reference", ContentPart{Type: PartImage, MIME: "image/png"}, ErrInvalidContent},
		{"data url", ContentPart{Type: PartImage, URL: "data:image/png;base64,AAAA", MIME: "image/png"}, ErrRawMediaNotAllowed},
		{"plaintext http remote", ContentPart{Type: PartImage, URL: "http://example.com/a.png", MIME: "image/png"}, ErrInvalidContent},
		{"bad hash", ContentPart{Type: PartImage, URL: "https://example.com/a.png", MIME: "image/png", MediaHash: "xyz"}, ErrInvalidContent},
		{"negative size", ContentPart{Type: PartImage, URL: "https://example.com/a.png", MIME: "image/png", Size: -1}, ErrInvalidContent},
		{"text with media ref", ContentPart{Type: PartText, Text: "x", URL: "https://example.com/a"}, ErrInvalidContent},
		{"empty text", ContentPart{Type: PartText}, ErrInvalidContent},
		{"media with text", ContentPart{Type: PartImage, Text: "x", URL: "https://example.com/a.png", MIME: "image/png"}, ErrInvalidContent},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateRequestContent(Request{Messages: []Message{{Role: RoleUser, Content: "x", Parts: []ContentPart{tc.part}}}}, DefaultContentLimits())
			if !errors.Is(err, tc.want) {
				t.Fatalf("error = %v, want %v", err, tc.want)
			}
		})
	}
	// data 与 media_hash 不一致。
	mismatch := ContentPart{Type: PartImage, MIME: "image/png", MediaHash: hash, Data: []byte("abc")}
	if err := ValidateRequestContent(Request{Messages: []Message{{Role: RoleUser, Content: "x", Parts: []ContentPart{mismatch}}}}, DefaultContentLimits()); !errors.Is(err, ErrInvalidContent) {
		t.Fatalf("hash mismatch error = %v", err)
	}
	// 非 tool/user 角色不允许媒体分片。
	for _, role := range []Role{RoleAssistant, RoleSystem} {
		err := ValidateRequestContent(Request{Messages: []Message{{Role: role, Content: "x", Parts: []ContentPart{validImage}}}}, DefaultContentLimits())
		if !errors.Is(err, ErrInvalidContent) {
			t.Fatalf("%s media error = %v", role, err)
		}
	}
}

func TestNewMediaPartHashesDataAndPersistsOnlyReferences(t *testing.T) {
	raw := []byte("\x89PNG\r\n\x1a\nRAW-IMAGE-BYTES-SENTINEL")
	part, err := NewMediaPart(PartImage, raw, "image/png", "photo.png")
	if err != nil {
		t.Fatalf("NewMediaPart: %v", err)
	}
	if part.MediaHash != HashMediaBytes(raw) || part.Size != int64(len(raw)) || part.MIME != "image/png" || part.Name != "photo.png" {
		t.Fatalf("part metadata = %+v", part)
	}
	if !bytes.Equal(part.Data, raw) {
		t.Fatal("ephemeral Data not preserved")
	}

	msg := Message{
		Role:       RoleTool,
		ToolCallID: "call-1",
		Name:       "tool",
		Content:    "tool result",
		Parts:      []ContentPart{part},
	}
	encoded, err := jsonx.Marshal(msg)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	text := string(encoded)
	for _, forbidden := range []string{
		"RAW-IMAGE-BYTES-SENTINEL",
		base64.StdEncoding.EncodeToString(raw),
		`"data"`,
	} {
		if strings.Contains(text, forbidden) {
			t.Fatalf("persisted message leaked raw media (%q): %s", forbidden, text)
		}
	}
	for _, want := range []string{part.MediaHash, `"media_hash"`, `"mime":"image/png"`, `"name":"photo.png"`, `"content":"tool result"`} {
		if !strings.Contains(text, want) {
			t.Fatalf("persisted message missing %q: %s", want, text)
		}
	}
	var decoded Message
	if err := jsonx.Unmarshal(encoded, &decoded); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if len(decoded.Parts) != 1 || decoded.Parts[0].MediaHash != part.MediaHash || decoded.Parts[0].Data != nil {
		t.Fatalf("decoded parts = %+v", decoded.Parts)
	}
	if decoded.Role != RoleTool || decoded.Content != "tool result" || decoded.ToolCallID != "call-1" {
		t.Fatalf("decoded message = %+v", decoded)
	}

	// 旧文本 session（无 parts 字段）保持可读。
	var legacy Message
	if err := jsonx.Unmarshal([]byte(`{"role":"user","content":"legacy text"}`), &legacy); err != nil {
		t.Fatalf("Unmarshal legacy: %v", err)
	}
	if legacy.Content != "legacy text" || len(legacy.Parts) != 0 {
		t.Fatalf("legacy message = %+v", legacy)
	}

	// 持久化记录中的 raw binary 字段与 data: URL 必须被拒绝。
	badPayloads := []string{
		`{"role":"user","content":"x","parts":[{"type":"image","mime":"image/png","media_hash":"` + part.MediaHash + `","data":"AAAA"}]}`,
		`{"role":"user","content":"x","parts":[{"type":"image","mime":"image/png","media_hash":"` + part.MediaHash + `","base64":"AAAA"}]}`,
		`{"role":"user","content":"x","parts":[{"type":"image","mime":"image/png","media_hash":"` + part.MediaHash + `","bytes":[1,2,3]}]}`,
		`{"role":"user","content":"x","parts":[{"type":"image","mime":"image/png","url":"data:image/png;base64,AAAA"}]}`,
	}
	for _, payload := range badPayloads {
		var msg Message
		if err := jsonx.Unmarshal([]byte(payload), &msg); !errors.Is(err, ErrRawMediaNotAllowed) {
			t.Fatalf("Unmarshal(%s) error = %v, want ErrRawMediaNotAllowed", payload, err)
		}
	}
}

func TestNewMediaPartRejectsOversizeAndUnsupportedMedia(t *testing.T) {
	oversize := make([]byte, defaultMaxImageBytes+1)
	if _, err := NewMediaPart(PartImage, oversize, "image/png", "big.png"); !errors.Is(err, ErrContentTooLarge) {
		t.Fatalf("oversize error = %v, want ErrContentTooLarge", err)
	}
	if _, err := NewMediaPart(PartImage, []byte("x"), "application/pdf", "x.pdf"); !errors.Is(err, ErrUnsupportedMediaType) {
		t.Fatalf("bad type error = %v, want ErrUnsupportedMediaType", err)
	}
	if _, err := NewMediaPart(PartFile, []byte("hello"), "text/plain", "a.txt"); err != nil {
		t.Fatalf("valid file part: %v", err)
	}
}
