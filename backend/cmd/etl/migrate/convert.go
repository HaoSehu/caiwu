// 迁移期的类型转换工具。
//
// 这里的每个函数都对应一条**会在生产上造成静默错误**的转换：
// 金额用 float 会丢分、时区不转会整体偏移 8 小时、NULL 与空串混淆会让
// 「未设置」变成「空字符串」。它们集中放在一个文件里，便于逐条审阅与测试。
package migrate

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// ParseDecimalCents 把 DECIMAL 字符串（如 "1234.56"）转成整数分。
//
// # 为什么不用 float64
//
// `float64(0.1) + float64(0.2) != float64(0.3)`：金额只要经过一次浮点运算
// 就可能丢 1 分。老库是 `decimal(12,2)`，读出来是字符串，**直接在字符串上做
// 定点解析**是唯一安全的方式。
//
// 支持：
//   - 正负号（老库的退款/调账可能是负数）；
//   - 两位小数（多于两位按四舍五入到分，老库列定义就是 2 位，多余位数属脏数据）；
//   - 空串与 "NULL" 视为 0（调用方应先判断 validity，这里兜底为 0）。
func ParseDecimalCents(s string) (int64, error) {
	s = strings.TrimSpace(s)
	if s == "" || strings.EqualFold(s, "NULL") {
		return 0, nil
	}
	neg := false
	switch s[0] {
	case '-':
		neg = true
		s = s[1:]
	case '+':
		s = s[1:]
	}

	intPart, fracPart, hasDot := strings.Cut(s, ".")
	if intPart == "" {
		intPart = "0"
	}
	whole, err := strconv.ParseInt(intPart, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("migrate: 金额整数部分非法: %q", s)
	}

	// 小数部分补齐/截断到两位。超过两位时**四舍五入**（不是截断）：
	// 截断会让每一条 0.005 都偏向 0，累计偏差单向。
	var cents int64
	if hasDot {
		frac := fracPart
		switch {
		case len(frac) == 0:
			frac = "00"
		case len(frac) == 1:
			frac += "0"
		case len(frac) > 2:
			// 保留三位用于判断进位，其余丢弃。
			roundUp := frac[2] >= '5'
			frac = frac[:2]
			v, perr := strconv.ParseInt(frac, 10, 64)
			if perr != nil {
				return 0, fmt.Errorf("migrate: 金额小数部分非法: %q", s)
			}
			cents = v
			if roundUp {
				cents++
			}
			frac = ""
		}
		if frac != "" {
			v, perr := strconv.ParseInt(frac, 10, 64)
			if perr != nil {
				return 0, fmt.Errorf("migrate: 金额小数部分非法: %q", s)
			}
			cents = v
		}
	}

	// 溢出检查：whole*100 + cents 不得超过 int64。
	if whole > (1<<62)/100 {
		return 0, fmt.Errorf("migrate: 金额超出范围: %q", s)
	}
	total := whole*100 + cents
	if neg {
		total = -total
	}
	return total, nil
}

// LegacyTime 把老库 timestamp 的**字面值**重新按 +08:00 解释，再转 UTC。
//
// # 为什么不是 `.In(LegacyLocation)`
//
// 老库 `timestamp` 列存的是「按 Asia/Shanghai 写入的钟面值」，例如
// `2026-03-01 12:00:00` 表示北京时间正午。连接串用 `loc=UTC` 时驱动把它
// 解析成 `2026-03-01 12:00:00 +0000 UTC`——即**时间点已经错了 8 小时**
// （它实际应为 UTC 04:00）。
//
// 此时 `.In(LegacyLocation)` 只会把同一个（错误的）时间点换个时区显示为
// `20:00 +0800`，再 `.UTC()` 又回到 `12:00 UTC`——**什么都没修**。
//
// 正确做法是：把钟面值（Y/M/D H:M:S）原样取出，**构造**成 +08:00 的时间，
// 再转 UTC。这样 `12:00` 会变成 `04:00 UTC`，与老库真实含义一致。
func LegacyTime(t time.Time) time.Time {
	if t.IsZero() {
		return time.Time{}
	}
	return time.Date(t.Year(), t.Month(), t.Day(),
		t.Hour(), t.Minute(), t.Second(), t.Nanosecond(), LegacyLocation).UTC()
}

// LegacyTimePtr 处理可空列。
func LegacyTimePtr(t *time.Time) *time.Time {
	if t == nil || t.IsZero() {
		return nil
	}
	u := LegacyTime(*t)
	return &u
}

// NullIfEmpty 把空串转成 sql NULL（`*string` 形式）。
//
// 老库大量列用「空串」表示未设置，而新库契约是 null。两者混淆会让
// 「未绑定手机号」变成「绑定了一个空字符串」，进而影响唯一性与展示。
func NullIfEmpty(s string) *string {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	return &s
}

// LegacyPasswordAlgo 按哈希形态推断算法。
//
// 老库是 Laravel `hashed` 转换（bcrypt，`$2y$` 前缀）；更早的历史数据是
// 裸 MD5（32 位十六进制）。新库 CHECK 只允许 `bcrypt` / `legacy_zjmf_md5`
// 两个值，**推断错了会让所有老用户登不进来**，所以按前缀严格判定。
//
// 无法识别的形态返回错误而不是猜：猜错等于把一个不认识的哈希当成 bcrypt，
// 用户永远登录失败且没有任何提示。
func LegacyPasswordAlgo(hash string) (string, error) {
	h := strings.TrimSpace(hash)
	switch {
	case strings.HasPrefix(h, "$2y$"), strings.HasPrefix(h, "$2a$"), strings.HasPrefix(h, "$2b$"):
		return "bcrypt", nil
	case len(h) == 32 && isHex(h):
		return "legacy_zjmf_md5", nil
	default:
		return "", fmt.Errorf("migrate: 无法识别的密码哈希形态（长度 %d）", len(h))
	}
}

// isHex 判断是否全为十六进制字符。
func isHex(s string) bool {
	for _, r := range s {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') && (r < 'A' || r > 'F') {
			return false
		}
	}
	return true
}
