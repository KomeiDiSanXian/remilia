package effect

import (
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

// #847：新增发送选项与高级按钮字段的 JSON 往返与空值省略。
func TestEffectSendOptionsRoundTrip847(t *testing.T) {
	msg := Message{
		Card: &LinkCard{
			Title:       "标题",
			Description: "描述",
			URL:         "https://example.com",
			ImageURL:    "https://example.com/a.png",
		},
		SuggestPrompts:           []string{"继续", "换一种说法"},
		Wakeup:                   true,
		ForceVerifyImageResource: true,
		Buttons: []Button{
			{
				ID:           "b1",
				Label:        "签到",
				Command:      "/checkin",
				Style:        ButtonDanger,
				VisitedLabel: "已签到",
				GroupID:      "grp",
				Enter:        true,
				Reply:        true,
				Anchor:       1,
				Modal:        &ButtonModal{Content: "确认签到？", ConfirmText: "确定", CancelText: "取消"},
				Permission:   &ButtonPermission{Type: 0, UserIDs: []string{"u1", "u2"}},
			},
			{
				ID:         "b2",
				Label:      "管理",
				Style:      ButtonSecondary,
				Permission: &ButtonPermission{Type: 3, RoleIDs: []string{"r1"}},
			},
		},
	}
	raw, err := jsonx.Marshal(msg)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	for _, want := range []string{
		`"card"`, `"image_url"`, `"suggest_prompts"`, `"wakeup":true`,
		`"force_verify_image_resource":true`, `"visited_label":"已签到"`, `"group_id":"grp"`,
		`"enter":true`, `"reply":true`, `"anchor":1`, `"modal"`, `"confirm_text":"确定"`,
		`"permission"`, `"user_ids"`, `"role_ids"`,
	} {
		if !strings.Contains(string(raw), want) {
			t.Fatalf("payload = %s, want %s", raw, want)
		}
	}
	var out Message
	if err := jsonx.Unmarshal(raw, &out); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if out.Card == nil || out.Card.Title != "标题" || out.Card.ImageURL != "https://example.com/a.png" ||
		len(out.SuggestPrompts) != 2 || out.SuggestPrompts[1] != "换一种说法" ||
		!out.Wakeup || !out.ForceVerifyImageResource || len(out.Buttons) != 2 ||
		out.Buttons[0].VisitedLabel != "已签到" || out.Buttons[0].GroupID != "grp" ||
		!out.Buttons[0].Enter || !out.Buttons[0].Reply || out.Buttons[0].Anchor != 1 ||
		out.Buttons[0].Modal == nil || out.Buttons[0].Modal.Content != "确认签到？" ||
		out.Buttons[0].Modal.ConfirmText != "确定" || out.Buttons[0].Modal.CancelText != "取消" ||
		out.Buttons[0].Permission == nil || out.Buttons[0].Permission.Type != 0 ||
		len(out.Buttons[0].Permission.UserIDs) != 2 ||
		out.Buttons[1].Permission == nil || len(out.Buttons[1].Permission.RoleIDs) != 1 {
		t.Fatalf("round trip = %+v", out)
	}

	empty, err := jsonx.Marshal(Message{})
	if err != nil {
		t.Fatalf("Marshal empty: %v", err)
	}
	for _, unwanted := range []string{
		`"card"`, `"suggest_prompts"`, `"wakeup"`, `"force_verify_image_resource"`,
		`"visited_label"`, `"group_id"`, `"enter"`, `"reply"`, `"anchor"`, `"modal"`, `"permission"`,
	} {
		if strings.Contains(string(empty), unwanted) {
			t.Fatalf("empty message should omit %s: %s", unwanted, empty)
		}
	}
	emptyButton, err := jsonx.Marshal(Button{})
	if err != nil {
		t.Fatalf("Marshal empty button: %v", err)
	}
	for _, unwanted := range []string{`"visited_label"`, `"group_id"`, `"enter"`, `"reply"`, `"anchor"`, `"modal"`, `"permission"`} {
		if strings.Contains(string(emptyButton), unwanted) {
			t.Fatalf("empty button should omit %s: %s", unwanted, emptyButton)
		}
	}
}
