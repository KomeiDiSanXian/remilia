package scheduler

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// cronHorizonYears 是 Next 搜索下一次触发时间的上限。
//
// 合法但永远不会触发的表达式（例如 2 月 31 日）会在这个范围内找不到候选，
// AddCron 会返回错误而不是静默注册一个永不执行的任务。
const cronHorizonYears = 5

// Cron 是解析后的 5 段 cron 表达式（分 时 日 月 周）。
//
// 支持 *、n、a-b、*/n、a-b/n、逗号列表以及 a/n（等价于 a-最大值/n）。
// 周日既可写 0 也可写 7。日（day-of-month）与周（day-of-week）同时受限时
// 采用 Vixie cron 的“或”语义：两者任一匹配即触发。
type Cron struct {
	expr string

	minute uint64
	hour   uint64
	dom    uint64
	month  uint64
	dow    uint64

	domStar bool
	dowStar bool
}

type cronField struct {
	bits uint64
	star bool
}

var cronFieldNames = [...]string{
	"minute",
	"hour",
	"day of month",
	"month",
	"day of week",
}

// ParseCron 解析标准 5 段 cron 表达式。
func ParseCron(expr string) (*Cron, error) {
	fields := strings.Fields(expr)
	if len(fields) != 5 {
		return nil, fmt.Errorf("scheduler: cron %q: expected 5 fields (minute hour day-of-month month day-of-week), got %d", expr, len(fields))
	}
	minute, err := parseCronField(fields[0], cronFieldNames[0], 0, 59, nil)
	if err != nil {
		return nil, cronFieldError(expr, 1, cronFieldNames[0], err)
	}
	hour, err := parseCronField(fields[1], cronFieldNames[1], 0, 23, nil)
	if err != nil {
		return nil, cronFieldError(expr, 2, cronFieldNames[1], err)
	}
	dom, err := parseCronField(fields[2], cronFieldNames[2], 1, 31, nil)
	if err != nil {
		return nil, cronFieldError(expr, 3, cronFieldNames[2], err)
	}
	month, err := parseCronField(fields[3], cronFieldNames[3], 1, 12, nil)
	if err != nil {
		return nil, cronFieldError(expr, 4, cronFieldNames[3], err)
	}
	dow, err := parseCronField(fields[4], cronFieldNames[4], 0, 7, func(v int) int {
		// 标准 cron 允许 0 和 7 都表示周日。
		if v == 7 {
			return 0
		}
		return v
	})
	if err != nil {
		return nil, cronFieldError(expr, 5, cronFieldNames[4], err)
	}
	return &Cron{
		expr:    strings.Join(fields, " "),
		minute:  minute.bits,
		hour:    hour.bits,
		dom:     dom.bits,
		month:   month.bits,
		dow:     dow.bits,
		domStar: dom.star,
		dowStar: dow.star,
	}, nil
}

func cronFieldError(expr string, index int, name string, err error) error {
	return fmt.Errorf("scheduler: cron %q: field %d (%s): %w", expr, index, name, err)
}

func parseCronField(raw, name string, min, max int, normalize func(int) int) (cronField, error) {
	if raw == "" {
		return cronField{}, fmt.Errorf("field %s is empty", name)
	}
	out := cronField{star: raw == "*"}
	for _, part := range strings.Split(raw, ",") {
		if part == "" {
			return cronField{}, fmt.Errorf("empty list element in %q", raw)
		}
		if err := parseCronPart(part, &out.bits, min, max, normalize); err != nil {
			return cronField{}, fmt.Errorf("%q: %w", part, err)
		}
	}
	if out.bits == 0 {
		return cronField{}, fmt.Errorf("no values selected")
	}
	return out, nil
}

func parseCronPart(part string, bits *uint64, min, max int, normalize func(int) int) error {
	body := part
	step := 1
	if strings.Contains(part, "/") {
		pieces := strings.Split(part, "/")
		if len(pieces) != 2 || pieces[0] == "" || pieces[1] == "" {
			return fmt.Errorf("invalid step syntax, expected <field>/<step>")
		}
		body = pieces[0]
		n, err := strconv.Atoi(pieces[1])
		if err != nil || n <= 0 {
			return fmt.Errorf("step %q must be a positive integer", pieces[1])
		}
		step = n
	}

	var lo, hi int
	switch {
	case body == "*":
		lo, hi = min, max
	case strings.Contains(body, "-"):
		pieces := strings.Split(body, "-")
		if len(pieces) != 2 || pieces[0] == "" || pieces[1] == "" {
			return fmt.Errorf("invalid range, expected <start>-<end>")
		}
		start, err := parseCronValue(pieces[0], min, max)
		if err != nil {
			return fmt.Errorf("range start: %w", err)
		}
		end, err := parseCronValue(pieces[1], min, max)
		if err != nil {
			return fmt.Errorf("range end: %w", err)
		}
		if start > end {
			return fmt.Errorf("range start %d is greater than end %d", start, end)
		}
		lo, hi = start, end
	default:
		value, err := parseCronValue(body, min, max)
		if err != nil {
			return err
		}
		lo, hi = value, value
		if step != 1 {
			// a/n 表示从 a 开始按 n 递增到字段上限。
			hi = max
		}
	}

	for value := lo; value <= hi; value += step {
		normalized := value
		if normalize != nil {
			normalized = normalize(value)
		}
		*bits |= uint64(1) << uint(normalized)
	}
	return nil
}

func parseCronValue(raw string, min, max int) (int, error) {
	if raw == "" {
		return 0, fmt.Errorf("value is empty")
	}
	for _, r := range raw {
		if r < '0' || r > '9' {
			return 0, fmt.Errorf("value %q is not a number", raw)
		}
	}
	value, err := strconv.Atoi(raw)
	if err != nil {
		return 0, fmt.Errorf("value %q is not a number", raw)
	}
	if value < min || value > max {
		return 0, fmt.Errorf("value %d out of range %d-%d", value, min, max)
	}
	return value, nil
}

// Expression 返回原始表达式。
func (c *Cron) Expression() string {
	if c == nil {
		return ""
	}
	return c.expr
}

// String 返回原始表达式。
func (c *Cron) String() string {
	return c.Expression()
}

// Next 返回严格晚于 after 的下一次触发时间。
//
// 计算使用 after 所在的时区；找不到候选时返回零值。结果精确到分钟。
func (c *Cron) Next(after time.Time) time.Time {
	if c == nil {
		return time.Time{}
	}
	loc := after.Location()
	// 从下一分钟开始找，保证严格晚于 after（同一分钟不重复触发）。
	t := after.Truncate(time.Minute).Add(time.Minute)
	limit := t.AddDate(cronHorizonYears, 0, 0)
	for !t.After(limit) {
		if c.month&(uint64(1)<<uint(t.Month())) == 0 {
			t = time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, loc).AddDate(0, 1, 0)
			continue
		}
		if !c.matchesDay(t) {
			t = time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, loc).AddDate(0, 0, 1)
			continue
		}
		if c.hour&(uint64(1)<<uint(t.Hour())) == 0 {
			// 当前小时不匹配，跳到下一小时整点。
			t = time.Date(t.Year(), t.Month(), t.Day(), t.Hour()+1, 0, 0, 0, loc)
			continue
		}
		if c.minute&(uint64(1)<<uint(t.Minute())) == 0 {
			t = t.Add(time.Minute)
			continue
		}
		return t
	}
	return time.Time{}
}

func (c *Cron) matchesDay(t time.Time) bool {
	domMatch := c.dom&(uint64(1)<<uint(t.Day())) != 0
	dowMatch := c.dow&(uint64(1)<<uint(int(t.Weekday()))) != 0
	switch {
	case c.domStar && c.dowStar:
		return true
	case c.domStar:
		return dowMatch
	case c.dowStar:
		return domMatch
	default:
		// Vixie cron：日与周同时受限时取“或”。
		return domMatch || dowMatch
	}
}
