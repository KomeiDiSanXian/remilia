package event

// 合并转发记录的平台无关结构（入站 Segment.Extra 载荷，见 #882）。
//
// QQ 官方 102 消息把完整聊天记录扁平渲染成文本，适配器解析后以 JSON 写入
// Segment.Extra["forward_nodes"]；103 引用 102 时写入 reply 段的
// Extra["quote_forward"]。title/summary 是跨平台降级展示用的标题与摘要。
const (
	// SegmentExtraForwardNodes 直发合并转发记录（SegmentForward 段）。
	SegmentExtraForwardNodes = "forward_nodes"
	// SegmentExtraQuotedForward 被引用合并转发记录（reply 段）。
	SegmentExtraQuotedForward = "quote_forward"
	// SegmentExtraTitle 合并转发记录标题（跨平台降级用）。
	SegmentExtraTitle = "title"
	// SegmentExtraSummary 合并转发记录摘要（跨平台降级用）。
	SegmentExtraSummary = "summary"
)

// ForwardNodeKind 是合并转发条目的语义类型。
type ForwardNodeKind string

const (
	// ForwardKindQuote 表示引用条目：Related 为被引用消息的渲染（通常 1 条）。
	ForwardKindQuote ForwardNodeKind = "quote"
	// ForwardKindRecord 表示嵌套合并转发条目：Related 为嵌套记录的消息列表。
	ForwardKindRecord ForwardNodeKind = "forward_record"
)

// ForwardNode 是合并转发记录中的单条子消息（或嵌套引用/嵌套记录条目）。
type ForwardNode struct {
	// Sender 是子消息发送者（平台多数只提供昵称，ID 可能为空）。
	Sender User `json:"sender,omitzero"`
	// Segments 是子消息内容段（text/image/audio/video/file，保序）。
	Segments []Segment `json:"segments,omitempty"`
	// Kind 是条目语义类型：空（普通消息）或 ForwardKindQuote/ForwardKindRecord。
	Kind ForwardNodeKind `json:"kind,omitempty"`
	// Related 是关联子条目：引用条目为被引用消息渲染，嵌套记录条目为内层消息。
	Related []ForwardNode `json:"related,omitempty"`
}

// ForwardRecord 是一条合并转发记录。
type ForwardRecord struct {
	// Title 是记录标题（如“XX和YY的聊天记录”），可能为空。
	Title string `json:"title,omitempty"`
	// Nodes 是按原始顺序排列的子消息。
	Nodes []ForwardNode `json:"nodes,omitempty"`
}
