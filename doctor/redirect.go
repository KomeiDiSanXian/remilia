package doctor

import (
	"errors"
	"net/http"
	"strings"

	"github.com/KomeiDiSanXian/remilia/v2/internal/httpguard"
)

// #921：doctor --online 凭据探测的重定向策略。拒绝跨源、HTTPS 降级、
// userinfo/非法目标与过多跳数；拒绝前清空请求头与请求体，避免凭据跨源或
// 明文转发。guard 拒绝、调用方 CheckRedirect 拒绝与 Location 解析失败均归一化为
// 类型化重定向错误，错误文本只含固定原因，不包含目标 URL/Location。
var errDoctorRedirect = errors.New("doctor: credential probe redirect rejected")

type doctorRedirectError struct {
	reason string
	cause  error
}

func (e *doctorRedirectError) Error() string {
	if e == nil || e.reason == "" {
		return errDoctorRedirect.Error()
	}
	return errDoctorRedirect.Error() + ": " + e.reason
}

// Unwrap 保留哨兵错误与调用方错误链，便于 errors.Is/As 匹配，但 Error 文本
// 永不包含 cause 的原始消息（其中可能带有 Location/path/query）。
func (e *doctorRedirectError) Unwrap() []error {
	if e == nil || e.cause == nil {
		return []error{errDoctorRedirect}
	}
	return []error{errDoctorRedirect, e.cause}
}

// doctorRedirectTransport 在 net/http 解析 Location 之前校验重定向响应的
// Location 头部；畸形 Location 直接归一化为固定重定向错误，避免标准库把原始
// Location 写入 *url.Error。
type doctorRedirectTransport struct {
	base http.RoundTripper
}

func (t *doctorRedirectTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(req)
	if err != nil || resp == nil {
		return resp, err
	}
	if !isDoctorRedirectStatus(resp.StatusCode) {
		return resp, nil
	}
	loc := resp.Header.Get("Location")
	if loc == "" {
		return resp, nil
	}
	if req == nil || req.URL == nil {
		if resp.Body != nil {
			_ = resp.Body.Close()
		}
		return nil, &doctorRedirectError{reason: "invalid redirect target"}
	}
	if _, parseErr := req.URL.Parse(loc); parseErr != nil {
		if resp.Body != nil {
			_ = resp.Body.Close()
		}
		return nil, &doctorRedirectError{reason: "invalid redirect location"}
	}
	return resp, nil
}

func isDoctorRedirectStatus(code int) bool {
	switch code {
	case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther,
		http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
		return true
	default:
		return false
	}
}

// withDoctorRedirectGuard 返回客户端浅拷贝，在保留调用方 Transport/Timeout/Jar
// 与既有 CheckRedirect 的同时叠加重定向策略。调用方注入的客户端不会被修改。
func withDoctorRedirectGuard(hc *http.Client) *http.Client {
	if hc == nil {
		hc = &http.Client{}
	}
	clone := *hc
	base := hc.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	clone.Transport = &doctorRedirectTransport{base: base}
	prev := hc.CheckRedirect
	clone.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if err := checkDoctorRedirect(req, via); err != nil {
			return err
		}
		if prev != nil {
			if err := prev(req, via); err != nil {
				clearDoctorRedirectRequest(req)
				if err == http.ErrUseLastResponse {
					return http.ErrUseLastResponse
				}
				return &doctorRedirectError{reason: "caller redirect policy refused", cause: err}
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
