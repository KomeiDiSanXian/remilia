package qq

// forward.go 解析 QQ 官方入站合并转发消息（message_type=102 及 103 引用 102）。
//
// QQ 官方 API 不提供转发记录回查接口，102 消息把聊天记录扁平渲染为文本。
// 实测存在两种渲染形态（见 v1-archived platform/qq/forward.go 与 #882）：
//
// 形态 A（直发 102）：首行 `[记录标题]`，其后按 `=== 消息 N ===` 分块，
// 块内字段行 [消息内容]/[发送者]/[附件N]。
//
// 形态 B（103 引用 102 的 msg_elements[0].content）：无标题行，整个记录包在
// 单个 `=== 消息 1 ===` 条目内，条目字段为 `[消息内容] [记录标题]` +
// `[消息类型]` + `[关联消息]`，实际消息列在 `--- 第N条 ---` 子条目中，
// 可继续嵌套（每层 +4 缩进，多行正文为同缩进连续行）。
//
// 解析结果写入 event.Event.Segment.Extra：
//   - SegmentForward.Extra["forward_nodes"]：JSON 编码的 event.ForwardRecord；
//   - SegmentForward.Extra["title"]/["summary"]：跨平台降级展示；
//   - 103 引用 102 时 reply.Extra["quote_forward"]：JSON 编码的记录。
//
// 解析失败返回 ok=false，调用方退化为普通文本，保证不丢数据。

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

const (
	// maxForwardRecordDepth 限制嵌套 [关联消息] 递归深度，避免恶意/异常文本
	// 触发无界递归（#882）。
	maxForwardRecordDepth = 32
	// maxForwardRecordNodes 限制单条记录解析出的节点总数，防止超长记录放大内存。
	maxForwardRecordNodes = 512
)

type (
	// ForwardRecord 是合并转发记录的平台无关结构（event.ForwardRecord 别名）。
	ForwardRecord = event.ForwardRecord
	// ForwardNode 是合并转发记录中的单条子消息（event.ForwardNode 别名）。
	ForwardNode = event.ForwardNode
	// ForwardKind 是条目语义类型（event.ForwardNodeKind 别名）。
	ForwardKind = event.ForwardNodeKind
)

const (
	ForwardKindQuote  = event.ForwardKindQuote
	ForwardKindRecord = event.ForwardKindRecord
)

// parallelMessage 是 103 引用消息的并行视图（#882）。
type parallelMessage struct {
	MsgNodes []parallelMsgNode `json:"msg_nodes"`
}

type parallelMsgNode struct {
	MessageType int    `json:"message_type"`
	Content     string `json:"content"`
}

// forwardNodeEmpty 报告节点是否不含任何有效内容（用于跳过空块）。
func forwardNodeEmpty(n ForwardNode) bool {
	return len(n.Segments) == 0 && n.Sender.DisplayName == "" && n.Kind == "" && len(n.Related) == 0
}

// forwardKindFromLabel 将渲染文本中的 [消息类型] 标签映射为统一条目类型；
// 未知标签原样保留（平台渲染变体兜底）。
func forwardKindFromLabel(v string) event.ForwardNodeKind {
	switch v {
	case "引用消息":
		return event.ForwardKindQuote
	case "合并转发消息":
		return event.ForwardKindRecord
	default:
		return event.ForwardNodeKind(v)
	}
}

// fwdLine 是预处理后的单行：前导空格数 + 去缩进文本（去尾随空白）。
type fwdLine struct {
	indent int
	text   string
}

// splitForwardLines 按行拆分渲染文本并计算缩进。
func splitForwardLines(content string) []fwdLine {
	raws := strings.Split(content, "\n")
	lines := make([]fwdLine, 0, len(raws))
	for _, raw := range raws {
		raw = strings.TrimRight(raw, "\r")
		trimmed := strings.TrimLeft(raw, " ")
		lines = append(lines, fwdLine{
			indent: len(raw) - len(trimmed),
			text:   strings.TrimRight(trimmed, " \t"),
		})
	}
	return lines
}

var (
	// qqForwardHeaderRe 匹配记录分块头（"=== 消息 1 ==="）。
	qqForwardHeaderRe = regexp.MustCompile(`^===\s*消息\s*\d+\s*===\s*$`)
	// qqForwardSubHeaderRe 匹配 [关联消息] 子条目头（"--- 第1条 ---"）。
	qqForwardSubHeaderRe = regexp.MustCompile(`^---\s*第\s*\d+\s*条\s*---\s*$`)
	// qqForwardTitleRe 匹配记录标题行（"[月莫法师和蕾米莉亚的聊天记录]"）。
	qqForwardTitleRe = regexp.MustCompile(`^\[(.+)\]$`)
	// qqForwardFieldRe 匹配条目字段行。
	qqForwardFieldRe = regexp.MustCompile(`^\[(消息内容|发送者|消息类型|附件\d+|关联消息)\]\s*(.*)$`)
	// qqForwardAttFieldRe 匹配附件行字段键（类型/文件名/尺寸/大小/URL）。
	qqForwardAttFieldRe = regexp.MustCompile(`(类型|文件名|尺寸|大小|URL):`)
	// qqForwardDimsRe 匹配附件尺寸（"600x503"）。
	qqForwardDimsRe = regexp.MustCompile(`^(\d+)x(\d+)$`)
	// qqForwardSizeRe 匹配附件大小（"30.8KB"、"1024B"）。
	qqForwardSizeRe = regexp.MustCompile(`^([\d.]+)\s*(B|KB|MB|GB)$`)
)

// isForwardHeader 报告文本是否为任一种条目头。
func isForwardHeader(text string) bool {
	return qqForwardHeaderRe.MatchString(text) || qqForwardSubHeaderRe.MatchString(text)
}

// fwdParser 是行流上的递归下降解析器。
type fwdParser struct {
	lines []fwdLine
	pos   int
	nodes int
}

func (p *fwdParser) addNode(n ForwardNode) bool {
	if p.nodes >= maxForwardRecordNodes {
		return false
	}
	p.nodes++
	return true
}

// parseForwardRecord 将扁平渲染的聊天记录文本解析为 ForwardRecord。
//
// 严格校验：必须出现至少一个 `=== 消息 N ===` 分块且至少还原出一条非空子消息，
// 普通聊天文本不会误判为记录。
func parseForwardRecord(content string) (*ForwardRecord, bool) {
	p := &fwdParser{lines: splitForwardLines(content)}
	rec := &ForwardRecord{}
	// 标题：首个 === 块之前的 `[...]` 行（形态 B 无标题行，直接命中块头）
	for p.pos < len(p.lines) {
		ln := p.lines[p.pos]
		if ln.indent == 0 && qqForwardHeaderRe.MatchString(ln.text) {
			break
		}
		if rec.Title == "" {
			if m := qqForwardTitleRe.FindStringSubmatch(ln.text); m != nil {
				rec.Title = strings.TrimSpace(m[1])
			}
		}
		p.pos++
	}
	// 块：=== 消息 N ===（缩进 0），块间的空行/杂行跳过
	for p.pos < len(p.lines) {
		ln := p.lines[p.pos]
		if ln.indent != 0 || !qqForwardHeaderRe.MatchString(ln.text) {
			p.pos++
			continue
		}
		if node := p.parseEntry(ln.indent, 0); !forwardNodeEmpty(node) && p.addNode(node) {
			rec.Nodes = append(rec.Nodes, node)
		}
	}
	if len(rec.Nodes) == 0 {
		return nil, false
	}
	return rec, true
}

// parseEntry 解析单个条目（p.pos 处须为 headerIndent 缩进的条目头）。
//
// 条目 = 头行 + 字段行（缩进由首个字段行确定）+ 可选 [关联消息] 子条目树
// （子条目头与字段同缩进，子条目字段逐层 +4）+ 多行正文连续行。
// 在兄弟/上层条目头或反缩进处停止（不消费）。
func (p *fwdParser) parseEntry(headerIndent, depth int) ForwardNode {
	p.pos++ // 消费条目头
	node := ForwardNode{}
	var text strings.Builder
	textStarted := false
	fieldIndent := -1
	sawRelated := false
	for p.pos < len(p.lines) {
		ln := p.lines[p.pos]
		// [关联消息] 之后的 --- 子条目：递归收集（须先于条目头判断，
		// 否则与父条目同缩进的子条目头会被误判为兄弟）
		if sawRelated && qqForwardSubHeaderRe.MatchString(ln.text) &&
			(fieldIndent == -1 || ln.indent >= fieldIndent) {
			if depth < maxForwardRecordDepth {
				node.Related = append(node.Related, p.parseSubEntries(ln.indent, depth+1)...)
			}
			sawRelated = false // [关联消息] 至多一个，其后同缩进头属兄弟层级
			continue
		}
		if isForwardHeader(ln.text) && ln.indent <= headerIndent {
			break // 下一个兄弟/上层条目
		}
		if fieldIndent == -1 {
			fieldIndent = ln.indent
		}
		if m := qqForwardFieldRe.FindStringSubmatch(ln.text); m != nil && ln.indent == fieldIndent {
			switch m[1] {
			case "消息内容":
				textStarted = true
				if v := strings.TrimSpace(m[2]); v != "" {
					text.WriteString(v)
					text.WriteString("\n")
				}
			case "发送者":
				node.Sender = event.User{DisplayName: strings.TrimSpace(m[2])}
			case "消息类型":
				node.Kind = forwardKindFromLabel(strings.TrimSpace(m[2]))
			case "关联消息":
				sawRelated = true
			default: // 附件N
				if seg, ok := parseForwardAttachment(m[2]); ok {
					node.Segments = append(node.Segments, seg)
				}
			}
			p.pos++
			continue
		}
		if ln.indent < fieldIndent {
			break // 反缩进：属于上层条目
		}
		// 连续行：并入正文（多行消息内容）；空行仅在正文已开始时保留
		if !isForwardHeader(ln.text) {
			if ln.text == "" {
				if textStarted {
					text.WriteString("\n")
				}
			} else {
				textStarted = true
				text.WriteString(ln.text)
				text.WriteString("\n")
			}
		}
		p.pos++
	}
	if t := strings.TrimSpace(text.String()); t != "" {
		// 正文在字段解析期后置收集，统一插到媒体段之前；记录内正文同样解析
		// 内联 face 标记，避免 <faceType=...> 元数据泄漏到文本段（#879/#882）。
		textSegs := qqContentSegments(t, nil)
		if len(textSegs) == 0 {
			textSegs = []event.Segment{{Type: event.SegmentText, Text: t}}
		}
		node.Segments = append(textSegs, node.Segments...)
	}
	return node
}

// parseSubEntries 解析 indent 缩进处的连续 --- 子条目（[关联消息] 内容）。
func (p *fwdParser) parseSubEntries(indent, depth int) []ForwardNode {
	var out []ForwardNode
	for p.pos < len(p.lines) {
		ln := p.lines[p.pos]
		if ln.indent != indent || !qqForwardSubHeaderRe.MatchString(ln.text) {
			break
		}
		if node := p.parseEntry(indent, depth); !forwardNodeEmpty(node) && p.addNode(node) {
			out = append(out, node)
		}
	}
	return out
}

// normalizeForwardRecord 识别形态 B（被引用记录的包裹渲染）并解包：
// 单块单条目、条目带 [消息类型] 标记、无发送者、仅一段括号标题文本且携带
// [关联消息] 时，该条目即记录摘要，Related 才是记录的实际消息。
func normalizeForwardRecord(rec *ForwardRecord) *ForwardRecord {
	if len(rec.Nodes) != 1 {
		return rec
	}
	n := rec.Nodes[0]
	if n.Kind == "" || len(n.Related) == 0 || n.Sender.DisplayName != "" || len(n.Segments) != 1 ||
		n.Segments[0].Type != event.SegmentText {
		return rec
	}
	inner := n.Segments[0].Text
	if m := qqForwardTitleRe.FindStringSubmatch(inner); m != nil {
		inner = strings.TrimSpace(m[1])
	}
	return &ForwardRecord{Title: inner, Nodes: n.Related}
}

// forwardSegment 将合并转发扁平文本解析为 SegmentForward 段。
func forwardSegment(content string) (event.Segment, bool) {
	rec, ok := parseForwardRecord(content)
	if !ok {
		return event.Segment{}, false
	}
	return forwardRecordSegment(normalizeForwardRecord(rec)), true
}

// forwardRecordSegment 将解析结果包装为 SegmentForward 段。
func forwardRecordSegment(rec *ForwardRecord) event.Segment {
	extra := map[string]jsonx.RawMessage{}
	if raw, err := jsonx.Marshal(rec); err == nil {
		extra[event.SegmentExtraForwardNodes] = jsonx.RawMessage(raw)
	}
	if raw, err := jsonx.Marshal(rec.Title); err == nil {
		extra[event.SegmentExtraTitle] = jsonx.RawMessage(raw)
	}
	if raw, err := jsonx.Marshal(forwardSummary(rec)); err == nil {
		extra[event.SegmentExtraSummary] = jsonx.RawMessage(raw)
	}
	return event.Segment{Type: event.SegmentForward, Extra: extra}
}

// quotedForwardRecord 从 103 引用消息的 msg_elements / parallel_message 中
// 提取被引用的合并转发记录（被引用消息为 102）。
//
// 取数顺序：优先 msg_elements[0]（与 103 纯文本引用的被引用消息位置一致，
// 实测该元素可能不携带 message_type 字段），兜底扫 parallel_message.msg_nodes
// 中的 102 节点。未标 message_type=102 时，内容仍满足严格记录格式（有标题
// 或形态 B 包裹结构）则同样接受，防止官方渲染变体漏解析。
func quotedForwardRecord(elements []msgElement, parallel parallelMessage) *ForwardRecord {
	if len(elements) > 0 {
		first := elements[0]
		if rec := quotedRecordFromText(first.Content, first.MessageType == 102); rec != nil {
			return rec
		}
	}
	for _, n := range parallel.MsgNodes {
		if rec := quotedRecordFromText(n.Content, n.MessageType == 102); rec != nil {
			return rec
		}
	}
	return nil
}

// quotedRecordFromText 从被引用元素的 content 提取记录；marked 表示元素显式
// 标记 message_type=102。无标记时要求解析结果带标题，防普通文本误判。
func quotedRecordFromText(content string, marked bool) *ForwardRecord {
	if strings.TrimSpace(content) == "" {
		return nil
	}
	rec, ok := parseForwardRecord(content)
	if !ok {
		return nil
	}
	rec = normalizeForwardRecord(rec)
	if !marked && rec.Title == "" {
		return nil
	}
	return rec
}

// forwardSummary 生成转发记录摘要（跨平台降级用）：前 3 条子消息的单行预览，
// 超出时附总条数。
func forwardSummary(rec *ForwardRecord) string {
	const maxPreview = 3
	var lines []string
	for i, n := range rec.Nodes {
		if i == maxPreview {
			lines = append(lines, fmt.Sprintf("… 共 %d 条消息", len(rec.Nodes)))
			break
		}
		if p := forwardPreview(n); p != "" {
			lines = append(lines, p)
		}
	}
	return strings.Join(lines, "\n")
}

// forwardPreview 生成子消息的单行预览：发送者 + 首个内容段摘要。
func forwardPreview(n ForwardNode) string {
	for _, s := range n.Segments {
		var desc string
		switch s.Type {
		case event.SegmentText:
			if t := strings.TrimSpace(s.Text); t != "" {
				desc = truncateForwardText(t, 32)
			}
		case event.SegmentImage:
			desc = "[图片]"
		case event.SegmentAudio:
			desc = "[语音]"
		case event.SegmentVideo:
			desc = "[视频]"
		case event.SegmentFile:
			desc = "[文件]"
		default:
			continue
		}
		if desc == "" {
			continue
		}
		return forwardPreviewJoin(n, desc)
	}
	if n.Kind != "" && len(n.Related) > 0 {
		return forwardPreviewJoin(n, forwardKindLabel(n.Kind))
	}
	return n.Sender.DisplayName
}

// forwardKindLabel 将统一条目类型映射为降级摘要中的可读标记。
func forwardKindLabel(k event.ForwardNodeKind) string {
	switch k {
	case event.ForwardKindQuote:
		return "[引用消息]"
	case event.ForwardKindRecord:
		return "[嵌套聊天记录]"
	default:
		return "[" + string(k) + "]"
	}
}

// forwardPreviewJoin 以发送者昵称为前缀拼接预览片段。
func forwardPreviewJoin(n ForwardNode, desc string) string {
	if n.Sender.DisplayName == "" {
		return desc
	}
	return n.Sender.DisplayName + ": " + desc
}

// truncateForwardText 按 rune 截断文本，超长补省略号。
func truncateForwardText(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "…"
}

// parseForwardAttachment 解析 [附件N] 行字段串并归一化为 event.Segment。
//
// 字段以已知键定位切片（文件名可含空格，不能按空白分词）：
//
//	类型:图片 文件名:AA.png 尺寸:600x503 大小:30.8KB URL:https://...
//
// 图片/视频尺寸写入 Extra["width"]/["height"]（JSON 数字）；MIME 按扩展名推断。
func parseForwardAttachment(rest string) (event.Segment, bool) {
	type forwardAttachment struct {
		kind          event.SegmentType
		name, url     string
		mime          string
		width, height int
		size          int64
	}
	var att forwardAttachment
	locs := qqForwardAttFieldRe.FindAllStringSubmatchIndex(rest, -1)
	if len(locs) == 0 {
		return event.Segment{}, false
	}
	for i, loc := range locs {
		key := rest[loc[2]:loc[3]]
		end := len(rest)
		if i+1 < len(locs) {
			end = locs[i+1][0]
		}
		val := strings.TrimSpace(rest[loc[1]:end])
		switch key {
		case "类型":
			att.kind = forwardAttachmentSegmentType(val)
		case "文件名":
			att.name = val
		case "尺寸":
			if m := qqForwardDimsRe.FindStringSubmatch(val); m != nil {
				att.width, _ = strconv.Atoi(m[1])
				att.height, _ = strconv.Atoi(m[2])
			}
		case "大小":
			att.size = parseForwardSize(val)
		case "URL":
			att.url = val
		}
	}
	if att.url == "" && att.name == "" {
		return event.Segment{}, false
	}
	if att.kind == "" {
		att.kind = event.SegmentFile
	}
	if ext := strings.ToLower(filepathExt(att.name)); ext != "" {
		if mime := mimeForExt(ext); mime != "application/octet-stream" {
			att.mime = mime
		}
	}
	seg := event.Segment{
		Type: att.kind,
		URL:  att.url,
		Name: att.name,
		MIME: att.mime,
		Size: att.size,
	}
	if att.width > 0 || att.height > 0 {
		seg.Extra = map[string]jsonx.RawMessage{}
		if att.width > 0 {
			seg.Extra["width"] = jsonx.RawMessage(strconv.Itoa(att.width))
		}
		if att.height > 0 {
			seg.Extra["height"] = jsonx.RawMessage(strconv.Itoa(att.height))
		}
	}
	return seg, true
}

// filepathExt 是 filepath.Ext 的薄封装，便于测试与复用。
func filepathExt(name string) string {
	if i := strings.LastIndexByte(name, '.'); i >= 0 {
		return name[i:]
	}
	return ""
}

// forwardAttachmentSegmentType 将附件行“类型”值映射为媒体段类型。
func forwardAttachmentSegmentType(v string) event.SegmentType {
	switch v {
	case "图片":
		return event.SegmentImage
	case "视频":
		return event.SegmentVideo
	case "语音", "音频":
		return event.SegmentAudio
	default:
		return event.SegmentFile
	}
}

// parseForwardSize 将附件大小字符串换算为近似字节数（"30.8KB" → 31539）。
func parseForwardSize(v string) int64 {
	m := qqForwardSizeRe.FindStringSubmatch(strings.ToUpper(strings.TrimSpace(v)))
	if m == nil {
		return 0
	}
	f, err := strconv.ParseFloat(m[1], 64)
	if err != nil {
		return 0
	}
	switch m[2] {
	case "KB":
		f *= 1024
	case "MB":
		f *= 1024 * 1024
	case "GB":
		f *= 1024 * 1024 * 1024
	}
	return int64(f)
}
