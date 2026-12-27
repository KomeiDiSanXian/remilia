package qq

// interaction_refs.go 解析 QQ 互动事件（INTERACTION_CREATE）类型 12–19 字段（#855）。

import (
	"maps"
	"strconv"
	"strings"

	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

// event.Event.Refs 中互动事件使用的键。
const (
	// RefInteractionType 是互动类型整数（11 按钮、12 快捷菜单、13 反馈、14 清空、
	// 15 故事集、16 切换模型、18/19 用户/群授权）。
	RefInteractionType = "qq:interaction_type"
	// RefInteractionData 是事件内层 data 对象的原始 JSON。
	RefInteractionData = "qq:interaction_data"
)

// qqInteractionResolved 是 INTERACTION_CREATE 内层 data.resolved 的结构。
type qqInteractionResolved struct {
	ButtonData   string `json:"button_data"`
	ButtonID     string `json:"button_id"`
	MessageID    string `json:"message_id"`
	UserID       string `json:"user_id"`
	FeatureID    string `json:"feature_id"`
	FeedbackOpt  string `json:"feedback_opt"`
	Checked      *int   `json:"checked"`
	Action       string `json:"action"`
	MessageScene struct {
		Ext []string `json:"ext"`
	} `json:"message_scene"`
	AuthorizeData struct {
		OptScene string `json:"opt_scene"`
		Scope    string `json:"scope"`
	} `json:"authorize_data"`
}

func interactionTypeValue(outer, inner int) int {
	if outer != 0 {
		return outer
	}
	return inner
}

// interactionSegmentExtra 收集互动事件段 Extra 字段（#855）。
func interactionSegmentExtra(outerType, innerType int, r qqInteractionResolved) map[string]jsonx.RawMessage {
	extra := map[string]jsonx.RawMessage{}
	addStr := func(key, value string) {
		if value == "" {
			return
		}
		if raw, err := jsonx.Marshal(value); err == nil {
			extra[key] = raw
		}
	}
	if typ := interactionTypeValue(outerType, innerType); typ != 0 {
		extra["interaction_type"] = jsonx.RawMessage(strconv.Itoa(typ))
	}
	addStr("button_data", r.ButtonData)
	addStr("button_id", r.ButtonID)
	addStr("message_id", r.MessageID)
	addStr("user_id", r.UserID)
	addStr("feature_id", r.FeatureID)
	addStr("feedback_opt", r.FeedbackOpt)
	addStr("action", r.Action)
	addStr("authorize_opt_scene", r.AuthorizeData.OptScene)
	addStr("authorize_scope", r.AuthorizeData.Scope)
	if r.Checked != nil {
		extra["checked"] = jsonx.RawMessage(strconv.Itoa(*r.Checked))
	}
	if len(r.MessageScene.Ext) > 0 {
		if raw, err := jsonx.Marshal(r.MessageScene.Ext); err == nil {
			extra["message_scene_ext"] = raw
		}
	}
	if len(extra) == 0 {
		return nil
	}
	return extra
}

// applyInteractionRefs 将互动类型与原始内层 data JSON 写入 Refs（#855）。
func applyInteractionRefs(ev *event.Event, outerType, innerType int, rawEventData []byte) {
	var refs event.Refs
	typ := interactionTypeValue(outerType, innerType)
	if typ != 0 {
		refs = event.Refs{RefInteractionType: jsonx.RawMessage(strconv.Itoa(typ))}
	}
	var wrapper struct {
		Data jsonx.RawMessage `json:"data"`
	}
	if err := jsonx.Unmarshal(rawEventData, &wrapper); err == nil {
		trimmed := strings.TrimSpace(string(wrapper.Data))
		if trimmed != "" && trimmed != "null" && trimmed != `""` {
			if refs == nil {
				refs = event.Refs{}
			}
			refs[RefInteractionData] = append(jsonx.RawMessage(nil), wrapper.Data...)
		}
	}
	if len(refs) == 0 {
		return
	}
	if ev.Refs == nil {
		ev.Refs = event.Refs{}
	}
	maps.Copy(ev.Refs, refs)
}
