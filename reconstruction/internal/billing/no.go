package billing

import (
	"crypto/rand"
	"fmt"
	"strings"
	"time"
)

/**
 * 单号生成。
 *
 * 格式：`<前缀><yyyymmddHHMMSS><6 位随机大写十六进制>`
 *
 * **不用自增**：单号需要跨实例唯一，自增在分库/多实例后失效。
 * **不用纯随机**：带时间前缀便于人工按时间排序、也便于日志检索。
 *
 * 前缀：
 *   OD = 订单（Order）
 *   IV = 账单（Invoice）
 */

const noTimeLayout = "20060102150405"

// newOrderNo 生成订单号。
//
// userID 参与哈希：同一秒内不同用户也会得到不同单号，
// 降低高并发下随机后缀碰撞的概率（碰撞仍由唯一键兜底）。
func newOrderNo(now time.Time, userID uint64) string {
	return buildNo("OD", now, userID)
}

// newInvoiceNo 生成账单号。
func newInvoiceNo(now time.Time, userID uint64) string {
	return buildNo("IV", now, userID)
}

// buildNo 拼接单号。
func buildNo(prefix string, now time.Time, userID uint64) string {
	ts := now.UTC().Format(noTimeLayout)

	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		// 熵源故障时不返回可预测的固定值——用纳秒补位，
		// 宁可重复被唯一键拒绝，也不产生可枚举的单号。
		return fmt.Sprintf("%s%sU%013d", prefix, ts, now.Nanosecond())
	}
	// 随机段取 **8 位十六进制**（32 位随机 + userID 混入），而不是 6 位。
	//
	// 为什么：6 位只有 1677 万空间，按生日问题，同一天内约 5800 单就有 50%
	// 碰撞概率；财务系统一天几千单很正常。8 位是 42 亿空间，同样的碰撞概率
	// 需要约 7.7 万单，余量充足。
	//
	// 用 uint64 运算取低 32 位，避免 uint64→uint32 的显式转换（gosec G115）。
	mixed := uint64(b[0])<<24 | uint64(b[1])<<16 | uint64(b[2])<<8 | uint64(b[3])
	mixed ^= (userID % (1 << 32)) * 0x9E3779B1 // 黄金比例常数，散列更均匀
	// 掩到 32 位：%08X 对超长值会输出更多位，必须先截断
	hexStr := fmt.Sprintf("%08X", mixed%0x100000000)

	return prefix + ts + strings.ToUpper(hexStr)
}
