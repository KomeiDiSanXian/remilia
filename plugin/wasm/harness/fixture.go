package harness

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/clock"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/plugin/wasm"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

// FixtureSchema 是 fixture JSON 的当前 schema 版本。
const FixtureSchema = 1

// Fixture 是一个本地契约测试样本（JSON，schema=1）。
//
// 示例见 scaffold 生成的 fixtures/*.json 或 docs/06-plugins/wasm-plugin-development.md。
type Fixture struct {
	Schema      int    `json:"schema"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	// Capabilities 非 nil 时覆盖 Manifest.Capabilities（用于验证能力拒绝）。
	Capabilities *[]string          `json:"capabilities,omitempty"`
	Config       map[string]any     `json:"config,omitempty"`
	State        []StateEntry       `json:"state,omitempty"` // 初始状态（guest 可见 namespace）
	Clock        *FixtureClock      `json:"clock,omitempty"`
	Event        *FixtureEvent      `json:"event,omitempty"`
	Expect       FixtureExpectation `json:"expect"`
	// Path 是 fixture 来源文件路径（不由 JSON 提供）。
	Path string `json:"-"`
}

// FixtureClock 控制 fixture 的虚拟时钟。
type FixtureClock struct {
	Start     string `json:"start,omitempty"`
	AdvanceMS int64  `json:"advance_ms,omitempty"`
}

// FixtureEvent 描述一条确定性测试事件；未填字段使用 MockPlatform 默认值。
type FixtureEvent struct {
	Kind       string `json:"kind,omitempty"`
	Text       string `json:"text,omitempty"`
	ChatID     string `json:"chat_id,omitempty"`
	ChatName   string `json:"chat_name,omitempty"`
	IsGroup    *bool  `json:"is_group,omitempty"`
	SenderID   string `json:"sender_id,omitempty"`
	SenderName string `json:"sender_name,omitempty"`
	NativeID   string `json:"native_id,omitempty"`
	DedupKey   string `json:"dedup_key,omitempty"`
	Tenant     string `json:"tenant,omitempty"`
	Platform   string `json:"platform,omitempty"`
	Account    string `json:"account,omitempty"`
	Proactive  bool   `json:"proactive,omitempty"`
}

// FixtureExpectation 断言执行结果；字段为 nil 表示不检查该项，显式空数组表示必须为空。
type FixtureExpectation struct {
	Effects           *[]map[string]any `json:"effects,omitempty"`
	HostCalls         *[]map[string]any `json:"host_calls,omitempty"`
	CapabilityDenials *[]map[string]any `json:"capability_denials,omitempty"`
	State             *[]StateEntry     `json:"state,omitempty"`
	ErrorContains     string            `json:"error_contains,omitempty"`
}

// FixtureResult 是单个 fixture 的执行结果；失败包含可操作 diff。
type FixtureResult struct {
	Name   string     `json:"name"`
	Path   string     `json:"path,omitempty"`
	Passed bool       `json:"passed"`
	Diffs  []Diff     `json:"diffs,omitempty"`
	Error  string     `json:"error,omitempty"`
	Result *RunResult `json:"result,omitempty"`
}

// LoadFixtures 读取目录下所有 *.json fixture（按文件名排序），拒绝重复名称与非法 schema。
func LoadFixtures(dir string) ([]Fixture, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, errors.New("harness: fixture directory is required")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("harness: read fixtures directory %s: %w", dir, err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		names = append(names, entry.Name())
	}
	sort.Strings(names)
	fixtures := make([]Fixture, 0, len(names))
	seen := make(map[string]string, len(names))
	for _, name := range names {
		path := filepath.Join(dir, name)
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("harness: read fixture %s: %w", path, err)
		}
		var fx Fixture
		if err := jsonx.Unmarshal(data, &fx); err != nil {
			return nil, fmt.Errorf("harness: parse fixture %s: %w", path, err)
		}
		if fx.Schema != FixtureSchema {
			return nil, fmt.Errorf("harness: fixture %s: unsupported schema %d (want %d)", path, fx.Schema, FixtureSchema)
		}
		fx.Name = strings.TrimSpace(fx.Name)
		if fx.Name == "" {
			return nil, fmt.Errorf("harness: fixture %s: name is required", path)
		}
		if prev, dup := seen[fx.Name]; dup {
			return nil, fmt.Errorf("harness: fixture %s: duplicate fixture name %q (also in %s)", path, fx.Name, prev)
		}
		if fx.Event == nil {
			return nil, fmt.Errorf("harness: fixture %s: event is required", path)
		}
		if fx.Clock != nil && fx.Clock.Start != "" {
			if _, err := time.Parse(time.RFC3339, fx.Clock.Start); err != nil {
				return nil, fmt.Errorf("harness: fixture %s: invalid clock.start %q: %w", path, fx.Clock.Start, err)
			}
		}
		if fx.Clock != nil && fx.Clock.AdvanceMS < 0 {
			return nil, fmt.Errorf("harness: fixture %s: clock.advance_ms must be >= 0", path)
		}
		if fx.Capabilities != nil {
			if _, err := plugin.ParseCapabilities(*fx.Capabilities); err != nil {
				return nil, fmt.Errorf("harness: fixture %s: %w", path, err)
			}
		}
		fx.Path = path
		seen[fx.Name] = path
		fixtures = append(fixtures, fx)
	}
	return fixtures, nil
}

// FilterFixtures 按名称或子串筛选 fixture；空 filter 返回全部。
func FilterFixtures(fixtures []Fixture, filters []string) []Fixture {
	if len(filters) == 0 {
		return fixtures
	}
	out := make([]Fixture, 0, len(fixtures))
	for _, fx := range fixtures {
		for _, raw := range filters {
			needle := strings.TrimSpace(raw)
			if needle == "" {
				continue
			}
			if fx.Name == needle || strings.Contains(fx.Name, needle) {
				out = append(out, fx)
				break
			}
		}
	}
	return out
}

// RunFixture 在隔离的 Session 中执行一个 fixture 并断言结果。
//
// 返回 error 表示 fixture 自身配置/加载错误（例如 manifest/config 校验失败）；
// 断言不匹配通过 FixtureResult.Passed=false + Diffs 表达。
func RunFixture(ctx context.Context, base Options, fx Fixture) (FixtureResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	result := FixtureResult{Name: fx.Name, Path: fx.Path}
	manifest := cloneManifest(base.Manifest)
	if fx.Capabilities != nil {
		caps, err := plugin.ParseCapabilities(*fx.Capabilities)
		if err != nil {
			result.Error = err.Error()
			result.Diffs = append(result.Diffs, Diff{Message: err.Error()})
			return result, err
		}
		manifest.Capabilities = caps
		if err := manifest.Validate(); err != nil {
			result.Error = err.Error()
			result.Diffs = append(result.Diffs, Diff{Message: err.Error()})
			return result, err
		}
	}
	start := DefaultStart()
	if fx.Clock != nil && fx.Clock.Start != "" {
		parsed, err := time.Parse(time.RFC3339, fx.Clock.Start)
		if err != nil {
			result.Error = err.Error()
			return result, err
		}
		start = parsed.UTC()
	}
	clk := clock.NewVirtual(start)
	memory := state.NewMemoryWithClock(clk.Now)
	tracked := NewTrackedStore(memory)
	mergedConfig := cloneMap(base.Config)
	if mergedConfig == nil {
		mergedConfig = make(map[string]any, len(fx.Config))
	}
	maps.Copy(mergedConfig, fx.Config)
	opts := base
	opts.Manifest = manifest
	opts.Clock = clk
	opts.State = tracked
	opts.Config = mergedConfig
	session, err := NewSession(ctx, opts)
	if err != nil {
		result.Error = err.Error()
		result.Diffs = append(result.Diffs, Diff{Message: err.Error()})
		return result, err
	}
	defer func() { _ = session.Close() }()
	if err := session.SeedState(ctx, fx.State); err != nil {
		result.Error = err.Error()
		result.Diffs = append(result.Diffs, Diff{Message: err.Error()})
		return result, err
	}
	if fx.Clock != nil && fx.Clock.AdvanceMS > 0 {
		advance := time.Duration(fx.Clock.AdvanceMS) * time.Millisecond
		if err := session.Advance(advance); err != nil {
			result.Error = err.Error()
			result.Diffs = append(result.Diffs, Diff{Message: err.Error()})
			return result, err
		}
	}
	ev := buildFixtureEvent(session, fx)
	var res RunResult
	if fx.Event.Proactive {
		res, err = session.ProcessProactive(ctx, ev)
	} else {
		res, err = session.ProcessEvent(ctx, ev)
	}
	result.Result = &res
	// guest / 协议错误属于被测行为，由 expect.error_contains 断言；否则记录为失败。
	diffs := evaluateExpectation(fx.Expect, res, err)
	result.Diffs = append(result.Diffs, diffs...)
	result.Passed = len(result.Diffs) == 0 && result.Error == ""
	if len(result.Diffs) > 0 && result.Error == "" {
		result.Error = FormatDiffs(result.Diffs)
	}
	return result, nil
}

func buildFixtureEvent(session *Session, fx Fixture) event.Event {
	platform := session.MockPlatform()
	spec := *fx.Event
	if spec.Tenant != "" {
		platform.Tenant = spec.Tenant
	}
	if spec.Platform != "" {
		platform.Platform = spec.Platform
	}
	if spec.Account != "" {
		platform.Account = spec.Account
	}
	if spec.ChatID != "" {
		platform.ChatID = spec.ChatID
	}
	if spec.SenderID != "" {
		platform.SenderID = spec.SenderID
	}
	kind := event.Kind(strings.TrimSpace(spec.Kind))
	if kind == "" {
		kind = event.KindGroupMessage
	}
	isGroup := kind == event.KindGroupMessage || kind == event.KindGuildMessage
	if spec.IsGroup != nil {
		isGroup = *spec.IsGroup
	}
	nativeID := strings.TrimSpace(spec.NativeID)
	if nativeID == "" {
		nativeID = "msg-1"
	}
	dedup := strings.TrimSpace(spec.DedupKey)
	if dedup == "" {
		dedup = event.MakeDedupKey(platform.Tenant, platform.Platform, platform.Account, platform.ChatID, nativeID)
	}
	chatName := spec.ChatName
	if chatName == "" {
		chatName = "harness-chat"
	}
	senderName := spec.SenderName
	if senderName == "" {
		senderName = "harness-user"
	}
	now := session.Now().UTC()
	return event.Event{
		Schema:     event.SchemaVersion,
		ID:         session.NewID("evt"),
		DedupKey:   dedup,
		NativeID:   nativeID,
		Tenant:     platform.Tenant,
		Platform:   platform.Platform,
		Account:    platform.Account,
		Kind:       kind,
		OccurredAt: now,
		ReceivedAt: now,
		Chat:       event.Chat{ID: platform.ChatID, Name: chatName, IsGroup: isGroup},
		Sender:     event.User{ID: platform.SenderID, DisplayName: senderName},
		Segments:   []event.Segment{{Type: event.SegmentText, Text: spec.Text}},
	}
}

func evaluateExpectation(expect FixtureExpectation, res RunResult, runErr error) []Diff {
	var diffs []Diff
	if expect.Effects != nil {
		actual, err := normalizeJSON(res.Effects)
		if err != nil {
			diffs = append(diffs, Diff{Path: "effects", Message: err.Error()})
		} else {
			matchSubset(normalizeExpectedList(*expect.Effects), actual, "effects", &diffs)
		}
	}
	if expect.HostCalls != nil {
		actual := hostCallsView(res.HostCalls)
		matchSubset(normalizeExpectedList(*expect.HostCalls), actual, "host_calls", &diffs)
	}
	if expect.CapabilityDenials != nil {
		actual := denialsView(res.CapabilityDenials)
		matchSubset(normalizeExpectedList(*expect.CapabilityDenials), actual, "capability_denials", &diffs)
	}
	if expect.State != nil {
		expectedState := append([]StateEntry(nil), (*expect.State)...)
		sort.SliceStable(expectedState, func(i, j int) bool {
			if expectedState[i].Namespace != expectedState[j].Namespace {
				return expectedState[i].Namespace < expectedState[j].Namespace
			}
			return expectedState[i].Key < expectedState[j].Key
		})
		expectedAny, err := normalizeJSON(expectedState)
		if err != nil {
			diffs = append(diffs, Diff{Path: "state", Message: err.Error()})
		}
		actualAny, err := normalizeJSON(res.State)
		if err != nil {
			diffs = append(diffs, Diff{Path: "state", Message: err.Error()})
		}
		if err == nil {
			compareExact(expectedAny, actualAny, "state", &diffs)
		}
	}
	if expect.ErrorContains != "" {
		if runErr == nil {
			diffs = append(diffs, Diff{Path: "error", Message: fmt.Sprintf("expected error containing %q, got <nil>", expect.ErrorContains)})
		} else if !strings.Contains(runErr.Error(), expect.ErrorContains) {
			diffs = append(diffs, Diff{Path: "error", Expected: fmt.Sprintf("contains %q", expect.ErrorContains), Actual: runErr.Error()})
		}
	} else if runErr != nil {
		diffs = append(diffs, Diff{Path: "error", Message: fmt.Sprintf("unexpected error: %v", runErr)})
	}
	return diffs
}

func normalizeExpectedList(items []map[string]any) []any {
	out := make([]any, len(items))
	for i, item := range items {
		normalized, err := normalizeJSON(map[string]any(item))
		if err != nil {
			out[i] = map[string]any(item)
			continue
		}
		out[i] = normalized
	}
	return out
}

func hostCallsView(calls []wasm.HostCall) []any {
	out := make([]any, 0, len(calls))
	for _, call := range calls {
		view := map[string]any{
			"function": call.Function,
		}
		if call.Capability != "" {
			view["capability"] = string(call.Capability)
		}
		if call.Request != "" {
			view["request"] = parseJSONOrString(call.Request)
		}
		if call.Response != "" {
			view["response"] = parseJSONOrString(call.Response)
		}
		if call.Status != 0 {
			view["status"] = call.Status
		}
		if call.OK {
			view["ok"] = true
		} else {
			view["ok"] = false
		}
		if call.ErrorCode != "" {
			view["error_code"] = string(call.ErrorCode)
		}
		if call.Error != "" {
			view["error"] = call.Error
		}
		if call.Level != 0 {
			view["level"] = call.Level
		}
		normalized, err := normalizeJSON(view)
		if err != nil {
			out = append(out, view)
			continue
		}
		out = append(out, normalized)
	}
	return out
}

func denialsView(denials []Denial) []any {
	out := make([]any, 0, len(denials))
	for _, denial := range denials {
		view := map[string]any{"capability": denial.Capability, "function": denial.Function}
		if denial.Message != "" {
			view["message"] = denial.Message
		}
		normalized, err := normalizeJSON(view)
		if err != nil {
			out = append(out, view)
			continue
		}
		out = append(out, normalized)
	}
	return out
}

func parseJSONOrString(raw string) any {
	var decoded any
	if err := jsonx.Unmarshal([]byte(raw), &decoded); err == nil {
		if normalized, err := normalizeJSON(decoded); err == nil {
			return normalized
		}
	}
	return raw
}
