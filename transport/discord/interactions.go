package discord

// interactions.go 实现 Discord HTTP Interactions 入站模式。
//
// Discord 用应用公钥对 timestamp+body 做 Ed25519 签名。校验通过后：
//   - type=1 PING 立即回 PONG；
//   - 命令/组件/Modal 先回 type=5（deferred），再把事件交给 runtime。
//
// 出站仍通过 Discord REST API 发送普通频道消息，因此不需要 interaction token。

import (
	"crypto/ed25519"
	"encoding/hex"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/bwmarrin/discordgo"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

const maxInteractionBody = 4 << 20

func (a *Adapter) handleInteraction(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxInteractionBody+1))
	if err != nil || len(body) > maxInteractionBody {
		http.Error(w, "bad body", http.StatusBadRequest)
		return
	}
	sig, err := hex.DecodeString(r.Header.Get("X-Signature-Ed25519"))
	if err != nil || len(sig) != ed25519.SignatureSize {
		http.Error(w, "bad signature", http.StatusUnauthorized)
		return
	}
	ts := r.Header.Get("X-Signature-Timestamp")
	if ts == "" {
		http.Error(w, "missing timestamp", http.StatusUnauthorized)
		return
	}
	msg := make([]byte, 0, len(ts)+len(body))
	msg = append(msg, ts...)
	msg = append(msg, body...)
	if !ed25519.Verify(a.pubKey, msg, sig) {
		http.Error(w, "bad signature", http.StatusUnauthorized)
		return
	}
	var in struct {
		Type int `json:"type"`
	}
	if err := jsonx.Unmarshal(body, &in); err != nil {
		http.Error(w, "bad interaction", http.StatusBadRequest)
		return
	}
	if in.Type == 1 {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"type":1}`))
		return
	}
	if in.Type != 2 && in.Type != 3 && in.Type != 5 {
		http.Error(w, "unsupported interaction type", http.StatusBadRequest)
		return
	}
	var inter discordgo.Interaction
	if err := jsonx.Unmarshal(body, &inter); err != nil || inter.ID == "" {
		http.Error(w, "bad interaction", http.StatusBadRequest)
		return
	}
	// 命令/组件/Modal 先 deferred，避免 3 秒超时。
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"type":5}`))
	raw, err := jsonx.Marshal(wireEvent{Type: "interaction_create", Interaction: &inter, ChannelID: inter.ChannelID, GuildID: inter.GuildID})
	if err != nil {
		return
	}
	select {
	case a.events <- transport.Delivery{Receipt: transport.Receipt("discord:interaction:" + inter.ID), Raw: transport.RawEvent{Payload: raw}}:
	default:
	}
}

func interactionText(data discordgo.InteractionData) string {
	switch d := data.(type) {
	case discordgo.ApplicationCommandInteractionData:
		text := "/" + d.Name
		for _, opt := range d.Options {
			text += " " + opt.Name + "=" + jsonValue(opt.Value)
		}
		return text
	case discordgo.MessageComponentInteractionData:
		text := d.CustomID
		if len(d.Values) > 0 {
			text += " " + strings.Join(d.Values, ",")
		}
		return text
	case discordgo.ModalSubmitInteractionData:
		return d.CustomID
	default:
		return ""
	}
}

func jsonValue(v any) string {
	if v == nil {
		return ""
	}
	switch typed := v.(type) {
	case string:
		return typed
	case float64:
		return strconv.FormatFloat(typed, 'f', -1, 64)
	case bool:
		return strconv.FormatBool(typed)
	default:
		raw, _ := jsonx.Marshal(v)
		return string(raw)
	}
}
