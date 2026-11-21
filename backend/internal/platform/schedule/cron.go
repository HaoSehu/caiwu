package schedule

// 本文件是「cron 表达式的解析、下一次触发时刻、以及心跳触发器的展示形式」。
//
// # 为什么需要自己写
//
// 本域只做展示与「下一次」推算，不执行任务；为此引入一个 cron 库不值当，
// 而标准库没有 cron。这里实现的是**保守子集**：`*`、`*/n`、`a`、`a-b`、
// `a-b/n`、逗号列表。超出子集的表达式在 `NewService` 里直接报错
// （fail-closed：注册表写错必须让装配失败，而不是静默把任务显示成「没有下次」）。
//
// # 时区
//
// 旧系统按 `app.timezone`（Asia/Shanghai）解释 cron 与心跳槽位。
// 本包不读配置：时区由 `ServiceDeps.Location` 注入（默认 UTC）。
// 装配层必须传入与调度器一致的时区——传错的表现是「下次执行时间差 8 小时」，
// 而执行器接入后那会直接变成「任务在错误的时间跑」。已记入 coordinatorTodo。
//
// # 心跳槽位的相位是绝对的
//
// 旧系统 `EveryTicks` 的判据是 `(globalNumber - offset) % interval == 0`，
// 其中 `globalNumber = floor(unix / 900) + 1`——**按纪元绝对计数**，不是
// 「每小时第 0 分钟」。因此本文件推导展示用 cron 时，也是按绝对槽位算相位，
// 只在**输出**时换算到注入的时区。
//
// 这条差异会真实影响运维的理解：`everyTicks(24)` 是「每 24 个槽位 = 每 6 小时」，
// 在 Asia/Shanghai 下实际落在 01:45 / 07:45 / 13:45 / 19:45——相位由纪元决定，
// 不是直觉上的 00:00 / 06:00。展示必须如实给出这四个时刻。

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
)

// tickSeconds 是一个心跳槽位的长度（旧 `TickSlot::SECONDS`）。
const tickSeconds = 900

// maxTickSlotsPerDay 是一天的槽位数（24h / 15min）。
const maxTickSlotsPerDay = 24 * 60 / 15

// cronExpr 是一个已解析的 5 段 cron 表达式。
//
// 五段都用「取值集合」表示，命中判断就是查表——比逐段重新解析快，
// 也让「表达式是否可能触发」可以提前算（见 NewService 的校验）。
type cronExpr struct {
	raw     string
	minutes [60]bool
	hours   [24]bool
	doms    [32]bool // 下标 1..31
	months  [13]bool // 下标 1..12
	dows    [7]bool  // 0=周日
	// domRestricted / dowRestricted 用于 cron 的「日与周同时受限时取或」规则。
	domRestricted bool
	dowRestricted bool
}

// String 返回原始表达式。
func (c *cronExpr) String() string {
	if c == nil {
		return ""
	}
	return c.raw
}

// parseCron 解析 5 段 cron 表达式。
func parseCron(raw string) (*cronExpr, error) {
	fields := strings.Fields(raw)
	if len(fields) != 5 {
		return nil, fmt.Errorf("cron 表达式必须有 5 段（分 时 日 月 周），收到 %d 段: %q", len(fields), raw)
	}
	c := &cronExpr{raw: strings.Join(fields, " ")}
	if err := parseCronField(fields[0], 0, 59, c.minutes[:]); err != nil {
		return nil, fmt.Errorf("cron 分钟段非法: %w", err)
	}
	if err := parseCronField(fields[1], 0, 23, c.hours[:]); err != nil {
		return nil, fmt.Errorf("cron 小时段非法: %w", err)
	}
	if err := parseCronField(fields[2], 1, 31, c.doms[:]); err != nil {
		return nil, fmt.Errorf("cron 日期段非法: %w", err)
	}
	if err := parseCronField(fields[3], 1, 12, c.months[:]); err != nil {
		return nil, fmt.Errorf("cron 月份段非法: %w", err)
	}
	// 周段允许 7 表示周日（部分 cron 实现如此）。
	var dows [8]bool
	if err := parseCronField(fields[4], 0, 7, dows[:]); err != nil {
		return nil, fmt.Errorf("cron 星期段非法: %w", err)
	}
	for i := 0; i <= 7; i++ {
		if dows[i] {
			c.dows[i%7] = true
		}
	}
	c.domRestricted = fields[2] != "*"
	c.dowRestricted = fields[4] != "*"
	return c, nil
}

// parseCronField 解析单段，把命中值写进 out（out 的下标即取值本身）。
//
// out 的形状是 `[max+1]bool`，下标 0 对日期/月份段恒为 false（取值范围从 1 起）。
func parseCronField(field string, min, max int, out []bool) error {
	if field == "" {
		return fmt.Errorf("段不能为空")
	}
	for _, part := range strings.Split(field, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			return fmt.Errorf("逗号列表里含空项")
		}
		step := 1
		if i := strings.Index(part, "/"); i >= 0 {
			stepRaw := part[i+1:]
			part = part[:i]
			n, err := strconv.Atoi(stepRaw)
			if err != nil || n < 1 {
				return fmt.Errorf("步长 %q 非法（必须是正整数）", stepRaw)
			}
			step = n
		}
		var lo, hi int
		switch {
		case part == "*":
			lo, hi = min, max
		case strings.Contains(part, "-"):
			bounds := strings.SplitN(part, "-", 2)
			a, aerr := strconv.Atoi(bounds[0])
			b, berr := strconv.Atoi(bounds[1])
			if aerr != nil || berr != nil {
				return fmt.Errorf("区间 %q 非法", bounds)
			}
			lo, hi = a, b
		default:
			n, err := strconv.Atoi(part)
			if err != nil {
				return fmt.Errorf("取值 %q 非法（只支持数字、*、区间与步长）", part)
			}
			lo, hi = n, n
			// `5/15` 这种写法在部分实现里等价于 `5-上限/15`，这里按同一语义处理。
			if step != 1 {
				hi = max
			}
		}
		if lo < min || hi > max || lo > hi {
			return fmt.Errorf("取值 %d-%d 超出允许范围 %d-%d", lo, hi, min, max)
		}
		for v := lo; v <= hi; v += step {
			out[v] = true
		}
	}
	return nil
}

// dayMatches 判断某天的「日 + 周」是否命中。
//
// cron 的标准规则：日与周**同时**受限时取「或」，否则取受限的那一个；
// 两者都不受限则恒真。这条规则容易被写成「与」，后果是 `0 0 1 * 1`
// 从「每月 1 号或每周一」变成「每月 1 号且是周一」——每天真的会差出十几次。
func (c *cronExpr) dayMatches(t time.Time) bool {
	domOK := c.doms[t.Day()]
	dowOK := c.dows[int(t.Weekday())]
	switch {
	case c.domRestricted && c.dowRestricted:
		return domOK || dowOK
	case c.domRestricted:
		return domOK
	case c.dowRestricted:
		return dowOK
	default:
		return true
	}
}

// Next 返回严格晚于 after 的下一个命中时刻（在 loc 时区里）。
//
// 返回 false 表示 5 年内没有命中（例如 `0 0 30 2 *`）。注册表在
// `NewService` 阶段会拒绝这类表达式，所以运行期正常情况下不会走到 false。
func (c *cronExpr) Next(after time.Time, loc *time.Location) (time.Time, bool) {
	if c == nil {
		return time.Time{}, false
	}
	if loc == nil {
		loc = time.UTC
	}
	t := after.In(loc).Truncate(time.Minute).Add(time.Minute)
	limit := t.AddDate(5, 0, 0)
	for t.Before(limit) {
		if !c.months[int(t.Month())] {
			// 整月不命中：跳到下个月 1 号 00:00。
			t = time.Date(t.Year(), t.Month()+1, 1, 0, 0, 0, 0, loc)
			continue
		}
		if !c.dayMatches(t) {
			t = time.Date(t.Year(), t.Month(), t.Day()+1, 0, 0, 0, 0, loc)
			continue
		}
		if !c.hours[t.Hour()] {
			t = time.Date(t.Year(), t.Month(), t.Day(), t.Hour()+1, 0, 0, 0, loc)
			continue
		}
		if !c.minutes[t.Minute()] {
			t = t.Add(time.Minute)
			continue
		}
		return t, true
	}
	return time.Time{}, false
}

// tickDue 判断绝对槽位 k（= unix/900）是否命中心跳触发器。
//
// 与旧 `EveryTicks::isDue` 逐字对应：`(globalNumber - offset) % interval == 0`，
// globalNumber = k + 1。Go 的 % 对正数取模与 PHP 一致，这里仍显式归一一次，
// 避免将来有人传入负数 offset。
func tickDue(k, interval, offset int) bool {
	if interval <= 0 {
		return false
	}
	m := (k + 1 - offset) % interval
	if m < 0 {
		m += interval
	}
	return m == 0
}

// deriveTickCron 把「每 N 个心跳槽位」推导成展示用 cron 表达式。
//
// 推导方式：在注入时区里枚举连续 3 天的全部槽位，取命中槽位的（时, 分）集合；
// 三天集合必须完全一致（即 N 整除 96，周期能被一天整除），否则返回 false。
//
// 返回 false 时调用方应当退化为文字描述（「每 N 次心跳」）——**不猜**一个
// 近似 cron，那会让运维按错误的周期去排查。
func deriveTickCron(interval, offset int, loc *time.Location) (string, bool) {
	if interval <= 0 || interval > maxEveryTicks {
		return "", false
	}
	if loc == nil {
		loc = time.UTC
	}
	base := time.Date(2026, 1, 5, 0, 0, 0, 0, loc) // 任一整日即可，相位与日期无关
	var first []int
	for day := 0; day < 3; day++ {
		start := base.AddDate(0, 0, day)
		var due []int
		for slot := 0; slot < maxTickSlotsPerDay; slot++ {
			t := start.Add(time.Duration(slot) * tickSeconds * time.Second)
			k := int(t.Unix() / tickSeconds)
			if tickDue(k, interval, offset) {
				due = append(due, t.Hour()*60+t.Minute())
			}
		}
		if day == 0 {
			first = due
			continue
		}
		if !equalInts(first, due) {
			return "", false
		}
	}
	if len(first) == 0 {
		return "", false
	}
	return cronFromMinuteOfDay(first)
}

// cronFromMinuteOfDay 把「一天内命中的分钟数集合」拟合成 cron 表达式。
func cronFromMinuteOfDay(due []int) (string, bool) {
	minuteSet := map[int]bool{}
	hourSet := map[int]bool{}
	for _, v := range due {
		minuteSet[v%60] = true
		hourSet[v/60] = true
	}
	minutes := sortedKeys(minuteSet)
	hours := sortedKeys(hourSet)

	if len(hours) == 24 {
		switch {
		case equalInts(minutes, []int{0, 15, 30, 45}):
			return "*/15 * * * *", true
		case equalInts(minutes, []int{0, 30}):
			return "*/30 * * * *", true
		case isArithmeticProgression(minutes, 30):
			// 相位不从 0 开始的半小时周期（如 :15 / :45）：`*/30` 会表达成
			// :00/:30，与实际相位不符，必须用逗号列表如实给出。
			return fmt.Sprintf("%d,%d * * * *", minutes[0], minutes[1]), true
		}
	}
	if len(minutes) != 1 {
		return "", false
	}
	m := minutes[0]
	switch {
	case len(hours) == 24:
		return fmt.Sprintf("%d * * * *", m), true
	case len(hours) == 1:
		return fmt.Sprintf("%d %d * * *", m, hours[0]), true
	}
	// 等步长的整点集合（如每 6 小时）可以写成 `m */k * * *`。
	step := hours[1] - hours[0]
	if step > 0 && 24%step == 0 && len(hours) == 24/step {
		even := true
		for i := 2; i < len(hours); i++ {
			if hours[i]-hours[i-1] != step {
				even = false
				break
			}
		}
		if even && hours[0] == 0 {
			return fmt.Sprintf("%d */%d * * *", m, step), true
		}
	}
	parts := make([]string, len(hours))
	for i, h := range hours {
		parts[i] = strconv.Itoa(h)
	}
	return fmt.Sprintf("%d %s * * *", m, strings.Join(parts, ",")), true
}

// isArithmeticProgression 报告有序切片是否以固定步长等距排列。
func isArithmeticProgression(v []int, step int) bool {
	if step <= 0 || len(v) != 60/step {
		return false
	}
	for i := 1; i < len(v); i++ {
		if v[i]-v[i-1] != step {
			return false
		}
	}
	return true
}

// sortedKeys 返回 map 的有序键。
func sortedKeys(m map[int]bool) []int {
	out := make([]int, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Ints(out)
	return out
}

// equalInts 判断两个有序切片是否逐元素相等。
func equalInts(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
