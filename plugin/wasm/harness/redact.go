package harness

import (
	"net/url"
	"sort"
	"strings"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

// harnessSecretPatterns 收集 harness 会话配置中声明的 secret（HTTP policy
// secrets + ConfigSchema secret + 键名启发式敏感值），并补充 JSON 转义形态，
// 保证 RunResult/CLI JSON 不泄露真实值（#915）。
func harnessSecretPatterns(httpSecrets map[string]string, schema []plugin.ConfigField, cfg map[string]any) []string {
	raw := make([]string, 0, len(httpSecrets)+4)
	for _, value := range httpSecrets {
		if value != "" {
			raw = append(raw, value)
		}
	}
	raw = append(raw, plugin.ConfigSecretsWithSchema(cfg, schema)...)
	seen := make(map[string]struct{}, len(raw)*4)
	add := func(value string) {
		if value != "" {
			seen[value] = struct{}{}
		}
	}
	for _, secret := range raw {
		add(secret)
		if escaped := url.PathEscape(secret); escaped != secret {
			add(escaped)
		}
		if escaped := url.QueryEscape(secret); escaped != secret {
			add(escaped)
		}
		current := secret
		for range 3 {
			encoded, err := jsonx.Marshal(current)
			if err != nil || len(encoded) < 2 || encoded[0] != '"' || encoded[len(encoded)-1] != '"' {
				break
			}
			escaped := string(encoded[1 : len(encoded)-1])
			if escaped == current {
				break
			}
			add(escaped)
			current = escaped
		}
	}
	return sortedHarnessPatterns(seen)
}

// mergeHarnessSecretPatterns 合并多轮 reload 产生的脱敏模式（含旧配置与新配置
// secret 及其 JSON 转义形态），使保留状态/历史观察中的旧 secret 仍被脱敏。
func mergeHarnessSecretPatterns(groups ...[]string) []string {
	seen := make(map[string]struct{})
	for _, group := range groups {
		for _, pattern := range group {
			if pattern != "" {
				seen[pattern] = struct{}{}
			}
		}
	}
	return sortedHarnessPatterns(seen)
}

func sortedHarnessPatterns(seen map[string]struct{}) []string {
	out := make([]string, 0, len(seen))
	for pattern := range seen {
		out = append(out, pattern)
	}
	sort.Slice(out, func(i, j int) bool {
		if len(out[i]) != len(out[j]) {
			return len(out[i]) > len(out[j])
		}
		return out[i] < out[j]
	})
	return out
}

func redactHarnessText(text string, patterns []string) string {
	if text == "" || len(patterns) == 0 {
		return text
	}
	for _, pattern := range patterns {
		if pattern == "" {
			continue
		}
		text = strings.ReplaceAll(text, pattern, "[REDACTED]")
	}
	return text
}

func redactHarnessStateEntries(entries []StateEntry, patterns []string) []StateEntry {
	if len(patterns) == 0 {
		return entries
	}
	for i := range entries {
		entries[i].Namespace = redactHarnessText(entries[i].Namespace, patterns)
		entries[i].Key = redactHarnessText(entries[i].Key, patterns)
		entries[i].Value = redactHarnessText(entries[i].Value, patterns)
	}
	return entries
}

func redactHarnessStrings(values []string, patterns []string) []string {
	if len(values) == 0 {
		return values
	}
	out := make([]string, len(values))
	for i, value := range values {
		out[i] = redactHarnessText(value, patterns)
	}
	return out
}

func redactHarnessRawJSON(raw event.RawMessage, patterns []string) event.RawMessage {
	if len(raw) == 0 || len(patterns) == 0 {
		return append(event.RawMessage(nil), raw...)
	}
	var value any
	if err := jsonx.Unmarshal(raw, &value); err == nil {
		redacted := redactHarnessValue(value, patterns)
		if out, marshalErr := jsonx.Marshal(redacted); marshalErr == nil {
			return event.RawMessage(out)
		}
	}
	return event.RawMessage(redactHarnessText(string(raw), patterns))
}

func redactHarnessValue(value any, patterns []string) any {
	switch typed := value.(type) {
	case string:
		return redactHarnessText(typed, patterns)
	case event.RawMessage:
		return redactHarnessRawJSON(typed, patterns)
	case []byte:
		return []byte(redactHarnessText(string(typed), patterns))
	case map[string]any:
		out := make(map[string]any, len(typed))
		for key, item := range typed {
			out[redactHarnessText(key, patterns)] = redactHarnessValue(item, patterns)
		}
		return out
	case map[string]string:
		out := make(map[string]string, len(typed))
		for key, item := range typed {
			out[redactHarnessText(key, patterns)] = redactHarnessText(item, patterns)
		}
		return out
	case []any:
		out := make([]any, len(typed))
		for i, item := range typed {
			out[i] = redactHarnessValue(item, patterns)
		}
		return out
	case []string:
		return redactHarnessStrings(typed, patterns)
	default:
		return value
	}
}

func redactHarnessChat(chat event.Chat, patterns []string) event.Chat {
	chat.ID = redactHarnessText(chat.ID, patterns)
	chat.ParentID = redactHarnessText(chat.ParentID, patterns)
	chat.Name = redactHarnessText(chat.Name, patterns)
	chat.UnionID = redactHarnessText(chat.UnionID, patterns)
	return chat
}

func redactHarnessSegment(seg event.Segment, patterns []string) event.Segment {
	seg.Type = event.SegmentType(redactHarnessText(string(seg.Type), patterns))
	seg.Text = redactHarnessText(seg.Text, patterns)
	seg.URL = redactHarnessText(seg.URL, patterns)
	seg.Name = redactHarnessText(seg.Name, patterns)
	seg.ReplyToID = redactHarnessText(seg.ReplyToID, patterns)
	seg.UserID = redactHarnessText(seg.UserID, patterns)
	seg.FaceID = redactHarnessText(seg.FaceID, patterns)
	seg.MediaID = redactHarnessText(seg.MediaID, patterns)
	seg.MediaHash = redactHarnessText(seg.MediaHash, patterns)
	seg.MIME = redactHarnessText(seg.MIME, patterns)
	if seg.Extra != nil {
		extra := make(map[string]event.RawMessage, len(seg.Extra))
		for key, raw := range seg.Extra {
			extra[redactHarnessText(key, patterns)] = redactHarnessRawJSON(raw, patterns)
		}
		seg.Extra = extra
	}
	return seg
}

func redactHarnessSegments(segments []event.Segment, patterns []string) []event.Segment {
	if len(segments) == 0 {
		return segments
	}
	out := make([]event.Segment, len(segments))
	for i, seg := range segments {
		out[i] = redactHarnessSegment(seg, patterns)
	}
	return out
}

func redactHarnessButton(button effect.Button, patterns []string) effect.Button {
	if button.Modal != nil {
		modal := *button.Modal
		modal.Content = redactHarnessText(modal.Content, patterns)
		modal.ConfirmText = redactHarnessText(modal.ConfirmText, patterns)
		modal.CancelText = redactHarnessText(modal.CancelText, patterns)
		button.Modal = &modal
	}
	if button.Permission != nil {
		permission := *button.Permission
		permission.UserIDs = redactHarnessStrings(permission.UserIDs, patterns)
		permission.RoleIDs = redactHarnessStrings(permission.RoleIDs, patterns)
		button.Permission = &permission
	}
	button.ID = redactHarnessText(button.ID, patterns)
	button.Label = redactHarnessText(button.Label, patterns)
	button.URL = redactHarnessText(button.URL, patterns)
	button.Command = redactHarnessText(button.Command, patterns)
	button.Style = effect.ButtonStyle(redactHarnessText(string(button.Style), patterns))
	button.Emoji = redactHarnessText(button.Emoji, patterns)
	button.VisitedLabel = redactHarnessText(button.VisitedLabel, patterns)
	button.GroupID = redactHarnessText(button.GroupID, patterns)
	return button
}

func redactHarnessEmbed(embed effect.Embed, patterns []string) effect.Embed {
	embed.Title = redactHarnessText(embed.Title, patterns)
	embed.Description = redactHarnessText(embed.Description, patterns)
	embed.URL = redactHarnessText(embed.URL, patterns)
	embed.ImageURL = redactHarnessText(embed.ImageURL, patterns)
	embed.ThumbnailURL = redactHarnessText(embed.ThumbnailURL, patterns)
	embed.FooterText = redactHarnessText(embed.FooterText, patterns)
	if len(embed.Fields) > 0 {
		fields := make([]effect.EmbedField, len(embed.Fields))
		for i, field := range embed.Fields {
			field.Name = redactHarnessText(field.Name, patterns)
			field.Value = redactHarnessText(field.Value, patterns)
			fields[i] = field
		}
		embed.Fields = fields
	}
	return embed
}

func redactHarnessForwardNode(node effect.ForwardNode, patterns []string) effect.ForwardNode {
	node.ChatID = redactHarnessText(node.ChatID, patterns)
	node.UserID = redactHarnessText(node.UserID, patterns)
	node.Name = redactHarnessText(node.Name, patterns)
	node.Segments = redactHarnessSegments(node.Segments, patterns)
	return node
}

func redactHarnessLinkCard(card *effect.LinkCard, patterns []string) *effect.LinkCard {
	if card == nil {
		return nil
	}
	copied := *card
	copied.Title = redactHarnessText(copied.Title, patterns)
	copied.Description = redactHarnessText(copied.Description, patterns)
	copied.URL = redactHarnessText(copied.URL, patterns)
	copied.ImageURL = redactHarnessText(copied.ImageURL, patterns)
	return &copied
}

func redactHarnessMarkdownTemplate(template *effect.MarkdownTemplate, patterns []string) *effect.MarkdownTemplate {
	if template == nil {
		return nil
	}
	copied := *template
	copied.ID = redactHarnessText(copied.ID, patterns)
	if len(copied.Params) > 0 {
		params := make([]effect.MarkdownParam, len(copied.Params))
		for i, param := range copied.Params {
			param.Key = redactHarnessText(param.Key, patterns)
			param.Values = redactHarnessStrings(param.Values, patterns)
			params[i] = param
		}
		copied.Params = params
	}
	return &copied
}

func redactHarnessARKFields(fields []effect.ARKField, patterns []string) []effect.ARKField {
	if len(fields) == 0 {
		return fields
	}
	out := make([]effect.ARKField, len(fields))
	for i, field := range fields {
		field.Key = redactHarnessText(field.Key, patterns)
		field.Value = redactHarnessText(field.Value, patterns)
		if len(field.Objects) > 0 {
			objects := make([]effect.ARKObject, len(field.Objects))
			for j, object := range field.Objects {
				object.Fields = redactHarnessARKFields(object.Fields, patterns)
				objects[j] = object
			}
			field.Objects = objects
		}
		out[i] = field
	}
	return out
}

func redactHarnessARK(card *effect.ARKCard, patterns []string) *effect.ARKCard {
	if card == nil {
		return nil
	}
	copied := *card
	copied.Fields = redactHarnessARKFields(copied.Fields, patterns)
	return &copied
}

func redactHarnessStream(stream *effect.StreamSpec, patterns []string) *effect.StreamSpec {
	if stream == nil {
		return nil
	}
	copied := *stream
	copied.ID = redactHarnessText(copied.ID, patterns)
	return &copied
}

func redactHarnessMessage(message *effect.Message, patterns []string) {
	message.MarkdownTemplate = redactHarnessMarkdownTemplate(message.MarkdownTemplate, patterns)
	message.ARK = redactHarnessARK(message.ARK, patterns)
	message.Stream = redactHarnessStream(message.Stream, patterns)
	message.Card = redactHarnessLinkCard(message.Card, patterns)
	message.Markdown = redactHarnessText(message.Markdown, patterns)
	message.MessageID = redactHarnessText(message.MessageID, patterns)
	message.MediaHash = redactHarnessText(message.MediaHash, patterns)
	message.Segments = redactHarnessSegments(message.Segments, patterns)
	if len(message.Forward) > 0 {
		forward := make([]effect.ForwardNode, len(message.Forward))
		for i, node := range message.Forward {
			forward[i] = redactHarnessForwardNode(node, patterns)
		}
		message.Forward = forward
	}
	if len(message.Buttons) > 0 {
		buttons := make([]effect.Button, len(message.Buttons))
		for i, button := range message.Buttons {
			buttons[i] = redactHarnessButton(button, patterns)
		}
		message.Buttons = buttons
	}
	if len(message.Embeds) > 0 {
		embeds := make([]effect.Embed, len(message.Embeds))
		for i, embed := range message.Embeds {
			embeds[i] = redactHarnessEmbed(embed, patterns)
		}
		message.Embeds = embeds
	}
	message.SuggestPrompts = redactHarnessStrings(message.SuggestPrompts, patterns)
}

func redactHarnessEffect(eff *effect.Effect, patterns []string) {
	if eff == nil || len(patterns) == 0 {
		return
	}
	eff.ID = redactHarnessText(eff.ID, patterns)
	eff.DedupKey = redactHarnessText(eff.DedupKey, patterns)
	eff.GroupID = redactHarnessText(eff.GroupID, patterns)
	eff.ShardKey = redactHarnessText(eff.ShardKey, patterns)
	eff.ReplyTo = redactHarnessText(eff.ReplyTo, patterns)
	eff.Target = redactHarnessText(eff.Target, patterns)
	eff.Action = effect.Action(redactHarnessText(string(eff.Action), patterns))
	eff.Chat = redactHarnessChat(eff.Chat, patterns)
	redactHarnessMessage(&eff.Message, patterns)
}
