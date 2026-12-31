package doctor

import (
	"errors"
	"net/http"
	"strings"

	"github.com/KomeiDiSanXian/remilia/v2/internal/httpguard"
)

// #921：doctor --online 凭据探测的重定向策略。拒绝跨源、HTTPS 降级、
// userinfo/非法目标与过多跳数；拒绝前清空请求头与请求体，避免凭据跨源或
// 明文转发。错误文本只含固定原因，不包含目标 URL/Location。
var errDoctorRedirect = errors.New("doctor: credential probe redirect rejected")

type doctorRedirectError struct {
	reason string
}

func (e *doctorRedirectError) Error() string {
	if e == nil || e.reason == "" {
		return errDoctorRedirect.Error()
	}
	return errDoctorRedirect.Error() + ": " + e.reason
}

func (e *doctorRedirectError) Unwrap() error { return errDoctorRedirect }

// withDoctorRedirectGuard 返回客户端浅拷贝，在保留调用方 Transport/Timeout/Jar
// 与既有 CheckRedirect 的同时叠加重定向策略。调用方注入的客户端不会被修改。
func withDoctorRedirectGuard(hc *http.Client) *http.Client {
	if hc == nil {
		hc = &http.Client{}
	}
	clone := *hc
	prev := hc.CheckRedirect
	clone.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if err := checkDoctorRedirect(req, via); err != nil {
			return err
		}
		if prev != nil {
			if err := prev(req, via); err != nil {
				clearDoctorRedirectRequest(req)
				return err
			}
		}
		return nil
	}
	return &clone
}

// checkDoctorRedirect 校验每一跳重定向：只允许 http/https 且始终与初始请求同源
// （scheme、host、有效端口一致）；HTTPS→HTTP 降级、跨源、userinfo、非法目标与
// 超过 MaxRedirects 均拒绝。
func checkDoctorRedirect(req *http.Request, via []*http.Request) error {
	reject := func(reason string) error {
		clearDoctorRedirectRequest(req)
		return &doctorRedirectError{reason: reason}
	}
	if req == nil || req.URL == nil {
		return reject("invalid redirect target")
	}
	if len(via) >= httpguard.MaxRedirects {
		return reject("too many redirects")
	}
	u := req.URL
	if u.Host == "" || u.Hostname() == "" || u.User != nil || u.Opaque != "" {
		return reject("invalid redirect target")
	}
	switch strings.ToLower(strings.TrimSpace(u.Scheme)) {
	case "http", "https":
	default:
		return reject("unsupported redirect scheme")
	}
	for _, previous := range via {
		if previous == nil || previous.URL == nil {
			return reject("invalid redirect chain")
		}
		if httpguard.IsHTTPSDowngrade(previous.URL, u) {
			return reject("https downgrade refused")
		}
		if !httpguard.SameOrigin(previous.URL, u) {
			return reject("cross-origin redirect refused")
		}
	}
	return nil
}

func clearDoctorRedirectRequest(req *http.Request) {
	if req == nil {
		return
	}
	httpguard.ClearRequestHeaders(req)
	req.Body = nil
	req.GetBody = nil
}
