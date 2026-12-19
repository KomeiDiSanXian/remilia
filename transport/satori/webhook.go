package satori

// webhook.go 实现 Satori SDK 主动 POST 事件模式。
//
// 请求头 Satori-Opcode=0 表示事件，body 是单个 Event JSON；Token 非空时按
// Authorization: Bearer <token> 鉴权。成功必须返回 2xx，否则 SDK 会重投。

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

const maxWebhookBody = 4 << 20

func (a *Adapter) handleWebhook(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if a.cfg.Token != "" {
		auth := r.Header.Get("Authorization")
		const prefix = "Bearer "
		if len(auth) < len(prefix) || !strings.EqualFold(auth[:len(prefix)], prefix) ||
			subtle.ConstantTimeCompare([]byte(auth[len(prefix):]), []byte(a.cfg.Token)) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
	}
	opcode, err := strconv.Atoi(r.Header.Get("Satori-Opcode"))
	if err != nil {
		http.Error(w, "bad opcode", http.StatusBadRequest)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxWebhookBody+1))
	if err != nil || len(body) > maxWebhookBody {
		http.Error(w, "bad body", http.StatusBadRequest)
		return
	}
	if opcode == 1 { // META：当前只确认收到
		w.WriteHeader(http.StatusOK)
		return
	}
	if opcode != 0 {
		http.Error(w, "unsupported opcode", http.StatusBadRequest)
		return
	}
	var ev satoriEvent
	if err := jsonx.Unmarshal(body, &ev); err != nil {
		http.Error(w, "bad event", http.StatusBadRequest)
		return
	}
	receipt := ""
	if ev.SN > 0 {
		receipt = "satori:" + strconv.FormatInt(ev.SN, 10)
	} else {
		sum := sha256.Sum256(body)
		receipt = "satori:hash:" + hex.EncodeToString(sum[:])
	}
	d := transport.Delivery{Receipt: transport.Receipt(receipt), Raw: transport.RawEvent{Payload: body}}
	if ev.SN > 0 {
		cursor := transport.Cursor(receipt)
		d.Cursor = &cursor
	}
	// #537：配置了 spool 时必须先完成 durable append 再回 200；append 失败
	// 返回可重试的 503 且不把未持久化事件放入内存队列。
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
