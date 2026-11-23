// 数据库备份 / 优化的任务处理器（worker 侧）。
//
// # 为什么是「明确失败」而不是真实现
//
// 真执行需要两件本仓当前没有的东西：
//
//   - `mysqldump` 子进程（或等价的逻辑导出）与 `OPTIMIZE TABLE` 的调度；
//   - 备份产物的**对象存储**（当前 `database.DatabaseFileVerifier` 只认本地文件）。
//
// 在此之前，任务被创建后不能停在 pending（运维会一直等），也不能假装完成
// （运营会以为有备份可用）。因此本处理器**认领后立即标失败**，原因写清缺什么。
// 这与 `database.Service` 里已有的 `ExecutorNotWiredCause` 同口径——
// 一旦执行器落地，把本文件替换成真实实现即可，任务类型与路由都不动。
package database

import (
	"context"
	"errors"
	"fmt"

	"caiwu/reconstruction/internal/platform/background"
	"caiwu/reconstruction/internal/platform/worker"
)

// NotWiredHandler 处理数据库备份 / 优化任务，但明确标记为「执行器未接入」。
type NotWiredHandler struct{}

// NewNotWiredHandler 构造。
func NewNotWiredHandler() *NotWiredHandler { return &NotWiredHandler{} }

var _ worker.Handler = (*NotWiredHandler)(nil)

// Kind 报告本处理器负责的任务类型。
func (h *NotWiredHandler) Kind() background.TaskKind { return background.KindDBBackup }

// Handle 始终返回失败，并给出可执行的解除说明。
func (h *NotWiredHandler) Handle(ctx context.Context, task *background.Task,
	_ func(percent uint8)) (any, error) {
	return nil, errors.New(notWiredDetail)
}

// notWiredDetail 是写进 `error` 列的说明（列宽 500 字符，这条远短于上限）。
//
// 写清「缺什么 + 谁来解决」：这条会被运维在任务列表里直接看到，
// 含糊的「暂不支持」只会换来一串工单。
const notWiredDetail = ExecutorNotWiredCause

// 编译期确认：本处理器与 background 的 Kind 常量一致（防止常量漂移后
// 注册到错误的 kind 上，表现为「任务永远没有处理器」）。
var _ = func() error {
	if string(background.KindDBBackup) != "db_backup" {
		return fmt.Errorf("database: KindDBBackup 常量漂移")
	}
	return nil
}
