// 日志清理任务处理器（worker 侧）。
//
// # 与 Service 的分工
//
// `logcleanup.Service` 负责「受理 + dry-run 预览」；本处理器负责**真正删除**。
// 两者共用 `ChannelSpec`（表名与时间列只来自代码常量），但删除走
// `DeleteRowsBefore`（分批、按 id 游标），它不在 `logcleanup.Repository` 接口里
// ——那是控制台读路径，不该长出一个「能删百万行」的方法。
package logcleanup

import (
	"context"
	"fmt"
	"time"

	"caiwu/reconstruction/internal/platform/background"
	"caiwu/reconstruction/internal/platform/worker"
)

// RowsDeleter 是执行删除所需的最小能力。
type RowsDeleter interface {
	CountRowsBefore(ctx context.Context, channel Channel, before time.Time) (uint64, error)
	DeleteRowsBefore(ctx context.Context, channel Channel, before time.Time) (uint64, error)
}

// TaskHandler 执行 `log_cleanup` 任务。
type TaskHandler struct {
	repo RowsDeleter
}

// NewTaskHandler 构造；repo 为 nil 即拒绝。
func NewTaskHandler(repo RowsDeleter) *TaskHandler {
	return &TaskHandler{repo: repo}
}

var _ worker.Handler = (*TaskHandler)(nil)

// Kind 报告本处理器负责的任务类型。
func (h *TaskHandler) Kind() background.TaskKind { return background.KindLogCleanup }

// cleanupPayload 是任务参数（与 Service 创建时写入的形状一致）。
//
// 只看 `op` 与清理范围；`dry_run` 已在受理阶段处理（dry-run 会同步完成，
// 不会进入 worker），因此这里出现 dry_run=true 说明是历史数据或误用——
// **按真删执行是危险的**，所以显式拒绝。
type cleanupPayload struct {
	Op      string `json:"op"`
	Channel string `json:"channel"`
	Before  string `json:"before"`
	DryRun  bool   `json:"dry_run"`
}

// Handle 执行清理。
func (h *TaskHandler) Handle(ctx context.Context, task *background.Task,
	progress func(percent uint8)) (any, error) {
	if h == nil || h.repo == nil {
		return nil, fmt.Errorf("logcleanup: 任务处理器未初始化")
	}

	var in cleanupPayload
	if err := worker.PayloadAs(task, &in); err != nil {
		return nil, err
	}
	if in.DryRun {
		// dry-run 不该走到 worker（受理时已同步完成）。真删是最危险的操作，
		// 宁可失败也不猜。
		return nil, fmt.Errorf("logcleanup: 收到 dry_run 任务（应已同步完成），拒绝真删")
	}

	channel := Channel(in.Channel)
	if _, ok := channel.Spec(); !ok {
		return nil, fmt.Errorf("logcleanup: 未登记的清理通道 %q", in.Channel)
	}
	before, err := time.Parse(time.RFC3339, in.Before)
	if err != nil {
		return nil, fmt.Errorf("logcleanup: 任务参数里的 before 不是 RFC3339: %q", in.Before)
	}

	// 先数一遍用于结果展示（也顺带在表不存在时提前返回 0）。
	total, err := h.repo.CountRowsBefore(ctx, channel, before)
	if err != nil {
		return nil, fmt.Errorf("logcleanup: 统计待删行数失败: %w", err)
	}
	if total == 0 {
		progress(100)
		return cleanupResult{Channel: string(channel), Deleted: 0, Planned: 0}, nil
	}

	deleted, err := h.repo.DeleteRowsBefore(ctx, channel, before)
	if err != nil {
		return nil, fmt.Errorf("logcleanup: 删除失败（已删 %d 行）: %w", deleted, err)
	}
	progress(100)
	return cleanupResult{Channel: string(channel), Deleted: deleted, Planned: total}, nil
}

// cleanupResult 是写进 result_json 的结果。
type cleanupResult struct {
	Channel string `json:"channel"`
	Planned uint64 `json:"planned"`
	Deleted uint64 `json:"deleted"`
}
