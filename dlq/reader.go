package dlq

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

// DefaultMaxLineBytes 是 JSONL 单行默认上限；超过时返回 ErrLineTooLarge。
const DefaultMaxLineBytes = 8 << 20

var (
	// ErrLineTooLarge 表示 JSONL 单行超过读取上限。
	ErrLineTooLarge = errors.New("dlq: record line too large")
	// ErrMalformed 表示 JSONL 记录缺少必要字段或 JSON 非法。
	ErrMalformed = errors.New("dlq: malformed record")
	// ErrRecordIDMissing 表示 redrive 选择器指定的记录 ID 不存在。
	ErrRecordIDMissing = errors.New("dlq: record id not found")
	// ErrAlreadyRedriven 表示该记录已有完成的 redrive 标记。
	ErrAlreadyRedriven = errors.New("dlq: record already redriven")
)

// LineError 携带出错行号（1-based）与字节偏移，便于运维定位损坏行。
type LineError struct {
	Line   int
	Offset int64
	Err    error
}

func (e *LineError) Error() string {
	if e == nil {
		return ""
	}
	return fmt.Sprintf("dlq: line %d (offset %d): %v", e.Line, e.Offset, e.Err)
}

func (e *LineError) Unwrap() error { return e.Err }

// ScanOptions 控制 ScanFile/ScanReader 的流式读取。
type ScanOptions struct {
	// MaxLineBytes 限制单行大小；<=0 使用 DefaultMaxLineBytes。
	MaxLineBytes int
	// OnRecord 接收每条有效记录；返回错误会中止扫描。
	OnRecord func(Record) error
	// OnTornTail 在遇到无换行结尾的撕裂尾行时调用（可选）。
	OnTornTail func(line int, offset int64)
}

// ScanStats 是流式读取统计。
type ScanStats struct {
	Records    int   `json:"records"`
	Bytes      int64 `json:"bytes"`
	TornTail   bool  `json:"torn_tail"`
	TornLine   int   `json:"torn_line,omitempty"`
	TornOffset int64 `json:"torn_offset,omitempty"`
}

// ScanFile 以流式、有界内存方式读取 handler DLQ JSONL 文件。
//
// 并发追加期间读取到 EOF 即停止；末尾没有换行符的撕裂行会被忽略并记录
// OnTornTail，之前的完整记录全部保留。完整但畸形/超限的行返回带行号与偏移的
// *LineError（errors.Is 可识别 ErrMalformed/ErrLineTooLarge）。
func ScanFile(ctx context.Context, path string, opts ScanOptions) (ScanStats, error) {
	if strings.TrimSpace(path) == "" {
		return ScanStats{}, errors.New("dlq: path is required")
	}
	f, err := os.Open(path)
	if err != nil {
		return ScanStats{}, err
	}
	defer func() { _ = f.Close() }()
	return ScanReader(ctx, f, opts)
}

// ScanReader 是 ScanFile 的 io.Reader 版本（用于并发追加/分块读取测试）。
func ScanReader(ctx context.Context, r io.Reader, opts ScanOptions) (ScanStats, error) {
	if r == nil {
		return ScanStats{}, errors.New("dlq: reader is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	maxLine := opts.MaxLineBytes
	if maxLine <= 0 {
		maxLine = DefaultMaxLineBytes
	}
	br := bufio.NewReaderSize(r, 64<<10)
	var (
		stats   ScanStats
		lineNo  int
		offset  int64
		lineBuf []byte
	)
	for {
		if err := ctx.Err(); err != nil {
			return stats, err
		}
		chunk, readErr := br.ReadSlice('\n')
		if len(chunk) > 0 {
			lineBuf = append(lineBuf, chunk...)
			if len(lineBuf) > maxLine {
				lineNo++
				return stats, &LineError{Line: lineNo, Offset: offset, Err: fmt.Errorf("%w: line exceeds %d bytes", ErrLineTooLarge, maxLine)}
			}
		}
		if errors.Is(readErr, bufio.ErrBufferFull) {
			continue
		}
		complete := errors.Is(readErr, nil)
		atEOF := errors.Is(readErr, io.EOF)
		if readErr != nil && !complete && !atEOF {
			lineNo++
			return stats, &LineError{Line: lineNo, Offset: offset, Err: readErr}
		}
		if len(lineBuf) == 0 && atEOF {
			break
		}
		lineStart := offset
		offset += int64(len(lineBuf))
		lineNo++
		if !complete && atEOF {
			// 无换行结尾：视为写到一半的撕裂尾行（并发追加/crash），不解析也不报错。
			stats.TornTail = true
			stats.TornLine = lineNo
			stats.TornOffset = lineStart
			if opts.OnTornTail != nil {
				opts.OnTornTail(lineNo, lineStart)
			}
			break
		}
		trimmed := bytes.TrimSpace(lineBuf)
		lineBuf = lineBuf[:0]
		if len(trimmed) == 0 {
			if atEOF {
				break
			}
			continue
		}
		rec, err := decodeRecord(trimmed)
		if err != nil {
			return stats, &LineError{Line: lineNo, Offset: lineStart, Err: err}
		}
		stats.Records++
		stats.Bytes += int64(len(trimmed))
		if opts.OnRecord != nil {
			if err := opts.OnRecord(rec); err != nil {
				return stats, err
			}
		}
		if atEOF {
			break
		}
	}
	return stats, nil
}

func decodeRecord(line []byte) (Record, error) {
	var rec Record
	if err := jsonx.Unmarshal(line, &rec); err != nil {
		return Record{}, fmt.Errorf("%w: invalid JSON: %v", ErrMalformed, err)
	}
	if rec.Time.IsZero() {
		return Record{}, fmt.Errorf("%w: time is required", ErrMalformed)
	}
	if rec.Event.IsZero() {
		return Record{}, fmt.Errorf("%w: event is required", ErrMalformed)
	}
	if strings.TrimSpace(rec.Error) == "" {
		return Record{}, fmt.Errorf("%w: error is required", ErrMalformed)
	}
	if rec.ID == "" {
		rec.ID = DeriveRecordID(rec)
	}
	return rec, nil
}

// DeriveRecordID 根据记录内容（时间、事件、错误、handler）生成确定性 ID。
func DeriveRecordID(rec Record) string {
	canonical := struct {
		Time    time.Time   `json:"time"`
		Event   event.Event `json:"event"`
		Error   string      `json:"error"`
		Handler string      `json:"handler,omitempty"`
	}{
		Time:    rec.Time.UTC(),
		Event:   rec.Event,
		Error:   rec.Error,
		Handler: rec.Handler,
	}
	raw, err := jsonx.Marshal(canonical)
	if err != nil {
		raw = []byte(fmt.Sprintf("%s\x00%s\x00%s", rec.Time.UTC().Format("2006-01-02T15:04:05.999999999Z07:00"), rec.Error, rec.Handler))
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// RedactRecord 返回移除平台扩展（Refs/Segment.Extra）并脱敏已知秘密与常见凭据的副本。
func RedactRecord(rec Record, secrets ...string) Record {
	out := rec
	out.Error = redactText(rec.Error, secrets...)
	out.Handler = redactText(rec.Handler, secrets...)
	out.ID = rec.ID
	out.Event = RedactEvent(rec.Event, secrets...)
	return out
}

// RedactEvent 返回剥离 Refs/Segment.Extra、URL userinfo 并脱敏字符串字段的事件副本。
func RedactEvent(ev event.Event, secrets ...string) event.Event {
	out := ev
	out.Refs = nil
	out.TraceID = redactText(ev.TraceID, secrets...)
	out.NativeID = redactText(ev.NativeID, secrets...)
	out.Chat.Name = redactText(ev.Chat.Name, secrets...)
	out.Chat.UnionID = redactText(ev.Chat.UnionID, secrets...)
	out.Sender.DisplayName = redactText(ev.Sender.DisplayName, secrets...)
	out.Sender.UnionID = redactText(ev.Sender.UnionID, secrets...)
	out.Sender.AvatarURL = redactURL(ev.Sender.AvatarURL)
	out.Caps.Mentions = append([]event.User(nil), ev.Caps.Mentions...)
	for i := range out.Caps.Mentions {
		out.Caps.Mentions[i].AvatarURL = redactURL(out.Caps.Mentions[i].AvatarURL)
	}
	if len(ev.Segments) > 0 {
		out.Segments = make([]event.Segment, len(ev.Segments))
		for i, seg := range ev.Segments {
			seg.Extra = nil
			seg.Text = redactText(seg.Text, secrets...)
			seg.URL = redactURL(seg.URL)
			seg.Name = redactText(seg.Name, secrets...)
			seg.MediaID = redactText(seg.MediaID, secrets...)
			out.Segments[i] = seg
		}
	}
	return out
}

const redactedPlaceholder = "<redacted>"

//pluginlint:allow: immutable redaction regex patterns.
var (
	redactBearerPattern   = regexp.MustCompile(`(?i)bearer\s+[A-Za-z0-9._~+/:=-]+`)
	redactUserinfoPattern = regexp.MustCompile(`://[^/\s:@]+:[^/\s@]+@`)
	redactQueryPattern    = regexp.MustCompile(`(?i)([?&](?:token|access_token|refresh_token|key|api_key|apikey|secret|password|passwd|auth|authorization|signature|sig)=)[^&\s"'<>]+`)
	redactAssignPattern   = regexp.MustCompile(`(?i)(^|[^A-Za-z0-9_])(password|passwd|pwd|secret|token|api[_-]?key|authorization)(["']?\s*[:=]\s*)(["']?)([^"',\s;，；&?#}\]]+)`)
)

func redactText(text string, secrets ...string) string {
	if text == "" {
		return text
	}
	for _, secret := range secrets {
		if secret == "" {
			continue
		}
		text = strings.ReplaceAll(text, secret, redactedPlaceholder)
	}
	text = redactBearerPattern.ReplaceAllString(text, "Bearer "+redactedPlaceholder)
	text = redactUserinfoPattern.ReplaceAllString(text, "://"+redactedPlaceholder+"@")
	text = redactQueryPattern.ReplaceAllString(text, "${1}"+redactedPlaceholder)
	text = redactAssignPattern.ReplaceAllString(text, "${1}${2}${3}${4}"+redactedPlaceholder)
	return text
}

func redactURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	parsed, err := url.Parse(trimmed)
	if err == nil && parsed.Scheme != "" {
		if parsed.User != nil {
			parsed.User = nil
		}
		// 移除查询串可能携带的 token/签名。
		if parsed.RawQuery != "" {
			parsed.RawQuery = ""
			parsed.ForceQuery = false
		}
		return parsed.String()
	}
	text := redactUserinfoPattern.ReplaceAllString(trimmed, "://"+redactedPlaceholder+"@")
	if before, _, ok := strings.Cut(text, "?"); ok {
		text = before
	}
	return redactText(text)
}
