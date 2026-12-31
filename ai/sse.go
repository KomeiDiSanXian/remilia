package ai

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
)

// ErrStreamProtocol 表示流式响应协议错误（截断、缺失终止事件、非法帧等）。
var ErrStreamProtocol = errors.New("ai: stream protocol error")

const (
	maxSSELineBytes        = maxResponseBytes
	maxSSEStreamBytes      = maxResponseBytes
	maxSSEEvents           = 65536
	maxStreamBufferedBytes = maxResponseBytes / 2
)

// sseFrame 是解析出的一个 Server-Sent Events 事件帧。
type sseFrame struct {
	Event string
	Data  string
	ID    string
}

// sseDecoder 是确定性的、单 goroutine 的 SSE 解析器。
//
// 它不启动后台 goroutine，按行读取并限制单行/单帧/累计流大小/事件数量，
// 支持任意网络分片、UTF-8 BOM、CRLF/LF/CR 行结束、注释/event/id/retry 字段、
// 多行 data 合并；空行分发事件，EOF 时若已有 data 行也会确定性分发最后一个事件。
type sseDecoder struct {
	r          *bufio.Reader
	maxLine    int
	maxTotal   int
	maxEvents  int
	event      string
	id         string
	data       []string
	dataSize   int
	totalBytes int
	events     int
	eof        bool
	bomChecked bool
	skipLF     bool
}

func newSSEDecoder(r io.Reader) *sseDecoder {
	return &sseDecoder{
		r:         bufio.NewReaderSize(r, 32*1024),
		maxLine:   maxSSELineBytes,
		maxTotal:  maxSSEStreamBytes,
		maxEvents: maxSSEEvents,
	}
}

var (
	errSSELineTooLong    = fmt.Errorf("%w: sse line exceeds size limit: token too long", ErrStreamProtocol)
	errSSEStreamTooLarge = fmt.Errorf("%w: sse stream exceeds size limit", ErrStreamProtocol)
	errSSETooManyEvents  = fmt.Errorf("%w: sse stream exceeds event limit", ErrStreamProtocol)
)

// Next 返回下一个带 data 的事件帧；流正常结束时返回 io.EOF。
func (d *sseDecoder) Next(ctx context.Context) (sseFrame, error) {
	if d == nil || d.r == nil {
		return sseFrame{}, io.EOF
	}
	for {
		if err := ctx.Err(); err != nil {
			return sseFrame{}, err
		}
		line, err := d.readLine()
		if err != nil {
			if errors.Is(err, io.EOF) {
				if d.eof {
					return sseFrame{}, io.EOF
				}
				d.eof = true
				frame, ok, dispatchErr := d.dispatchFrame()
				if dispatchErr != nil {
					return sseFrame{}, dispatchErr
				}
				if ok {
					return frame, nil
				}
				return sseFrame{}, io.EOF
			}
			return sseFrame{}, err
		}
		if line == "" {
			frame, ok, dispatchErr := d.dispatchFrame()
			if dispatchErr != nil {
				return sseFrame{}, dispatchErr
			}
			if ok {
				return frame, nil
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		field, value, found := strings.Cut(line, ":")
		if !found {
			field, value = line, ""
		} else if strings.HasPrefix(value, " ") {
			value = value[1:]
		}
		switch field {
		case "data":
			if d.dataSize+len(value)+1 > d.maxLine {
				return sseFrame{}, errSSELineTooLong
			}
			d.data = append(d.data, value)
			d.dataSize += len(value) + 1
		case "event":
			d.event = value
		case "id":
			if !strings.ContainsRune(value, 0) {
				d.id = value
			}
		case "retry":
			// retry 字段对本解析器无意义，忽略。
		default:
			// 未知字段与无冒号字段按 SSE 规范忽略。
		}
	}
}

func (d *sseDecoder) dispatchFrame() (sseFrame, bool, error) {
	frame, ok := d.dispatch()
	if !ok {
		return sseFrame{}, false, nil
	}
	d.events++
	if d.maxEvents > 0 && d.events > d.maxEvents {
		return sseFrame{}, false, errSSETooManyEvents
	}
	return frame, true, nil
}

func (d *sseDecoder) dispatch() (sseFrame, bool) {
	event := d.event
	id := d.id
	dataLines := d.data
	dataSize := d.dataSize
	d.event = ""
	d.data = nil
	d.dataSize = 0
	// id 在事件分发后保留（SSE 规范 last-event-id 语义），但这里只读响应，
	// 保留不会影响后续帧的显式 id 覆盖。
	_ = id
	_ = dataSize
	if len(dataLines) == 0 {
		return sseFrame{}, false
	}
	return sseFrame{Event: event, Data: strings.Join(dataLines, "\n"), ID: id}, true
}

// stripBOM 只剥离流开头的一次 UTF-8 BOM；BOM 可被任意分片拆开。
func (d *sseDecoder) stripBOM() {
	if d.bomChecked {
		return
	}
	d.bomChecked = true
	b1, err := d.r.Peek(1)
	if err != nil || len(b1) < 1 || b1[0] != 0xEF {
		return
	}
	b2, err := d.r.Peek(2)
	if err != nil || len(b2) < 2 || b2[1] != 0xBB {
		return
	}
	b3, err := d.r.Peek(3)
	if err != nil || len(b3) < 3 || b3[2] != 0xBF {
		return
	}
	_, _ = d.r.Discard(3)
	d.totalBytes += 3
}

func (d *sseDecoder) readLine() (string, error) {
	d.stripBOM()
	var buf []byte
	for {
		b, err := d.r.ReadByte()
		if err != nil {
			if errors.Is(err, io.EOF) {
				if len(buf) == 0 {
					return "", io.EOF
				}
				return d.finishLine(buf)
			}
			return "", fmt.Errorf("ai: sse read: %w", err)
		}
		d.totalBytes++
		if d.skipLF {
			d.skipLF = false
			if b == '\n' {
				continue
			}
		}
		switch b {
		case '\n':
			return d.finishLine(buf)
		case '\r':
			// CR 或 CRLF 行结束；后续 LF 在下一行开头被跳过。
			d.skipLF = true
			return d.finishLine(buf)
		default:
			if len(buf) >= d.maxLine {
				return "", errSSELineTooLong
			}
			buf = append(buf, b)
		}
	}
}

func (d *sseDecoder) finishLine(buf []byte) (string, error) {
	if d.maxTotal > 0 && d.totalBytes > d.maxTotal {
		return "", errSSEStreamTooLarge
	}
	return string(buf), nil
}
