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

const maxSSELineBytes = maxResponseBytes

// sseFrame 是解析出的一个 Server-Sent Events 事件帧。
type sseFrame struct {
	Event string
	Data  string
	ID    string
}

// sseDecoder 是确定性的、单 goroutine 的 SSE 解析器。
//
// 它不启动后台 goroutine，按行读取并限制单行/单帧大小（maxSSELineBytes），
// 支持任意网络分片、CRLF/LF、注释/event/id/retry 字段、多行 data 合并；
// 空行分发事件，EOF 时若已有 data 行也会确定性分发最后一个事件。
type sseDecoder struct {
	r        *bufio.Reader
	maxLine  int
	event    string
	id       string
	data     []string
	dataSize int
	eof      bool
}

func newSSEDecoder(r io.Reader) *sseDecoder {
	return &sseDecoder{
		r:       bufio.NewReaderSize(r, 32*1024),
		maxLine: maxSSELineBytes,
	}
}

var errSSELineTooLong = errors.New("ai: sse line exceeds size limit: token too long")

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
				if frames, ok := d.dispatch(); ok {
					return frames, nil
				}
				return sseFrame{}, io.EOF
			}
			return sseFrame{}, err
		}
		if line == "" {
			if frame, ok := d.dispatch(); ok {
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

func (d *sseDecoder) readLine() (string, error) {
	var buf []byte
	for {
		frag, err := d.r.ReadSlice('\n')
		if len(buf)+len(frag) > d.maxLine+2 {
			return "", errSSELineTooLong
		}
		buf = append(buf, frag...)
		switch {
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		case err == nil:
			return trimSSELineEnding(buf), nil
		case errors.Is(err, io.EOF):
			if len(buf) == 0 {
				return "", io.EOF
			}
			return trimSSELineEnding(buf), nil
		default:
			return "", fmt.Errorf("ai: sse read: %w", err)
		}
	}
}

func trimSSELineEnding(buf []byte) string {
	if n := len(buf); n > 0 && buf[n-1] == '\n' {
		buf = buf[:n-1]
	}
	if n := len(buf); n > 0 && buf[n-1] == '\r' {
		buf = buf[:n-1]
	}
	return string(buf)
}
