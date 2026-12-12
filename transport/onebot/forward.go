package onebot

// forward.go 实现合并转发展开（get_forward_msg）。
//
// 入站 forward 段只携带平台 ID（Extra["forward_id"]）；插件需要正文时通过
// transport.ForwardResolver 展开。返回的平台无关节点可直接用于
// effect.Message.Forward 再次发送。

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

// forwardNodeData 是 OneBot node 段的 data 字段。
//
// user_id 在不同实现里可能是数字或字符串，统一用 RawMessage 承接。
type forwardNodeData struct {
	UserID   jsonx.RawMessage `json:"user_id"`
	Nickname string           `json:"nickname"`
	Name     string           `json:"name"`
	Content  jsonx.RawMessage `json:"content"`
}

// forwardNodePayload 兼容两种 get_forward_msg 返回：
//
//   - OneBot v11 标准/ NapCat / Lagrange：{"type":"node","data":{...}}
//   - go-cqhttp 早期：{"content":[...],"sender":{...},"time":...}
type forwardNodePayload struct {
	Type string          `json:"type"`
	Data forwardNodeData `json:"data"`

	Content jsonx.RawMessage `json:"content"`
	Sender  struct {
		UserID   jsonx.RawMessage `json:"user_id"`
		Nickname string           `json:"nickname"`
		Card     string           `json:"card"`
	} `json:"sender"`
	Time int64 `json:"time"`
}

// ResolveForward 实现 transport.ForwardResolver。
func (a *Adapter) ResolveForward(ctx context.Context, forwardID string) ([]effect.ForwardNode, error) {
	if strings.TrimSpace(forwardID) == "" {
		return nil, errors.New("onebot: forward id is required")
	}
	var data jsonx.RawMessage
	if err := a.callAPI(ctx, "get_forward_msg", map[string]any{"id": forwardID}, &data); err != nil {
		return nil, err
	}
	return decodeForwardNodes(data)
}

// decodeForwardNodes 解析 get_forward_msg 的 data。
func decodeForwardNodes(data jsonx.RawMessage) ([]effect.ForwardNode, error) {
	if len(data) == 0 || string(data) == "null" {
		return nil, nil
	}
	var list struct {
		Message  []forwardNodePayload `json:"message"`
		Messages []forwardNodePayload `json:"messages"`
	}
	if err := jsonx.Unmarshal(data, &list); err != nil {
		// 少数实现把 data 直接返回成数组。
		var arr []forwardNodePayload
		if err := jsonx.Unmarshal(data, &arr); err != nil {
			return nil, fmt.Errorf("onebot: decode forward nodes: %w", err)
		}
		list.Message = arr
	}
	rawNodes := list.Message
	if len(rawNodes) == 0 {
		rawNodes = list.Messages
	}
	nodes := make([]effect.ForwardNode, 0, len(rawNodes))
	for _, n := range rawNodes {
		content := firstRaw(n.Data.Content, n.Content)
		segments := parseForwardContent(content)
		if len(segments) == 0 {
			continue
		}
		nodes = append(nodes, effect.ForwardNode{
			UserID:   firstNonEmpty(rawString(n.Data.UserID), rawString(n.Sender.UserID)),
			Name:     firstNonEmpty(n.Data.Nickname, n.Data.Name, n.Sender.Card, n.Sender.Nickname),
			Segments: segments,
		})
	}
	return nodes, nil
}

// parseForwardContent 复用入站段解析，并兼容 content 是单个消息段对象
// （而不是数组）的实现。content 也可能是 CQ 码字符串。
func parseForwardContent(content jsonx.RawMessage) []event.Segment {
	segments, _, _ := parseSegments(content, "", 0)
	if len(segments) > 0 || len(content) == 0 {
		return segments
	}
	var single segment
	if err := jsonx.Unmarshal(content, &single); err != nil || single.Type == "" {
		return nil
	}
	segments, _, _ = convertSegments([]segment{single}, 0)
	return segments
}

// firstRaw 返回第一个非空且非 null 的原始 JSON。
func firstRaw(values ...jsonx.RawMessage) jsonx.RawMessage {
	for _, v := range values {
		if len(v) > 0 && string(v) != "null" {
			return v
		}
	}
	return nil
}

var _ transport.ForwardResolver = (*Adapter)(nil)
