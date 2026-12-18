// Package opsstatus 是 #426 的示例运维插件：展示命名空间 Prometheus 指标、
// 结构化健康状态、doctor 检查与受 RBAC 保护的 admin 路由。
//
// 该插件注册在 node scope：指标暴露为
// remilia_v2_plugin_opsstatus_pending_jobs，admin 路由挂载在
// /api/v1/plugins/opsstatus/status（viewer）与 /pending（operator）。
package opsstatus

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"sync/atomic"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

const (
	pluginName  = "opsstatus"
	pluginVer   = "1.0.0"
	defaultMax  = 100
	statusPath  = "status"
	pendingPath = "pending"
)

// Plugin 是示例插件的运行时实例；方法并发安全。
type Plugin struct {
	pending atomic.Int64
	limit   int64
	health  *plugin.HealthRegistrar
}

// New 返回示例插件 Descriptor。
func New() *plugin.Descriptor {
	return &plugin.Descriptor{
		Manifest: plugin.Manifest{
			APIVersion:  "v2",
			Name:        pluginName,
			Version:     pluginVer,
			Description: "Example operational plugin: metrics, health, doctor check and RBAC admin route",
			Scope:       plugin.ScopeNode,
			Source:      plugin.SourceBuiltin,
			Isolation:   plugin.IsolationInProc,
		},
		ConfigSchema: []plugin.ConfigField{
			{Key: "max_pending", Type: plugin.ConfigTypeInt, Default: defaultMax, Description: "积压阈值，超过后健康降级"},
		},
		Setup: func(pctx *plugin.Context) (any, error) {
			p := &Plugin{health: pctx.Health}
			p.limit = int64(defaultMax)
			if raw, ok := pctx.Config["max_pending"]; ok {
				if n, ok := raw.(int); ok && n > 0 {
					p.limit = int64(n)
				}
			}
			if err := pctx.Metrics.Add(plugin.MetricFamily{
				Name:   "pending_jobs",
				Help:   "Current pending jobs reported by the example operational plugin",
				Type:   plugin.MetricGauge,
				Labels: []string{"queue"},
				Collect: func(context.Context) ([]plugin.MetricSample, error) {
					return []plugin.MetricSample{{
						Labels: map[string]string{"queue": "default"},
						Value:  float64(p.pending.Load()),
					}}, nil
				},
			}); err != nil {
				return nil, fmt.Errorf("opsstatus: register metric: %w", err)
			}
			if err := pctx.DoctorChecks.Add(plugin.DoctorCheck{
				Name:    "backlog",
				Timeout: plugin.DefaultPluginDoctorCheckTimeout,
				Check:   p.doctorCheck,
			}); err != nil {
				return nil, fmt.Errorf("opsstatus: register doctor check: %w", err)
			}
			if err := pctx.AdminRoutes.Add(plugin.AdminRoute{
				Method:       http.MethodGet,
				Path:         statusPath,
				RequiredRole: plugin.AdminRoleViewer,
				Handler:      p.handleStatus,
			}); err != nil {
				return nil, fmt.Errorf("opsstatus: register status route: %w", err)
			}
			if err := pctx.AdminRoutes.Add(plugin.AdminRoute{
				Method:       http.MethodPost,
				Path:         pendingPath,
				RequiredRole: plugin.AdminRoleOperator,
				Handler:      p.handleSetPending,
			}); err != nil {
				return nil, fmt.Errorf("opsstatus: register pending route: %w", err)
			}
			if err := p.updateHealth(p.pending.Load()); err != nil {
				return nil, err
			}
			return p, nil
		},
	}
}

// Pending 返回当前积压值。
func (p *Plugin) Pending() int64 {
	if p == nil {
		return 0
	}
	return p.pending.Load()
}

// SetPending 更新积压值并同步健康状态；负值返回错误。
func (p *Plugin) SetPending(value int64) error {
	if p == nil {
		return fmt.Errorf("opsstatus: nil plugin")
	}
	if value < 0 {
		return fmt.Errorf("opsstatus: pending must be non-negative")
	}
	p.pending.Store(value)
	return p.updateHealth(value)
}

func (p *Plugin) updateHealth(value int64) error {
	if p.health == nil {
		return nil
	}
	limit := p.limit
	if limit <= 0 {
		limit = defaultMax
	}
	switch {
	case value > limit*2:
		return p.health.Set(plugin.HealthUnhealthy, fmt.Sprintf("pending %d exceeds hard limit %d", value, limit*2))
	case value > limit:
		return p.health.Set(plugin.HealthDegraded, fmt.Sprintf("pending %d exceeds soft limit %d", value, limit))
	default:
		return p.health.Set(plugin.HealthHealthy, "backlog within limit")
	}
}

func (p *Plugin) doctorCheck(_ context.Context) plugin.DoctorResult {
	pending := p.pending.Load()
	limit := p.limit
	if limit <= 0 {
		limit = defaultMax
	}
	if pending > limit {
		return plugin.DoctorResult{
			Status:  plugin.DoctorFail,
			Message: fmt.Sprintf("pending jobs %d exceed limit %d", pending, limit),
			Hint:    "drain the queue or raise plugins.opsstatus.max_pending",
			Details: map[string]any{"pending": pending, "limit": limit},
		}
	}
	return plugin.DoctorResult{
		Status:  plugin.DoctorPass,
		Message: fmt.Sprintf("pending jobs %d within limit %d", pending, limit),
		Details: map[string]any{"pending": pending, "limit": limit},
	}
}

type statusResponse struct {
	Plugin  string `json:"plugin"`
	Pending int64  `json:"pending"`
	Limit   int64  `json:"limit"`
}

func (p *Plugin) handleStatus(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	limit := p.limit
	if limit <= 0 {
		limit = defaultMax
	}
	raw, err := jsonx.Marshal(statusResponse{Plugin: pluginName, Pending: p.pending.Load(), Limit: limit})
	if err != nil {
		http.Error(w, "encode status", http.StatusInternalServerError)
		return
	}
	_, _ = w.Write(raw)
}

func (p *Plugin) handleSetPending(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, plugin.MaxPluginAdminRequestBodyBytes+1))
	if err != nil {
		writeExampleError(w, http.StatusBadRequest, "invalid", "read request body: "+err.Error())
		return
	}
	if len(body) > plugin.MaxPluginAdminRequestBodyBytes {
		writeExampleError(w, http.StatusRequestEntityTooLarge, "request_too_large", "request body too large")
		return
	}
	var req struct {
		Pending int64 `json:"pending"`
	}
	if len(body) > 0 {
		if err := jsonx.Unmarshal(body, &req); err != nil {
			writeExampleError(w, http.StatusBadRequest, "invalid", "invalid JSON body")
			return
		}
	}
	if err := p.SetPending(req.Pending); err != nil {
		writeExampleError(w, http.StatusBadRequest, "invalid", err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	raw, err := jsonx.Marshal(statusResponse{Plugin: pluginName, Pending: p.Pending(), Limit: p.limit})
	if err != nil {
		http.Error(w, "encode status", http.StatusInternalServerError)
		return
	}
	_, _ = w.Write(raw)
}

func writeExampleError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	raw, _ := jsonx.Marshal(map[string]any{"error": message, "code": code})
	_, _ = w.Write(raw)
}
