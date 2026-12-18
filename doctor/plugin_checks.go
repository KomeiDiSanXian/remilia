package doctor

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

const (
	maxPluginCheckMessageBytes = 1024
	maxPluginCheckHintBytes    = 512
	maxPluginCheckDetailDepth  = 4
	maxPluginCheckDetailItems  = 64
	maxPluginCheckDetailValue  = 512
)

// pluginChecks 返回当前生效的插件 doctor 检查快照（已按稳定检查名排序）。
func (s *session) pluginChecks() []plugin.PluginDoctorCheck {
	if s == nil || s.in.Extensions == nil {
		return nil
	}
	return s.in.Extensions.DoctorChecks()
}

// runPluginCheck 在独立超时、panic 恢复与 goroutine 隔离下执行单个插件检查，
// 不阻塞/不中断其他检查（#426）。
func (s *session) runPluginCheck(ctx context.Context, reg plugin.PluginDoctorCheck) (out Check) {
	start := time.Now()
	name := reg.Name
	if strings.TrimSpace(name) == "" {
		name = "plugin.unknown"
	}
	timeout := reg.Timeout
	if timeout <= 0 || (s.in.Timeout > 0 && timeout > s.in.Timeout) {
		timeout = s.in.Timeout
	}
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	if ctx == nil {
		ctx = context.Background()
	}
	checkCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	type result struct {
		res      plugin.DoctorResult
		panicked bool
		panicVal any
	}
	ch := make(chan result, 1)
	go func() {
		var r result
		defer func() {
			if recovered := recover(); recovered != nil {
				r = result{panicked: true, panicVal: recovered}
			}
			ch <- r
		}()
		r.res = reg.Check(checkCtx)
	}()

	select {
	case r := <-ch:
		if r.panicked {
			message := "plugin check panicked: " + fmt.Sprint(r.panicVal)
			out = Check{
				Name:    name,
				Status:  StatusUnknown,
				Message: truncatePluginCheckText(message, maxPluginCheckMessageBytes),
				Hint:    "fix the plugin doctor check; the panic was isolated from other checks",
			}
		} else {
			out = convertPluginDoctorResult(name, r.res)
			if err := checkCtx.Err(); err != nil &&
				out.Status != StatusFail && out.Status != StatusPass && out.Status != StatusSkip {
				out.Status = StatusFail
				out.Message = pluginCheckTimeoutMessage(err, timeout)
				if out.Hint == "" {
					out.Hint = "plugin check did not finish within its timeout"
				}
			}
		}
	case <-checkCtx.Done():
		out = Check{
			Name:    name,
			Status:  StatusFail,
			Message: pluginCheckTimeoutMessage(checkCtx.Err(), timeout),
			Hint:    "plugin check did not finish within its timeout; ensure it honors context cancellation",
		}
	}
	out.Name = name
	out.DurationMS = max(time.Since(start).Milliseconds(), 0)
	return out
}

func pluginCheckTimeoutMessage(err error, timeout time.Duration) string {
	if err == context.Canceled {
		return "plugin check canceled"
	}
	return fmt.Sprintf("plugin check timed out after %s", timeout)
}

func convertPluginDoctorResult(name string, res plugin.DoctorResult) Check {
	var status Status
	switch res.Status {
	case plugin.DoctorPass:
		status = StatusPass
	case plugin.DoctorFail:
		status = StatusFail
	case plugin.DoctorSkip:
		status = StatusSkip
	case plugin.DoctorUnknown:
		status = StatusUnknown
	default:
		message := "plugin check returned unknown status " + fmt.Sprintf("%q", string(res.Status))
		if strings.TrimSpace(res.Message) != "" {
			message += ": " + res.Message
		}
		return Check{
			Name:    name,
			Status:  StatusUnknown,
			Message: truncatePluginCheckText(message, maxPluginCheckMessageBytes),
			Hint:    truncatePluginCheckText(res.Hint, maxPluginCheckHintBytes),
		}
	}
	message := res.Message
	if strings.TrimSpace(message) == "" {
		switch status {
		case StatusPass:
			message = "plugin check passed"
		case StatusFail:
			message = "plugin check failed"
		case StatusSkip:
			message = "plugin check skipped"
		default:
			message = "plugin check returned unknown"
		}
	}
	check := Check{
		Name:    name,
		Status:  status,
		Message: truncatePluginCheckText(message, maxPluginCheckMessageBytes),
		Hint:    truncatePluginCheckText(res.Hint, maxPluginCheckHintBytes),
	}
	if len(res.Details) > 0 {
		if details, ok := boundPluginDetails(res.Details).(map[string]any); ok {
			check.Details = details
		}
	}
	return check
}

// boundPluginDetails 递归限制插件 details 的深度/条目/字符串长度，随后仍会经过
// doctor sanitizeCheck 的密钥脱敏。
func boundPluginDetails(value any) any {
	return boundPluginDetailValue(value, 0)
}

func boundPluginDetailValue(value any, depth int) any {
	if value == nil {
		return nil
	}
	if depth > maxPluginCheckDetailDepth {
		return "<truncated>"
	}
	switch v := value.(type) {
	case string:
		return truncatePluginCheckText(v, maxPluginCheckDetailValue)
	case bool, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, float32, float64:
		return v
	case map[string]any:
		keys := make([]string, 0, len(v))
		for k := range v {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		out := make(map[string]any, min(len(keys), maxPluginCheckDetailItems)+1)
		for i, k := range keys {
			if i >= maxPluginCheckDetailItems {
				out["_truncated"] = true
				break
			}
			out[k] = boundPluginDetailValue(v[k], depth+1)
		}
		return out
	case map[string]string:
		keys := make([]string, 0, len(v))
		for k := range v {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		out := make(map[string]any, min(len(keys), maxPluginCheckDetailItems)+1)
		for i, k := range keys {
			if i >= maxPluginCheckDetailItems {
				out["_truncated"] = true
				break
			}
			out[k] = truncatePluginCheckText(v[k], maxPluginCheckDetailValue)
		}
		return out
	case []any:
		limit := min(len(v), maxPluginCheckDetailItems)
		out := make([]any, 0, limit+1)
		for i := range limit {
			out = append(out, boundPluginDetailValue(v[i], depth+1))
		}
		if len(v) > limit {
			out = append(out, "<truncated>")
		}
		return out
	case []string:
		limit := min(len(v), maxPluginCheckDetailItems)
		out := make([]any, 0, limit+1)
		for i := range limit {
			out = append(out, truncatePluginCheckText(v[i], maxPluginCheckDetailValue))
		}
		if len(v) > limit {
			out = append(out, "<truncated>")
		}
		return out
	default:
		return truncatePluginCheckText(fmt.Sprint(v), maxPluginCheckDetailValue)
	}
}

func truncatePluginCheckText(text string, maxBytes int) string {
	if maxBytes <= 0 || len(text) <= maxBytes {
		return text
	}
	cut := maxBytes
	for cut > 0 && !utf8.ValidString(text[:cut]) {
		cut--
	}
	return text[:cut]
}
