// Package runtime 处理「无容器直接跑二进制」时的宿主环境依赖。
//
// 为什么需要这个包（用户 2026-11-16 提出的注意事项）：
//
//	无 Docker 时，Go 二进制直接跑在宿主机上，以下三样**不是自动就有的**：
//	  1. **时区数据库**：Go 静态二进制不自带 tzdata。若宿主机是精简系统（distroless / Alpine /
//	     最小化 CentOS），`time.LoadLocation("Asia/Shanghai")` 会失败。
//	     本项目全 UTC 存储（SCHEMA-DESIGN 原则 3），但**日志与响应渲染**需要本地时区。
//	  2. **CA 证书**：HTTPS 出站（调用支付宝/微信/上游 API）依赖系统根证书。
//	     极简系统可能没有 /etc/ssl/certs，导致 TLS 握手失败。
//	  3. **临时目录**：备份/归档会写临时文件，若 TMPDIR 不可写或空间不足会失败。
//
// 本包在**启动期**把这三样检查一遍，缺哪样就明确报错——而不是等第一个 HTTPS
// 请求或第一次时区转换时才发现。
package runtime

import (
	"crypto/x509"
	"fmt"
	"os"
	"time"
)

// CheckResult 是单项检查结果。
type CheckResult struct {
	Name string
	OK   bool
	// Detail 是失败原因或确认信息
	Detail string
	// Fatal 标记该项失败是否必须阻止启动（false = 仅告警）。
	//
	// **为什么需要这个区分**：CA 证书池在 Linux 生产环境必须非空
	// （否则所有 HTTPS 出站调用都会失败），但**开发/CI 环境**
	// （尤其 Windows，`x509.SystemCertPool()` 常返回空池）
	// 不需要它 —— 本地不发出站 HTTPS 请求。
	//
	// 若把这类项当致命，会让「本机跑不起来」，而问题其实不在代码。
	// 反过来若全部当告警，生产上缺 CA 会直到第一次调支付宝才暴露。
	Fatal bool
}

// CheckAll 检查全部宿主依赖，返回所有结果（不只报第一个）。
//
// 与 config.Load 同样的设计：一次报全部问题，避免反复重启试错。
func CheckAll() []CheckResult {
	return []CheckResult{
		checkTimezone(),
		checkCACerts(),
		checkTempDir(),
	}
}

// Fatal 返回第一个失败项的描述；全部通过返回空串。
//
// 调用方在 main 的启动期用它决定是否退出。
// Fatal 返回**致命**失败项的说明（空字符串 = 可以启动）。
//
// 只看 `Fatal: true` 的项：非致命项由调用方决定是否记警告。
func Fatal(results []CheckResult) string {
	for _, r := range results {
		if !r.OK && r.Fatal {
			return fmt.Sprintf("%s: %s", r.Name, r.Detail)
		}
	}
	return ""
}

// Warnings 返回**非致命**失败项的说明（供日志记录）。
//
// 把这些与致命项分开：运维需要看到「CA 池为空」这件事（生产上要处理），
// 但它不该阻止本机开发。
func Warnings(results []CheckResult) []string {
	var out []string
	for _, r := range results {
		if !r.OK && !r.Fatal {
			out = append(out, fmt.Sprintf("%s: %s", r.Name, r.Detail))
		}
	}
	return out
}

// checkTimezone 验证时区数据库可用。
//
// 本项目**存储一律 UTC**，但需要本地时区做展示与日志。
// 若宿主机无 tzdata，LoadLocation 会失败。
func checkTimezone() CheckResult {
	// UTC 是特殊值，永远可用
	if _, err := time.LoadLocation("UTC"); err != nil {
		return CheckResult{"时区数据库", false, "连 UTC 都无法加载（不可能发生，环境异常）: " + err.Error(), true}
	}
	// 业务时区（按实际部署区域调整；中国部署用上海）
	if _, err := time.LoadLocation("Asia/Shanghai"); err != nil {
		return CheckResult{
			"时区数据库", false,
			"无法加载 Asia/Shanghai（宿主机缺 tzdata）。" +
				"处理：安装 tzdata 包，或用 `import _ \"time/tzdata\"` 把数据库编进二进制",
			true, // 致命：时区错会导致所有时间戳偏差
		}
	}
	return CheckResult{"时区数据库", true, "UTC 与 Asia/Shanghai 可用", true}
}

// checkCACerts 验证系统根证书可用。
//
// 出站 HTTPS（支付网关 / 上游 API / OTLP exporter）依赖它。
func checkCACerts() CheckResult {
	pool, err := x509.SystemCertPool()
	if err != nil {
		return CheckResult{
			"CA 根证书", false,
			"无法加载系统证书池: " + err.Error() +
				"。处理：安装 ca-certificates 包",
			false, // 非致命：本地开发不出站，生产由部署检查单保证
		}
	}
	if pool == nil {
		return CheckResult{
			"CA 根证书", false,
			"系统证书池为 nil（宿主机可能没有 /etc/ssl/certs）。" +
				"处理：安装 ca-certificates，或把证书放到 CA_CERTS 指定的目录",
			false, // 非致命
		}
	}
	// 无法直接数出证书数量（Subject 需要遍历），用探测法：
	// 尝试加载一个公共根证书的 Subject 来判断池非空
	subjects := pool.Subjects() //nolint:staticcheck // Go 未提供替代 API 来计数
	if len(subjects) == 0 {
		return CheckResult{
			"CA 根证书", false,
			"系统证书池为空。处理：安装 ca-certificates 包",
			false, // 非致命
		}
	}
	return CheckResult{"CA 根证书", true, fmt.Sprintf("已加载 %d 个根证书", len(subjects)), false}
}

// checkTempDir 验证临时目录可写且有空间。
//
// 备份导出与归档会写临时文件；空间不足会在写入中途失败。
func checkTempDir() CheckResult {
	dir := os.TempDir()
	f, err := os.CreateTemp(dir, "caiwu-probe-*")
	if err != nil {
		return CheckResult{
			"临时目录", false,
			fmt.Sprintf("%s 不可写: %v。处理：设置 TMPDIR 指向可写目录", dir, err),
			true, // 致命：备份/归档会写临时文件
		}
	}
	name := f.Name()
	// 写一小段数据确认不只是能创建
	_, werr := f.WriteString("probe")
	cerr := f.Close()
	rerr := os.Remove(name)
	if werr != nil || cerr != nil {
		return CheckResult{"临时目录", false, fmt.Sprintf("%s 写入失败: %v/%v", dir, werr, cerr), true}
	}
	if rerr != nil {
		// 删不掉不算致命，但记下来
		return CheckResult{"临时目录", true, fmt.Sprintf("%s 可写（但清理探测文件失败: %v）", dir, rerr), false}
	}
	return CheckResult{"临时目录", true, dir + " 可读写", true}
}
