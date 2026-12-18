package plugin

import (
	"net/http"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/clock"
)

// Now 返回注入时钟的当前时间（默认真实时钟）。
func (c *Context) Now() time.Time {
	if c == nil || c.Clock == nil {
		return time.Now()
	}
	return c.Clock.Now()
}

// NewID 使用注入的 ID 生成器生成带前缀 ID（默认真实生成器）。
func (c *Context) NewID(prefix string) string {
	if c == nil || c.IDGenerator == nil {
		return clock.NewIDGenerator().NewID(prefix)
	}
	return c.IDGenerator.NewID(prefix)
}

// RandIntN 从注入随机源返回 [0,n) 随机数（默认真实随机源）。
func (c *Context) RandIntN(n int) int {
	if c == nil || c.Random == nil {
		return clock.NewRandom().IntN(n)
	}
	return c.Random.IntN(n)
}

// RandFloat64 从注入随机源返回 [0,1) 随机数（默认真实随机源）。
func (c *Context) RandFloat64() float64 {
	if c == nil || c.Random == nil {
		return clock.NewRandom().Float64()
	}
	return c.Random.Float64()
}

// ServiceHTTPClient 是可选的外部 HTTP 客户端提供者服务（#441）。
//
// 值可以是 HTTPClientProvider、func(string) *http.Client 或 *http.Client；
// 宿主（如 remilia-replay 的 cassette 管理器）按 boundary 名称返回客户端，
// 未配置时插件应回退到自己的默认客户端。
const ServiceHTTPClient = "http_client"

// HTTPClientProvider 按边界名称提供 HTTP 客户端。
type HTTPClientProvider interface {
	Client(service string) *http.Client
}

// HTTPClient 返回指定边界注入的 HTTP 客户端；未配置时返回 nil。
func (c *Context) HTTPClient(service string) *http.Client {
	if c == nil || c.Services == nil {
		return nil
	}
	raw, ok := c.Services[ServiceHTTPClient]
	if !ok || raw == nil {
		return nil
	}
	switch provider := raw.(type) {
	case HTTPClientProvider:
		return provider.Client(service)
	case func(string) *http.Client:
		if provider == nil {
			return nil
		}
		return provider(service)
	case *http.Client:
		return provider
	default:
		return nil
	}
}
