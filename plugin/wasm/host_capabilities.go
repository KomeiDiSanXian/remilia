package wasm

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/media"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

const (
	maxGuestNamespaceBytes = 128
	maxGuestKeyBytes       = 512
	maxStateValueBytes     = 1 << 20
	maxStateListLimit      = 1000
	defaultStateListLimit  = 100
	maxAuditMetaBytes      = 4096
)

type stateHostRequest struct {
	Op        string  `json:"op"`
	Namespace string  `json:"namespace"`
	Key       string  `json:"key"`
	Value     string  `json:"value"`
	Old       *string `json:"old"`
	New       *string `json:"new"`
	Prefix    string  `json:"prefix"`
	Limit     int     `json:"limit"`
	TTLMillis int64   `json:"ttl_ms"`
}

type stateHostItem struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

func (p *Plugin) handleState(ctx context.Context, raw []byte) (any, *HostError) {
	if p.stateStore == nil {
		return nil, p.hostError(HostErrUnavailable, plugin.CapabilityState, "state store is not configured")
	}
	var req stateHostRequest
	if err := jsonx.Unmarshal(raw, &req); err != nil {
		return nil, p.hostError(HostErrInvalidArgument, plugin.CapabilityState, "decode state request: "+err.Error())
	}
	op := strings.ToLower(strings.TrimSpace(req.Op))
	if err := validateGuestNamespace(req.Namespace); err != nil {
		return nil, p.hostError(HostErrInvalidArgument, plugin.CapabilityState, err.Error())
	}
	if op != "list" {
		if err := validateGuestKey(req.Key); err != nil {
			return nil, p.hostError(HostErrInvalidArgument, plugin.CapabilityState, err.Error())
		}
	}
	ctx = normalizeHostContext(ctx)
	if err := ctx.Err(); err != nil {
		return nil, stateContextError(ctx, err)
	}

	switch op {
	case "get":
		value, err := p.stateStore.Get(ctx, req.Namespace, req.Key)
		if err != nil {
			return nil, stateCallError(p, ctx, err)
		}
		if limit := p.hostResponseLimitBytes(); limit > 0 {
			base, marshalErr := jsonx.Marshal(hostResponse{OK: true, Result: map[string]any{"value": ""}})
			if marshalErr == nil && int64(len(base)-2)+int64(len(value)) > limit {
				return nil, p.hostError(HostErrLimitExceeded, plugin.CapabilityState, fmt.Sprintf("state response exceeds limit %d bytes", limit))
			}
		}
		return map[string]any{"value": string(value)}, nil
	case "put":
		if len(req.Value) > maxStateValueBytes {
			return nil, p.hostError(HostErrLimitExceeded, plugin.CapabilityState, fmt.Sprintf("state value %d bytes exceeds limit %d", len(req.Value), maxStateValueBytes))
		}
		if req.TTLMillis < 0 {
			return nil, p.hostError(HostErrInvalidArgument, plugin.CapabilityState, "ttl_ms must be >= 0")
		}
		var opts []state.Opt
		if req.TTLMillis > 0 {
			opts = append(opts, state.WithTTL(time.Duration(req.TTLMillis)*time.Millisecond))
		}
		if err := p.stateStore.Put(ctx, req.Namespace, req.Key, []byte(req.Value), opts...); err != nil {
			return nil, stateCallError(p, ctx, err)
		}
		return map[string]any{"stored": true}, nil
	case "cas":
		if req.New == nil {
			return nil, p.hostError(HostErrInvalidArgument, plugin.CapabilityState, "cas requires new")
		}
		if len(*req.New) > maxStateValueBytes {
			return nil, p.hostError(HostErrLimitExceeded, plugin.CapabilityState, fmt.Sprintf("state value %d bytes exceeds limit %d", len(*req.New), maxStateValueBytes))
		}
		var old []byte
		if req.Old != nil {
			old = []byte(*req.Old)
		}
		applied, err := p.stateStore.CAS(ctx, req.Namespace, req.Key, old, []byte(*req.New))
		if err != nil {
			return nil, stateCallError(p, ctx, err)
		}
		return map[string]any{"applied": applied}, nil
	case "delete":
		if err := p.stateStore.Delete(ctx, req.Namespace, req.Key); err != nil {
			return nil, stateCallError(p, ctx, err)
		}
		return map[string]any{"deleted": true}, nil
	case "list":
		limit := req.Limit
		if limit == 0 {
			limit = defaultStateListLimit
		}
		if limit < 0 {
			return nil, p.hostError(HostErrInvalidArgument, plugin.CapabilityState, "limit must be >= 0")
		}
		if limit > maxStateListLimit {
			limit = maxStateListLimit
		}
		if len(req.Prefix) > maxGuestKeyBytes {
			return nil, p.hostError(HostErrInvalidArgument, plugin.CapabilityState, "prefix is too long")
		}
		items, err := p.stateStore.List(ctx, req.Namespace, req.Prefix, limit)
		if err != nil {
			return nil, stateCallError(p, ctx, err)
		}
		if len(items) > limit {
			items = items[:limit]
		}
		// 在复制 value/构造响应与 JSON 序列化前累计计算响应字节数，避免
		// limit*maxStateValueBytes 级别（如 1000*1MiB）的宿主内存峰值（#915）。
		limitBytes := p.hostResponseLimitBytes()
		used := int64(0)
		if limitBytes > 0 {
			base, marshalErr := jsonx.Marshal(hostResponse{OK: true, Result: map[string]any{"items": []stateHostItem{}}})
			if marshalErr != nil {
				return nil, p.hostError(HostErrInternal, plugin.CapabilityState, "encode state list response")
			}
			used = int64(len(base))
			if used > limitBytes {
				return nil, p.hostError(HostErrLimitExceeded, plugin.CapabilityState, fmt.Sprintf("state list response exceeds limit %d bytes", limitBytes))
			}
		}
		out := make([]stateHostItem, 0, len(items))
		for _, item := range items {
			key := p.redactString(item.Key)
			// 下界检查先于 string(item.Value) 复制：超限大值不会整批 materialize。
			lowerBound := int64(len(key)) + int64(len(item.Value)) + int64(len(`{"key":"","value":""}`))
			if len(out) > 0 {
				lowerBound++
			}
			if limitBytes > 0 && used+lowerBound > limitBytes {
				return nil, p.hostError(HostErrLimitExceeded, plugin.CapabilityState, fmt.Sprintf("state list response exceeds limit %d bytes", limitBytes))
			}
			candidate := stateHostItem{Key: key, Value: p.redactString(string(item.Value))}
			if limitBytes > 0 {
				encoded, marshalErr := jsonx.Marshal(candidate)
				if marshalErr != nil {
					return nil, p.hostError(HostErrInternal, plugin.CapabilityState, "encode state list item")
				}
				added := int64(len(encoded))
				if len(out) > 0 {
					added++
				}
				if used+added > limitBytes {
					return nil, p.hostError(HostErrLimitExceeded, plugin.CapabilityState, fmt.Sprintf("state list response exceeds limit %d bytes", limitBytes))
				}
				used += added
			}
			out = append(out, candidate)
		}
		return map[string]any{"items": out}, nil
	default:
		return nil, p.hostError(HostErrInvalidArgument, plugin.CapabilityState, fmt.Sprintf("unsupported state op %q", req.Op))
	}
}

func normalizeHostContext(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

// hostResponseLimitBytes 返回宿主能力响应上限；未配置（0）表示不限制，
// 与 writeHostResponse 的既有语义保持一致（New/Options.normalized 会填入默认值）。
func (p *Plugin) hostResponseLimitBytes() int64 {
	if p == nil || p.opts.ResponseSizeMax == 0 {
		return 0
	}
	return int64(p.opts.ResponseSizeMax)
}

func validateGuestNamespace(namespace string) error {
	if namespace == "" {
		return errors.New("namespace is required")
	}
	if len(namespace) > maxGuestNamespaceBytes {
		return fmt.Errorf("namespace exceeds %d bytes", maxGuestNamespaceBytes)
	}
	if !utf8.ValidString(namespace) || containsControl(namespace) {
		return errors.New("namespace contains invalid characters")
	}
	return nil
}

func validateGuestKey(key string) error {
	if key == "" {
		return errors.New("key is required")
	}
	if len(key) > maxGuestKeyBytes {
		return fmt.Errorf("key exceeds %d bytes", maxGuestKeyBytes)
	}
	if !utf8.ValidString(key) || containsControl(key) {
		return errors.New("key contains invalid characters")
	}
	return nil
}

func containsControl(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

func stateContextError(ctx context.Context, err error) *HostError {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return &HostError{Code: HostErrTimeout, Capability: plugin.CapabilityState, Message: "state operation timed out"}
	}
	return &HostError{Code: HostErrCanceled, Capability: plugin.CapabilityState, Message: "state operation canceled"}
}

func stateCallError(p *Plugin, ctx context.Context, err error) *HostError {
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded), ctx.Err() != nil:
		return stateContextError(ctx, err)
	case errors.Is(err, state.ErrNotFound):
		return p.hostError(HostErrNotFound, plugin.CapabilityState, "state key not found")
	default:
		return p.hostError(HostErrState, plugin.CapabilityState, err.Error())
	}
}

type configHostRequest struct {
	Op string `json:"op"`
}

func (p *Plugin) handleConfig(_ context.Context, raw []byte) (any, *HostError) {
	var req configHostRequest
	if len(raw) > 0 {
		if err := jsonx.Unmarshal(raw, &req); err != nil {
			return nil, p.hostError(HostErrInvalidArgument, plugin.CapabilityConfig, "decode config request: "+err.Error())
		}
	}
	if op := strings.ToLower(strings.TrimSpace(req.Op)); op != "" && op != "get" {
		return nil, p.hostError(HostErrInvalidArgument, plugin.CapabilityConfig, fmt.Sprintf("unsupported config op %q", req.Op))
	}
	if p.configErr != nil {
		return nil, p.hostError(HostErrInternal, plugin.CapabilityConfig, "plugin config is not serializable: "+p.configErr.Error())
	}
	if len(p.configJSON) == 0 {
		return map[string]any{}, nil
	}
	var result any
	if err := jsonx.Unmarshal(p.configJSON, &result); err != nil {
		return nil, p.hostError(HostErrInternal, plugin.CapabilityConfig, "decode plugin config: "+err.Error())
	}
	if redacted, changed := p.redactJSONValue(result); changed {
		return redacted, nil
	}
	return result, nil
}

type auditHostRequest struct {
	Action  string         `json:"action"`
	Content string         `json:"content"`
	UserID  string         `json:"user_id"`
	ChatID  string         `json:"chat_id"`
	Meta    map[string]any `json:"meta"`
}

func (p *Plugin) handleAudit(_ context.Context, raw []byte) (any, *HostError) {
	if p.audit == nil {
		return nil, p.hostError(HostErrUnavailable, plugin.CapabilityAudit, "audit sink is not configured")
	}
	var req auditHostRequest
	if err := jsonx.Unmarshal(raw, &req); err != nil {
		return nil, p.hostError(HostErrInvalidArgument, plugin.CapabilityAudit, "decode audit request: "+err.Error())
	}
	action := strings.TrimSpace(req.Action)
	if action == "" {
		return nil, p.hostError(HostErrInvalidArgument, plugin.CapabilityAudit, "audit action is required")
	}
	if len(action) > 128 || containsControl(action) {
		return nil, p.hostError(HostErrInvalidArgument, plugin.CapabilityAudit, "audit action is invalid")
	}
	if len(req.Content) > 1024 {
		return nil, p.hostError(HostErrLimitExceeded, plugin.CapabilityAudit, fmt.Sprintf("audit content %d bytes exceeds limit 1024", len(req.Content)))
	}
	if len(req.UserID) > 128 || len(req.ChatID) > 128 {
		return nil, p.hostError(HostErrInvalidArgument, plugin.CapabilityAudit, "audit user_id/chat_id is too long")
	}
	if len(req.Meta) > 0 {
		metaJSON, err := jsonx.Marshal(req.Meta)
		if err != nil {
			return nil, p.hostError(HostErrInvalidArgument, plugin.CapabilityAudit, "audit meta is not serializable")
		}
		if len(metaJSON) > maxAuditMetaBytes {
			return nil, p.hostError(HostErrLimitExceeded, plugin.CapabilityAudit, fmt.Sprintf("audit meta %d bytes exceeds limit %d", len(metaJSON), maxAuditMetaBytes))
		}
	}
	p.emitAudit(plugin.AuditRecord{
		Action:  action,
		Content: req.Content,
		UserID:  req.UserID,
		ChatID:  req.ChatID,
		Meta:    req.Meta,
	})
	return map[string]any{"written": true}, nil
}

type i18nHostRequest struct {
	Op     string `json:"op"`
	Locale string `json:"locale"`
	Key    string `json:"key"`
	Args   []any  `json:"args,omitempty"`
	Data   any    `json:"data,omitempty"`
}

func (p *Plugin) handleI18N(_ context.Context, raw []byte) (any, *HostError) {
	if p.i18n == nil {
		return nil, p.hostError(HostErrUnavailable, plugin.CapabilityI18N, "i18n bundle is not configured")
	}
	var req i18nHostRequest
	if err := jsonx.Unmarshal(raw, &req); err != nil {
		return nil, p.hostError(HostErrInvalidArgument, plugin.CapabilityI18N, "decode i18n request: "+err.Error())
	}
	if len(req.Locale) > 128 || len(req.Key) > 256 {
		return nil, p.hostError(HostErrInvalidArgument, plugin.CapabilityI18N, "i18n locale/key is too long")
	}
	if req.Key == "" {
		return nil, p.hostError(HostErrInvalidArgument, plugin.CapabilityI18N, "i18n key is required")
	}
	op := strings.ToLower(strings.TrimSpace(req.Op))
	if op == "" {
		op = "t"
	}
	switch op {
	case "t":
		return map[string]any{"text": p.i18n.T(req.Locale, req.Key, req.Args...)}, nil
	case "tdata":
		text, err := p.i18n.TData(req.Locale, req.Key, req.Data)
		if err != nil {
			return nil, p.hostError(HostErrInvalidArgument, plugin.CapabilityI18N, err.Error())
		}
		return map[string]any{"text": text}, nil
	default:
		return nil, p.hostError(HostErrInvalidArgument, plugin.CapabilityI18N, fmt.Sprintf("unsupported i18n op %q", req.Op))
	}
}

type mediaHostRequest struct {
	Op   string `json:"op"`
	Hash string `json:"hash"`
}

func (p *Plugin) handleMedia(ctx context.Context, raw []byte) (any, *HostError) {
	var req mediaHostRequest
	if err := jsonx.Unmarshal(raw, &req); err != nil {
		return nil, p.hostError(HostErrInvalidArgument, plugin.CapabilityMedia, "decode media request: "+err.Error())
	}
	hash, err := media.NormalizeHash(req.Hash)
	if err != nil {
		return nil, p.hostError(HostErrInvalidArgument, plugin.CapabilityMedia, "invalid media hash")
	}
	op := strings.ToLower(strings.TrimSpace(req.Op))
	if op == "" {
		op = "normalize"
	}
	switch op {
	case "normalize", "ref":
		return map[string]any{"hash": hash}, nil
	case "stat":
		if p.media == nil {
			return nil, p.hostError(HostErrUnavailable, plugin.CapabilityMedia, "media store is not configured")
		}
		ctx = normalizeHostContext(ctx)
		if err := ctx.Err(); err != nil {
			return nil, stateContextError(ctx, err)
		}
		entry, err := p.media.Stat(ctx, media.Ref{Hash: hash})
		if err != nil {
			switch {
			case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded), ctx.Err() != nil:
				return nil, stateContextError(ctx, err)
			case errors.Is(err, media.ErrNotFound):
				return nil, p.hostError(HostErrNotFound, plugin.CapabilityMedia, "media reference not found")
			default:
				return nil, p.hostError(HostErrState, plugin.CapabilityMedia, err.Error())
			}
		}
		return map[string]any{
			"hash":   entry.Hash,
			"size":   entry.Size,
			"mime":   entry.MIME,
			"name":   entry.Name,
			"exists": true,
		}, nil
	default:
		return nil, p.hostError(HostErrInvalidArgument, plugin.CapabilityMedia, fmt.Sprintf("unsupported media op %q", req.Op))
	}
}
