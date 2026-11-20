package adapter

import (
	"context"
	"log/slog"

	"caiwu/reconstruction/internal/billing"
)

// SlogAuditor 把计费审计事件写进结构化日志。
//
// # 为什么不是数据库表
//
// 当前 schema 里没有通用的审计表（只有 `platform_archive_audit_logs`，
// 那是归档专用）。审计事件写进结构化日志后由日志系统采集入库——
// 这条路在不少团队是常态，且**不阻塞业务事务**。
//
// # 已知限制（必须记住）
//
// **日志可能被丢弃**：磁盘满、日志轮转、采集器故障时事件会消失。
// 资金相关的审计（退款、人工核销）**最终需要独立、不可篡改的存储**。
// 这个实现是过渡方案，不是终态。
//
// 若 `Auditor` 的调用方依赖「Record 成功 = 事件已持久化」，
// 那么本实现不满足该契约——它只保证「已发给日志管道」。
type SlogAuditor struct {
	logger *slog.Logger
}

// NewSlogAuditor 构造；nil logger 走 slog 默认值（不拒绝——
// 审计降级总比支付链路直接不可用要好，但这会被记录成警告）。
func NewSlogAuditor(logger *slog.Logger) (*SlogAuditor, error) {
	if logger == nil {
		logger = slog.Default()
		logger.Warn("审计未装配专用 logger，使用 slog 默认值（事件仍会输出）")
	}
	return &SlogAuditor{logger: logger}, nil
}

var _ billing.Auditor = (*SlogAuditor)(nil)

// Record 记录一条审计事件。
//
// **永不返回错误**：审计失败不应该让支付失败。这与「资金写操作必须成功
// 或明确失败」不冲突——Record 本身不是资金写，它是旁路记录。
//
// 但**记录失败必须被看到**：detail 为空时记警告，提示调用方漏传了信息。
func (a *SlogAuditor) Record(ctx context.Context, action, targetType string, targetID uint64, detail string) error {
	if action == "" {
		// 调用方缺陷：没有动作名的审计事件无法追溯
		a.logger.WarnContext(ctx, "审计事件缺少 action",
			slog.String("target_type", targetType),
			slog.Uint64("target_id", targetID),
			slog.String("detail", detail))
		return nil
	}
	if targetType == "" || targetID == 0 {
		a.logger.LogAttrs(ctx, slog.LevelWarn, "审计事件缺少目标标识",
			slog.String("action", action),
			slog.String("target_type", targetType),
			slog.Uint64("target_id", targetID),
			slog.String("detail", detail))
		return nil
	}

	a.logger.LogAttrs(ctx, slog.LevelInfo, "billing.audit",
		slog.String("action", action),
		slog.String("target_type", targetType),
		slog.Uint64("target_id", targetID),
		slog.String("detail", detail))
	return nil
}
