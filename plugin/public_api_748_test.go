package plugin_test

import (
	"context"
	"encoding/json/jsontext"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/ai"
	"github.com/KomeiDiSanXian/remilia/v2/command"
	"github.com/KomeiDiSanXian/remilia/v2/egress"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

// 回归 #748：公开插件/扩展 API 不再要求导入 internal 包即可构造和使用
// LogBuffer、AI RawMessage、event/command/egress RawMessage。
func TestPublicAPIContract748(t *testing.T) {
	lb := plugin.NewLogBuffer(8)
	if _, err := lb.Write([]byte("hello-748\n")); err != nil {
		t.Fatalf("LogBuffer.Write: %v", err)
	}
	if got := strings.Join(lb.Tail(4), ""); !strings.Contains(got, "hello-748") {
		t.Fatalf("LogBuffer.Tail = %q", got)
	}
	if lb.Len() == 0 || lb.Cap() != 8 {
		t.Fatalf("LogBuffer Len/Cap = %d/%d, want >0/8", lb.Len(), lb.Cap())
	}
	ch, cancel := lb.Subscribe(1)
	if ch == nil || cancel == nil {
		t.Fatal("LogBuffer.Subscribe returned nil")
	}
	cancel()

	raw := useAIRawMessage(jsontext.Value(`{"type":"object"}`))
	tool, err := ai.ValidateTool(ai.Tool{
		Name:   "lookup",
		Schema: raw,
	}, ai.ToolExecutorFunc(func(_ context.Context, args ai.RawMessage) (string, error) {
		return string(args), nil
	}))
	if err != nil || tool.Name != "lookup" {
		t.Fatalf("ai.ValidateTool = %+v, %v", tool, err)
	}

	def := command.Definition{
		Name:      "demo",
		Arguments: []command.Argument{{Name: "x", Type: command.ArgText, Required: true}},
	}
	cmdSchema, err := def.ToolSchema()
	if err != nil || len(cmdSchema) == 0 || !cmdSchema.IsValid() {
		t.Fatalf("Definition.ToolSchema = %q, %v", cmdSchema, err)
	}
	_ = useCommandRaw(cmdSchema)

	seg := event.Segment{
		Type:  event.SegmentText,
		Text:  "hi",
		Extra: map[string]event.RawMessage{"k": jsontext.Value(`1`)},
	}
	ev := event.Event{Refs: event.Refs{"r": jsontext.Value(`{}`)}}
	if string(seg.Extra["k"]) != "1" || string(ev.Refs["r"]) != "{}" {
		t.Fatalf("event raw fields = %+v / %+v", seg, ev)
	}
	body := useEgressRaw(jsontext.Value(`{}`))
	rec := egress.DLQRecord{Body: body}
	if string(rec.Body) != "{}" {
		t.Fatalf("egress DLQ Body = %q", rec.Body)
	}

	host, err := plugin.NewHost(plugin.HostConfig{
		Scope:    plugin.ScopeNode,
		Registry: plugin.NewRegistry(),
		Logs:     lb,
	})
	if err != nil {
		t.Fatalf("plugin.NewHost with public LogBuffer: %v", err)
	}
	if err := host.Stop(context.Background()); err != nil {
		t.Fatalf("host.Stop: %v", err)
	}
}

func useAIRawMessage(v ai.RawMessage) ai.RawMessage         { return v }
func useCommandRaw(v command.RawMessage) command.RawMessage { return v }
func useEgressRaw(v egress.RawMessage) egress.RawMessage    { return v }
