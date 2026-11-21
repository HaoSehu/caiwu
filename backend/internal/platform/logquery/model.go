package logquery

// 本文件是「运行日志查询」两个管理端端点（`adminListLogs` /
// `adminGetLogSummary`）的领域模型与**能力边界说明**。
//
// # 覆盖范围（api/openapi.yaml）
//
//	GET /api/v1/admin/logs/{channel}              adminListLogs
//	GET /api/v1/admin/log_summaries/{channel}     adminGetLogSummary
//
// # 本域为什么没有 Repository、没有 Service、没有 SQL（本文件最重要的一段）
//
// 契约 `LogEntry` 的核心字段是 `level`（debug / info / warning / error）+
// `message` + `context` + `actor` + `request_id`，即「一条带级别与结构化
// 上下文的日志」。新库**没有**任何表是这个形状：
//
//	表（都存在）                         缺什么
//	---------------------------------    ------------------------------------------
//	platform_activity_logs               无 level 列；description 是审计文案，
//	                                     不是应用日志；context 列语义不同
//	identity_admin_login_logs           无 level / message；是登录尝试审计
//	identity_api_call_logs              无 level / message；是调用元信息
//	notification_message_logs           无 level；是投递记录
//	platform_schedule_run_logs          无 level；是调度执行记录
//	platform_automation_logs            无 level / message；是自动化执行记录
//
// 旧库同样没有日志内容表（旧系统的「运行日志」读的是 Laravel 的
// `storage/logs/laravel.log` 文本文件，不在数据库里）。
//
// 因此本域**刻意不声明 Repository 接口**：一个没有任何实现、也没有表的
// 仓储契约只会让人以为「接上实现就能用」，而真正缺的是日志落库这件事本身。
// 同理不建 `db/queries/platform/logs.sql`——没有可执行的查询，写一个空的
// 查询文件是噪音。
//
// 两个端点**仍然挂载并如实回答 501**：返回 200 + 空列表会让运维以为
// 「最近没有日志」，那是本批最明确禁止的伪造。参数校验（channel / level /
// 分页 / 时间范围）照常执行——非法参数应当得到 422，而不是被
// 「未接入」掩盖成一个需要找运维的问题。
//
// # 接上数据面时需要什么（给协调者 / 后续批次）
//
//  1. 一张日志内容表（建议 `platform_runtime_logs`：id / channel / level /
//     message / context_json / actor / request_id / created_at + 索引
//     (channel, created_at) 与 (channel, level, created_at)）；
//  2. 写入侧：应用日志经 slog handler 落库（或由采集器写入），
//     `actor` / `request_id` 从请求上下文取；
//  3. 本包加 `Repository`（List / Count / Summarize）并在 `cmd/adapter`
//     实现，HTTP 层把 `NotWiredError` 分支换成真实查询。
//
// 在那之前，**任何**返回日志行或摘要数字的实现都只能编造 `level`。

import (
	"errors"
	"strings"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// ─────────────────────────────────────────────────────────────
// 通道
// ─────────────────────────────────────────────────────────────

// Channel 是契约 `adminListLogs` 路径里的通道（9 个固定枚举）。
//
// 与 `internal/platform/logcleanup.Channel` **不是**同一个闭集：那个描述
// 「哪张表可以被清理」，取值是物理落点（activity / admin_login / api /
// sms / email / schedule_run）；本枚举是**契约词汇表**（admin-logins /
// schedules 带连字符与复数）。两者混用会让 `?channel=admin-logins` 落到
// 清理域时被判 422——两个词表按各自契约独立维护，差异写在这里。
type Channel string

const (
	// ChannelActivity 业务审计（platform_activity_logs）。
	ChannelActivity Channel = "activity"
	// ChannelRuntime 运行时日志（**没有任何落库表**）。
	ChannelRuntime Channel = "runtime"
	// ChannelAdminLogins 管理员登录（identity_admin_login_logs）。
	ChannelAdminLogins Channel = "admin-logins"
	// ChannelAPI 开放 API 调用（identity_api_call_logs）。
	ChannelAPI Channel = "api"
	// ChannelSMS 短信投递（notification_message_logs，channel='sms'）。
	ChannelSMS Channel = "sms"
	// ChannelEmail 邮件投递（notification_message_logs，channel='email'）。
	ChannelEmail Channel = "email"
	// ChannelTasks 后台任务（platform_background_tasks）。
	ChannelTasks Channel = "tasks"
	// ChannelGateway 支付网关交互（**没有任何落库表**）。
	ChannelGateway Channel = "gateway"
	// ChannelSchedules 调度执行（platform_schedule_run_logs）。
	ChannelSchedules Channel = "schedules"
)

// allChannels 是登记顺序（错误文案与前端下拉用；map 遍历随机，不能用）。
var allChannels = []Channel{
	ChannelActivity, ChannelRuntime, ChannelAdminLogins, ChannelAPI,
	ChannelSMS, ChannelEmail, ChannelTasks, ChannelGateway, ChannelSchedules,
}

// Channels 返回全部通道（新切片，调用方可安全修改）。
func Channels() []Channel {
	out := make([]Channel, len(allChannels))
	copy(out, allChannels)
	return out
}

// ParseChannel 解析并校验路径里的 channel。
//
// 空串与未知值都是 422：契约的路径参数是必填枚举，空值意味着路由没匹配上
// 却进来了（装配错误），而未知值应当是客户端的问题。
func ParseChannel(raw string) (Channel, error) {
	v := strings.TrimSpace(raw)
	if v == "" {
		return "", invalid("channel", "通道不能为空")
	}
	c := Channel(v)
	if !c.Valid() {
		return "", invalid("channel",
			"不支持的日志通道（可选："+knownChannelList()+"）")
	}
	return c, nil
}

// Valid 报告通道是否在契约闭集内。
func (c Channel) Valid() bool {
	for _, known := range allChannels {
		if c == known {
			return true
		}
	}
	return false
}

// knownChannelList 返回稳定顺序的通道列表（错误文案用）。
func knownChannelList() string {
	parts := make([]string, 0, len(allChannels))
	for _, c := range allChannels {
		parts = append(parts, string(c))
	}
	return strings.Join(parts, " / ")
}

// ─────────────────────────────────────────────────────────────
// 级别
// ─────────────────────────────────────────────────────────────

// Level 是契约 `LogEntry.level` 的闭集（也是 `?level=` 的筛选值）。
type Level string

const (
	LevelDebug   Level = "debug"
	LevelInfo    Level = "info"
	LevelWarning Level = "warning"
	LevelError   Level = "error"
)

// ParseLevel 解析可选的 `?level=`；空串表示不筛选。
//
// 非法值 422 而不是忽略：静默忽略会让「我筛了 error」变成「看到全部级别」，
// 而运维据此判断「没有报错」，这是最难察觉的一类误报。
func ParseLevel(raw string) (Level, error) {
	v := strings.TrimSpace(raw)
	if v == "" {
		return "", nil
	}
	l := Level(v)
	switch l {
	case LevelDebug, LevelInfo, LevelWarning, LevelError:
		return l, nil
	default:
		return "", invalid("level", "不支持的日志级别（可选：debug / info / warning / error）")
	}
}

// ─────────────────────────────────────────────────────────────
// 查询参数
// ─────────────────────────────────────────────────────────────

// Query 是一次日志列表查询的（已校验）参数。
//
// 目前只用于参数校验与测试断言：查询本身尚未接入（见文件头）。
type Query struct {
	Channel Channel
	// From / To 为 nil 表示不限。两端都含（闭区间语义由未来 SQL 决定，
	// 接入时必须在 SQL 注释里写明）。
	From  *time.Time
	To    *time.Time
	Level Level
}

// Validate 校验时间范围。
//
// 规则只有一条：from 不得晚于 to。相等允许（查一个瞬时时刻）。
// 时区由 HTTP 层解析后统一转 UTC——库按 UTC 存储，传本地时区进去会被
// 驱动当成 UTC 字面值，表现为整体偏移 8 小时。
func (q Query) Validate() error {
	if q.From != nil && q.To != nil && q.From.After(*q.To) {
		return invalid("from", "起始时间不能晚于结束时间")
	}
	return nil
}

// SummaryQuery 是一次日志摘要查询的（已校验）参数。
//
// 契约的 `from` / `to` 是 `format: date`（按日），与列表端点的
// `date-time` 不同——别把两者混成一个解析器。
type SummaryQuery struct {
	Channel Channel
	From    *time.Time
	To      *time.Time
}

// Validate 校验日期范围（规则同 Query.Validate）。
func (q SummaryQuery) Validate() error {
	if q.From != nil && q.To != nil && q.From.After(*q.To) {
		return invalid("from", "起始日期不能晚于结束日期")
	}
	return nil
}

// ─────────────────────────────────────────────────────────────
// 未接入
// ─────────────────────────────────────────────────────────────

// NotWiredError 返回一条带具体原因的未接入错误。
//
// 它是**结论**，不是故障：与「仓储连不上」（500）不同，重试永远不会成功，
// 改变部署也不会——必须先在数据库里有一张日志内容表。HTTP 层把它映射为
// 501（`PLT_NOT_IMPLEMENTED`），detail 写明缺什么，让调用方一眼区分
// 「服务坏了」与「这个能力还没做」。
//
// 原因按通道区分：runtime / gateway 在库里**完全没有任何表**；
// 其余通道有审计/投递类表，但缺少 `level` / `message` / `context` 三列，
// 无法组成契约要求的 `LogEntry`。把两类混成一句话会让运维去翻
// 「明明存在的表」，浪费排查时间。
func NotWiredError(c Channel) error {
	switch c {
	case ChannelRuntime, ChannelGateway:
		return errors.New("日志通道 " + string(c) +
			" 尚未接入：本库没有存储该类日志的表，也没有接入日志采集器")
	default:
		return errors.New("日志通道 " + string(c) +
			" 尚未接入：本库只有审计/投递类记录表，" +
			"缺少 LogEntry 要求的 level / message / context 字段，无法组成日志条目")
	}
}

// SummaryNotWiredError 返回摘要端点的未接入错误。
//
// 摘要需要按 level 分组计数，而库里没有任何带 level 的日志表——列表端点
// 的缺口在本端点表现为「连分组维度都不存在」，故单独一条文案。
func SummaryNotWiredError(c Channel) error {
	return errors.New("日志通道 " + string(c) +
		" 的摘要尚未接入：本库没有带 level 字段的日志表，无法按级别统计")
}

// invalid 是本域的 422 工厂。
func invalid(field, detail string) error {
	return errs.New(errs.CodePLTValidationFailed, detail).
		WithFields(errs.FieldError{Field: field, Message: detail})
}
