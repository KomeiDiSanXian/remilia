package qq

// refs.go 把 QQ 入站事件中的平台结构化字段写入 event.Event.Refs（#849）。
//
// Refs 是 v2 的版本化平台扩展入口；DLQ 的 RedactEvent 会整体剥离 Refs，
// 因此 message_scene 的 auth_token 等凭据只放在这里，不进入正文/段文本。

import (
	"strconv"
	"strings"

	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

// event.Event.Refs 中 QQ 适配器使用的键。
//
// 戳一戳（message_type=104 / nudge）说明：
//   - 事件仍按 private_message/group_message 解码，正文 Segment 是平台戳一戳文案；
//     结构化信息仅保留原始 RefMessageType=104 与 RefNudge（nudge 原始 JSON）。
//   - 群戳一戳以 nudge.to.is_you=true 判断目标是当前机器人；单聊 nudge 按官方
//     文档不带 bot/is_you 字段。
//   - 戳一戳没有 @ mention，因此 Caps.DirectedAtBot 保持 false；需要识别或
//     优先处理戳一戳时读取 RefMessageType/RefNudge，不要依赖 DirectedAtBot。
//   - 真实平台群戳一戳的 author 可能缺少 member_role/avatar/bot，Sender.GroupRole
//     会保持 unknown、AvatarURL 为空（适配器不臆造字段）。
const (
	RefMessageType        = "qq:message_type"
	RefARKData            = "qq:ark_data"
	RefNudge              = "qq:nudge"
	RefMessageSceneSource = "qq:message_scene_source"
	RefMessageIdx         = "qq:message_idx"
	RefRefMsgIdx          = "qq:ref_msg_idx"
	RefAuthToken          = "qq:auth_token"
	// RefMsgElements 是完整入站 msg_elements 原始 JSON（含嵌套 ark_data/引用元素，#867）。
	RefMsgElements = "qq:msg_elements"
)

func nonEmptyRawJSON(raw jsonx.RawMessage) bool {
	trimmed := strings.TrimSpace(string(raw))
	return trimmed != "" && trimmed != "null" && trimmed != `""`
}

// sceneExtValue 取 message_scene.ext 中首个非空 key=value 的 value（#849）。
func sceneExtValue(scene messageScene, key string) (string, bool) {
	prefix := key + "="
	for _, ext := range scene.Ext {
		v, ok := strings.CutPrefix(strings.TrimSpace(ext), prefix)
		if !ok {
			continue
		}
		if v = strings.TrimSpace(v); v != "" {
			return v, true
		}
	}
	return "", false
}

func rawJSONString(v string) jsonx.RawMessage {
	raw, _ := jsonx.Marshal(v)
	return raw
}

func nonEmptyRawElementsJSON(raw jsonx.RawMessage) bool {
	if !nonEmptyRawJSON(raw) {
		return false
	}
	trimmed := strings.TrimSpace(string(raw))
	return trimmed != "[]" && trimmed != "{}"
}

func applyInboundRefs(ev *event.Event, messageType int, arkData, nudge, msgElements jsonx.RawMessage, scene messageScene) {
	// 复用已有 Refs，避免覆盖其他分支写入的键（如 #855 互动事件）。
	refs := ev.Refs
	set := func(key string, raw jsonx.RawMessage) {
		if refs == nil {
			refs = event.Refs{}
		}
		refs[key] = raw
	}
	if messageType != 0 {
		// message_type=104（戳一戳）只保留原始类型与 nudge，不改变 Kind/Segments，
		// 也不推导 Caps.DirectedAtBot（其值为 false，见文件头 Refs 键说明）。
		set(RefMessageType, jsonx.RawMessage(strconv.Itoa(messageType)))
	}
	if nonEmptyRawJSON(arkData) {
		set(RefARKData, append(jsonx.RawMessage(nil), arkData...))
	}
	if nonEmptyRawJSON(nudge) {
		set(RefNudge, append(jsonx.RawMessage(nil), nudge...))
	}
	if nonEmptyRawElementsJSON(msgElements) {
		set(RefMsgElements, append(jsonx.RawMessage(nil), msgElements...))
	}
	if src := strings.TrimSpace(scene.Source); src != "" {
		set(RefMessageSceneSource, rawJSONString(src))
	}
	for _, item := range []struct {
		extKey string
		refKey string
	}{
		{"msg_idx", RefMessageIdx},
		{"ref_msg_idx", RefRefMsgIdx},
		{"auth_token", RefAuthToken},
	} {
		if v, ok := sceneExtValue(scene, item.extKey); ok {
			set(item.refKey, rawJSONString(v))
		}
	}
	if len(refs) > 0 {
		ev.Refs = refs
	}
}
