package telegram

// webhook.go 实现 Telegram webhook 入站。
//
// Telegram 对非 2xx 响应会重投。配置了 Spool 时先在返回 2xx 前 durable Append，
// append 失败或事件通道满都返回 503，让平台稍后重试（#349）。

import (
	"crypto/subtle"
	"errors"
	"net/http"
	"strconv"

	"github.com/KomeiDiSanXian/remilia/v2/internal/inboundhttp"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

const maxWebhookBody = 4 << 20

func (a *Adapter) handleWebhook(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if a.cfg.WebhookSecret != "" {
		got := r.Header.Get("X-Telegram-Bot-Api-Secret-Token")
		if subtle.ConstantTimeCompare([]byte(got), []byte(a.cfg.WebhookSecret)) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
	}
	body, err := inboundhttp.ReadBody(w, r, maxWebhookBody, a.cfg.ReadTimeout)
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
	var u update
	if err := jsonx.Unmarshal(body, &u); err != nil {
		http.Error(w, "bad update", http.StatusBadRequest)
		return
	}
	if u.UpdateID == 0 {
		http.Error(w, "missing update_id", http.StatusBadRequest)
		return
	}
	receipt := transport.Receipt("tg:" + strconv.FormatInt(u.UpdateID, 10))
	d := transport.Delivery{Receipt: receipt, Raw: transport.RawEvent{Payload: body}}
	// #349：先持久化再回 200，失败返回 503 让 Telegram 重投。
	if a.cfg.Spool != nil {
		if _, err := a.cfg.Spool.Append(r.Context(), d); err != nil {
			http.Error(w, "spool unavailable", http.StatusServiceUnavailable)
			return
		}
	}
	select {
	case a.events <- d:
		w.WriteHeader(http.StatusOK)
	default:
		http.Error(w, "busy", http.StatusServiceUnavailable)
	}
}
