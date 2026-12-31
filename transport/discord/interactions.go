package discord

// interactions.go 实现 Discord HTTP Interactions 入站模式。
//
// Discord 用应用公钥对 timestamp+body 做 Ed25519 签名。校验通过后：
//   - type=1 PING 立即回 PONG；
//   - 命令/组件/Modal 先回 type=5（deferred），再把事件交给 runtime。
//
// 出站仍通过 Discord REST API 发送普通频道消息，因此不需要 interaction token。

import (
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/bwmarrin/discordgo"

	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/inboundhttp"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/internal/webhooktime"
)

const maxInteractionBody = 4 << 20

func (a *Adapter) handleInteraction(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	ts := r.Header.Get("X-Signature-Timestamp")
	if ts == "" {
		http.Error(w, "missing timestamp", http.StatusUnauthorized)
		return
	}
	// #682：在任何解析/入队/durable append 之前拒绝缺失、畸形或超出重放窗口的
	// 时间戳（包括 type=1 PING），避免捕获的已签名请求被无限重放。
	if err := webhooktime.Check(ts, a.timeNow(), a.cfg.ReplayWindow); err != nil {
		http.Error(w, "stale timestamp", http.StatusUnauthorized)
		return
	}
	sig, err := hex.DecodeString(r.Header.Get("X-Signature-Ed25519"))
	if err != nil || len(sig) != ed25519.SignatureSize {
		http.Error(w, "bad signature", http.StatusUnauthorized)
		return
	}
	body, err := inboundhttp.ReadBody(w, r, maxInteractionBody, a.cfg.ReadTimeout)
	if err != nil {
		switch {
		case errors.Is(err, inboundhttp.ErrBodyTooLarge):
			http.Error(w, "body too large", http.StatusRequestEntityTooLarge)
		case errors.Is(err, inboundhttp.ErrBodyTimeout):
			http.Error(w, "request timeout", http.StatusRequestTimeout)
		default:
			http.Error(w, "bad body", http.StatusBadRequest)
		}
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
	// 与 gateway 共用同一交付路径（#277），receipt/native key 保持一致。
	d, err := a.interactionDelivery(&inter)
	if err != nil {
		http.Error(w, "bad interaction", http.StatusBadRequest)
		return
	}
	// #349：先在 spool durable append，再入队并回 deferred ACK；append 失败返回
	// 可重试的 503，让 Discord 重投。
	if a.cfg.Spool != nil {
		if _, err := a.cfg.Spool.Append(r.Context(), d); err != nil {
			http.Error(w, "spool unavailable", http.StatusServiceUnavailable)
			return
		}
	}
	// #376：必须先成功进入事件队列再回 deferred ACK，队列满或适配器关闭时返回
	// 可重试的 503，让 Discord 重投，不能 ACK 后静默丢弃。
	if err := a.enqueue(d); err != nil {
		http.Error(w, "busy", http.StatusServiceUnavailable)
		return
	}
	// 命令/组件/Modal 在事件已入队后 deferred，避免 3 秒超时。
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"type":5}`))
}

// AckInteraction 实现 transport.InteractionAcker（#235）。
//
// Discord 要求 3 秒内 ACK；适配器已经在入站路径同步发送 deferred 响应
// （webhook 直接写 type=5，gateway 调用 InteractionRespond）。再次 ACK 会被
// 平台拒绝，因此这里只返回 nil，让 runtime 的“ACK 先于业务处理”阶段保持
// 幂等。业务 handler 在 chat worker 里异步执行，不会拖过截止时间。
func (a *Adapter) AckInteraction(context.Context, event.Event) error { return nil }

func interactionText(data discordgo.InteractionData) string {
	switch d := data.(type) {
	case discordgo.ApplicationCommandInteractionData:
		var text strings.Builder
		text.WriteString("/" + d.Name)
		for _, opt := range d.Options {
			text.WriteString(" " + opt.Name + "=" + jsonValue(opt.Value))
		}
		return text.String()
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
