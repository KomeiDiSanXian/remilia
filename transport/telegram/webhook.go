package telegram

// webhook.go 实现 Telegram webhook 入站。
//
// Telegram 对非 2xx 响应会重投，因此事件通道满时返回 503，让平台稍后重试；
// 持久化由 runtime/spool 负责，这里只做有界入队。

import (
	"crypto/subtle"
	"io"
	"net/http"
	"strconv"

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
	body, err := io.ReadAll(io.LimitReader(r.Body, maxWebhookBody+1))
	if err != nil || len(body) > maxWebhookBody {
		http.Error(w, "bad body", http.StatusBadRequest)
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
	select {
	case a.events <- transport.Delivery{Receipt: receipt, Raw: transport.RawEvent{Payload: body}}:
		w.WriteHeader(http.StatusOK)
	default:
		http.Error(w, "busy", http.StatusServiceUnavailable)
	}
}
