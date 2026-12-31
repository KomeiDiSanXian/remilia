package scheduler

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata"
)

// cronHorizonYears 是 Next 搜索下一次触发时间的上限。
//
// 合法但永远不会触发的表达式（例如 2 月 31 日）会在这个范围内找不到候选，
// AddCron 会返回错误而不是静默注册一个永不执行的任务。
const cronHorizonYears = 5

// MaxCronJitter 是允许配置的最大 jitter 偏移（24 小时）。
const MaxCronJitter = 24 * time.Hour

// CronOptions 是扩展 cron 解析选项（#431）。
type CronOptions struct {
	// Timezone 是 IANA 时区名（如 Asia/Shanghai、America/New_York）；空值沿用
	// 表达式所在时间的时区（向后兼容 5 段 cron）。
	Timezone string
	// Jitter 是触发时间偏移上限；0 表示不抖动。偏移是 [0, Jitter] 内由表达式、
	// 触发时间与 JitterSeed 决定的确定性值，便于测试与回放。
	Jitter time.Duration
	// JitterSeed 是 jitter 哈希种子；相同表达式/触发时间/种子得到相同偏移。
	JitterSeed uint64
}

// Cron 是解析后的 cron 表达式。
//
// 支持：
//   - 标准 5 段（分 时 日 月 周）；
//   - 可选 6 段（秒 分 时 日 月 周）；
//   - 命名描述符 @yearly/@annually/@monthly/@weekly/@daily/@midnight/@hourly；
//   - 前缀 CRON_TZ=<IANA> 或 TZ=<IANA>，或通过 CronOptions.Timezone 指定；
//   - *、n、a-b、*/n、a-b/n、逗号列表以及 a/n；周日可写 0 或 7。
//
// 日（day-of-month）与周（day-of-week）同时受限时采用 Vixie cron 的“或”语义。
// DST 语义（#431）：
//   - 春季跳变造成的不存在本地时间（gap）会被跳过，不会在跳变后补跑；
//   - 秋季回拨造成的重复本地时间（fold）会在两个绝对时刻各触发一次。
//     这是按绝对时间线枚举的确定性结果，跨平台由内嵌 IANA 时区库保证一致。
type Cron struct {
	loc        *time.Location
	expr       string
	second     uint64
	minute     uint64
	hour       uint64
	dom        uint64
	month      uint64
	dow        uint64
	jitter     time.Duration
	jitterSeed uint64
	hasSeconds bool
	domStar    bool
	dowStar    bool
}

type cronField struct {
	bits uint64
	star bool
}

var cronSecondFieldNames = [...]string{
	"second",
	"minute",
	"hour",
	"day of month",
	"month",
	"day of week",
}

var cronDescriptors = map[string]string{
	"@yearly":   "0 0 0 1 1 *",
	"@annually": "0 0 0 1 1 *",
	"@monthly":  "0 0 0 1 * *",
	"@weekly":   "0 0 0 * * 0",
	"@daily":    "0 0 0 * * *",
	"@midnight": "0 0 0 * * *",
	"@hourly":   "0 0 * * * *",
}

// ParseCron 解析 5 段/6 段 cron 表达式或命名描述符。
func ParseCron(expr string) (*Cron, error) {
	return ParseCronWithOptions(expr, CronOptions{})
}

// ParseCronWithOptions 解析 cron 表达式并应用时区/jitter 选项。
func ParseCronWithOptions(expr string, opts CronOptions) (*Cron, error) {
	if opts.Jitter < 0 {
		return nil, fmt.Errorf("scheduler: cron %q: jitter %s must not be negative", expr, opts.Jitter)
	}
	if opts.Jitter > MaxCronJitter {
		return nil, fmt.Errorf("scheduler: cron %q: jitter %s exceeds maximum %s", expr, opts.Jitter, MaxCronJitter)
	}
	var loc *time.Location
	if strings.TrimSpace(opts.Timezone) != "" {
		var err error
		loc, err = LoadCronLocation(strings.TrimSpace(opts.Timezone))
		if err != nil {
			return nil, fmt.Errorf("scheduler: cron %q: %w", expr, err)
		}
	}

	trimmed := strings.TrimSpace(expr)
	if trimmed == "" {
		return nil, fmt.Errorf("scheduler: cron %q: expected 5 fields (minute hour day-of-month month day-of-week), got 0", expr)
	}
	if strings.HasPrefix(trimmed, "@") {
		token, rest, _ := strings.Cut(trimmed, " ")
		canonical, ok := cronDescriptors[strings.ToLower(token)]
		if !ok {
			return nil, fmt.Errorf("scheduler: cron %q: unknown descriptor %q", expr, token)
		}
		if strings.TrimSpace(rest) != "" {
			return nil, fmt.Errorf("scheduler: cron %q: unexpected fields after descriptor %q", expr, token)
		}
		c, err := parseCronFields(canonical, strings.ToLower(token), loc, opts)
		if err != nil {
			return nil, err
		}
		return c, nil
	}

	fields := strings.Fields(trimmed)
	normalized := strings.Join(fields, " ")
	if len(fields) > 0 {
		if tz, ok := cronTimezonePrefix(fields[0]); ok {
			if tz == "" {
				return nil, fmt.Errorf("scheduler: cron %q: timezone prefix requires an IANA timezone name", expr)
			}
			parsed, err := LoadCronLocation(tz)
			if err != nil {
				return nil, fmt.Errorf("scheduler: cron %q: %w", expr, err)
			}
			loc = parsed
			fields = fields[1:]
			normalized = strings.Join(fields, " ")
		}
	}
	if len(fields) != 5 && len(fields) != 6 {
		return nil, fmt.Errorf("scheduler: cron %q: expected 5 fields (minute hour day-of-month month day-of-week) or 6 fields with seconds, got %d", expr, len(fields))
	}
	return parseCronFields(strings.Join(fields, " "), normalized, loc, opts)
}

func cronTimezonePrefix(token string) (string, bool) {
	for _, prefix := range []string{"CRON_TZ=", "TZ="} {
		if after, ok := strings.CutPrefix(token, prefix); ok {
			return strings.TrimSpace(after), true
		}
	}
	return "", false
}

// LoadCronLocation 校验并加载 IANA 时区名。
func LoadCronLocation(name string) (*time.Location, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, fmt.Errorf("timezone is empty")
	}
	if strings.EqualFold(name, "Local") {
		return nil, fmt.Errorf("timezone %q is not an IANA timezone", name)
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		return nil, fmt.Errorf("invalid IANA timezone %q: %w", name, err)
	}
	return loc, nil
}

func parseCronFields(expr, normalized string, loc *time.Location, opts CronOptions) (*Cron, error) {
	fields := strings.Fields(expr)
	c := &Cron{
		expr:       normalized,
		loc:        loc,
		jitter:     opts.Jitter,
		jitterSeed: opts.JitterSeed,
	}
	if len(fields) == 6 {
		c.hasSeconds = true
		second, err := parseCronField(fields[0], cronSecondFieldNames[0], 0, 59, nil)
		if err != nil {
			return nil, cronFieldError(normalized, 1, cronSecondFieldNames[0], err)
		}
		c.second = second.bits
		fields = fields[1:]
	} else {
		c.second = 1
	}
	names := cronSecondFieldNames
	base := 0
	if c.hasSeconds {
		base = 1
	}
	minute, err := parseCronField(fields[0], names[1], 0, 59, nil)
	if err != nil {
		return nil, cronFieldError(normalized, base+1, names[1], err)
	}
	hour, err := parseCronField(fields[1], names[2], 0, 23, nil)
	if err != nil {
		return nil, cronFieldError(normalized, base+2, names[2], err)
	}
	dom, err := parseCronField(fields[2], names[3], 1, 31, nil)
	if err != nil {
		return nil, cronFieldError(normalized, base+3, names[3], err)
	}
	month, err := parseCronField(fields[3], names[4], 1, 12, nil)
	if err != nil {
		return nil, cronFieldError(normalized, base+4, names[4], err)
	}
	dow, err := parseCronField(fields[4], names[5], 0, 7, func(v int) int {
		// 标准 cron 允许 0 和 7 都表示周日。
		if v == 7 {
			return 0
		}
		return v
	})
	if err != nil {
		return nil, cronFieldError(normalized, base+5, names[5], err)
	}
	c.minute = minute.bits
	c.hour = hour.bits
	c.dom = dom.bits
	c.month = month.bits
	c.dow = dow.bits
	c.domStar = dom.star
	c.dowStar = dow.star
	return c, nil
}

func cronFieldError(expr string, index int, name string, err error) error {
	return fmt.Errorf("scheduler: cron %q: field %d (%s): %w", expr, index, name, err)
}

func parseCronField(raw, name string, min, max int, normalize func(int) int) (cronField, error) {
	if raw == "" {
		return cronField{}, fmt.Errorf("field %s is empty", name)
	}
	out := cronField{star: raw == "*"}
	for part := range strings.SplitSeq(raw, ",") {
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

// Expression 返回规范化后的原始表达式。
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

// HasSeconds 报告表达式是否包含秒字段（6 段或描述符）。
func (c *Cron) HasSeconds() bool {
	return c != nil && c.hasSeconds
}

// Timezone 返回显式指定的时区名；未指定时返回空串。
func (c *Cron) Timezone() string {
	if c == nil || c.loc == nil {
		return ""
	}
	return c.loc.String()
}

// Location 返回显式时区；未指定时为 nil（Next 使用 after 的时区）。
func (c *Cron) Location() *time.Location {
	if c == nil {
		return nil
	}
	return c.loc
}

// Jitter 返回触发偏移上限。
func (c *Cron) Jitter() time.Duration {
	if c == nil {
		return 0
	}
	return c.jitter
}

// Options 返回解析时使用的时区与 jitter 选项。
func (c *Cron) Options() CronOptions {
	if c == nil {
		return CronOptions{}
	}
	return CronOptions{
		Timezone:   c.Timezone(),
		Jitter:     c.jitter,
		JitterSeed: c.jitterSeed,
	}
}

// Next 返回严格晚于 after 的下一次触发时间（已应用 jitter）。
//
// 未显式设置时区时沿用 after 所在时区；结果精确到秒（秒级表达式）或分钟。
// jitter 大于调度间隔时会跨基础触发点重排，Next 扫描所有可能早于当前最佳
// 候选的基础点并取最早的 jitter 后触发时间，不再只抖动单个 nextBase（#892）。
func (c *Cron) Next(after time.Time) time.Time {
	next, _ := c.nextTrigger(after)
	return next
}

// NextBase 返回 Next(after) 对应的未应用 jitter 的基础触发时间。
//
// 无 jitter 时与 Next 相同；有 jitter 时满足 Next(after) ==
// NextBase(after)+jitterOffset(NextBase(after)) 且结果落在
// [NextBase(after), NextBase(after)+Jitter] 内（#892）。
func (c *Cron) NextBase(after time.Time) time.Time {
	_, base := c.nextTrigger(after)
	return base
}

func (c *Cron) nextTrigger(after time.Time) (time.Time, time.Time) {
	if c == nil {
		return time.Time{}, time.Time{}
	}
	loc := c.loc
	if loc == nil {
		loc = after.Location()
		if loc == nil {
			loc = time.UTC
		}
	}
	if c.jitter <= 0 {
		base := c.nextBase(after, loc)
		if base.IsZero() {
			return time.Time{}, time.Time{}
		}
		base = base.In(loc)
		return base, base
	}
	// 偏移范围 [0, jitter]：只有 base > after-jitter 才可能产生 > after 的触发。
	// 触发时间不随 base 单调（jitter 大于间隔时可重排），因此继续扫描到 base
	// 已经不小于当前最佳触发时间为止；后续 base 的触发时间 >= base 不可能更早。
	var best, bestBase time.Time
	start := after.Add(-c.jitter)
	for b := c.nextBase(start, loc); !b.IsZero(); b = c.nextBase(b, loc) {
		if !best.IsZero() && b.After(best) {
			break
		}
		cand := b.Add(c.jitterOffset(b))
		if !cand.After(after) {
			continue
		}
		if best.IsZero() || cand.Before(best) || (cand.Equal(best) && b.After(bestBase)) {
			best = cand
			bestBase = b
		}
	}
	if best.IsZero() {
		return time.Time{}, time.Time{}
	}
	return best.In(loc), bestBase.In(loc)
}

// Prev 返回严格早于 before 的最近一次触发时间（已应用 jitter，#688）。
//
// 与 Next 使用相同的时区、DST gap/fold 与 jitter 语义；在 5 年搜索范围内找不到
// 时返回零值。jitter 大于间隔时返回完整触发集合中严格早于 before 的最大值，
// 与 Next 互为逆（#892）。
func (c *Cron) Prev(before time.Time) time.Time {
	prev, _ := c.prevTrigger(before)
	return prev
}

// PrevBase 返回 Prev(before) 对应的未应用 jitter 的基础触发时间（#892）。
func (c *Cron) PrevBase(before time.Time) time.Time {
	_, base := c.prevTrigger(before)
	return base
}

func (c *Cron) prevTrigger(before time.Time) (time.Time, time.Time) {
	if c == nil || before.IsZero() {
		return time.Time{}, time.Time{}
	}
	loc := c.loc
	if loc == nil {
		loc = before.Location()
		if loc == nil {
			loc = time.UTC
		}
	}
	base := c.prevBase(before, loc)
	if base.IsZero() {
		return time.Time{}, time.Time{}
	}
	if c.jitter <= 0 {
		base = base.In(loc)
		return base, base
	}
	var best, bestBase time.Time
	for b := base; !b.IsZero(); b = c.prevBase(b, loc) {
		cand := b.Add(c.jitterOffset(b))
		if cand.Before(before) && (best.IsZero() || cand.After(best) || (cand.Equal(best) && b.After(bestBase))) {
			best = cand
			bestBase = b
		}
		// 更早的基础触发点最多得到 b_old+jitter < b+jitter；若当前 b+jitter 已不晚于
		// 已知最佳候选，则继续向前不可能改善结果。
		if !best.IsZero() && !b.Add(c.jitter).After(best) {
			break
		}
	}
	if best.IsZero() {
		return time.Time{}, time.Time{}
	}
	return best.In(loc), bestBase.In(loc)
}

func (c *Cron) prevBase(before time.Time, loc *time.Location) time.Time {
	resolution := time.Minute
	if c.hasSeconds {
		resolution = time.Second
	}
	start := before.Truncate(resolution)
	if !start.Before(before) {
		start = start.Add(-resolution)
	}
	startLocal := start.In(loc)
	y, mo, d := startLocal.Date()
	limitLocal := startLocal.AddDate(-cronHorizonYears, 0, 0)
	ly, lmo, ld := limitLocal.Date()
	limitDate := time.Date(ly, lmo, ld, 0, 0, 0, 0, time.UTC)

	hours := matchingValues(c.hour, 24, 0)
	minutes := matchingValues(c.minute, 60, 0)
	seconds := []int{0}
	if c.hasSeconds {
		seconds = matchingValues(c.second, 60, 0)
	}
	if len(hours) == 0 || len(minutes) == 0 || len(seconds) == 0 {
		return time.Time{}
	}
	for {
		dateUTC := time.Date(y, mo, d, 0, 0, 0, 0, time.UTC)
		if dateUTC.Before(limitDate) {
			return time.Time{}
		}
		if c.month&(uint64(1)<<uint(mo)) == 0 {
			prev := time.Date(y, mo, 0, 0, 0, 0, 0, time.UTC)
			y, mo, d = prev.Date()
			continue
		}
		if !c.matchesDay(dateUTC) {
			prev := dateUTC.AddDate(0, 0, -1)
			y, mo, d = prev.Date()
			continue
		}
		if cand, ok := c.prevCandidateOnDate(y, mo, d, loc, start, hours, minutes, seconds); ok {
			return cand
		}
		prev := dateUTC.AddDate(0, 0, -1)
		y, mo, d = prev.Date()
	}
}

// prevCandidateOnDate 在指定本地日期反向枚举匹配墙钟时间，返回 <= start 的最近绝对时刻。
func (c *Cron) prevCandidateOnDate(y int, mo time.Month, d int, loc *time.Location, start time.Time, hours, minutes, seconds []int) (time.Time, bool) {
	dayStart := time.Date(y, mo, d, 0, 0, 0, 0, loc)
	dayEnd := time.Date(y, mo, d+1, 0, 0, 0, 0, loc)
	if !dayEnd.After(dayStart) {
		dayEnd = dayStart.Add(24 * time.Hour)
	}
	offsets := activeOffsets(dayStart, dayEnd, loc)
	var best time.Time
	for _, off := range offsets {
		// 固定偏移下 abs = wall - off；因此 wall <= start + off 等价于 abs <= start。
		cutoff := start.Add(time.Duration(off) * time.Second).UTC()
		cand, ok := prevWallCandidateForOffset(y, mo, d, off, loc, start, cutoff, hours, minutes, seconds)
		if ok && (best.IsZero() || cand.After(best)) {
			best = cand
		}
	}
	if best.IsZero() {
		return time.Time{}, false
	}
	return best.In(loc), true
}

func prevWallCandidateForOffset(y int, mo time.Month, d int, off int, loc *time.Location, start, cutoff time.Time, hours, minutes, seconds []int) (time.Time, bool) {
	dateUTC := time.Date(y, mo, d, 0, 0, 0, 0, time.UTC)
	cy, cmo, cd := cutoff.Date()
	cutoffDateUTC := time.Date(cy, cmo, cd, 0, 0, 0, 0, time.UTC)
	if dateUTC.After(cutoffDateUTC) {
		return time.Time{}, false
	}
	limited := dateUTC.Equal(cutoffDateUTC)
	cutHour, cutMinute, cutSecond := cutoff.Hour(), cutoff.Minute(), cutoff.Second()
	for _, h := range slices.Backward(hours) {
		if limited && h > cutHour {
			continue
		}
		for _, m := range slices.Backward(minutes) {
			if limited && h == cutHour && m > cutMinute {
				continue
			}
			for _, sec := range slices.Backward(seconds) {
				if limited && h == cutHour && m == cutMinute && sec > cutSecond {
					continue
				}
				wallUTC := time.Date(y, mo, d, h, m, sec, 0, time.UTC)
				abs := wallUTC.Add(-time.Duration(off) * time.Second)
				if abs.After(start) {
					continue
				}
				local := abs.In(loc)
				if local.Year() != y || local.Month() != mo || local.Day() != d ||
					local.Hour() != h || local.Minute() != m || local.Second() != sec {
					continue
				}
				if _, actualOff := local.Zone(); actualOff != off {
					continue
				}
				return local, true
			}
		}
	}
	return time.Time{}, false
}

func (c *Cron) jitterOffset(base time.Time) time.Duration {
	// FNV-1a 64 of expr + base unix nanos + seed; deterministic and stateless.
	var h uint64 = 14695981039346656037
	mix := func(v uint64) {
		for range 8 {
			h ^= v & 0xff
			h *= 1099511628211
			v >>= 8
		}
	}
	for i := range len(c.expr) {
		h ^= uint64(c.expr[i])
		h *= 1099511628211
	}
	mix(uint64(base.UnixNano()))
	mix(c.jitterSeed)
	span := uint64(c.jitter) + 1
	return time.Duration(h % span)
}

func (c *Cron) nextBase(after time.Time, loc *time.Location) time.Time {
	resolution := time.Minute
	if c.hasSeconds {
		resolution = time.Second
	}
	start := after.Truncate(resolution).Add(resolution)
	if !start.After(after) {
		start = start.Add(resolution)
	}
	startLocal := start.In(loc)
	y, mo, d := startLocal.Date()
	limit := startLocal.AddDate(cronHorizonYears, 0, 0)
	ly, lmo, ld := limit.Date()
	limitDate := time.Date(ly, lmo, ld, 0, 0, 0, 0, time.UTC)

	hours := matchingValues(c.hour, 24, 0)
	minutes := matchingValues(c.minute, 60, 0)
	seconds := []int{0}
	if c.hasSeconds {
		seconds = matchingValues(c.second, 60, 0)
	}
	if len(hours) == 0 || len(minutes) == 0 || len(seconds) == 0 {
		return time.Time{}
	}
	firstDate := true
	for {
		dateUTC := time.Date(y, mo, d, 0, 0, 0, 0, time.UTC)
		if dateUTC.After(limitDate) {
			return time.Time{}
		}
		if c.month&(uint64(1)<<uint(mo)) == 0 {
			next := time.Date(y, mo+1, 1, 0, 0, 0, 0, time.UTC)
			y, mo, d = next.Date()
			firstDate = false
			continue
		}
		if !c.matchesDay(dateUTC) {
			next := dateUTC.AddDate(0, 0, 1)
			y, mo, d = next.Date()
			firstDate = false
			continue
		}
		if cand, ok := c.candidateOnDate(y, mo, d, loc, start, firstDate, startLocal, hours, minutes, seconds); ok {
			return cand
		}
		next := dateUTC.AddDate(0, 0, 1)
		y, mo, d = next.Date()
		firstDate = false
	}
}

func matchingValues(bits uint64, count, offset int) []int {
	out := make([]int, 0, count)
	for v := range count {
		if bits&(uint64(1)<<uint(v+offset)) != 0 {
			out = append(out, v)
		}
	}
	return out
}

// candidateOnDate 在指定本地日期枚举所有存在的本地墙钟触发点。
//
// 通过当天实际生效的时区偏移集合验证墙钟时间：gap 小时没有匹配偏移，
// fold 小时会有两个偏移，分别对应两个绝对时刻。
func (c *Cron) candidateOnDate(y int, mo time.Month, d int, loc *time.Location, start time.Time, firstDate bool, startLocal time.Time, hours, minutes, seconds []int) (time.Time, bool) {
	dayStart := time.Date(y, mo, d, 0, 0, 0, 0, loc)
	dayEnd := time.Date(y, mo, d+1, 0, 0, 0, 0, loc)
	if !dayEnd.After(dayStart) {
		dayEnd = dayStart.Add(24 * time.Hour)
	}
	offsets := activeOffsets(dayStart, dayEnd, loc)
	// 偏移从大到小：回拨 fold 时较大偏移对应较早的绝对时刻。
	slices.SortFunc(offsets, func(a, b int) int { return b - a })

	startHour := 0
	if firstDate {
		startHour = startLocal.Hour()
	}
	for _, h := range hours {
		if firstDate && h < startHour {
			continue
		}
		for _, off := range offsets {
			for _, m := range minutes {
				for _, sec := range seconds {
					wallUTC := time.Date(y, mo, d, h, m, sec, 0, time.UTC)
					abs := wallUTC.Add(-time.Duration(off) * time.Second)
					if abs.Before(start) {
						continue
					}
					local := abs.In(loc)
					if local.Year() != y || local.Month() != mo || local.Day() != d ||
						local.Hour() != h || local.Minute() != m || local.Second() != sec {
						continue
					}
					_, actualOff := local.Zone()
					if actualOff != off {
						continue
					}
					return local, true
				}
			}
		}
	}
	return time.Time{}, false
}

func activeOffsets(start, end time.Time, loc *time.Location) []int {
	seen := make(map[int]struct{}, 2)
	cur := start
	for cur.Before(end) {
		_, off := cur.Zone()
		seen[off] = struct{}{}
		_, zoneEnd := cur.ZoneBounds()
		if zoneEnd.IsZero() || !zoneEnd.After(cur) {
			break
		}
		if zoneEnd.After(end) {
			break
		}
		cur = zoneEnd.In(loc)
	}
	out := make([]int, 0, len(seen))
	for off := range seen {
		out = append(out, off)
	}
	return out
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
